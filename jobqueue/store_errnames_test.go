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

// Tests that every way an error leaves a running store, a method's return or
// a log line, names its files under dbFile as configured when dbFile is a
// symbolic link to the store directory, not the link's target.

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/VertebrateResequencing/wr/limiter"
	. "github.com/smartystreets/goconvey/convey"
)

// errNamesRepGroup is the rep group of the jobs these tests store.
const errNamesRepGroup = "errnames"

// errNamesJobs are the jobs an errNames store holds: archived, sealed in a
// history segment; member, in dep group errnames, which dependent depends on;
// and std, which has stored std. failSync, once set, fails the store's next
// wal sync (see walSyncFailer).
type errNamesJobs struct {
	archived, member, dependent, std *Job
	failSync                         *atomic.Bool
	logCtx                           context.Context //nolint:containedctx // the context the store logs with
}

// linkedErrNamesStore opens a store at the target of a symbolic link at the db
// file, logging to the returned log's path, holding errNamesJobs, then
// reopens it, so that nothing it holds is cached, and returns it, its config
// and its target. The folder is paused.
func linkedErrNamesStore(t *testing.T, ctx context.Context) (*logStore, storeConfig, string, string, errNamesJobs) {
	t.Helper()

	pauseLogFolder()

	logPath, logCtx := managerLogContext(t, ctx)

	cfg, _ := logStoreOpenConfig(t)
	target := filepath.Join(t.TempDir(), "target.db")
	So(os.Symlink(target, cfg.dbFile), ShouldBeNil)

	s, err := openLogStoreLocked(logCtx, cfg)
	So(err, ShouldBeNil)

	jobs := errNamesJobs{
		archived:  testDBJob("echo errnames archived", errNamesRepGroup),
		member:    testDBJob("echo errnames member", errNamesRepGroup),
		dependent: testDBJob("echo errnames dependent", errNamesRepGroup),
		std:       testDBJob("echo errnames std", errNamesRepGroup),
	}
	jobs.member.DepGroups = []string{errNamesRepGroup}
	jobs.dependent.Dependencies = Dependencies{NewDepGroupDependency(errNamesRepGroup)}

	_, err = s.storeNewJobsGuarded(ctx, []*Job{jobs.archived, jobs.member, jobs.dependent, jobs.std}, false, nil)
	So(err, ShouldBeNil)

	end := time.Now().Truncate(time.Second)
	jobs.archived.State, jobs.archived.Exited, jobs.archived.StartTime, jobs.archived.EndTime =
		JobStateComplete, true, end, end
	_, err = s.archiveCompletion(jobs.archived.Key(), jobs.archived)
	So(err, ShouldBeNil)
	So(s.foldNow(), ShouldBeNil)
	So(s.sealNow(), ShouldBeNil)
	So(s.updateJobAfterExitDurable(jobs.std, []byte("out"), []byte("err"), true), ShouldBeNil)
	So(s.close(ctx), ShouldBeNil)

	jobs.failSync = walSyncFailer()
	jobs.logCtx = logCtx

	s, err = openLogStoreLocked(logCtx, cfg)
	So(err, ShouldBeNil)

	return s, cfg, target, logPath, jobs
}

