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

// The big-DB speed scenarios (add-storm, archive-rate and archive-ceiling)
// time the store's add and archive paths against a production-sized history.
// Their fixtures are bbolt files, as they were before spec F5, so the speed
// gate's baseline can run them as it always did; this tree converts its copy
// of the fixture to a log store first, outside the measured window, with the
// same conversion a manager's first start runs.
//
// A store's history ages as well as grows: the folder seals a segment at
// histSegmentBytes of records or at histSegmentAge, so production's store gains
// about one segment an hour, some 8,760 a year, whatever their size. The
// conversion alone would seal this history into a handful of 256MiB segments,
// and a cost that grows with the number of segments would then not show. So
// the conversion seals at a size that gives the converted history about as many
// segments as a store some months old has: the fixture's size over
// bigDBAgedSegmentDivisor, unless WR_BIGDB_SEGMENT_KIB says otherwise (0 for
// production's 256MiB). The timed window runs at production's limits.

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/internal"
	"golang.org/x/sys/unix"
)

// bigDBAgedSegmentDivisor is the fixture bytes per history segment of a
// converted big-DB store. It gives the speed gate's fixtures 3,578 (pristine6),
// 3,764 (prod.db) and 4,659 (pristine10) segments: some months of production's
// one an hour.
const bigDBAgedSegmentDivisor = 10_000

// bigDBWork returns the path a scenario's mutable copy of dbFile goes at:
// name in the directory workEnv names, else in WRDEV_ROOT, else beside dbFile.
// That is how the same run is taken on NFS or on local disk.
func bigDBWork(workEnv, dbFile, name string) string {
	scratch := os.Getenv(workEnv)
	if scratch == "" {
		scratch = os.Getenv("WRDEV_ROOT")
	}

	if scratch == "" {
		scratch = filepath.Dir(dbFile)
	}

	return filepath.Join(scratch, name)
}

// convertBigDB makes work a log store converted from a copy of the bbolt file
// dbFile, which is never opened itself, and registers its removal, with
// everything else named work followed by something (its backup, lock and the
// conversion's sidecars), for the end of the test.
//
// It converts by opening and closing the store, as a manager's first start
// does, then deletes the bbolt copy the conversion keeps at a pre name, which
// nothing reads again, and writes the filesystem's dirty data to disk, so the
// caller's measured window opens on the converted store with neither the
// conversion nor its writeback pending (see copyBigDBSynced).
func convertBigDB(t *testing.T, ctx context.Context, tag, dbFile, work string) {
	t.Helper()

	reliable4RSRemoveWork(work)
	t.Cleanup(func() { reliable4RSRemoveWork(work) })

	t.Logf("%s: copying big DB %s -> %s (mutated by the run)", tag, dbFile, work)

	t0 := time.Now()

	if err := copyBigDBSynced(dbFile, work); err != nil {
		t.Fatalf("failed to copy big DB: %v", err)
	}

	t.Logf("%s: copy took %s", tag, time.Since(t0).Round(time.Second))

	t0 = time.Now()

	segBytes := bigDBSegmentBytes(dbFile)
	convertAged(t, ctx, work, segBytes)

	kept, err := filepath.Glob(work + storeBoltPreInfix + "*")
	if err != nil {
		t.Fatalf("listing the bbolt file kept beside %s failed: %v", work, err)
	}

	for _, path := range kept {
		if err = os.Remove(path); err != nil {
			t.Fatalf("removing the kept bbolt file %s failed: %v", path, err)
		}
	}

	syncFilesystemOf(t, work)

	segments, err := histSegmentNumbers(work)
	if err != nil {
		t.Fatalf("listing the history segments of %s failed: %v", work, err)
	}

	t.Logf("%s: converted to a log store of %.2fGiB with %d history segments sealed at %dKiB "+
		"in %s (outside the measured window)", tag, float64(pathBytes(work))/(1<<30),
		len(segments), segBytes>>10, time.Since(t0).Round(time.Second))
}

// bigDBSegmentBytes returns the bytes of records at which convertBigDB's
// conversion of dbFile seals each history segment: WR_BIGDB_SEGMENT_KIB KiB if
// that is set (histSegmentBytes if it is 0), else dbFile's size over
// bigDBAgedSegmentDivisor.
func bigDBSegmentBytes(dbFile string) int64 {
	if kib := envIntDefault("WR_BIGDB_SEGMENT_KIB", -1); kib >= 0 {
		if kib == 0 {
			return histSegmentBytes
		}

		return int64(kib) << 10
	}

	info, err := os.Stat(dbFile)
	if err != nil || info.Size() < bigDBAgedSegmentDivisor {
		return histSegmentBytes
	}

	return info.Size() / bigDBAgedSegmentDivisor
}

// convertAged converts the bbolt file at work to a log store by opening and
// closing it, sealing its history segments at segBytes of records, and puts
// the production limit back before it returns.
func convertAged(t *testing.T, ctx context.Context, work string, segBytes int64) {
	t.Helper()

	logHistSegmentBytes.Store(segBytes)
	defer logHistSegmentBytes.Store(0)

	s, _, err := openStore(ctx, storeConfig{
		dbFile: work, dbBkFile: work + "_bk", deployment: internal.Development,
	})
	if err != nil {
		t.Fatalf("converting %s failed: %v", work, err)
	}

	if err = s.close(ctx); err != nil {
		t.Fatalf("closing the store converted at %s failed: %v", work, err)
	}
}

// syncFilesystemOf writes everything dirty on path's filesystem to disk.
func syncFilesystemOf(t *testing.T, path string) {
	t.Helper()

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("opening %s to sync its filesystem failed: %v", path, err)
	}

	defer func() { _ = f.Close() }()

	if unix.Syncfs(int(f.Fd())) != nil {
		unix.Sync()
	}
}

// pathBytes returns the total size of the regular files at or under path, or
// 0 if there are none.
func pathBytes(path string) int64 {
	var total int64

	err := filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil //nolint:nilerr // a file removed mid-walk just does not count
		}

		if info, errs := d.Info(); errs == nil {
			total += info.Size()
		}

		return nil
	})
	if err != nil {
		return 0
	}

	return total
}
