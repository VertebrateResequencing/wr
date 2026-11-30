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

// This file holds throughput benchmarks for the jobqueue manager's critical
// persistence paths, through the store interface on a real on-disk store in a
// temp dir, so that future performance regressions in adding, changing,
// archiving and modifying jobs can be caught (make speed). They are plain
// testing.B benchmarks, so only run under `go test -bench`; `go test` (and so
// `make test` and `make race`) never executes them. Until bbolt was retired
// (spec F5) they ran on bbolt and also reported its page writes per job.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/limiter"
	. "github.com/smartystreets/goconvey/convey"
)

const (
	// benchJobCount is the number of jobs each benchmark iteration operates
	// on: a few thousand, so that throughput, and the per-job commit cost, are
	// meaningful rather than dominated by fixed overheads.
	benchJobCount = 3000

	// benchLimitStoreParallelism is the RunParallel parallelism (goroutines per
	// GOMAXPROCS) of BenchmarkServerStoreLimitGroups' concurrent cases.
	benchLimitStoreParallelism = 16

	// benchArchiveConcurrency is how many jobs are archived concurrently, as
	// the live server archives from many simultaneous client-request handlers.
	benchArchiveConcurrency = 64

	// benchModifySeedJobs is how many live jobs, each with a dep group and a
	// dependency, BenchmarkModifyLiveJobsReverseLookup's store holds.
	benchModifySeedJobs = 5000
)

