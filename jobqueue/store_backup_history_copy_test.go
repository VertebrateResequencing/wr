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
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/VertebrateResequencing/wr/internal"
	. "github.com/smartystreets/goconvey/convey"
)

// copyTestTicks is how many ticks' worth of deferTestJobs the history copy
// tests archive and seal into one segment, over 3MiB of zstd blocks.
const copyTestTicks = 150

func TestLogStoreIncrementalBackupPacesHistoryEveryMiB(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment whose sealed history segment is over 3MiB, and the "+
		"default backup pace", t, func() {
		withManualBackupTicks()
		pauseLogFolder()

		origHook := backupPaceHook
		backupPaceHook = func() { incTestPaces.Add(1) }

		Reset(func() { backupPaceHook = origHook })

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)
		segment := sealCopyTestSegment(ctx, s)

		Convey("a tick forces the writeback of its copy of the segment at least once a MiB", func() {
			rec := recordBackupOps(s)

			So(s.backupTick(), ShouldBeNil)

			n := rec.putBytes[segment]
			So(n, ShouldBeGreaterThan, 3<<20)
			So(rec.paces[segment], ShouldBeGreaterThanOrEqualTo, int(n>>20)-1)
		})
	})
}

func TestLogStoreIncrementalBackupDropsHistoryCopyFromCache(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment whose sealed history segment is over 3MiB, backing up "+
		"to a directory paced every 128KiB", t, func() {
		withManualBackupTicks()
		pauseLogFolder()

		origBytes := backupCopySyncBytes
		backupCopySyncBytes = 128 << 10

		Reset(func() { backupCopySyncBytes = origBytes })

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)
		segment := sealCopyTestSegment(ctx, s)

		Convey("a tick's copy of it is left mostly out of the page cache, so a large copy does not evict "+
			"pages the manager uses", func() {
			So(s.backupTick(), ShouldBeNil)

			f, err := os.Open(filepath.Join(cfg.dbBkFile, segment))
			So(err, ShouldBeNil)

			defer f.Close()

			info, err := f.Stat()
			So(err, ShouldBeNil)
			So(info.Size(), ShouldBeGreaterThan, 3<<20)
			soResidency(t, f, info.Size(), ShouldBeLessThanOrEqualTo, 0.5)
		})
	})
}

// sealCopyTestSegment adds and archives copyTestTicks ticks' worth of
// deferTestJobs in s, folds them and seals them into one segment, and returns
// its name.
func sealCopyTestSegment(ctx context.Context, s *logStore) string {
	r := rand.New(rand.NewSource(1)) //nolint:gosec // reproducible commands

	jobs := make([]*Job, 0, copyTestTicks*20)
	for tick := range copyTestTicks {
		jobs = append(jobs, deferTestJobs(r, tick)...)
	}

	_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
	So(err, ShouldBeNil)
	archiveIncTestJobs(s, jobs)
	foldOverlay(s)
	So(s.segs().segs, ShouldHaveLength, 1)

	return filepath.Base(histSegmentPath("", s.segs().segs[0].n))
}

// deferTestJobs returns 20 jobs for tick, each with 4KiB of random hex in its
// command, so each tick ships some tens of KiB of wal.
func deferTestJobs(r *rand.Rand, tick int) []*Job {
	jobs := make([]*Job, 20)
	pad := make([]byte, 4096)

	for i := range jobs {
		for j := range pad {
			pad[j] = "0123456789abcdef"[r.Intn(16)]
		}

		jobs[i] = testDBJob(fmt.Sprintf("echo defer %d %d %s", tick, i, pad), incTestRepGroup)
	}

	return jobs
}
