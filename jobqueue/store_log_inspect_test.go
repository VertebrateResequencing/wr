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

// The log store's storeInspector (spec A2).

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/internal"
	. "github.com/smartystreets/goconvey/convey"
)

var (
	// errLogStoreUnknownKind is count's error for a kind it does not know.
	errLogStoreUnknownKind = errors.New("unknown record kind")

	// errLogStoreNoBackups is forceBackup's error for a store with no backup
	// path, or an S3 one it never backs up to.
	errLogStoreNoBackups = errors.New("store makes no backups")
)

// logStoreFlushPoll is how often flush checks for unfinished writes.
const logStoreFlushPoll = time.Millisecond

var _ storeInspector = (*logStore)(nil)

// envStoreBackupChild makes TestLogBackupInspectorChild (the child half of
// TestLogBackupInspectorTempDir) do its work instead of skipping. Its value
// says how the child leaves the inspector it opens: storeBackupChildAbandon or
// storeBackupChildKilled.
const envStoreBackupChild = "WR_TEST_STORE_BACKUP_CHILD"

const (
	// storeBackupChildAbandon has the child return without closing its
	// inspector, as a failed assertion before the close does.
	storeBackupChildAbandon = "abandon"

	// storeBackupChildKilled has the child wait, its inspector open, to be
	// killed, as a test timeout or an interrupted run does.
	storeBackupChildKilled = "killed"
)

// storeBackupChildWait bounds how long a storeBackupChildKilled child waits to
// be killed, should its parent fail to.
const storeBackupChildWait = time.Minute

//nolint:gochecknoinits // registers this store kind's file opener
func init() {
	storeFileOpeners = append(storeFileOpeners, openLogBackupFileInspector)
}

// TestLogBackupInspectorChild is the child half of
// TestLogBackupInspectorTempDir: it opens an inspector over a log store's
// backup, reports the directory that restored it into, and never closes it.
func TestLogBackupInspectorChild(t *testing.T) {
	mode := os.Getenv(envStoreBackupChild)
	if mode == "" {
		t.Skip("child of TestLogBackupInspectorTempDir")
	}

	ctx := context.Background()

	Convey("A log store's backup opened by an inspector that is never closed", t, func() {
		src, err := newTestTempDir("inspector-src")
		So(err, ShouldBeNil)

		s := openStoreIn(ctx, src)
		So(inspectorOf(s).forceBackup(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		inspector, _, err := openLogBackupFileInspector(filepath.Join(src, testStoreBackupFile))
		So(err, ShouldBeNil)

		restored, ok := inspector.(*logStore)
		So(ok, ShouldBeTrue)

		fmt.Println("\n" + tempDirChildReport + filepath.Dir(restored.dir)) //nolint:forbidigo

		if mode == storeBackupChildKilled {
			time.Sleep(storeBackupChildWait)
		}
	})
}

// openLogBackupFileInspector is the storeFileOpeners entry for a log store's
// backup: a self-contained one (spec E5), or a backup directory an incremental
// backup writes (E4). It restores the backup at path into a store in a new
// temporary directory, as a manager restores a missing db file from its
// backup (spec E2), so that path itself is never changed. Closing it closes
// the store and removes the directory. The directory is a newTestTempDir, so
// one a test never closes, because an assertion failed first or the binary was
// killed, is still removed when the binary exits or by a later run's reaper.
func openLogBackupFileInspector(path string) (storeInspector, func() error, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}

	isTar := false
	if !info.IsDir() {
		if isTar, err = hasTarMagic(path, path); err != nil {
			return nil, nil, err
		}
	}

	if !info.IsDir() && !isTar {
		return nil, nil, fmt.Errorf("%w: %s", errNotSelfContainedBackup, path)
	}

	dir, err := newTestTempDir("store-backup")
	if err != nil {
		return nil, nil, err
	}

	ctx := context.Background()

	s, err := openLogStoreLocked(ctx, storeConfig{
		dbFile:     filepath.Join(dir, "queue.db"),
		dbBkFile:   path,
		deployment: internal.Development,
	})
	if err != nil {
		return nil, nil, errors.Join(err, os.RemoveAll(dir))
	}

	return s, func() error { return errors.Join(s.close(ctx), os.RemoveAll(dir)) }, nil
}

func TestLogBackupInspectorTempDir(t *testing.T) {
	if runnermode || servermode {
		return
	}

	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	Convey("Given a test that opens an inspector over a log store's backup and never closes it", t, func() {
		Convey("the directory it restored into is removed when its test binary exits", func() {
			dir := runStoreBackupChild(t, storeBackupChildAbandon)
			So(dir, ShouldStartWith, tmp)
			So(dir, shouldNotExist)
		})

		Convey("the directory it restored into is reaped by a later run after its test binary is killed", func() {
			dir := runStoreBackupChild(t, storeBackupChildKilled)
			So(dir, ShouldStartWith, tmp)

			_, err := os.Stat(dir)
			So(err, ShouldBeNil)

			reapDeadTestTempDirs()

			So(dir, shouldNotExist)
		})
	})
}

// runStoreBackupChild runs this test binary as TestLogBackupInspectorChild in
// mode, killing it once it reports if mode is storeBackupChildKilled, and
// returns the directory it reported once it has exited.
func runStoreBackupChild(t *testing.T, mode string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run", "^TestLogBackupInspectorChild$") //nolint:gosec

	cmd.Env = append(os.Environ(), envStoreBackupChild+"="+mode)

	if mode == storeBackupChildAbandon {
		out, err := cmd.CombinedOutput()
		So(err, ShouldBeNil)

		return childReportedDir(string(out))
	}

	stdout, err := cmd.StdoutPipe()
	So(err, ShouldBeNil)
	So(cmd.Start(), ShouldBeNil)

	dir := ""
	scanner := bufio.NewScanner(stdout)

	for dir == "" && scanner.Scan() {
		dir = childReportedDir(scanner.Text())
	}

	So(cmd.Process.Kill(), ShouldBeNil)

	err = cmd.Wait()
	So(err, ShouldNotBeNil)
	So(dir, ShouldNotBeEmpty)

	return dir
}

// childReportedDir returns the directory a child reported in out with
// tempDirChildReport, or "" if it reported none.
func childReportedDir(out string) string {
	for line := range strings.SplitSeq(out, "\n") {
		if reported, found := strings.CutPrefix(strings.TrimSpace(line), tempDirChildReport); found {
			return reported
		}
	}

	return ""
}

// openTestLogStore opens a log store in a new directory, closed when the
// Convey block ends, and returns it with its directory.
func openTestLogStore(t *testing.T, ctx context.Context) (*logStore, string) {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "store")
	s := openLogStoreIn(ctx, dir)

	Reset(func() { So(s.close(ctx), ShouldBeNil) })

	return s, dir
}

