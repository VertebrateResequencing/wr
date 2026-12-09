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

// Tests of the log store's self-contained backup (spec E5).

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	jqs "github.com/VertebrateResequencing/wr/jobqueue/scheduler"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	. "github.com/smartystreets/goconvey/convey"
)

const (
	// backupTestWriterCount is how many goroutines keep writing while E5 test
	// 1's backup is made.
	backupTestWriterCount = 4

	// backupTestWarmWrites is how many jobs each of those adds before the
	// backup is called, so that the backup has acknowledged writes of every
	// writer to hold, spread over several wal files of smallWALSegments' size,
	// and is made while they keep writing.
	backupTestWarmWrites = 100

	// backupTestWarmWait bounds the wait for those writes: each is one small
	// durable write, a few milliseconds even on a loaded host.
	backupTestWarmWait = time.Minute

	// backupTestCheckpointWait is how long a test lets a checkpoint or close
	// that a backup should hold back run before the backup goes on: either
	// takes milliseconds on a store this small, so one held back for this long
	// is waiting for the backup.
	backupTestCheckpointWait = time.Second

	// backupTestFoldBatch is how many jobs addUntilFoldedPast adds at a time,
	// and backupTestFoldBatches the most batches it adds: about 300 jobs fill
	// a wal file of smallWALSegments' size.
	backupTestFoldBatch   = 50
	backupTestFoldBatches = 100

	// tarMagicOffset is where a tar header holds "ustar", which is how open
	// tells a self-contained backup from other files (spec "Location, lock,
	// conversion, restore and backup").
	tarMagicOffset = 257

	// tarMagic is what a tar header holds at tarMagicOffset.
	tarMagic = "ustar"
)

// errBackupTestNoResult is what awaitBackupTestResult returns when no result
// arrives within backupTestWarmWait.
var errBackupTestNoResult = errors.New("did not finish within backupTestWarmWait")

// backupSegmentsBatch is how many jobs backupSegmentsStore completes in each
// place, and adds live.
const backupSegmentsBatch = 6

// tarNameLen is the length of a tar header's name field, at its start.
const tarNameLen = 100

// backupCutWALFiles is how many wal files TestLogStoreSelfContainedBackupCutShort
// fills after the checkpoint, each its own tar member of the backup.
const backupCutWALFiles = 6

func TestLogStoreSelfContainedBackupDamagedLiveCheckpoint(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store at the target of a link at the db file, with jobs live and complete and a "+
		"checkpoint", t, func() {
		cfg, _ := logStoreOpenConfig(t)
		target := filepath.Join(t.TempDir(), "target.db")
		So(os.Symlink(target, cfg.dbFile), ShouldBeNil)

		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		jobs := testLogJobs("backup damaged", "backup", 3)
		_, err = s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)

		start := time.Now()
		archiveTestJob(s, jobs[0], start, start.Add(time.Second))

		ckpt := checkpointed(s)

		Convey("once that checkpoint's trailer is damaged, a backup fails with errStoreCorrupt naming its file "+
			"under the db file, writing nothing", func() {
			damageTrailerFrame(checkpointPath(target, ckpt))

			var buf bytes.Buffer

			err = s.backup(&buf)
			So(err, ShouldWrap, errStoreCorrupt)
			So(err, ShouldWrap, errCheckpointInvalid)
			So(err.Error(), ShouldContainSubstring, checkpointPath(cfg.dbFile, ckpt))
			So(buf.Len(), ShouldEqual, 0)
		})

		Convey("once that checkpoint is gone, a backup fails with the error of opening it, not as corrupt", func() {
			So(os.Remove(checkpointPath(target, ckpt)), ShouldBeNil)

			err = s.backup(io.Discard)
			So(err, ShouldWrap, os.ErrNotExist)
			So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
			So(err.Error(), ShouldContainSubstring, checkpointPath(cfg.dbFile, ckpt))
		})
	})
}

// backupCut is where TestLogStoreSelfContainedBackupCutShort cuts a backup
// short, at, and what is there, what.
type backupCut struct {
	what string
	at   int
}

// backupCuts returns where TestLogStoreSelfContainedBackupCutShort cuts the
// self-contained backup data short: at the header of each member after the
// first, part way through the content of the last wal file's member, before
// the end-of-archive marker, and after its first zero block. Each member's
// header must be where its name says, as a ustar header is.
func backupCuts(data []byte) []backupCut {
	var (
		cuts []backupCut
		mid  backupCut
	)

	tr := tar.NewReader(bytes.NewReader(data))
	at := 0

	hdr, err := tr.Next()
	for ; err == nil; hdr, err = tr.Next() {
		So(string(data[at:at+len(hdr.Name)]), ShouldEqual, hdr.Name)

		if at > 0 {
			cuts = append(cuts, backupCut{what: "at " + hdr.Name + "'s header", at: at})
		}

		if filepath.Ext(hdr.Name) == wal.SegmentExt && hdr.Size > 1 {
			mid = backupCut{what: "part way through " + hdr.Name, at: at + tarBlockLen + int(hdr.Size/2)}
		}

		at += tarBlockLen + int((hdr.Size+tarBlockLen-1)/tarBlockLen*tarBlockLen)
	}

	So(err, ShouldWrap, io.EOF)
	So(at, ShouldEqual, len(data)-tarEndLen)
	So(data[at:], ShouldResemble, make([]byte, tarEndLen))
	So(mid.at, ShouldBeGreaterThan, 0)

	return append(cuts, mid,
		backupCut{what: "before the end-of-archive marker", at: at},
		backupCut{what: "after the marker's first zero block", at: at + tarBlockLen})
}