func TestStoreMethodErrorsNameConfigured(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	reads := []errNamesCase{
		{"retrieveCompleteJobsByKeys()", func(_ context.Context, s *logStore, j errNamesJobs) error {
			_, err := s.retrieveCompleteJobsByKeys([]string{j.archived.Key()})

			return err
		}},
		{"retrieveCompleteJobsByRepGroup()", func(_ context.Context, s *logStore, _ errNamesJobs) error {
			_, err := s.retrieveCompleteJobsByRepGroup(errNamesRepGroup)

			return err
		}},
		{"retrieveOldestCompleteJobsByRepGroup()", func(_ context.Context, s *logStore, _ errNamesJobs) error {
			_, err := s.retrieveOldestCompleteJobsByRepGroup(errNamesRepGroup, completeJobsQuery{
				group: func(*archivedJobFacets) (string, bool) { return "", true },
				limit: func(string) int { return 1 },
			})

			return err
		}},
		{"retrieveCompleteJobStatusByRepGroup()", func(_ context.Context, s *logStore, _ errNamesJobs) error {
			_, err := s.retrieveCompleteJobStatusByRepGroup(errNamesRepGroup, true)

			return err
		}},
		{"retrieveCompleteJobsRecent()", func(_ context.Context, s *logStore, _ errNamesJobs) error {
			_, err := s.retrieveCompleteJobsRecent(time.Time{})

			return err
		}},
		{"spendArchivedBytesByRepGroup()", func(_ context.Context, s *logStore, _ errNamesJobs) error {
			return s.spendArchivedBytesByRepGroup(errNamesRepGroup, newArchivedBytesBudget())
		}},
		{"storeNewJobsGuarded() reading a live dependent", func(ctx context.Context, s *logStore, _ errNamesJobs) error {
			another := testDBJob("echo errnames another member", errNamesRepGroup)
			another.DepGroups = []string{errNamesRepGroup}

			_, err := s.storeNewJobsGuarded(ctx, []*Job{another}, false, nil)

			return err
		}},
		{"backup()", func(_ context.Context, s *logStore, _ errNamesJobs) error {
			return s.backup(io.Discard)
		}},
	}

	for _, c := range reads {
		Convey("Given a store at the target of a link at the db file whose reads fail, "+c.name+" fails naming "+
			"the file under the db file", t, func() {
			s, cfg, target, _, jobs := linkedErrNamesStore(t, ctx)

			Reset(func() { So(s.close(ctx), ShouldBeNil) })

			failReadsUnder(target)

			err := c.call(ctx, s, jobs)
			So(err, ShouldNotBeNil)
			soNamedAsConfigured(err.Error(), cfg.dbFile, target)
		})
	}

	conveyUnlessRoot("Given a store at the target of a link at the db file whose wal files and checkpoints are "+
		"then unreadable, recoverIncompleteJobs fails naming the file under the db file", t, func() {
		s, cfg, target, _, _ := linkedErrNamesStore(t, ctx)

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		chmodUnreadable(target, "*"+wal.SegmentExt, "*"+checkpointFileExt)

		_, _, err := s.recoverIncompleteJobs()
		So(err, ShouldNotBeNil)
		soNamedAsConfigured(err.Error(), cfg.dbFile, target)
	})

	Convey("Given a store at the target of a link at the db file whose read files fail to close, close fails "+
		"naming them under the db file", t, func() {
		s, cfg, target, _, jobs := linkedErrNamesStore(t, ctx)

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		stdo, _ := s.retrieveJobStd(ctx, jobs.std.Key())
		So(string(stdo), ShouldEqual, "out")

		s.filesMu.Lock()
		So(s.files, ShouldNotBeEmpty)

		for _, f := range s.files {
			So(f.Close(), ShouldBeNil)
		}

		s.filesMu.Unlock()

		err := s.close(ctx)
		So(err, ShouldWrap, os.ErrClosed)
		soNamedAsConfigured(err.Error(), cfg.dbFile, target)
	})

	writes := []errNamesCase{
		{"storeNewJobsGuarded()", func(ctx context.Context, s *logStore, _ errNamesJobs) error {
			_, err := s.storeNewJobsGuarded(ctx, []*Job{testDBJob("echo errnames new", errNamesRepGroup)}, false, nil)

			return err
		}},
		{"storeEnv()", func(_ context.Context, s *logStore, _ errNamesJobs) error {
			_, err := s.storeEnv([]byte("errnames env"))

			return err
		}},
		{"storeLimitGroups()", func(_ context.Context, s *logStore, _ errNamesJobs) error {
			_, _, err := s.storeLimitGroups(map[string]*limiter.GroupData{
				"errnameslimit": limiter.NewCountGroupData(3),
			})

			return err
		}},
		{"storeRepGroupLookups()", func(ctx context.Context, s *logStore, j errNamesJobs) error {
			j.member.RepGroup = "errnames moved"

			return s.storeRepGroupLookups(ctx, []*Job{j.member})
		}},
		{"updateJobRunStateDurable()", func(_ context.Context, s *logStore, j errNamesJobs) error {
			j.member.State = JobStateRunning

			return s.updateJobRunStateDurable(j.member)
		}},
		{"updateJobAfterChangeDurable()", func(_ context.Context, s *logStore, j errNamesJobs) error {
			j.member.State = JobStateRunning

			return s.updateJobAfterChangeDurable(j.member)
		}},
		{"updateJobAfterExitDurable()", func(_ context.Context, s *logStore, j errNamesJobs) error {
			return s.updateJobAfterExitDurable(j.member, []byte("o"), []byte("e"), true)
		}},
		{"archiveCompletion()", func(_ context.Context, s *logStore, j errNamesJobs) error {
			end := time.Now().Truncate(time.Second)
			j.member.State, j.member.Exited, j.member.StartTime, j.member.EndTime = JobStateComplete, true, end, end

			_, err := s.archiveCompletion(j.member.Key(), j.member)

			return err
		}},
		{"deleteLiveJobs()", func(ctx context.Context, s *logStore, j errNamesJobs) error {
			return s.deleteLiveJobs(ctx, []string{j.dependent.Key()})
		}},
		{"modifyLiveJobs()", func(ctx context.Context, s *logStore, j errNamesJobs) error {
			old := j.dependent.Key()
			j.dependent.Cmd = "echo errnames modified"

			return s.modifyLiveJobs(ctx, []string{old}, []*Job{j.dependent})
		}},
		{"storeLiveForRerun()", func(_ context.Context, s *logStore, j errNamesJobs) error {
			return s.storeLiveForRerun([]*Job{j.archived})
		}},
		{"storeRunningRerunMarks()", func(_ context.Context, s *logStore, j errNamesJobs) error {
			j.member.State = JobStateRunning
			j.member.RerunAfterRun = true

			return s.storeRunningRerunMarks([]*Job{j.member})
		}},
	}

	for _, c := range writes {
		Convey("Given a store at the target of a link at the db file whose next wal sync fails, "+c.name+
			" fails naming the wal file under the db file", t, func() {
			s, cfg, target, _, jobs := linkedErrNamesStore(t, ctx)

			Reset(func() { So(s.close(ctx), ShouldBeNil) })

			jobs.failSync.Store(true)

			err := c.call(ctx, s, jobs)
			So(err, ShouldNotBeNil)
			soNamedAsConfigured(err.Error(), cfg.dbFile, target)
		})
	}
}

