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
	"encoding/binary"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

const (
	// unlookedCostJobs is how many jobs, each in a dep group of its own,
	// TestLogStoreAddCostWithUnlooked adds, so its dependent scan reads the
	// dependents of as many dep groups.
	unlookedCostJobs = 500

	// unlookedCostKeys is how many keys TestLogStoreAddCostWithUnlooked notes
	// as dropped by a modify not yet folded, as a big modify leaves them until
	// the folder folds it.
	unlookedCostKeys = 20000

	// depScanRoot is the dep group TestLogStoreDependentsScanReadsEachDepGroupOnce
	// scans from.
	depScanRoot = "root"
)

// TestLogStoreAddCostWithUnlooked proves that an add's dependent scan costs no
// more for the keys a modify not yet folded dropped, however many there are:
// reading a dep group's dependents must not copy them all.
func TestLogStoreAddCostWithUnlooked(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store, and what an add of jobs each in a dep group of its own allocates", t, func() {
		s, _ := openTestLogStore(t, ctx)

		add := func(prefix string) uint64 {
			jobs := testLogJobs(prefix, "unlooked-cost", unlookedCostJobs)
			for i, job := range jobs {
				job.DepGroups = []string{fmt.Sprintf("%s %d", prefix, i)}
			}

			var err error

			allocated := bytesAllocatedBy(func() { _, err = s.storeNewJobsGuarded(ctx, jobs, false, nil) })

			So(err, ShouldBeNil)

			return allocated
		}

		alone := add("unlooked cost alone")

		Convey("the same add made while many keys are dropped by a modify not yet folded allocates under twice "+
			"as much", func() {
			s.mu.Lock()

			for i := range unlookedCostKeys {
				var k logKey

				binary.BigEndian.PutUint64(k[:], uint64(i)+1)
				s.state.unlooked[k] = 1
			}

			s.mu.Unlock()

			So(add("unlooked cost with"), ShouldBeLessThan, 2*alone)
		})
	})
}

// TestLogStoreReverseDepsChangedDuringRead proves that the dependents of a dep
// group are those of one moment, even when a modify not yet folded is applied
// or folded while they are read. They leave out a key such a modify dropped
// from the group, even once the folder has folded it: the read can find the
// key's postings from before the fold, which the fold stops queries skipping
// only once it has dropped them. And they hold a key a modify applied during
// the read makes depend on the group, though it drops the key's postings.
func TestLogStoreReverseDepsChangedDuringRead(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store with its folder paused, holding the folded completion of a job depending on g1, "+
		"reopened from a checkpoint, so only its postings say it did, the job added again depending on g3", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)

		job := testDBJob("echo reverse deps changed during read", "rdchanged")
		job.Dependencies = Dependencies{NewDepGroupDependency("g1")}
		_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
		So(err, ShouldBeNil)
		So(archiveConcurrently(s, []*Job{job}, time.Now().Truncate(time.Second)), ShouldBeNil)
		foldOverlay(s)
		So(s.checkpoint(), ShouldBeNil)

		s = reopenLogStore(ctx, s)

		again := modifiedCopy(job, job.Cmd)
		again.Dependencies = Dependencies{NewDepGroupDependency("g3")}
		_, err = s.storeNewJobsGuarded(ctx, []*Job{again}, false, nil)
		So(err, ShouldBeNil)

		k := mustLogKey(job)

		var posted []logKey

		So(s.foldedReverseDeps("g1", func(pk logKey) { posted = append(posted, pk) }), ShouldBeNil)
		So(posted, ShouldResemble, []logKey{k})

		s.mu.RLock()
		So(s.state.reverseDeps["g1"], ShouldBeEmpty)
		s.mu.RUnlock()

		dependsOn := func(dg string) *Job {
			modified := modifiedCopy(job, job.Cmd)
			modified.Dependencies = Dependencies{NewDepGroupDependency(dg)}

			return modified
		}

		duringRead := func(fn func()) {
			var calls atomic.Int32

			hook := func() {
				if calls.Add(1) == 1 {
					fn()
				}
			}
			logReverseDepsReadHook.Store(&hook)

			Reset(func() { logReverseDepsReadHook.Store(nil) })
		}

		Convey("then modified, keeping its key, to depend on g2, g1's dependents, read while the folder folds "+
			"the modify, leave it out", func() {
			So(s.modifyLiveJobs(ctx, []string{job.Key()}, []*Job{dependsOn("g2")}), ShouldBeNil)

			s.mu.RLock()
			So(s.state.unlooked, ShouldContainKey, k)
			s.mu.RUnlock()

			duringRead(func() { So(s.foldNow(), ShouldBeNil) })

			keys, errd := s.reverseDepKeys("g1")
			So(errd, ShouldBeNil)
			So(keys, ShouldBeEmpty)

			s.mu.RLock()
			So(s.state.unlooked, ShouldBeEmpty)
			s.mu.RUnlock()

			onG2, errd := s.reverseDepKeys("g2")
			So(errd, ShouldBeNil)
			So(onG2, ShouldResemble, []logKey{k})
		})

		Convey("g1's dependents, read while a modify of it, keeping its key, to depend on g1 is applied, hold "+
			"it", func() {
			duringRead(func() {
				So(s.modifyLiveJobs(ctx, []string{job.Key()}, []*Job{dependsOn("g1")}), ShouldBeNil)
			})

			keys, errd := s.reverseDepKeys("g1")
			So(errd, ShouldBeNil)
			So(keys, ShouldResemble, []logKey{k})

			s.mu.RLock()
			So(s.state.unlooked, ShouldContainKey, k)
			s.mu.RUnlock()
		})
	})
}