func TestClientBackupDBSelfContained(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a manager on the log store holding one job", t, func() {
		config, serverConfig, addr, standardReqs, clientConnectTime := jobqueueTestInit(false)

		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, config.ManagerCAFile, config.ManagerCertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		backupTmpAddJob(jq, standardReqs)

		Convey("Client.BackupDB writes one regular file, a tar that a manager started with it as its db file "+
			"restores as a store with that job", func() {
			path := filepath.Join(t.TempDir(), "mydb.db")

			So(jq.BackupDB(path), ShouldBeNil)

			info, err := os.Lstat(path)
			So(err, ShouldBeNil)
			So(info.Mode().IsRegular(), ShouldBeTrue)

			data, err := os.ReadFile(path)
			So(err, ShouldBeNil)
			So(len(data), ShouldBeGreaterThan, tarMagicOffset+len(tarMagic))
			So(string(data[tarMagicOffset:tarMagicOffset+len(tarMagic)]), ShouldEqual, tarMagic)

			server.Stop(ctx, true)

			serverConfig.DBFile = path
			serverConfig.dontWipeDevDB = true

			restarted, msg, _, err := serve(ctx, serverConfig)
			So(err, ShouldBeNil)

			defer restarted.Stop(ctx, true)

			So(msg, ShouldContainSubstring, "restored db directory "+path+" from self-contained backup file")

			info, err = os.Stat(path)
			So(err, ShouldBeNil)
			So(info.IsDir(), ShouldBeTrue)
			So(waitUntilRecovered(restarted), ShouldBeTrue)
			So(inspectedCount(restarted.inspector(), kindLive), ShouldEqual, 1)
		})
	})

	Convey("Given a manager on the log store with jobs complete in a sealed history segment and in its open "+
		"one, and one live job", t, func() {
		pauseLogFolder()

		config, serverConfig, addr, standardReqs, clientConnectTime := jobqueueTestInit(false)

		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, config.ManagerCAFile, config.ManagerCertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		s, ok := server.db.(*logStore)
		So(ok, ShouldBeTrue)

		backupClientCompleteJobs(jq, standardReqs, "sealed")
		So(s.foldNow(), ShouldBeNil)
		So(s.sealNow(), ShouldBeNil)

		open := backupClientCompleteJobs(jq, standardReqs, "open")

		So(s.foldNow(), ShouldBeNil)
		So(len(s.segs().segs), ShouldEqual, 1)
		So(segmentHolding(s, open), ShouldEqual, len(open))

		backupTmpAddJob(jq, standardReqs)

		Convey("Client.BackupDB writes a file that a manager started with it as its db file restores as a "+
			"store with the sealed segment, the open one and the live job", func() {
			path := filepath.Join(t.TempDir(), "mydb.db")

			So(jq.BackupDB(path), ShouldBeNil)

			server.Stop(ctx, true)

			serverConfig.DBFile = path
			serverConfig.dontWipeDevDB = true

			restarted, msg, _, err := serve(ctx, serverConfig)
			So(err, ShouldBeNil)

			defer restarted.Stop(ctx, true)

			So(msg, ShouldContainSubstring, "restored db directory "+path+" from self-contained backup file")
			So(waitUntilRecovered(restarted), ShouldBeTrue)

			restored, ok := restarted.db.(*logStore)
			So(ok, ShouldBeTrue)
			So(len(restored.segs().segs), ShouldEqual, 1)
			So(segmentHolding(restored, open), ShouldEqual, len(open))
			So(inspectedCount(restarted.inspector(), kindComplete), ShouldEqual, 2*backupSegmentsBatch)
			So(inspectedCount(restarted.inspector(), kindLive), ShouldEqual, 1)
		})
	})
}

// backupTestAcks are the writes the backup test's writers have had
// acknowledged: the jobs added, and those archived.
type backupTestAcks struct {
	added, archived []*Job
}

// backupTestWriters are goroutines adding jobs to a store, and archiving every
// other one, until stopped, noting each write acknowledged.
type backupTestWriters struct {
	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
	warmed   sync.WaitGroup

	mu    sync.Mutex
	acks  backupTestAcks
	first error
}

// startBackupTestWriters starts backupTestWriterCount goroutines writing to s.
func startBackupTestWriters(ctx context.Context, s *logStore) *backupTestWriters {
	w := &backupTestWriters{stopCh: make(chan struct{})}

	w.warmed.Add(backupTestWriterCount)

	for i := range backupTestWriterCount {
		w.wg.Go(func() { w.write(ctx, s, i) })
	}

	return w
}

// write is writer i's loop: it adds a job, archives every other one, and notes
// each acknowledged write, until stopped or a write fails.
func (w *backupTestWriters) write(ctx context.Context, s *logStore, i int) {
	var warmOnce sync.Once

	defer warmOnce.Do(w.warmed.Done)

	for n := 0; ; n++ {
		select {
		case <-w.stopCh:
			return
		default:
		}

		if n == backupTestWarmWrites {
			warmOnce.Do(w.warmed.Done)
		}

		job := testDBJob(fmt.Sprintf("echo backup writer %d %d", i, n), "backup writers")

		if _, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil); err != nil {
			w.fail(err)

			return
		}

		w.note(&w.acks.added, job)

		if n%2 == 1 {
			continue
		}

		if err := archiveBackupTestJob(s, job); err != nil {
			w.fail(err)

			return
		}

		w.note(&w.acks.archived, job)
	}
}

// archiveBackupTestJob archives job, which must leave it no longer live.
func archiveBackupTestJob(s *logStore, job *Job) error {
	job.Lock()
	job.State = JobStateComplete
	job.Exited = true
	job.EndTime = time.Now()
	job.Unlock()

	outcome, err := s.archiveCompletion(job.Key(), job)
	if err == nil && outcome != archiveRemovedLive {
		err = fmt.Errorf("archive of %s: outcome %d", job.Key(), outcome) //nolint:err113 // a test failure
	}

	return err
}

// note appends job to acks under the writers' lock.
func (w *backupTestWriters) note(acks *[]*Job, job *Job) {
	w.mu.Lock()
	defer w.mu.Unlock()

	*acks = append(*acks, job)
}