// beforeAndAfterReopen calls check with s, then with s reopened as a restart
// would (see reopenLogStore), so that check reads s while it is still open.
func beforeAndAfterReopen(ctx context.Context, s *logStore, check func(st *logStore)) {
	check(s)
	check(reopenLogStore(ctx, s))
}

// reopenLogStore closes s and opens its directory again, as a restart would,
// returning the new store, closed when the Convey block ends.
func reopenLogStore(ctx context.Context, s *logStore) *logStore {
	So(s.close(ctx), ShouldBeNil)

	reopened := openLogStoreIn(ctx, s.dir)

	Reset(func() { So(reopened.close(ctx), ShouldBeNil) })

	return reopened
}

// openLogStoreIn opens the log store in dir, asserting it opened. The caller
// closes it.
func openLogStoreIn(ctx context.Context, dir string) *logStore {
	s, err := openLogStore(ctx, dir)
	So(err, ShouldBeNil)

	return s
}

// unsealedSamples returns how many of values, samples of kind of reqGroup,
// segs's sealed segments do not hold.
func unsealedSamples(segs *histIndex, reqGroup string, kind histSampleKind, values []int) int {
	n := 0

	for _, v := range values {
		if _, sealed := slices.BinarySearch(segs.sampleValues(reqGroup, kind), v); !sealed {
			n++
		}
	}

	return n
}

// liveJob returns the keyed job as its latest durable spec and state, and
// whether it is live.
func (s *logStore) liveJob(key string) (*Job, bool, error) {
	k, err := parseLogKey(key)
	if err != nil {
		return nil, false, err
	}

	jobs, err := s.liveJobsOf([]logKey{k})
	if err != nil {
		return nil, false, err
	}

	return jobs[0], jobs[0] != nil, nil
}

// completeJob returns the keyed job as its history entry holds it, and whether
// it has one.
func (s *logStore) completeJob(key string) (*Job, bool, error) {
	k, err := parseLogKey(key)
	if err != nil {
		return nil, false, err
	}

	return s.historyJob(k)
}

// count returns how many records of kind the store holds.
func (s *logStore) count(kind recordKind) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	switch kind {
	case kindLive:
		return len(s.state.live), nil
	case kindComplete:
		return len(s.historyKeys()), nil
	case kindStdOut, kindStdErr:
		stream := stdOut
		if kind == kindStdErr {
			stream = stdErr
		}

		n := 0

		for _, e := range s.state.live {
			if e.hasStd[stream] {
				n++
			}
		}

		return n, nil
	case kindEnv:
		return len(s.state.envs), nil
	case kindLimit:
		return len(s.state.limits), nil
	case kindStat:
		return s.sampleCount(), nil
	default:
		return 0, fmt.Errorf("%w: %d", errLogStoreUnknownKind, kind)
	}
}

// forceBackup is storeInspector.forceBackup: it makes an incremental backup
// tick (spec E4) now, even if periodic backups are disabled, from when on the
// store keeps the wal files the backup may need, as a periodic store does.
func (s *logStore) forceBackup() error {
	if s.inc == nil {
		return errLogStoreNoBackups
	}

	if !s.startBackup() {
		return errDBClosed
	}

	defer s.backups.Done()

	return s.backupTick()
}

// flush is foldFlushed, then seals the open history segment, for a test that
// wants its history sealed.
func (s *logStore) flush() error {
	if err := s.foldFlushed(); err != nil {
		return err
	}

	return s.sealNow()
}

// foldFlushed waits until every write appended, and every job change queued,
// so far has finished, then folds them, so that what the folder writes, such as
// learned-requirement samples, is there too. It leaves the open history segment
// to seal when it is due, as the folder does.
func (s *logStore) foldFlushed() error {
	for s.writing.Load() != 0 {
		time.Sleep(logStoreFlushPoll)
	}

	return s.foldNow()
}

// archivedDecodeCount returns how many complete jobs s has decoded in full from
// its history.
func (s *logStore) archivedDecodeCount() uint64 {
	return s.archivedDecodes.Load()
}

// reqStatCache returns s's learned requirement cache.
func (s *logStore) reqStatCache() *reqStatCache {
	return s.reqStats
}

// sampleCount returns how many distinct learned-requirement samples history
// holds: those of the sealed segments, and those of the open segment they do
// not hold.
func (s *logStore) sampleCount() int {
	segs := s.segs()
	n := 0

	for _, samples := range segs.samples {
		for kind := range histSampleKinds {
			n += len(samples[kind])
		}
	}

	for reqGroup, samples := range s.openSampled() {
		for kind := range histSampleKinds {
			n += unsealedSamples(segs, reqGroup, kind, samples[kind])
		}
	}

	return n
}