// BenchmarkLogStoreAddWithUnlooked measures an add of 2000 jobs, each in a dep
// group of its own, with no keys, and with 100000 keys, dropped by a modify
// not yet folded.
func BenchmarkLogStoreAddWithUnlooked(b *testing.B) {
	ctx := context.Background()

	for _, unlooked := range []int{0, 100000} {
		b.Run(fmt.Sprintf("unlooked=%d", unlooked), func(b *testing.B) {
			s, err := openLogStore(ctx, filepath.Join(b.TempDir(), "store"))
			if err != nil {
				b.Fatal(err)
			}

			defer func() {
				if errc := s.close(ctx); errc != nil {
					b.Fatal(errc)
				}
			}()

			s.mu.Lock()

			for i := range unlooked {
				var k logKey

				binary.BigEndian.PutUint64(k[:], uint64(i)+1)
				s.state.unlooked[k] = 1
			}

			s.mu.Unlock()

			n := 0

			for b.Loop() {
				prefix := fmt.Sprintf("bench unlooked %d", n)
				n++

				jobs := testLogJobs(prefix, "unlooked-bench", 2000)
				for i, job := range jobs {
					job.DepGroups = []string{fmt.Sprintf("%s %d", prefix, i)}
				}

				if _, err = s.storeNewJobsGuarded(ctx, jobs, false, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestLogStoreDependentsScanReadsEachDepGroupOnce proves a dependents scan
// reads a dep group once however many of the dependents it finds are in it:
// the scan's result would be the same, but each repeat is a read of the
// reverse dep group index and history's postings.
func TestLogStoreDependentsScanReadsEachDepGroupOnce(t *testing.T) {
	ctx := context.Background()

	Convey("Given jobs x and y in dep group a, both depending on root, and z depending on a", t, func() {
		s, _ := openTestLogStore(t, ctx)

		x := testDBJob("echo depscan x", "depscan")
		x.Dependencies = Dependencies{NewDepGroupDependency(depScanRoot)}
		x.DepGroups = []string{"a"}
		y := testDBJob("echo depscan y", "depscan")
		y.Dependencies = Dependencies{NewDepGroupDependency(depScanRoot)}
		y.DepGroups = []string{"a"}
		z := testDBJob("echo depscan z", "depscan")
		z.Dependencies = Dependencies{NewDepGroupDependency("a")}

		_, err := s.storeNewJobsGuarded(ctx, []*Job{x, y, z}, false, nil)
		So(err, ShouldBeNil)

		reads := 0
		hook := func() { reads++ }
		logReverseDepsReadHook.Store(&hook)

		Reset(func() { logReverseDepsReadHook.Store(nil) })

		Convey("a dependents scan from root finds all three, reading root and a once each", func() {
			_, live, errd := s.dependentJobs(map[string]bool{depScanRoot: true}, nil)
			So(errd, ShouldBeNil)
			So(live, ShouldHaveLength, 3)
			So(reads, ShouldEqual, 2)
		})
	})
}