// fail notes err, if it is the first write to fail.
func (w *backupTestWriters) fail(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.first == nil {
		w.first = err
	}
}

// warm waits up to backupTestWarmWait for every writer to have made
// backupTestWarmWrites writes, or ended, reporting whether they did.
func (w *backupTestWriters) warm() bool {
	done := make(chan struct{})

	go func() {
		w.warmed.Wait()
		close(done)
	}()

	select {
	case <-done:
		return true
	case <-time.After(backupTestWarmWait):
		return false
	}
}

// acknowledged returns a copy of the writes acknowledged so far.
func (w *backupTestWriters) acknowledged() backupTestAcks {
	w.mu.Lock()
	defer w.mu.Unlock()

	return backupTestAcks{added: slices.Clone(w.acks.added), archived: slices.Clone(w.acks.archived)}
}

// stop stops the writers and waits for them to end.
func (w *backupTestWriters) stop() {
	w.stopOnce.Do(func() { close(w.stopCh) })
	w.wg.Wait()
}

// err returns the first write that failed, if any.
func (w *backupTestWriters) err() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.first
}

func TestLogStoreSelfContainedBackup(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store with jobs live only in its checkpoint, complete only in its history, and more in its "+
		"wal", t, func() {
		smallWALSegments()

		s, _ := openTestLogStore(t, ctx)

		checkpointed := testLogJobs("backup checkpointed", "backup", 3)
		folded := testLogJobs("backup folded", "backup", 3)
		_, err := s.storeNewJobsGuarded(ctx, slices.Concat(checkpointed, folded), false, nil)
		So(err, ShouldBeNil)

		start := time.Now()
		for _, job := range folded {
			archiveTestJob(s, job, start, start.Add(time.Second))
		}

		So(s.checkpoint(), ShouldBeNil)

		logged := testLogJobs("backup logged", "backup", 3)
		_, err = s.storeNewJobsGuarded(ctx, logged, false, nil)
		So(err, ShouldBeNil)
		archiveTestJob(s, logged[0], start, start.Add(time.Second))

		Convey("a backup made while 4 goroutines keep writing is a tar of VERSION, one checkpoint, wal files and "+
			"history files that holds every write acknowledged before it was called", func() {
			writers := startBackupTestWriters(ctx, s)
			Reset(writers.stop)

			So(writers.warm(), ShouldBeTrue)

			acked := writers.acknowledged()

			var buf bytes.Buffer

			err := s.backup(&buf)

			writers.stop()
			So(err, ShouldBeNil)
			So(writers.err(), ShouldBeNil)

			data := buf.Bytes()
			So(len(data), ShouldBeGreaterThan, tarMagicOffset+len(tarMagic))
			So(string(data[tarMagicOffset:tarMagicOffset+len(tarMagic)]), ShouldEqual, tarMagic)

			So(data[len(data)-tarEndLen:], ShouldResemble, make([]byte, tarEndLen))

			members := backupMemberKinds(data)
			So(members[storeVersionFile], ShouldEqual, 1)
			So(members[checkpointFileExt], ShouldEqual, 1)
			So(members[wal.SegmentExt], ShouldBeGreaterThan, 1)
			openSegments := slices.DeleteFunc(slices.Collect(maps.Keys(members)), func(kind string) bool {
				return !isOpenSegmentMember(kind)
			})
			So(len(openSegments), ShouldBeLessThanOrEqualTo, 1)
			So(slices.DeleteFunc(slices.Sorted(maps.Keys(members)), isHistoryMemberKind), ShouldResemble,
				[]string{checkpointFileExt, wal.SegmentExt, storeVersionFile})

			// opened as spec E2 opens it: restored as a missing db file's
			// backup.
			restored := openBackupBytes(t, data)

			So(backupLiveOrComplete(restored, slices.Concat(checkpointed, logged[1:])), ShouldBeEmpty)
			So(backupComplete(restored, append(slices.Clone(folded), logged[0])), ShouldBeEmpty)
			So(len(acked.added), ShouldBeGreaterThanOrEqualTo, backupTestWriterCount*backupTestWarmWrites)
			So(len(acked.archived), ShouldBeGreaterThan, 0)
			So(backupLiveOrComplete(restored, acked.added), ShouldBeEmpty)
			So(backupComplete(restored, acked.archived), ShouldBeEmpty)
		})

		Convey("a backup made once history has folded past the checkpoint's walFrom file into sealed segments "+
			"holds the segments and the jobs added since the checkpoint", func() {
			walFrom := s.checkpointFrom()
			added := addUntilFoldedPast(ctx, s, walFrom)

			var buf bytes.Buffer
			So(s.backup(&buf), ShouldBeNil)
			So(backupMemberKinds(buf.Bytes())[histFileExt], ShouldEqual, len(s.segs().segs))

			restored := openBackupBytes(t, buf.Bytes())
			So(backupLiveOrComplete(restored, slices.Concat(checkpointed, logged[1:], added)), ShouldBeEmpty)
			So(backupComplete(restored, append(slices.Clone(folded), logged[0])), ShouldBeEmpty)
		})

		Convey("a checkpoint due during a backup waits for it, and the backup holds every job acknowledged before "+
			"it was called", func() {
			ckptDone := make(chan error, 1)
			ckptDuringBackup := false

			hook := func() {
				go func() { ckptDone <- s.checkpoint() }()

				select {
				case err := <-ckptDone:
					ckptDuringBackup = true

					ckptDone <- err
				case <-time.After(backupTestCheckpointWait):
				}
			}
			logBackupWALHook.Store(&hook)
			Reset(func() { logBackupWALHook.Store(nil) })

			var buf bytes.Buffer

			err := s.backup(&buf)

			logBackupWALHook.Store(nil)
			So(err, ShouldBeNil)

			So(awaitBackupTestResult(ckptDone), ShouldBeNil)

			restored := openBackupBytes(t, buf.Bytes())
			So(backupLiveOrComplete(restored, slices.Concat(checkpointed, logged[1:])), ShouldBeEmpty)
			So(backupComplete(restored, append(slices.Clone(folded), logged[0])), ShouldBeEmpty)
			So(ckptDuringBackup, ShouldBeFalse)
		})

		Convey("a close during a backup waits for it, keeping the store's lock, and the backup "+
			"fails with errDBClosed", func() {
			held, dbFile := openHeldLogStore(t, ctx)

			withStoreLockOpenTimeout()

			closeDone := make(chan error, 1)

			var (
				closedEarly      bool
				lockErr          error
				lockDuringBackup *storeLock
			)

			hook := func() {
				go func() { closeDone <- held.close(ctx) }()

				select {
				case <-held.ckptExited:
				case <-time.After(backupTestWarmWait):
					return
				}

				select {
				case <-closeDone:
					closedEarly = true
				case <-time.After(backupTestCheckpointWait):
				}

				lockDuringBackup, lockErr = lockStore(ctx, dbFile)
			}
			logBackupWALHook.Store(&hook)
			Reset(func() { logBackupWALHook.Store(nil) })

			err := held.backup(io.Discard)

			logBackupWALHook.Store(nil)
			So(lockDuringBackup.release(), ShouldBeNil)
			So(err, ShouldWrap, errDBClosed)
			So(closedEarly, ShouldBeFalse)
			So(lockErr, ShouldNotBeNil)
			So(lockErr, ShouldWrap, ErrDBLocked)
			So(awaitBackupTestResult(closeDone), ShouldBeNil)

			lock, err := lockStore(ctx, dbFile)
			So(err, ShouldBeNil)
			So(lock.release(), ShouldBeNil)
		})

		Convey("backups started as it closes each succeed or fail with errDBClosed, and close waits for those "+
			"that started", func() {
			var (
				wg       sync.WaitGroup
				mu       sync.Mutex
				outcomes []error
			)

			for range backupTestWriterCount {
				wg.Go(func() {
					for {
						err := s.backup(io.Discard)

						mu.Lock()

						outcomes = append(outcomes, err)
						mu.Unlock()

						if err != nil {
							return
						}
					}
				})
			}

			So(s.close(ctx), ShouldBeNil)
			wg.Wait()

			So(len(outcomes), ShouldBeGreaterThanOrEqualTo, backupTestWriterCount)

			others := slices.DeleteFunc(slices.Clone(outcomes), func(err error) bool {
				return err == nil || errors.Is(err, errDBClosed)
			})
			So(others, ShouldBeEmpty)
		})

		Convey("a backup once it is closed fails with errDBClosed", func() {
			So(s.close(ctx), ShouldBeNil)
			So(s.backup(io.Discard), ShouldWrap, errDBClosed)
		})
	})
}

