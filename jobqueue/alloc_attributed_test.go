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
func bytesAllocatedBy(fn func()) uint64 {
	rate := runtime.MemProfileRate
	runtime.MemProfileRate = 1

	defer func() { runtime.MemProfileRate = rate }()

	before := bytesAllocatedUnderMeasured()

	allocMeasured(fn)

	return bytesAllocatedUnderMeasured() - before
}

// bytesAllocatedUnderMeasured returns the bytes the heap profile has recorded
// allocated under allocMeasured, after a GC, which publishes all those made
// before it.
func bytesAllocatedUnderMeasured() uint64 {
	runtime.GC()

	measured := runtime.FuncForPC(reflect.ValueOf(allocMeasured).Pointer()).Name()

	var total uint64

	for _, r := range memProfileRecords() {
		if stackHolds(r.Stack(), measured) {
			total += uint64(r.AllocBytes) //nolint:gosec // a count of bytes, never negative
		}
	}

	return total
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
