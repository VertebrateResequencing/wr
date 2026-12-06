//go:build reliability_repro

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

// DB GENERATOR for the reliable4 FINDING 1 scale gate
// (.docs/reliable4/prod-run-20260817.md): it builds a manager store whose
// ARCHIVED history is large, so that developers/wrdev.sh control-rpc-history can
// point a REAL wr manager at it and time the REAL `wr limit` / `wr suspend -i` /
// `wr resume -i -z` commands against it.
//
// The history is written straight into one sealed history segment, as a fold
// would leave it, because running hundreds of thousands of jobs through the
// queue to get the same shape would take hours. Nothing else is pre-populated:
// the manager under test adds its own live jobs.
//
// Production's shape, for reference: ~2.15M complete records averaging ~1.5KB
// against ~118k live jobs, and `wr resume -i portal -z` over that history ran
// CPU-bound for 12+ minutes and took the manager's heap from 0.35GB to 12.1GB.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	jqs "github.com/VertebrateResequencing/wr/jobqueue/scheduler"
	"github.com/ugorji/go/codec"
)

const (
	historySeedDefaultArchived = 400000
	historySeedDefaultGroups   = 20

	// historySeedPadding pads each archived job's Cwd so its encoded record is
	// production-sized (~1.5KB) rather than the ~200 bytes a minimal test job
	// encodes to. Record size is what turns a decode-everything scan into a heap
	// excursion, so a gate seeded with tiny records would understate the bug.
	historySeedPadding = 1200
)

// TestReliable4SeedArchivedHistory writes a store with WR_HS_ARCHIVED archived
// jobs spread evenly over WR_HS_GROUPS RepGroups named <WR_HS_RG_PREFIX><n>, at
// WR_HS_DB, which must not exist. It is a generator, not an assertion:
// developers/wrdev.sh control-rpc-history runs it and then measures a real
// manager serving that store.
func TestReliable4SeedArchivedHistory(t *testing.T) {
	dir := os.Getenv("WR_HS_DB")
	if dir == "" {
		t.Skip("set WR_HS_DB to the store directory to create (see wrdev.sh control-rpc-history)")
	}

	archived := historySeedEnvInt("WR_HS_ARCHIVED", historySeedDefaultArchived)
	groups := historySeedEnvInt("WR_HS_GROUPS", historySeedDefaultGroups)
	prefix := os.Getenv("WR_HS_RG_PREFIX")

	if prefix == "" {
		prefix = "hsrg"
	}

	if groups < 1 || archived < groups {
		t.Fatalf("need WR_HS_ARCHIVED (%d) >= WR_HS_GROUPS (%d) >= 1", archived, groups)
	}

	perGroup := archived / groups
	started := time.Now()

	seeded, size := seedHistoryStore(t, dir, prefix, groups, perGroup)

	fmt.Printf("HISTORY-SEED archived=%d groups=%d perGroup=%d bytes=%d recordBytes=%d seconds=%.1f db=%s\n",
		seeded, groups, perGroup, size, size/int64(seeded), time.Since(started).Seconds(), dir)
}

func historySeedEnvInt(name string, fallback int) int {
	value, err := strconv.Atoi(os.Getenv(name))
	if err != nil || value <= 0 {
		return fallback
	}

	return value
}

// seedHistoryStore creates a log store in dir and writes perGroup archived jobs
// of each of groups RepGroups into its first history segment, returning how
// many completions it wrote and the size of the store, having checked that the
// store opens holding them all.
func seedHistoryStore(t *testing.T, dir, prefix string, groups, perGroup int) (int, int64) {
	t.Helper()

	ctx := context.Background()

	if _, err := os.Stat(dir); err == nil {
		t.Fatalf("%s already exists", dir)
	}

	s, err := openLogStore(ctx, dir)
	if err != nil {
		t.Fatalf("could not create a store in %s: %s", dir, err)
	}

	if err = s.close(ctx); err != nil {
		t.Fatalf("could not close %s: %s", dir, err)
	}

	w, err := createHistSegment(dir, 1, new(codec.BincHandle))
	if err != nil {
		t.Fatalf("could not create a history segment in %s: %s", dir, err)
	}

	end := time.Now()
	seq := uint64(0)

	for g := range groups {
		repGroup := prefix + strconv.Itoa(g)

		for i := range perGroup {
			seq++

			if err = addSeededCompletion(w, historySeedJob(prefix, repGroup, i, end), repGroup, seq); err != nil {
				t.Fatalf("could not add a completion of %s: %s", repGroup, err)
			}
		}
	}

	if err = w.seal(historyPos{}); err != nil {
		t.Fatalf("could not seal the history segment in %s: %s", dir, err)
	}

	checkSeededStore(t, ctx, dir, int(seq))

	size, err := storeBytes(dir)
	if err != nil {
		t.Fatalf("could not size %s: %s", dir, err)
	}

	return int(seq), size
}

// addSeededCompletion adds job's completion, of seq, and an rglookup of it
// under repGroup to w.
func addSeededCompletion(w *histSegmentWriter, job *Job, repGroup string, seq uint64) error {
	k, err := parseLogKey(job.Key())
	if err != nil {
		return err
	}

	if err = w.addLookup(repGroup, k, seq); err != nil {
		return err
	}

	return w.addCompletion(&historyFolded{key: k, seq: seq, job: job})
}

// historySeedJob returns job i of repGroup, completed at end, whose encoded
// size is production-like. Its own RepGroup is prefix, as every seeded job's
// is, so that the jobs differ only in their Cmd and all fall in one status
// group, which control-rpc-history's `wr status -z --limit 1` relies on; each
// is found under repGroup by its rglookup, as a job added again under another
// RepGroup is.
func historySeedJob(prefix, repGroup string, i int, end time.Time) *Job {
	pad := strings.Repeat("d", historySeedPadding)

	return &Job{
		Cmd: "bash -c 'set -euo pipefail; compress --input /lustre/scratch/" + pad[:200] + "/" + repGroup + "/" +
			strconv.Itoa(i) + " --output /lustre/scratch/out --threads 4'",
		Cwd:          "/lustre/scratch/" + pad,
		ReqGroup:     prefix + "-reqgroup",
		RepGroup:     prefix,
		Requirements: &jqs.Requirements{RAM: 2000, Time: time.Hour, Cores: 2, Disk: 10, Other: make(map[string]string)},
		DepGroups:    []string{prefix + "-depgroup"},
		LimitGroups:  []string{prefix + "-limitgroup"},
		State:        JobStateComplete,
		Exited:       true,
		Exitcode:     0,
		StartTime:    end.Add(-time.Hour),
		EndTime:      end,
		PeakRAM:      1500,
		PeakDisk:     8,
		CPUtime:      time.Hour,
		Attempts:     1,
	}
}

// checkSeededStore fails t unless the store in dir opens holding want
// completed jobs.
func checkSeededStore(t *testing.T, ctx context.Context, dir string, want int) {
	t.Helper()

	s, err := openLogStore(ctx, dir)
	if err != nil {
		t.Fatalf("could not reopen %s: %s", dir, err)
	}

	got, errc := s.count(kindComplete)

	if err = errors.Join(errc, s.close(ctx)); err != nil {
		t.Fatalf("could not close %s: %s", dir, err)
	}

	if got != want {
		t.Fatalf("%s holds %d completed jobs, not %d", dir, got, want)
	}
}