// backupMemberKinds returns how many members of the tar data hold each kind of
// store file: VERSION by name, checkpoints, wal files and
// sealed history segments by extension, and anything else, the open history
// segment included, by its whole name. A member that is not a regular file at
// the top level counts under its name with a "!" in front.
func backupMemberKinds(data []byte) map[string]int {
	kinds := make(map[string]int)

	tr := tar.NewReader(bytes.NewReader(data))

	hdr, err := tr.Next()
	for ; err == nil; hdr, err = tr.Next() {
		kind := hdr.Name

		switch ext := filepath.Ext(hdr.Name); {
		case hdr.Typeflag != tar.TypeReg || strings.Contains(hdr.Name, "/"):
			kind = "!" + hdr.Name
		case ext == checkpointFileExt || ext == wal.SegmentExt || ext == histFileExt:
			kind = ext
		}

		kinds[kind]++
	}

	So(err, ShouldWrap, io.EOF)

	return kinds
}

// isOpenSegmentMember reports whether name is the open history segment's.
func isOpenSegmentMember(name string) bool {
	return strings.HasSuffix(name, histFileExt+storeTmpExt)
}

// openBackupBytes opens the self-contained backup data as a store, through
// openStoreFileInspector, returning an inspector closed when the Convey block
// ends.
func openBackupBytes(t *testing.T, data []byte) storeInspector {
	t.Helper()

	path := filepath.Join(t.TempDir(), "backup.tar")
	So(os.WriteFile(path, data, dbFilePermission), ShouldBeNil)

	inspector, closeFiles, err := openStoreFileInspector(path)
	So(err, ShouldBeNil)

	Reset(func() { So(closeFiles(), ShouldBeNil) })

	return inspector
}

// backupLiveOrComplete returns the keys of those of jobs that inspector holds
// neither live nor complete.
func backupLiveOrComplete(inspector storeInspector, jobs []*Job) []string {
	return backupMissing(jobs, func(key string) (bool, error) {
		_, live, err := inspector.liveJob(key)
		if live || err != nil {
			return live, err
		}

		_, complete, err := inspector.completeJob(key)

		return complete, err
	})
}

// backupMissing returns the keys of those of jobs for which held is false,
// asserting it never failed.
func backupMissing(jobs []*Job, held func(key string) (bool, error)) []string {
	var (
		missing []string
		errs    []error
	)

	for _, job := range jobs {
		found, err := held(job.Key())
		if err != nil {
			errs = append(errs, err)
		}

		if !found {
			missing = append(missing, job.Key())
		}
	}

	So(errors.Join(errs...), ShouldBeNil)

	return missing
}

// backupComplete returns the keys of those of jobs that inspector does not hold
// complete.
func backupComplete(inspector storeInspector, jobs []*Job) []string {
	return backupMissing(jobs, func(key string) (bool, error) {
		_, complete, err := inspector.completeJob(key)

		return complete, err
	})
}