// BenchmarkOwnMemoryAccounting guards the per-job own-memory accounting cost on
// the runner's hot path. After a job command exits, Client.Execute adds the
// runner's own memory footprint to the job's peak RAM. It does this once per
// job, so the cost of that single measurement directly scales `wr add`
// throughput for large batches of trivial jobs.
//
// The two sub-benchmarks contrast the two ways to obtain that footprint:
//
//	own_pss - ownMemoryMB(): reads only this process's /proc/<pid>/smaps Pss.
//	          This is what Execute now uses.
//	tree    - currentMemory(os.Getpid()): the previous approach, which also
//	          walks the whole process tree via gopsutil Children(), enumerating
//	          every entry under /proc. On a busy host this whole-/proc scan is
//	          the bulk of the cost and was the source of the #503 v3->v4 gopsutil
//	          regression.
func BenchmarkOwnMemoryAccounting(b *testing.B) {
	pid := os.Getpid()

	b.Run("own_pss", func(b *testing.B) {
		for range b.N {
			if _, err := ownMemoryMB(); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("tree", func(b *testing.B) {
		for range b.N {
			if _, err := currentMemory(pid); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkAddJobs measures the add path: storing a batch of new jobs, and
// their lookups, through storeNewJobsGuarded, as the server does when jobs are
// added.
func BenchmarkAddJobs(b *testing.B) {
	ctx := context.Background()
	s := newBenchStore(b)

	for i := range b.N {
		// each batch is built with the timer stopped, so storage and not job
		// construction is measured, and needs unique keys, as an add treats
		// a duplicate key as already added.
		b.StopTimer()

		batch := makeBenchJobs(fmt.Sprintf("add-%d", i), benchJobCount)

		b.StartTimer()

		if _, err := s.storeNewJobsGuarded(ctx, batch, false, nil); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkServerStoreLimitGroups measures Server.storeLimitGroups, which every
// add, modify of limit groups and `wr limit` calls: with no limit groups, with a
// limit group whose limit is already stored (the usual case when adding to a
// limited group), with that from many adds at once, and with many adds at once
// each storing a new limit.
func BenchmarkServerStoreLimitGroups(b *testing.B) {
	s := newBenchStore(b)
	server := &Server{db: s, limiter: limiter.New(s.retrieveLimitGroup)}
	stored := map[string]*limiter.GroupData{"bench-lg": limiter.NewCountGroupData(5)}

	// changed-parallel's round-up runs share this store, so its group names
	// come from here, to be new to it on every call.
	var next atomic.Int64

	if err := server.storeLimitGroups(stored); err != nil {
		b.Fatal(err)
	}

	b.Run("none", func(b *testing.B) {
		none := map[string]*limiter.GroupData{}

		for range b.N {
			if err := server.storeLimitGroups(none); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("unchanged", func(b *testing.B) {
		for range b.N {
			if err := server.storeLimitGroups(stored); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("unchanged-parallel", func(b *testing.B) {
		b.SetParallelism(benchLimitStoreParallelism)
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if err := server.storeLimitGroups(stored); err != nil {
					b.Error(err)

					return
				}
			}
		})
	})

	b.Run("changed-parallel", func(b *testing.B) {
		b.SetParallelism(benchLimitStoreParallelism)
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				group := fmt.Sprintf("bench-new-%d", next.Add(1))

				err := server.storeLimitGroups(map[string]*limiter.GroupData{group: limiter.NewCountGroupData(5)})
				if err != nil {
					b.Error(err)

					return
				}
			}
		})
	})
}

// BenchmarkUpdateJobState measures the per-job state-change persistence path
// of the suspend, resume and kick style updates that the server makes with
// queueJobChangeAhead and does not wait for. Each iteration changes the state
// of a batch of jobs, then waits until every change is durable, so the timer
// covers the full persistence of the batch.
func BenchmarkUpdateJobState(b *testing.B) {
	ctx := context.Background()
	s := newBenchStore(b)
	inspector := inspectorOf(s)

	jobs := makeBenchJobs("update", benchJobCount)
	if _, err := s.storeNewJobsGuarded(ctx, jobs, false, nil); err != nil {
		b.Fatal(err)
	}

	if err := inspector.flush(); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()

	for range b.N {
		now := time.Now()

		// flip the state and bump a timestamp so the recorded state genuinely
		// differs each time.
		flip := func(job *Job) {
			if job.State == JobStateRunning {
				job.State = JobStateReserved
			} else {
				job.State = JobStateRunning
				job.StartTime = now
			}
		}

		for _, job := range jobs {
			s.queueJobChangeAhead(ctx, job, nil, flip)
		}

		if err := inspector.flush(); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkArchiveJobs measures the completion path: archiveCompletion
// recording a job complete and removing it from the live jobs, driven
// concurrently as the server drives it. Each iteration freshly stores
// benchJobCount live jobs (outside the timer) and then archives them all
// (inside the timer).
func BenchmarkArchiveJobs(b *testing.B) {
	s := newBenchStore(b)

	for i := range b.N {
		b.StopTimer()

		jobs := seedCompletableJobs(b, s, fmt.Sprintf("archive-%d", i))

		b.StartTimer()

		archiveJobsConcurrently(b, s, jobs)
	}
}

// BenchmarkModifyLiveJobsReverseLookup measures a modify that changes a live
// job's key, dep groups and dependencies, in a store holding
// benchModifySeedJobs other live jobs with dep groups and dependencies of their
// own, so that finding the modified job's lookups is not trivially cheap.
func BenchmarkModifyLiveJobsReverseLookup(b *testing.B) {
	ctx := context.Background()
	s := newBenchStore(b)

	jobs := make([]*Job, 0, benchModifySeedJobs)
	for i := range benchModifySeedJobs {
		job := testDBJob(fmt.Sprintf("echo seed %d", i), "seed")
		job.DepGroups = []string{fmt.Sprintf("seed-dg-%d", i)}
		job.Dependencies = Dependencies{NewDepGroupDependency(fmt.Sprintf("seed-parent-%d", i))}
		jobs = append(jobs, job)
	}

	if _, err := s.storeNewJobsGuarded(ctx, jobs, false, nil); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()

	for i := range b.N {
		b.StopTimer()

		target := testDBJob(fmt.Sprintf("echo target %d", i), "target")
		target.DepGroups = []string{fmt.Sprintf("target-dg-%d", i)}
		target.Dependencies = Dependencies{NewDepGroupDependency(fmt.Sprintf("target-parent-%d", i))}

		if _, err := s.storeNewJobsGuarded(ctx, []*Job{target}, false, nil); err != nil {
			b.Fatal(err)
		}

		modified := testDBJob(fmt.Sprintf("echo modified target %d", i), "target")
		modified.DepGroups = []string{fmt.Sprintf("modified-target-dg-%d", i)}
		modified.Dependencies = Dependencies{NewDepGroupDependency(fmt.Sprintf("modified-target-parent-%d", i))}

		b.StartTimer()

		if err := s.modifyLiveJobs(ctx, []string{target.Key()}, []*Job{modified}); err != nil {
			b.Fatal(err)
		}
	}
}

// newBenchStore opens a store in a temp dir through openStore, in Development
// mode so that backups do not perturb the measurements, closed when the
// benchmark ends.
func newBenchStore(b *testing.B) store {
	b.Helper()

	ctx := context.Background()
	dir := b.TempDir()

	s, _, err := openStore(ctx, storeConfig{dbFile: filepath.Join(dir, "queue.db"),
		dbBkFile: filepath.Join(dir, testStoreBackupFile), deployment: internal.Development})
	if err != nil {
		b.Fatal(err)
	}

	b.Cleanup(func() {
		if errc := s.close(ctx); errc != nil {
			b.Fatal(errc)
		}
	})

	return s
}

// seedCompletableJobs stores benchJobCount fresh live jobs and marks each as a
// successfully exited job with realistic completion data.
func seedCompletableJobs(b *testing.B, s store, prefix string) []*Job {
	b.Helper()

	jobs := makeBenchJobs(prefix, benchJobCount)
	if _, err := s.storeNewJobsGuarded(context.Background(), jobs, false, nil); err != nil {
		b.Fatal(err)
	}

	markBenchJobsCompleted(jobs)

	return jobs
}

// makeBenchJobs builds n valid, distinct jobs (distinct Cmd => distinct Key).
// prefix keeps keys unique across separate batches within one benchmark run.
func makeBenchJobs(prefix string, n int) []*Job {
	jobs := make([]*Job, n)
	for i := range n {
		jobs[i] = testDBJob(fmt.Sprintf("echo %s %d", prefix, i), "bench")
	}

	return jobs
}

// TestArchiveJobsConcurrentlyDoesNotDeadlockOnError guards the drain behaviour
// of archiveJobsConcurrently: a worker that hits an archive error must keep
// draining the unbuffered work channel rather than returning, otherwise the
// sender deadlocks once enough workers have exited. Every archive is made to
// fail by closing the store first, and the real helper is run via
// testing.Benchmark inside a watchdog: a regression to an early return would
// hang here, which the timeout turns into a clear failure instead of a stuck
// test run.
func TestArchiveJobsConcurrentlyDoesNotDeadlockOnError(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("archiveJobsConcurrently drains its work channel even when every archive errors", t, func() {
		ctx := context.Background()
		s := openStoreIn(ctx, storeKindLog, t.TempDir())

		// closing the store makes every later archive fail, so all
		// benchArchiveConcurrency workers take the error path.
		So(s.close(ctx), ShouldBeNil)

		// more jobs than workers, so an early-returning worker would leave the
		// sender blocked on the unbuffered channel.
		jobs := make([]*Job, benchArchiveConcurrency*4)
		for i := range jobs {
			jobs[i] = testDBJob(fmt.Sprintf("echo deadlock %d", i), "bench")
		}

		markBenchJobsCompleted(jobs)

		done := make(chan struct{})

		go func() {
			defer close(done)

			// testing.Benchmark gives a real *testing.B to pass to the helper.
			// The forced archive errors mark this inner benchmark as failed
			// (its result is discarded); they do not fail the parent test.
			_ = testing.Benchmark(func(b *testing.B) {
				b.Helper()
				archiveJobsConcurrently(b, s, jobs)
			})
		}()

		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("archiveJobsConcurrently deadlocked on an archive error")
		}
	})
}

// markBenchJobsCompleted marks each job as a successfully exited job with
// realistic completion data. Each job gets a distinct end time spread over a
// small window, as real jobs finish at distinct instants.
func markBenchJobsCompleted(jobs []*Job) {
	start := time.Now()

	for i, job := range jobs {
		job.Lock()
		job.State = JobStateComplete
		job.Exited = true
		job.StartTime = start
		job.EndTime = start.Add(time.Second).Add(time.Duration(i) * time.Microsecond)
		job.PeakRAM = 100
		job.Unlock()
	}
}

// archiveJobsConcurrently archives jobs in s with benchArchiveConcurrency
// workers, so that the store sees archives arriving together, as it does under
// the concurrent server request load.
//
// On an archive error a worker records it (b.Error is goroutine-safe) and sets
// a shared failed flag, but keeps draining work to completion rather than
// returning early, which would let the unbuffered-channel sender block forever
// once enough workers had exited.
func archiveJobsConcurrently(b *testing.B, s store, jobs []*Job) {
	b.Helper()

	work := make(chan *Job)

	var (
		wg     sync.WaitGroup
		failed atomic.Bool
	)

	for range benchArchiveConcurrency {
		wg.Go(func() {
			for job := range work {
				if failed.Load() {
					continue
				}

				if _, err := s.archiveCompletion(job.Key(), job); err != nil {
					b.Error(err)
					failed.Store(true)
				}
			}
		})
	}

	for _, job := range jobs {
		work <- job
	}

	close(work)
	wg.Wait()
}