// failReadsUnder makes every read of a file under target fail with EIO until
// the Convey block ends.
func failReadsUnder(target string) {
	Reset(wal.SetTestReadHook(func(name string) error {
		if strings.HasPrefix(name, target+string(filepath.Separator)) {
			return syscall.EIO
		}

		return nil
	}))
}

// soNamedAsConfigured asserts that msg, an error's message or the line logging
// it, names a file under dbFile, as configured, and nothing under target, the
// directory dbFile links to.
func soNamedAsConfigured(msg, dbFile, target string) {
	So(msg, ShouldContainSubstring, dbFile+string(filepath.Separator))
	So(msg, ShouldNotContainSubstring, target)
}

// chmodUnreadable makes every file in dir matching any of patterns unreadable
// until the Convey block ends.
func chmodUnreadable(dir string, patterns ...string) {
	for _, pattern := range patterns {
		paths, err := filepath.Glob(filepath.Join(dir, pattern))
		So(err, ShouldBeNil)

		for _, path := range paths {
			So(os.Chmod(path, 0), ShouldBeNil)
			Reset(func() { So(os.Chmod(path, dbFilePermission), ShouldBeNil) })
		}
	}
}

func TestReadStoreErrorsNameConfigured(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed store at the target of a link at the db file, holding a sealed history segment "+
		"whose block reads fail once its live jobs are read, ReadStore fails naming the segment under the db "+
		"file", t, func() {
		s, cfg, target, _, _ := linkedErrNamesStore(t, ctx)
		So(s.close(ctx), ShouldBeNil)

		// the first live record read is ReadStore's own, after recovery, so
		// history reads fail only from then on
		var reading atomic.Bool

		arm := func() { reading.Store(true) }

		logSegmentFileHook.Store(&arm)
		Reset(func() { logSegmentFileHook.Store(nil) })

		Reset(wal.SetTestReadHook(func(name string) error {
			under := strings.HasPrefix(name, target+string(filepath.Separator))
			if reading.Load() && under && strings.HasSuffix(name, histFileExt) {
				return syscall.EIO
			}

			return nil
		}))

		err := ReadStore(cfg.dbFile, func(bool, *Job) error { return nil })
		So(err, ShouldNotBeNil)
		So(err.Error(), ShouldEqual, "wal: read frame at 0: read "+histSegmentPath(cfg.dbFile, 1)+
			": input/output error")
	})
}