// addUntilFoldedPast adds jobs to s, folding after each batch, until history
// has folded past wal file walFrom, asserting it did, and returns the jobs.
func addUntilFoldedPast(ctx context.Context, s *logStore, walFrom uint32) []*Job {
	var added []*Job

	for i := range backupTestFoldBatches {
		if foldedFile(s) > walFrom {
			break
		}

		jobs := testLogJobs(fmt.Sprintf("backup fold %d", i), "backup", backupTestFoldBatch)

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(s.flush(), ShouldBeNil)

		added = append(added, jobs...)
	}

	So(foldedFile(s), ShouldBeGreaterThan, walFrom)

	return added
}

// foldedFile returns the wal file history has folded to.
func foldedFile(s *logStore) uint32 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.state.folded.file
}

// awaitBackupTestResult returns the result results receives, or
// errBackupTestNoResult if none arrives within backupTestWarmWait.
func awaitBackupTestResult(results <-chan error) error {
	select {
	case err := <-results:
		return err
	case <-time.After(backupTestWarmWait):
		return errBackupTestNoResult
	}
}

// openHeldLogStore opens a log store at a new dbFile holding its store lock, as
// a manager does, closed when the Convey block ends, and returns it with
// dbFile.
func openHeldLogStore(t *testing.T, ctx context.Context) (*logStore, string) {
	t.Helper()

	cfg, _ := logStoreOpenConfig(t)

	s, err := openLogStoreLocked(ctx, cfg)
	So(err, ShouldBeNil)

	Reset(func() { So(s.close(ctx), ShouldBeNil) })

	return s, cfg.dbFile
}

type backupSegmentsGroups struct {
	rgs, dgs, reqGroups []string
}

func TestLogStoreSelfContainedBackupSegments(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store with completions in a sealed history segment, in its open segment and in its wal "+
		"alone, learned-requirement samples, and live jobs depending on the complete ones", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)
		groups := backupSegmentsGroups{
			rgs:       []string{"backup-seg-rg1", "backup-seg-rg2"},
			dgs:       []string{"backup-seg-dg1", "backup-seg-dg2", "backup-seg-dg3"},
			reqGroups: []string{"backup-seg-q1", "backup-seg-q2", "backup-seg-q3"},
		}
		jobs, walOnly := backupSegmentsStore(ctx, s, groups)

		want := backupSegmentsAnswers(ctx, s, jobs, groups)

		// soFoldedAsStore asserts that restored, once it and s have folded
		// what they hold, answers every query as s does.
		soFoldedAsStore := func(restored *logStore) {
			So(restored.foldNow(), ShouldBeNil)
			So(s.foldNow(), ShouldBeNil)
			So(differingAnswers(backupSegmentsAnswers(ctx, restored, jobs, groups),
				backupSegmentsAnswers(ctx, s, jobs, groups)), ShouldBeEmpty)
		}

		Convey("a backup holds each sealed segment as the store's file and the open one's committed bytes, and "+
			"restores to a store answering every query as it does", func() {
			var buf bytes.Buffer
			So(s.backup(&buf), ShouldBeNil)

			members := backupMembers(buf.Bytes())

			for _, seg := range s.segs().segs {
				path := histSegmentPath(s.dir, seg.n)
				So(members[filepath.Base(path)], ShouldEqual, sha256Of(path))
			}

			open := s.segs().open
			openPath := histSegmentPath(s.dir, open.seg.n) + storeTmpExt
			So(members[filepath.Base(openPath)], ShouldEqual, sha256OfPrefix(openPath, open.mark().end))

			restored := restoredBackupBytes(t, buf.Bytes())
			So(len(restored.segs().segs), ShouldEqual, 1)
			So(segmentHolding(restored, jobs), ShouldEqual, backupSegmentsBatch)
			So(differingAnswers(backupSegmentsAnswers(ctx, restored, jobs, groups), want), ShouldBeEmpty)
			soFoldedAsStore(restored)
		})

		Convey("a backup during which the folder folds the wal's completions and seals the open segment, once "+
			"the backup has read which segments there are, holds the open segment's bytes to its last commit, "+
			"that fold's, and restores to a store answering every query as it does", func() {
			var (
				buf     bytes.Buffer
				openSeg *histSegment
				openEnd int64
			)

			w := &tarMemberWriter{w: &buf, suffix: histFileExt, hook: func() {
				So(s.foldNow(), ShouldBeNil)

				openSeg, openEnd = s.segs().open.seg, s.segs().open.mark().end

				So(s.sealNow(), ShouldBeNil)
			}}
			So(s.backup(w), ShouldBeNil)
			So(w.fired, ShouldBeTrue)
			So(len(s.segs().segs), ShouldEqual, 2)

			sealedPath := histSegmentPath(s.dir, openSeg.n)
			info, err := os.Stat(sealedPath)
			So(err, ShouldBeNil)
			So(info.Size(), ShouldBeGreaterThan, openEnd)
			So(backupMembers(buf.Bytes())[filepath.Base(sealedPath)+storeTmpExt], ShouldEqual,
				sha256OfPrefix(sealedPath, openEnd))

			restored := restoredBackupBytes(t, buf.Bytes())
			So(len(restored.segs().segs), ShouldEqual, 1)
			So(segmentHolding(restored, walOnly), ShouldEqual, len(walOnly))
			soFoldedAsStore(restored)
		})

		Convey("a backup during which the folder folds the wal's completions into the open segment as the "+
			"backup copies it restores to a store answering every query as it does", func() {
			var buf bytes.Buffer

			w := &tarMemberWriter{w: &buf, suffix: histFileExt + storeTmpExt, hook: func() {
				So(s.foldNow(), ShouldBeNil)
			}}
			So(s.backup(w), ShouldBeNil)
			So(w.fired, ShouldBeTrue)
			So(segmentHolding(s, walOnly), ShouldEqual, len(walOnly))

			restored := restoredBackupBytes(t, buf.Bytes())
			So(segmentHolding(restored, walOnly), ShouldEqual, 0)
			So(differingAnswers(backupSegmentsAnswers(ctx, restored, jobs, groups), want), ShouldBeEmpty)
			soFoldedAsStore(restored)
		})
	})

	Convey("Given a log store converted from bbolt, whose first sealed segment holds complete jobs, with more "+
		"complete in a sealed segment and its open segment", t, func() {
		pauseLogFolder()

		boltFile, _ := boltRestoreBackup(t)
		dbFile := filepath.Join(t.TempDir(), "converted")
		copyTestFile(boltFile, dbFile)

		s, ok := openStoreOf(ctx, dbFile).(*logStore)
		So(ok, ShouldBeTrue)

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		So(len(s.segs().segs), ShouldEqual, 1)

		converted := sealedCompletes(s)
		So(converted, ShouldBeGreaterThan, 0)

		start := time.Now()

		for i, name := range []string{"into a sealed segment", "into the open segment"} {
			jobs := testLogJobs("backup converted "+name, storeRestoreRepGroup, backupSegmentsBatch)
			_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
			So(err, ShouldBeNil)

			for _, job := range jobs {
				archiveTestJob(s, job, start, start.Add(time.Second))
			}

			So(s.foldNow(), ShouldBeNil)

			if i == 0 {
				So(s.sealNow(), ShouldBeNil)
			}
		}

		So(len(s.segs().segs), ShouldEqual, 2)
		So(s.segs().open, ShouldNotBeNil)

		want := snapshotOf(s)
		So(len(want.complete), ShouldEqual, converted+2*backupSegmentsBatch)

		Convey("a backup holds the converted and sealed segments and the open one, and restores every live and "+
			"complete job", func() {
			var buf bytes.Buffer
			So(s.backup(&buf), ShouldBeNil)

			members := backupMemberKinds(buf.Bytes())
			So(members[histFileExt], ShouldEqual, 2)
			So(members[filepath.Base(histSegmentPath("", s.segs().open.seg.n))+storeTmpExt], ShouldEqual, 1)

			restored := restoredBackupBytes(t, buf.Bytes())
			So(snapshotOf(restored), ShouldResemble, want)
			So(sealedCompletes(restored), ShouldEqual, converted+backupSegmentsBatch)
		})
	})
}

