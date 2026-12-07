/*******************************************************************************
 * Copyright (c) 2026 Genome Research Ltd.
 *
 * Author: Sendu Bala <sb10@sanger.ac.uk>
 *
 * Permission is hereby granted, free of charge, to any person obtaining
 * a copy of this software and associated documentation files (the
 * "Software"), to deal in the Software without restriction, including
 * without limitation the rights to use, copy, modify, merge, publish,
 * distribute, sublicense, and/or sell copies of the Software, and to
 * permit persons to whom the Software is furnished to do so, subject to
 * the following conditions:
 *
 * The above copyright notice and this permission notice shall be included
 * in all copies or substantial portions of the Software.
 *
 * THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND,
 * EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF
 * MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT.
 * IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY
 * CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT,
 * TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE
 * SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
 ******************************************************************************/

package jobqueue

// Measuring what one call allocates, apart from what the rest of the process
// allocates meanwhile.

import (
	"reflect"
	"runtime"
)

// bytesAllocatedBy returns how many bytes fn allocates on its own goroutine:
// those of the heap profile's allocations made under allocMeasured, sampling
// every allocation while fn runs. Unlike MemStats.TotalAlloc, it leaves out
// what other goroutines allocate meanwhile, such as a store's background work
// or a goroutine an earlier test left running. It misses what fn allocates on
// goroutines it starts, and allocations more than the profile's stack depth
// (128 frames) below allocMeasured.
//
// It must not be used in a parallel test: the sampling rate it sets is the
// process's, and a measurement running at the same time, under its own
// allocMeasured, would be counted as fn's.
func bytesAllocatedBy(fn func()) uint64 {
	bytes, _ := allocatedBy(fn)

	return bytes
}

// mallocsBy returns how many heap objects fn allocates on its own goroutine,
// counted as bytesAllocatedBy counts bytes, with the same limits. Unlike
// MemStats.Mallocs, it leaves out what other goroutines allocate meanwhile.
// It also counts fewer tiny allocations (under 16 bytes, holding no pointers):
// the profile records one only when it starts a new 16-byte block, not those
// packed into a block already started. A race build packs no tiny
// allocations, so there it counts about as many as MemStats.Mallocs.
func mallocsBy(fn func()) uint64 {
	_, objects := allocatedBy(fn)

	return objects
}

// allocatedBy returns the bytes and objects fn allocates on its own goroutine
// (see bytesAllocatedBy).
func allocatedBy(fn func()) (uint64, uint64) {
	rate := runtime.MemProfileRate
	runtime.MemProfileRate = 1

	defer func() { runtime.MemProfileRate = rate }()

	beforeBytes, beforeObjects := allocatedUnderMeasured()

	allocMeasured(fn)

	afterBytes, afterObjects := allocatedUnderMeasured()

	return afterBytes - beforeBytes, afterObjects - beforeObjects
}

// allocatedUnderMeasured returns the bytes and objects the heap profile has
// recorded allocated under allocMeasured, after a GC, which publishes all
// those made before it.
func allocatedUnderMeasured() (uint64, uint64) {
	runtime.GC()

	measured := runtime.FuncForPC(reflect.ValueOf(allocMeasured).Pointer()).Name()

	var bytes, objects uint64

	for _, r := range memProfileRecords() {
		if stackHolds(r.Stack(), measured) {
			bytes += uint64(r.AllocBytes)     //nolint:gosec // a count of bytes, never negative
			objects += uint64(r.AllocObjects) //nolint:gosec // a count of objects, never negative
		}
	}

	return bytes, objects
}

// memProfileRecords returns every record of the heap profile, freed or not.
func memProfileRecords() []runtime.MemProfileRecord {
	n, _ := runtime.MemProfile(nil, true)

	for {
		records := make([]runtime.MemProfileRecord, n+n/4+16)

		var ok bool
		if n, ok = runtime.MemProfile(records, true); ok {
			return records[:n]
		}
	}
}

// stackHolds says if stack, expanded to frames including inlined ones, holds a
// frame of the function named name.
func stackHolds(stack []uintptr, name string) bool {
	frames := runtime.CallersFrames(stack)

	for {
		frame, more := frames.Next()
		if frame.Function == name {
			return true
		}

		if !more {
			return false
		}
	}
}

// allocMeasured calls fn, as the frame bytesAllocatedBy finds in the stacks of
// fn's allocations.
//
//go:noinline
func allocMeasured(fn func()) {
	fn()
}