func TestStoreLoggedErrorsNameConfigured(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a store at the target of a link at the db file, logging to a file", t, func() {
		s, cfg, target, logPath, jobs := linkedErrNamesStore(t, ctx)

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		soLogged := func(msg string) {
			var lines []string

			So(pollUntilFor(foldTestWait, func() bool {
				lines = logLinesContaining(readLogFile(t, logPath), msg)

				return len(lines) > 0
			}), ShouldBeTrue)
			soNamedAsConfigured(lines[0], cfg.dbFile, target)
		}

		Convey("a wal sync that fails is logged naming the wal file under the db file", func() {
			jobs.failSync.Store(true)

			_, err := s.storeEnv([]byte("errnames logged env"))
			So(err, ShouldNotBeNil)
			soLogged(walWriteFailedLogMsg)
		})

		Convey("a modify that fails is logged naming the wal file under the db file", func() {
			jobs.failSync.Store(true)

			old := jobs.dependent.Key()
			jobs.dependent.Cmd = "echo errnames modified and logged"
			So(s.modifyLiveJobs(jobs.logCtx, []string{old}, []*Job{jobs.dependent}), ShouldNotBeNil)
			soLogged("Database error during modify")
		})

		Convey("a fold that fails is logged naming the file under the db file", func() {
			s.foldFailed(&fs.PathError{Op: "read", Path: wal.SegmentPath(target, 1), Err: syscall.EIO})
			soLogged(foldFailedLogMsg)
		})

		Convey("a std read that fails is logged naming the wal file under the db file", func() {
			failReadsUnder(target)

			s.retrieveJobStd(jobs.logCtx, jobs.std.Key())
			soLogged("Database retrieve failed")
		})
	})

	Convey("Given a store at the target of a link at the db file due a checkpoint every 100ms, whose "+
		"checkpoints fail renaming into place, the failure is logged naming the file under the db file", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		target := filepath.Join(t.TempDir(), "target.db")
		So(os.Symlink(target, cfg.dbFile), ShouldBeNil)

		failing := func() error {
			return &os.LinkError{Op: pathOpRename, Old: filepath.Join(target, "00000002.ckpt.tmp"),
				New: filepath.Join(target, "00000002.ckpt"), Err: syscall.EIO}
		}

		logCheckpointRenameHook.Store(&failing)
		logCheckpointEvery.Store(int64(100 * time.Millisecond))

		Reset(func() {
			logCheckpointRenameHook.Store(nil)
			logCheckpointEvery.Store(0)
		})

		logCtx, logged := cmdLogSyncCapture(ctx)
		s, err := openLogStoreLocked(logCtx, cfg)
		So(err, ShouldBeNil)
		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		_, err = s.storeNewJobsGuarded(ctx, testLogJobs("errnames ckpt", errNamesRepGroup, 5), false, nil)
		So(err, ShouldBeNil)

		var lines []string

		So(pollUntilFor(ckptTestTimeout, func() bool {
			lines = logLinesContaining(logged.String(), `msg="`+checkpointFailedLogMsg+`"`)

			return len(lines) > 0
		}), ShouldBeTrue)
		soNamedAsConfigured(lines[0], cfg.dbFile, target)
	})

	Convey("Given a store at the target of a link at the db file that ticked to a directory backup whose "+
		"IDENTITY is then gone, a read failure of it that starts the backup again is logged naming the "+
		"file under the db file", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		target := filepath.Join(t.TempDir(), "target.db")
		So(os.Symlink(target, cfg.dbFile), ShouldBeNil)

		logCtx, logged := cmdLogSyncCapture(ctx)
		s, err := openLogStoreLocked(logCtx, cfg)
		So(err, ShouldBeNil)
		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		addIncTestJobs(ctx, s, "errnames gone", 2)
		So(s.backupTick(), ShouldBeNil)
		So(os.Remove(filepath.Join(cfg.dbBkFile, storeIdentityFile)), ShouldBeNil)

		So(s.startAgainIfIdentityGone(&fs.PathError{Op: "open",
			Path: filepath.Join(target, backupCheckDownloadName), Err: syscall.EIO}), ShouldBeNil)

		lines := logLinesContaining(logged.String(), backupGoneLogMsg)
		So(lines, ShouldHaveLength, 1)
		soNamedAsConfigured(lines[0], cfg.dbFile, target)
	})
}

// errNamesCase is a call that fails while the store's files fail as armed.
type errNamesCase struct {
	name string
	call func(ctx context.Context, s *logStore, jobs errNamesJobs) error
}

// walSyncFailer returns a flag that, once set, makes the next sync of a wal
// file by a writer made after this call fail with a *fs.PathError naming it,
// as a sync that fails gives, until the Convey block ends.
func walSyncFailer() *atomic.Bool {
	armed := new(atomic.Bool)

	Reset(wal.SetTestSyncHook(func(path string) error {
		if strings.HasSuffix(path, wal.SegmentExt) && armed.CompareAndSwap(true, false) {
			return &fs.PathError{Op: "sync", Path: path, Err: syscall.EIO}
		}

		return nil
	}))

	return armed
}