// differingAnswers returns, sorted, the queries whose answers in got and want
// differ, or that only one holds.
func differingAnswers(got, want map[string][32]byte) []string {
	var differ []string

	for query, answer := range want {
		if g, ok := got[query]; !ok || g != answer {
			differ = append(differ, query)
		}
	}

	for query := range got {
		if _, ok := want[query]; !ok {
			differ = append(differ, query)
		}
	}

	slices.Sort(differ)

	return differ
}

// backupMembers returns the sha256 of each member of the tar data, by name.
func backupMembers(data []byte) map[string]string {
	sums := make(map[string]string)

	tr := tar.NewReader(bytes.NewReader(data))

	hdr, err := tr.Next()
	for ; err == nil; hdr, err = tr.Next() {
		h := sha256.New()
		_, err = io.CopyN(h, tr, hdr.Size)
		So(err, ShouldBeNil)

		sums[hdr.Name] = hex.EncodeToString(h.Sum(nil))
	}

	So(err, ShouldWrap, io.EOF)

	return sums
}

// sha256OfPrefix returns the sha256 of the first n bytes of the file at path,
// as sha256Of returns a whole file's.
func sha256OfPrefix(path string, n int64) string {
	f, err := os.Open(path)
	So(err, ShouldBeNil)

	defer func() { So(f.Close(), ShouldBeNil) }()

	h := sha256.New()
	_, err = io.CopyN(h, f, n)
	So(err, ShouldBeNil)

	return hex.EncodeToString(h.Sum(nil))
}

// restoredBackupBytes is openBackupBytes as the log store it restores.
func restoredBackupBytes(t *testing.T, data []byte) *logStore {
	t.Helper()

	restored, ok := openBackupBytes(t, data).(*logStore)
	So(ok, ShouldBeTrue)

	return restored
}

// backupSegmentsStore makes, in s, jobs of groups' rep groups whose completions
// are in a sealed history segment, in the open segment, and in the wal alone,
// with learned-requirement samples in both segments, live jobs depending on
// the dep groups of the complete ones, and a checkpoint before the last
// completions, and returns them all with those in the wal alone.
func backupSegmentsStore(ctx context.Context, s *logStore, groups backupSegmentsGroups) ([]*Job, []*Job) {
	start := time.Now()
	batch := func(name string, i int) []*Job {
		jobs := testLogJobs("backup segments "+name, "", backupSegmentsBatch)
		for j, job := range jobs {
			job.RepGroup = groups.rgs[j%len(groups.rgs)]
			job.ReqGroup = groups.reqGroups[i%len(groups.reqGroups)]
			job.DepGroups = []string{groups.dgs[i%len(groups.dgs)]}
		}

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)

		for j, job := range jobs {
			began := start.Add(time.Duration(i*backupSegmentsBatch+j) * time.Second)
			archiveTestJobWith(s, job, began, began.Add(time.Minute), func(job *Job) {
				job.PeakRAM = 100 * (i + j + 1)
			})
		}

		return jobs
	}

	sealed := batch("folded and sealed", 0)

	So(s.foldNow(), ShouldBeNil)
	So(s.sealNow(), ShouldBeNil)

	open := batch("folded", 1)

	So(s.foldNow(), ShouldBeNil)
	So(s.checkpoint(), ShouldBeNil)

	walOnly := batch("logged", 2)

	dependents := make([]*Job, 0, len(groups.dgs))

	for _, dg := range groups.dgs {
		job := testDBJob("echo backup segments depends on "+dg, groups.rgs[0])
		job.Dependencies = Dependencies{NewDepGroupDependency(dg)}
		dependents = append(dependents, job)
	}

	plain := testLogJobs("backup segments live", groups.rgs[1], backupSegmentsBatch)

	_, err := s.storeNewJobsGuarded(ctx, slices.Concat(dependents, plain), false, nil)
	So(err, ShouldBeNil)

	So(len(s.segs().segs), ShouldEqual, 1)
	So(s.segs().open, ShouldNotBeNil)
	So(segmentHolding(s, open), ShouldEqual, len(open))

	return slices.Concat(sealed, open, walOnly, dependents, plain), walOnly
}

