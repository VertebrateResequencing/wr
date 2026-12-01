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

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// BenchmarkLogStoreFold times adding a job and folding it, with a store
// directory holding 10 or 5,000 sealed history segments, about a year of them
// sealed by age: a fold's cost must not grow with them.
func BenchmarkLogStoreFold(b *testing.B) {
	if runnermode || servermode {
		return
	}

	for _, segments := range []int{10, 5000} {
		b.Run(fmt.Sprintf("segments=%d", segments), func(b *testing.B) {
			s := openFoldBenchStore(b, segments)
			i := 0

			for b.Loop() {
				jobs := testLogJobs(fmt.Sprintf("fold bench %d", i), "fold bench", 1)
				i++

				if _, err := s.storeNewJobsGuarded(context.Background(), jobs, false, nil); err != nil {
					b.Fatal(err)
				}

				if err := s.foldNow(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// openFoldBenchStore opens a log store with its folder paused, then puts
// segments files named as sealed history segments in its directory, numbered
// past any it seals, which the store never reads once open. The store closes,
// and its folder resumes, when b ends.
func openFoldBenchStore(b *testing.B, segments int) *logStore {
	b.Helper()

	paused := func() bool { return false }
	logFoldHook.Store(&paused)
	b.Cleanup(func() { logFoldHook.CompareAndSwap(&paused, nil) })

	s, err := openLogStore(context.Background(), filepath.Join(b.TempDir(), "store"))
	if err != nil {
		b.Fatal(err)
	}

	b.Cleanup(func() {
		if errc := s.close(context.Background()); errc != nil {
			b.Error(errc)
		}
	})

	for i := range segments {
		path := histSegmentPath(s.dir, uint32(0x10000000+i))
		if err = os.WriteFile(path, nil, dbFilePermission); err != nil {
			b.Fatal(err)
		}
	}

	return s
}