// backupSegmentsAnswers asks s every read of the store interface about jobs
// and groups, a new job depending on each dep group among them, and returns
// each answer's storeDigest by query, with how many complete jobs and
// learned-requirement samples s holds.
func backupSegmentsAnswers(ctx context.Context, s *logStore, jobs []*Job,
	groups backupSegmentsGroups,
) map[string][32]byte {
	a := make(map[string][32]byte)

	live, _, err := s.recoverIncompleteJobs()
	a["recoverIncompleteJobs"] = storeDigest(sortedByKey(live), err)

	keys := jobKeys(jobs)
	for _, key := range keys {
		isLive, errl := s.checkIfLive(key)
		complete, errc := s.checkIfComplete(key)
		stdo, stde := s.retrieveJobStd(ctx, key)
		a["key "+key] = storeDigest(isLive, errl, complete, errc, stdo, stde)
	}

	byKeys, err := s.retrieveCompleteJobsByKeys(keys)
	a["retrieveCompleteJobsByKeys"] = storeDigest(sortedByKey(byKeys), err)

	for _, rg := range groups.rgs {
		convertRepGroupAnswers(s, rg, a)
	}

	recent, err := s.retrieveCompleteJobsRecent(time.Time{})
	a["retrieveCompleteJobsRecent"] = storeDigest(sortedByKey(recent), err)

	last, err := s.retrieveLastCompletionTimeByRepGroup(groups.rgs)
	a["retrieveLastCompletionTimeByRepGroup"] = storeDigest(last, err)

	rgs, err := s.retrieveRepGroups()
	slices.Sort(rgs)
	a["retrieveRepGroups"] = storeDigest(rgs, err)

	seen, err := s.depGroupsEverSeen(groups.dgs)
	a["depGroupsEverSeen"] = storeDigest(seen, err)

	for _, dg := range groups.dgs {
		reverse, errr := s.reverseDepKeys(dg)
		a["reverseDepKeys "+dg] = storeDigest(reverse, errr)

		job := testDBJob("echo backup segments new dependent of "+dg, groups.rgs[0])
		job.Dependencies = Dependencies{NewDepGroupDependency(dg)}

		resolved, errd := s.resolveDependencies(ctx, []*Job{job}, newDepGroupMembers())
		So(errd, ShouldBeNil)
		So(resolved, ShouldHaveLength, 1)

		a["resolveDependencies "+dg] = storeDigest(slices.Sorted(slices.Values(resolved[0].deps)),
			job.WaitingForDepGroups)
	}

	for _, reqGroup := range groups.reqGroups {
		a["refreshReqGroupRecs "+reqGroup] = storeDigest(s.refreshReqGroupRecs(reqGroup))
	}

	a["counts"] = storeDigest(inspectedCount(s, kindComplete), inspectedCount(s, kindStat))

	return a
}

// tarMemberWriter passes what it is written to w, first calling hook, once,
// when it is written the tar header of a member whose name ends with suffix.
// A tar.Writer writes each header in one Write of one block.
type tarMemberWriter struct {
	w      io.Writer
	suffix string
	hook   func()
	fired  bool
}

// Write implements io.Writer.
func (t *tarMemberWriter) Write(p []byte) (int, error) {
	if !t.fired && len(p) == tarBlockLen && string(p[tarMagicOffset:tarMagicOffset+len(tarMagic)]) == tarMagic {
		if name, _, _ := strings.Cut(string(p[:tarNameLen]), "\x00"); strings.HasSuffix(name, t.suffix) {
			t.fired = true
			t.hook()
		}
	}

	return t.w.Write(p)
}

// backupClientCompleteJobs adds backupSegmentsBatch jobs through jq, then
// reserves, starts and archives each, as a runner would, and returns them.
func backupClientCompleteJobs(jq *Client, reqs *jqs.Requirements, name string) []*Job {
	jobs := make([]*Job, backupSegmentsBatch)
	for i := range jobs {
		jobs[i] = &Job{
			Cmd:          fmt.Sprintf("echo backup client %s %d", name, i),
			Cwd:          testCwd,
			RepGroup:     "backup_client_" + name,
			ReqGroup:     "backup_client",
			Requirements: reqs,
		}
	}

	inserts, _, err := jq.Add(jobs, os.Environ(), true)
	So(err, ShouldBeNil)
	So(inserts, ShouldEqual, len(jobs))

	for range jobs {
		job, errr := jq.Reserve(time.Second)
		So(errr, ShouldBeNil)
		So(job, ShouldNotBeNil)
		So(jq.Started(job, os.Getpid()), ShouldBeNil)
		So(jq.Archive(job, &JobEndState{Cwd: testCwd, Exited: true, EndTime: time.Now()}), ShouldBeNil)
	}

	return jobs
}

// TestLogStoreSelfContainedBackupCutShort: a self-contained backup that lacks
// the two zero blocks ending a whole tar, as a copy or download cut short
// leaves it, is refused wherever it is restored from, leaving it as it was;
// a whole one, with or without more zero blocks after them, restores.
func TestLogStoreSelfContainedBackupCutShort(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a self-contained backup holding several wal files after its checkpoint", t, func() {
		smallWALSegments()

		s, _ := openTestLogStore(t, ctx)

		jobs := testLogJobs("cut checkpointed", "cut", 3)
		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)
		So(s.checkpoint(), ShouldBeNil)

		for i := range backupCutWALFiles {
			logged := testLogJobs(fmt.Sprintf("cut logged %d", i), "cut", 5)
			_, err = s.storeNewJobsGuarded(ctx, logged, false, nil)
			So(err, ShouldBeNil)

			_, err = s.rotate()
			So(err, ShouldBeNil)

			jobs = append(jobs, logged...)
		}

		var buf bytes.Buffer

		So(s.backup(&buf), ShouldBeNil)

		data := buf.Bytes()
		So(backupMemberKinds(data)[wal.SegmentExt], ShouldBeGreaterThan, backupCutWALFiles/2)

		cuts := backupCuts(data)

		Convey("one cut at any member's header, part way through a member, or in the end-of-archive marker is "+
			"refused at dbFile with errNotSelfContainedBackup, leaving dbFile as it was", func() {
			var wrong []string

			for _, cut := range cuts {
				cfg, _ := logStoreOpenConfig(t)
				if msg := backupCutNotRefused(ctx, cfg, cfg.dbFile, data[:cut.at]); msg != "" {
					wrong = append(wrong, fmt.Sprintf("%s (%d of %d bytes): %s", cut.what, cut.at, len(data), msg))
				}
			}

			So(wrong, ShouldBeEmpty)
		})

		Convey("the same cuts are refused as dbBkFile, with nothing at dbFile, with errNotSelfContainedBackup, "+
			"leaving dbBkFile as it was and creating no dbFile", func() {
			var wrong []string

			for _, cut := range cuts {
				cfg, dir := logStoreOpenConfig(t)
				cfg.dbBkFile = filepath.Join(dir, "backup.tar")

				msg := backupCutNotRefused(ctx, cfg, cfg.dbBkFile, data[:cut.at])
				if _, errs := os.Lstat(cfg.dbFile); msg == "" && !errors.Is(errs, fs.ErrNotExist) {
					msg = fmt.Sprintf("left something at dbFile: %v", errs)
				}

				if msg != "" {
					wrong = append(wrong, fmt.Sprintf("%s (%d of %d bytes): %s", cut.what, cut.at, len(data), msg))
				}
			}

			So(wrong, ShouldBeEmpty)
		})

		Convey("the whole backup restores every job", func() {
			So(backupLiveOrComplete(openBackupBytes(t, data), jobs), ShouldBeEmpty)
		})

		Convey("the whole backup followed by more zero blocks, padding it to a tar record, restores every job", func() {
			padded := slices.Concat(data, make([]byte, 20*tarBlockLen-len(data)%(20*tarBlockLen)))
			So(len(padded), ShouldBeGreaterThan, len(data))

			So(backupLiveOrComplete(openBackupBytes(t, padded), jobs), ShouldBeEmpty)
		})
	})
}

// backupCutNotRefused writes data, a self-contained backup cut short, to path,
// cfg's dbFile or dbBkFile, and opens the store cfg names, returning what was
// wrong if the open did not fail with errNotSelfContainedBackup saying the
// backup was cut short, or changed path, or left a restore's leftovers beside
// cfg's dbFile; or "" if none was.
func backupCutNotRefused(ctx context.Context, cfg storeConfig, path string, data []byte) string {
	So(os.WriteFile(path, data, dbFilePermission), ShouldBeNil)

	result := openStoreBounded(ctx, cfg)
	closeOpenResult(ctx, result)

	kept, err := os.ReadFile(path)

	_, errRestoring := os.Lstat(cfg.dbFile + storeRestoringSuffix)
	_, errCorrupt := os.Lstat(cfg.dbFile + storeCorruptSuffix)

	switch {
	case result.err == nil:
		return "restored with no error"
	case !errors.Is(result.err, errNotSelfContainedBackup) || !strings.Contains(result.err.Error(), "cut short"):
		return "wrong error: " + result.err.Error()
	case err != nil || !bytes.Equal(kept, data):
		return fmt.Sprintf("changed the backup: %v", err)
	case !errors.Is(errRestoring, fs.ErrNotExist) || !errors.Is(errCorrupt, fs.ErrNotExist):
		return fmt.Sprintf("left restore leftovers: %v, %v", errRestoring, errCorrupt)
	}

	return ""
}

func TestLogStoreSelfContainedBackupOpenSegment(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store with 10 completions folded into its open history segment, not sealed, then "+
		"checkpointed, so the checkpoint's backlog starts past them", t, func() {
		pauseLogFolder()

		s, _ := openTestLogStore(t, ctx)
		jobs := testLogJobs("backup open segment", "backup", 10)

		_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
		So(err, ShouldBeNil)

		start := time.Now()
		for _, job := range jobs {
			archiveTestJob(s, job, start, start.Add(time.Second))
		}

		So(s.foldNow(), ShouldBeNil)
		So(s.checkpoint(), ShouldBeNil)
		So(checkpointHistFrom(s.dir, s.checkpointFrom()).after(historyPos{}), ShouldBeTrue)

		// history's folded position is in a wal file before the checkpoint's
		// walFrom, which is where the backup's wal files start
		So(s.segs().open.mark().folded.file, ShouldBeLessThan, s.checkpointFrom())

		Convey("a backup holds the open segment as its .hist.tmp, and restores with the 10 complete, found "+
			"through the restored store's open segment", func() {
			var buf bytes.Buffer
			So(s.backup(&buf), ShouldBeNil)

			members := backupMemberKinds(buf.Bytes())
			So(members[filepath.Base(histSegmentPath("", 1))+storeTmpExt], ShouldEqual, 1)

			restored := openBackupBytes(t, buf.Bytes())
			So(backupComplete(restored, jobs), ShouldBeEmpty)

			ls, ok := restored.(*logStore)
			So(ok, ShouldBeTrue)
			So(segmentHolding(ls, jobs), ShouldEqual, 10)
		})
	})
}

// isHistoryMemberKind reports whether kind, of backupMemberKinds, is a history
// file: a sealed segment or the open one, NNNNNNNN.hist.tmp, which the folder,
// folding every foldInterval, starts once a completion is due to fold.
func isHistoryMemberKind(kind string) bool {
	return kind == histFileExt || isOpenSegmentMember(kind)
}
