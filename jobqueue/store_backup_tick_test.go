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

// Tests of the log store's incremental backups (spec E4).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	. "github.com/smartystreets/goconvey/convey"
)

const (
	// incTestRepGroup is the rep group of the incremental backup tests' jobs.
	incTestRepGroup = "incremental backup"

	// incTestSyncOp is the op a recordingTarget records for a sync.
	incTestSyncOp = "sync"

	// incTestBackupName is the name of the backup beside the tests' db file.
	incTestBackupName = "db_bk"

	// incTestCrashPoints bounds how many crash points E4 test 3 tries: a tick
	// of its store makes a few dozen changes to the backup.
	incTestCrashPoints = 200

	// incTestDevTicks is how many tick intervals E4 test 4 waits through.
	incTestDevTicks = 3

	// incTestDevTickEvery is E4 test 4's tick interval: long enough for the
	// adds between ticks, short enough to wait through quickly.
	incTestDevTickEvery = 20 * time.Millisecond

	// incTestTickEvery is the tick interval of the tests of the ticker.
	incTestTickEvery = 10 * time.Millisecond

	// incTestSlowPut is how long a slowed part put takes: many intervals, so
	// a tick making one takes far longer than the interval.
	incTestSlowPut = 20 * incTestTickEvery

	// incTestTickGaps is how many gaps between slowed ticks a test measures.
	incTestTickGaps = 3

	// incTestTickWait bounds how long a test of the ticker waits for ticks:
	// far longer than the incTestTickGaps+1 slowed ticks it may wait for take,
	// each about 2*incTestSlowPut from the start of one to the next.
	incTestTickWait = 50 * incTestSlowPut

	// incTestCloseWait is how long a test waits to see that a close does not
	// return: far longer than closing a test's small store, final tick
	// included, takes.
	incTestCloseWait = incTestSlowPut

	// incTestShortWrite is how many bytes a recordingTarget writes of a put
	// it fails part-way: a page, far short of any test store's history copy.
	incTestShortWrite = 4096
)

// errIncTestCrash is what a recordingTarget returns at its failAt op, as a
// crash would end the tick there.
var errIncTestCrash = errors.New("crashed")

// errIncTestNoSpace is what a recordingTarget's put of failPartWay returns
// once it has written incTestShortWrite bytes, as a full disk would.
var errIncTestNoSpace = errors.New("no space left on device")

// incTestPaces counts backupPaceHook's calls while a recordingTarget puts.
var incTestPaces atomic.Int64 //nolint:gochecknoglobals // counted by a test hook

func TestCopyFileTo(t *testing.T) {
	Convey("Given a file of 10 bytes", t, func() {
		path := filepath.Join(t.TempDir(), "f")
		So(os.WriteFile(path, []byte("0123456789"), dbFilePermission), ShouldBeNil)

		Convey("copyFileTo of 0 bytes from 0 writes nothing, and of -1 from 4 writes the rest", func() {
			var zero, rest bytes.Buffer

			So(copyFileTo(path, 0, 0)(&zero), ShouldBeNil)
			So(zero.Len(), ShouldEqual, 0)

			So(copyFileTo(path, 4, -1)(&rest), ShouldBeNil)
			So(rest.String(), ShouldEqual, "456789")
		})
	})
}

func TestForgetMergedSegmentsKeepsBackupHeld(t *testing.T) {
	Convey("Given a backup that holds segment 1, noted as merged into 3, which the store lacks", t, func() {
		dir := t.TempDir()
		s := &logStore{dir: dir, name: dir, inc: &incBackup{
			hists:  map[uint32]bool{1: true},
			merged: map[uint32]uint32{1: 3},
		}}

		So(writeMergedSegments(dir, s.inc.merged), ShouldBeNil)

		Convey("forgetMergedSegments keeps the note, in memory and in its file", func() {
			So(s.forgetMergedSegments([]*histSegment{{n: 2}}), ShouldBeNil)
			So(s.inc.merged, ShouldResemble, map[uint32]uint32{1: 3})

			merged, err := readMergedSegments(dir, dir)
			So(err, ShouldBeNil)
			So(merged, ShouldResemble, map[uint32]uint32{1: 3})
		})
	})
}

func TestAssembleWALPartsNoPartAtZero(t *testing.T) {
	Convey("Given a restore directory holding only a part of wal file 5 starting past offset 0", t, func() {
		dir := t.TempDir()
		So(os.WriteFile(filepath.Join(dir, backupPartName(5, 16)), []byte("abcd"), dbFilePermission), ShouldBeNil)

		Convey("assembleWALParts makes no wal file 5 and removes the part", func() {
			So(assembleWALParts(dir), ShouldBeNil)
			So(wal.SegmentPath(dir, 5), shouldNotExist)

			entries, err := os.ReadDir(dir)
			So(err, ShouldBeNil)
			So(entries, ShouldBeEmpty)
		})
	})
}

// countingWriter counts the bytes written through it, failing with
// errIncTestNoSpace once it has written limit bytes, if limit is not 0.
type countingWriter struct {
	w     io.Writer
	n     int64
	limit int64
}

// Write writes p to w, counting what it wrote, writing only up to limit (if
// set) and failing if p did not fit.
func (c *countingWriter) Write(p []byte) (int, error) {
	full := c.limit > 0 && c.n+int64(len(p)) > c.limit
	if full {
		p = p[:c.limit-c.n]
	}

	n, err := c.w.Write(p)
	c.n += int64(n)

	if err == nil && full {
		err = errIncTestNoSpace
	}

	return n, err
}

// recordingTarget is a backupTarget recording every change made to the
// backup it wraps, and every sync of it, failing the one at index failAt (if
// not -1) and every later one, and any that is failOn (if set), with
// errIncTestCrash without making it, failing a put of failPartWay (if set)
// with errIncTestNoSpace once it has written incTestShortWrite bytes, and
// calling afterPut, if set, after each put it makes, and afterSync, if set,
// after each sync it makes.
type recordingTarget struct {
	backupTarget

	mu          sync.Mutex
	ops         []string
	putBytes    map[string]int64
	paces       map[string]int
	failAt      int
	failOn      string
	failPartWay string
	afterPut    func(name string)
	afterSync   func()
}

// newRecordingTarget returns a recordingTarget around target failing from the
// op at index failAt on (none if -1).
func newRecordingTarget(target backupTarget, failAt int) *recordingTarget {
	return &recordingTarget{backupTarget: target, putBytes: make(map[string]int64), paces: make(map[string]int),
		failAt: failAt}
}

// recordBackupOps puts a recordingTarget around s's backup target and returns
// it.
func recordBackupOps(s *logStore) *recordingTarget {
	s.inc.tickMu.Lock()
	defer s.inc.tickMu.Unlock()

	r := newRecordingTarget(s.inc.target, -1)
	s.inc.target = r

	return r
}

// failFromNextOp makes r fail every op after those it has recorded.
func (r *recordingTarget) failFromNextOp() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.failAt = len(r.ops)
}

// op notes op and returns errIncTestCrash if it is at or after failAt.
func (r *recordingTarget) op(op string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if (r.failAt >= 0 && len(r.ops) >= r.failAt) || (r.failOn != "" && op == r.failOn) {
		return errIncTestCrash
	}

	r.ops = append(r.ops, op)

	return nil
}

// put records "put name", the bytes put and the paces made putting them.
func (r *recordingTarget) put(name string, write func(w io.Writer) error) error {
	if err := r.op("put " + name); err != nil {
		return err
	}

	var n int64

	before := incTestPaces.Load()

	var limit int64

	r.mu.Lock()
	if name == r.failPartWay {
		limit = incTestShortWrite
	}
	r.mu.Unlock()

	err := r.backupTarget.put(name, func(w io.Writer) error {
		cw := &countingWriter{w: w, limit: limit}
		errw := write(cw)
		n = cw.n

		return errw
	})

	r.mu.Lock()
	r.putBytes[name] = n
	r.paces[name] = int(incTestPaces.Load() - before)
	afterPut := r.afterPut
	r.mu.Unlock()

	if err == nil && afterPut != nil {
		afterPut(name)
	}

	return err
}

// remove records "remove name".
func (r *recordingTarget) remove(name string) error {
	if err := r.op("remove " + name); err != nil {
		return err
	}

	return r.backupTarget.remove(name)
}

// sync records "sync".
func (r *recordingTarget) sync() error {
	if err := r.op(incTestSyncOp); err != nil {
		return err
	}

	err := r.backupTarget.sync()

	r.mu.Lock()
	afterSync := r.afterSync
	r.mu.Unlock()

	if err == nil && afterSync != nil {
		afterSync()
	}

	return err
}

// recorded returns the ops recorded so far, and clears them.
func (r *recordingTarget) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	ops := r.ops
	r.ops = nil

	return ops
}

// partBytes returns the total bytes of the parts put in ops.
func (r *recordingTarget) partBytes(ops []string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()

	var total int64

	for _, op := range ops {
		name, ok := strings.CutPrefix(op, "put ")
		if _, _, isPart := parseBackupPart(name); ok && isPart {
			total += r.putBytes[name]
		}
	}

	return total
}

func TestLogStoreIncrementalBackup(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment that has made a backup tick", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		first := addIncTestJobs(ctx, s, "inc first", 100)
		So(s.backupTick(), ShouldBeNil)

		Convey("a second tick after 100 archives ships only what is new or changed, no sealed file twice, and "+
			"wal parts totalling exactly the wal bytes made durable since the first", func() {
			rec := recordBackupOps(s)
			sizesAtFirst := walFileSizes(s.dir)
			durFileAtFirst, _ := s.w.Durable()

			archiveIncTestJobs(s, first)
			So(s.flush(), ShouldBeNil)

			So(s.backupTick(), ShouldBeNil)

			ops := rec.recorded()
			sizes := walFileSizes(s.dir)

			var durable int64
			for n, size := range sizes {
				durable += size - sizesAtFirst[n]
			}

			So(durable, ShouldBeGreaterThan, 0)
			So(rec.partBytes(ops), ShouldEqual, durable)
			So(opsNamed(ops, "put", func(name string) bool { return !isPart(name) }), ShouldResemble,
				[]string{filepath.Base(histSegmentPath("", 1)), backupMarkFile})

			parts := opsNamed(ops, "put", isPart)
			So(len(parts), ShouldEqual, len(slices.Compact(slices.Sorted(slices.Values(parts)))))

			for _, name := range parts {
				n, off, _ := parseBackupPart(name)
				So(n, ShouldBeGreaterThanOrEqualTo, durFileAtFirst)

				if n == durFileAtFirst {
					So(off, ShouldEqual, sizesAtFirst[n])
				}
			}

			Convey("and a third with nothing new ships nothing", func() {
				So(s.backupTick(), ShouldBeNil)
				So(rec.recorded(), ShouldBeEmpty)
			})

			Convey("and a third after more archives ships the segment they are sealed in, and not the first "+
				"again", func() {
				archiveIncTestJobs(s, addIncTestJobs(ctx, s, "inc third", 10))
				So(s.flush(), ShouldBeNil)
				So(s.backupTick(), ShouldBeNil)

				So(opsNamed(rec.recorded(), "put", func(name string) bool { return !isPart(name) }), ShouldResemble,
					[]string{filepath.Base(histSegmentPath("", 2)), backupMarkFile})
			})
		})

		Convey("after a checkpoint deleted old wal files, the next tick deletes them from the backup only after "+
			"the new checkpoint is there", func() {
			So(s.checkpoint(), ShouldBeNil)
			So(s.backupTick(), ShouldBeNil)

			oldCkpt := s.checkpointFrom()
			archiveIncTestJobs(s, first)
			addIncTestJobs(ctx, s, "inc more", 100)
			So(s.checkpoint(), ShouldBeNil)

			// The folder, once its interval passes, as it does when a slow
			// run takes over a second to get here, folds and drops the
			// archives before the checkpoint, so its histFrom is past the
			// last seal and the tick would rightly keep it back (spec E4,
			// step 4). Sealing now lets the tick ship it whichever way the
			// folder ran.
			So(s.sealNow(), ShouldBeNil)

			newCkpt := filepath.Base(checkpointPath("", s.checkpointFrom()))
			rec := recordBackupOps(s)

			So(s.backupTick(), ShouldBeNil)

			ops := rec.recorded()
			putCkpt := slices.Index(ops, "put "+newCkpt)
			So(putCkpt, ShouldBeGreaterThanOrEqualTo, 0)

			removedParts := 0

			for i, op := range ops {
				name, ok := strings.CutPrefix(op, "remove ")
				if !ok {
					continue
				}

				if isPart(name) {
					removedParts++
				}

				So(i, ShouldBeGreaterThan, putCkpt)
			}

			So(removedParts, ShouldBeGreaterThan, 0)
			So(ops, ShouldContain, "remove "+filepath.Base(checkpointPath("", oldCkpt)))
			So(backupCheckpoints(cfg.dbBkFile), ShouldResemble, []uint32{s.checkpointFrom()})
		})

		Convey("a store closed 10 archives after the last tick leaves a backup holding them complete", func() {
			archiveIncTestJobs(s, first[:10])
			So(s.close(ctx), ShouldBeNil)

			restored := restoredBackup(cfg.dbBkFile)
			So(completeWithCmd(restored, first[:10]), ShouldResemble, jobKeys(first[:10]))
		})
	})

	Convey("Given a log store in production deployment whose backup has shipped one checkpoint and archives", t,
		func() {
			withManualBackupTicks()
			smallWALSegments()

			cfg := incBackupConfig(t, internal.Production)
			s := openIncBackupStore(ctx, cfg)

			archived := addIncTestJobs(ctx, s, "inc crash archived", 50)
			archiveIncTestJobs(s, archived)
			So(s.checkpoint(), ShouldBeNil)
			So(s.backupTick(), ShouldBeNil)

			later := addIncTestJobs(ctx, s, "inc crash later", 100)
			archiveIncTestJobs(s, later[:50])
			So(s.flush(), ShouldBeNil)
			So(s.checkpoint(), ShouldBeNil)

			pre := filepath.Join(t.TempDir(), "pre")
			So(os.CopyFS(pre, os.DirFS(cfg.dbBkFile)), ShouldBeNil)

			Convey("a crash at any point in the next tick leaves a backup that opens as a store whose every "+
				"history entry is complete, holding the 50 it held complete and, live or complete, a prefix "+
				"of the 100 added since in the order they were added", func() {
				crashes := 0

				for k := range incTestCrashPoints {
					dir := filepath.Join(t.TempDir(), fmt.Sprintf("crash%d", k))
					So(os.CopyFS(dir, os.DirFS(pre)), ShouldBeNil)

					retargetBackup(s, newRecordingTarget(dirTarget{path: dir}, k))

					err := s.backupTick()
					if err == nil {
						break
					}

					So(err, ShouldWrap, errIncTestCrash)

					crashes++

					restored := restoredBackup(dir)

					complete, errc := restored.retrieveCompleteJobsByRepGroup(incTestRepGroup)
					So(errc, ShouldBeNil)
					So(len(complete), ShouldBeGreaterThanOrEqualTo, len(archived))
					So(slices.ContainsFunc(complete, func(j *Job) bool { return j.State != JobStateComplete }),
						ShouldBeFalse)
					So(completeWithCmd(restored, archived), ShouldResemble, jobKeys(archived))
					So(heldIn(restored, later), ShouldResemble, heldIn(restored, later[:heldPrefix(restored, later)]))
				}

				So(crashes, ShouldBeGreaterThan, 5)
				So(crashes, ShouldBeLessThan, incTestCrashPoints)
			})
		})

	Convey("Given a log store in production deployment that has made no checkpoint", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)
		jobs := addIncTestJobs(ctx, s, "inc no checkpoint", 300)
		So(s.checkpointFrom(), ShouldEqual, 0)

		Convey("a crash at any point in its first tick leaves a backup that either fails to restore, saying "+
			"to move it aside, or restores every job live", func() {
			base := t.TempDir()
			crashes, refused := 0, 0

			for k := range incTestCrashPoints {
				dir := filepath.Join(base, fmt.Sprintf("crash%d", k))
				retargetBackup(s, newRecordingTarget(dirTarget{path: dir}, k))

				err := s.backupTick()

				inspector, closeFiles, erro := openLogBackupFileInspector(dir)

				switch {
				case errors.Is(erro, errNotABackup):
					So(err, ShouldNotBeNil)
					So(erro.Error(), ShouldContainSubstring, "move it aside")

					refused++
				case erro != nil:
					So(erro, ShouldWrap, fs.ErrNotExist)
					So(dir, shouldNotExist)
				default:
					restored, ok := inspector.(*logStore)
					So(ok, ShouldBeTrue)

					live := liveIn(restored, jobs)

					So(closeFiles(), ShouldBeNil)
					So(live, ShouldHaveLength, len(jobs))
				}

				if err == nil {
					break
				}

				So(err, ShouldWrap, errIncTestCrash)

				crashes++
			}

			So(refused, ShouldBeGreaterThan, 1)
			So(crashes, ShouldBeLessThan, incTestCrashPoints)
		})
	})

	Convey("Given a log store in development deployment without forceBackups and a short tick interval", t, func() {
		old := logBackupEvery.Load()
		logBackupEvery.Store(int64(incTestDevTickEvery))

		Reset(func() { logBackupEvery.Store(old) })

		cfg := incBackupConfig(t, internal.Development)
		s := openIncBackupStore(ctx, cfg)

		Convey("nothing is shipped as 3 ticks pass, nor when it closes", func() {
			for i := range incTestDevTicks {
				addIncTestJobs(ctx, s, fmt.Sprintf("inc dev %d", i), 10)
				<-time.After(2 * incTestDevTickEvery)
			}

			So(s.close(ctx), ShouldBeNil)
			So(cfg.dbBkFile, shouldNotExist)
		})

		Convey("a checkpoint deletes the wal files it made redundant, keeping none for a backup", func() {
			addIncTestJobs(ctx, s, "inc dev redundant", 10)
			w, _ := s.w.Durable()
			So(s.checkpoint(), ShouldBeNil)

			addIncTestJobs(ctx, s, "inc dev redundant more", 10)
			So(s.checkpoint(), ShouldBeNil)
			So(s.checkpointFrom(), ShouldBeGreaterThan, w)
			So(wal.SegmentPath(s.dir, w), shouldNotExist)
		})
	})

	Convey("Given a log store in development deployment without forceBackups whose backup a test forced", t,
		func() {
			cfg := incBackupConfig(t, internal.Development)
			s := openIncBackupStore(ctx, cfg)

			addIncTestJobs(ctx, s, "inc dev forced early", 10)
			So(s.forceBackup(), ShouldBeNil)

			w, _ := s.w.Durable()
			ten := addIncTestJobs(ctx, s, "inc dev forced", 10)
			So(s.checkpoint(), ShouldBeNil)
			So(s.checkpointFrom(), ShouldBeGreaterThan, w)

			Convey("a checkpoint sealing wal file w before the next forced tick shipped its last 10 adds keeps "+
				"w until that tick, which deletes it, and restoring the backup yields the 10 live", func() {
				So(wal.SegmentPath(s.dir, w), shouldExist)

				So(s.forceBackup(), ShouldBeNil)
				So(wal.SegmentPath(s.dir, w), shouldNotExist)
				So(liveIn(restoredBackup(cfg.dbBkFile), ten), ShouldResemble, jobKeys(ten))
			})
		})

	Convey("Given a log store in development deployment with forceBackups and an S3 backup", t, func() {
		withManualBackupTicks()

		fake := withFakeS3Objects()

		cfg := incBackupConfig(t, internal.Development)
		cfg.dbBkFile = storeWipeS3Backup
		cfg.forceBackups = true
		s := openIncBackupStore(ctx, cfg)

		addIncTestJobs(ctx, s, "inc s3 dev", 10)
		So(s.checkpoint(), ShouldBeNil)

		Convey("a tick ships every object under <dbBkFile>.development/", func() {
			So(s.backupTick(), ShouldBeNil)

			keys := fake.keys()
			So(keys, ShouldNotBeEmpty)

			for _, key := range keys {
				So(key, ShouldStartWith, storeWipeS3Key+"/")
			}

			So(keys, ShouldContain, storeWipeS3Key+"/"+storeVersionFile)
			So(keys, ShouldContain, storeWipeS3Key+"/"+filepath.Base(checkpointPath("", s.checkpointFrom())))
			So(filepath.Join(s.dir, backupUploadName), shouldNotExist)
		})
	})

	Convey("Given a log store in production deployment with one open wal file", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		added := make([]*Job, 0, 30)

		for i := range 3 {
			added = append(added, addIncTestJobs(ctx, s, fmt.Sprintf("inc parts %d", i), 10)...)
			So(s.backupTick(), ShouldBeNil)
		}

		files, err := walFileNumbers(s.dir)
		So(err, ShouldBeNil)
		So(files, ShouldResemble, []uint32{1})

		Convey("3 ticks with 10 adds before each leave 3 parts of it that tile it from 0, and restoring the "+
			"backup yields all 30 jobs live", func() {
			parts := backupParts(cfg.dbBkFile, 1)
			So(parts, ShouldHaveLength, 3)

			var end int64
			for _, p := range parts {
				So(p.off, ShouldEqual, end)
				end = p.end()
			}

			So(end, ShouldEqual, walFileSizes(s.dir)[1])

			restored := restoredBackup(cfg.dbBkFile)
			So(liveIn(restored, added), ShouldResemble, jobKeys(added))
			So(partFilesIn(restored.dir), ShouldBeEmpty)
		})

		Convey("a store reopened over the backup keeps all 3 parts on its first tick, deleting none", func() {
			So(s.close(ctx), ShouldBeNil)

			before := backupParts(cfg.dbBkFile, 1)
			So(before, ShouldHaveLength, 3)

			reopened := openIncBackupStore(ctx, cfg)
			rec := recordBackupOps(reopened)
			So(reopened.backupTick(), ShouldBeNil)

			So(opsNamed(rec.recorded(), "remove", isPart), ShouldBeEmpty)
			So(backupParts(cfg.dbBkFile, 1)[:len(before)], ShouldResemble, before)
		})

		Convey("with the last part deleted, restoring yields the first 20 live and no error", func() {
			parts := backupParts(cfg.dbBkFile, 1)
			So(os.Remove(filepath.Join(cfg.dbBkFile, parts[len(parts)-1].name)), ShouldBeNil)

			So(liveIn(restoredBackup(cfg.dbBkFile), added), ShouldResemble, jobKeys(added[:20]))
		})

		Convey("with the middle part deleted, restoring stops at the gap, yielding the first 10 live and no "+
			"error", func() {
			parts := backupParts(cfg.dbBkFile, 1)
			So(os.Remove(filepath.Join(cfg.dbBkFile, parts[1].name)), ShouldBeNil)

			So(liveIn(restoredBackup(cfg.dbBkFile), added), ShouldResemble, jobKeys(added[:10]))
		})

		Convey("with the first two parts replaced by a whole wal file holding them, as a copy of a store "+
			"directory holds, restoring yields all 30 live", func() {
			parts := backupParts(cfg.dbBkFile, 1)

			var whole []byte

			for _, p := range parts[:2] {
				data, err := os.ReadFile(filepath.Join(cfg.dbBkFile, p.name))
				So(err, ShouldBeNil)
				So(os.Remove(filepath.Join(cfg.dbBkFile, p.name)), ShouldBeNil)

				whole = append(whole, data...)
			}

			So(os.WriteFile(wal.SegmentPath(cfg.dbBkFile, 1), whole, dbFilePermission), ShouldBeNil)

			So(liveIn(restoredBackup(cfg.dbBkFile), added), ShouldResemble, jobKeys(added))

			Convey("and the first part also left at offset 0, restoring starts from the whole file, which "+
				"that part then overlaps, yielding the first 20 live", func() {
				So(os.WriteFile(filepath.Join(cfg.dbBkFile, parts[0].name), whole[:parts[0].size],
					dbFilePermission), ShouldBeNil)

				So(liveIn(restoredBackup(cfg.dbBkFile), added), ShouldResemble, jobKeys(added[:20]))
			})
		})
	})

	Convey("Given a log store in production deployment that shipped 2 parts of its open wal file to an S3 "+
		"backup, then closed and reopened", t, func() {
		withManualBackupTicks()

		fake := withFakeS3Objects()

		cfg := incBackupConfig(t, internal.Production)
		cfg.dbBkFile = storeWipeS3Backup

		s := openIncBackupStore(ctx, cfg)
		added := addIncTestJobs(ctx, s, "inc s3 parts 1", 10)
		So(s.backupTick(), ShouldBeNil)
		added = append(added, addIncTestJobs(ctx, s, "inc s3 parts 2", 10)...)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		parts := slices.DeleteFunc(fake.keys(), func(key string) bool { return !isPart(path.Base(key)) })
		So(len(parts), ShouldBeGreaterThanOrEqualTo, 2)

		reopened := openIncBackupStore(ctx, cfg)
		added = append(added, addIncTestJobs(ctx, reopened, "inc s3 parts 3", 10)...)

		Convey("its first tick keeps every part it shipped before, and a store restored from the backup "+
			"holds all 30 jobs live", func() {
			So(reopened.backupTick(), ShouldBeNil)

			keys := fake.keys()
			for _, p := range parts {
				So(keys, ShouldContain, p)
			}

			So(reopened.close(ctx), ShouldBeNil)
			So(os.RemoveAll(cfg.dbFile), ShouldBeNil)

			So(liveIn(openIncBackupStore(ctx, cfg), added), ShouldResemble, jobKeys(added))
		})
	})

	Convey("Given a log store in production deployment whose backup holds a leftover .tmp file of a store's, "+
		"a .tmp file no store writes, and a part after a gap in its open wal file's parts", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		added := addIncTestJobs(ctx, s, "inc gap 0", 10)
		So(s.backupTick(), ShouldBeNil)

		tmp := filepath.Join(cfg.dbBkFile, "00000009.ckpt"+storeTmpExt)
		foreign := filepath.Join(cfg.dbBkFile, "x"+storeTmpExt)
		stale := filepath.Join(cfg.dbBkFile, backupPartName(1, walFileSizes(s.dir)[1]+1))

		for _, path := range []string{tmp, foreign, stale} {
			So(os.WriteFile(path, []byte("left over"), dbFilePermission), ShouldBeNil)
		}

		retargetBackup(s, dirTarget{path: cfg.dbBkFile})

		Convey("the next ticks delete the store's two, warning that they left the other, and restoring the "+
			"backup yields every job live", func() {
			capture := captureLogsAtLevel("warn")

			for i := 1; i <= 2; i++ {
				added = append(added, addIncTestJobs(ctx, s, fmt.Sprintf("inc gap %d", i), 10)...)
				So(s.backupTick(), ShouldBeNil)
			}

			So(tmp, shouldNotExist)
			So(stale, shouldNotExist)
			So(foreign, shouldExist)

			kept := logLinesContaining(capture.String(), backupForeignTmpKeptLogMsg)
			So(kept, ShouldHaveLength, 1)
			So(kept[0], ShouldContainSubstring, "x"+storeTmpExt)
			So(kept[0], ShouldNotContainSubstring, "00000009.ckpt"+storeTmpExt)
			So(kept[0], ShouldNotContainSubstring, storeVersionFile)
			So(kept[0], ShouldNotContainSubstring, wal.SegmentExt)
			So(liveIn(restoredBackup(cfg.dbBkFile), added), ShouldResemble, jobKeys(added))
		})
	})

	Convey("Given a log store in production deployment whose backup directory came to hold only a "+
		"subdirectory of files no store writes", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)

		s := openIncBackupStore(ctx, cfg)
		addIncTestJobs(ctx, s, "inc foreign subdir", 2)

		plantFile(filepath.Join(cfg.dbBkFile, "data", "precious.txt"))

		before := storeDirIdentity(t, cfg.dbBkFile)

		Convey("a tick refuses it as not a store backup, changing nothing there", func() {
			err := s.backupTick()
			So(err, ShouldWrap, errNotABackup)
			So(err.Error(), ShouldContainSubstring, "data/")
			So(storeDirIdentity(t, cfg.dbBkFile), ShouldResemble, before)
		})
	})

	Convey("Given a log store in production deployment that ticked to an S3 backup, then closed and reopened, "+
		"with a backup stage a crash left in its directory since recovery ran", t, func() {
		withManualBackupTicks()
		withFakeS3Objects()

		cfg := incBackupConfig(t, internal.Production)
		cfg.dbBkFile = storeWipeS3Backup

		s := openIncBackupStore(ctx, cfg)
		addIncTestJobs(ctx, s, "inc stage 1", 2)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		reopened := openIncBackupStore(ctx, cfg)
		addIncTestJobs(ctx, reopened, "inc stage 2", 2)
		plantFile(filepath.Join(reopened.dir, backupStageName, "x.part.minio"))

		Convey("its first tick, reading the backup's VERSION and IDENTITY, succeeds and leaves no stage", func() {
			So(reopened.backupTick(), ShouldBeNil)
			So(filepath.Join(reopened.dir, backupStageName), shouldNotExist)
		})
	})

	Convey("Given a log store in production deployment that ticked to an S3 backup, then closed, with a file "+
		"no store writes named as its backup stage in its directory, reopened", t, func() {
		withManualBackupTicks()
		withFakeS3Objects()

		cfg := incBackupConfig(t, internal.Production)
		cfg.dbBkFile = storeWipeS3Backup

		s := openIncBackupStore(ctx, cfg)
		addIncTestJobs(ctx, s, "inc stage file 1", 2)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		stage := filepath.Join(cfg.dbFile, backupStageName)
		plantFileHolding(stage, "precious")

		reopened := openIncBackupStore(ctx, cfg)

		Convey("its first tick, needing the stage, fails naming the file and leaves it as it was", func() {
			err := reopened.backupTick()
			So(err, ShouldWrap, errBackupStageTaken)
			So(err.Error(), ShouldContainSubstring, stage)

			data, errr := os.ReadFile(stage)
			So(errr, ShouldBeNil)
			So(string(data), ShouldEqual, "precious")
		})
	})

	conveyUnlessRoot("Given a log store in production deployment whose directory backup holds a subdirectory "+
		"it cannot read, not a lost+found, which holds no data", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		added := addIncTestJobs(ctx, s, "inc unreadable subdir 0", 10)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		unreadable := filepath.Join(cfg.dbBkFile, "unreadable")
		So(os.Mkdir(unreadable, logStoreDirPerm), ShouldBeNil)
		So(os.WriteFile(filepath.Join(unreadable, "x"), []byte("not a store's"), dbFilePermission), ShouldBeNil)

		Reset(func() { So(os.Chmod(unreadable, logStoreDirPerm), ShouldBeNil) })

		So(os.Chmod(unreadable, 0), ShouldBeNil)

		Convey("a reopened store's first tick succeeds, warning that it left the subdirectory, which it leaves "+
			"as it was", func() {
			capture := captureLogsAtLevel("warn")

			reopened := openIncBackupStore(ctx, cfg)
			added = append(added, addIncTestJobs(ctx, reopened, "inc unreadable subdir 1", 10)...)

			So(reopened.backupTick(), ShouldBeNil)

			kept := logLinesContaining(capture.String(), backupForeignTmpKeptLogMsg)
			So(kept, ShouldHaveLength, 1)
			So(kept[0], ShouldContainSubstring, "dirs=[unreadable]")

			So(reopened.close(ctx), ShouldBeNil)
			So(os.Chmod(unreadable, logStoreDirPerm), ShouldBeNil)

			data, err := os.ReadFile(filepath.Join(unreadable, "x"))
			So(err, ShouldBeNil)
			So(string(data), ShouldEqual, "not a store's")
		})

		Convey("a store whose VERSION is gone is restored from the backup with every job live", func() {
			So(os.Remove(filepath.Join(cfg.dbFile, storeVersionFile)), ShouldBeNil)

			So(liveIn(openIncBackupStore(ctx, cfg), added), ShouldResemble, jobKeys(added))
		})

		Convey("opening a store at the absent db file restores the backup with every job live", func() {
			So(os.RemoveAll(cfg.dbFile), ShouldBeNil)

			So(liveIn(openIncBackupStore(ctx, cfg), added), ShouldResemble, jobKeys(added))
		})
	})

	Convey("Given a log store in production deployment whose directory backup holds a symbolic link to a "+
		"directory of another program's files", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		added := addIncTestJobs(ctx, s, "inc link beside 0", 10)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		elsewhere := t.TempDir()
		plantFileHolding(filepath.Join(elsewhere, "precious.txt"), "precious")

		link := filepath.Join(cfg.dbBkFile, "notes")
		So(os.Symlink(elsewhere, link), ShouldBeNil)

		Convey("a reopened store's first tick succeeds, warning that it left the link, which it leaves as it "+
			"was, and the backup restores every job live", func() {
			capture := captureLogsAtLevel("warn")

			Reset(clog.ToDefault)

			reopened := openIncBackupStore(ctx, cfg)
			added = append(added, addIncTestJobs(ctx, reopened, "inc link beside 1", 10)...)

			So(reopened.backupTick(), ShouldBeNil)

			kept := logLinesContaining(capture.String(), backupForeignTmpKeptLogMsg)
			So(kept, ShouldHaveLength, 1)
			So(kept[0], ShouldContainSubstring, "others=[notes]")

			So(reopened.close(ctx), ShouldBeNil)
			soLinkKept(link, elsewhere)

			So(os.RemoveAll(cfg.dbFile), ShouldBeNil)
			So(liveIn(openIncBackupStore(ctx, cfg), added), ShouldResemble, jobKeys(added))
		})
	})

	Convey("Given a log store in production deployment that has made no backup tick, its backup directory "+
		"holding only a symbolic link to a directory", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)
		addIncTestJobs(ctx, s, "inc link only", 5)

		elsewhere := t.TempDir()
		plantFileHolding(filepath.Join(elsewhere, "precious.txt"), "precious")

		link := filepath.Join(cfg.dbBkFile, "notes")
		So(os.MkdirAll(cfg.dbBkFile, logStoreDirPerm), ShouldBeNil)
		So(os.Symlink(elsewhere, link), ShouldBeNil)

		Convey("a tick refuses it as not a backup, as the development wipe does, naming the link, making no "+
			"backup and leaving the link as it was", func() {
			So(refuseNotStoreBackup(dirTarget{path: cfg.dbBkFile}), ShouldWrap, errNotABackup)

			err := s.backupTick()
			So(err, ShouldWrap, errNotABackup)
			So(err.Error(), ShouldContainSubstring, "holds notes and none")
			So(filepath.Join(cfg.dbBkFile, storeVersionFile), shouldNotExist)
			soLinkKept(link, elsewhere)
		})
	})

	Convey("Given a log store in production deployment whose backup holds a checkpoint and folded archives", t,
		func() {
			withManualBackupTicks()
			smallWALSegments()

			cfg := incBackupConfig(t, internal.Production)
			s := openIncBackupStore(ctx, cfg)

			twenty := addIncTestJobs(ctx, s, "inc twenty", 20)
			before := addIncTestJobs(ctx, s, "inc before", 20)
			archiveIncTestJobs(s, before)

			durFile, _ := s.w.Durable()
			addUntilFoldedPast(ctx, s, durFile)

			twentyFiles := jobWALFiles(s, twenty)
			So(twentyFiles, ShouldNotBeEmpty)

			So(s.checkpoint(), ShouldBeNil)
			So(s.backupTick(), ShouldBeNil)

			c1 := s.checkpointFrom()
			folded1 := backupHistFolded(t, cfg.dbBkFile)

			for _, n := range twentyFiles {
				So(n, ShouldBeLessThan, min(c1, folded1.file))
				So(backupParts(cfg.dbBkFile, n), ShouldBeEmpty)
			}

			// the next tick ships a segment, folded past these but not the 20
			// jobs' completions
			resume := pauseLogFolder()
			others := addIncTestJobs(ctx, s, "inc others", 5)
			archiveIncTestJobs(s, others)
			foldOverlay(s)
			archiveIncTestJobs(s, twenty)

			Convey("a seal and a checkpoint past the 20 jobs' completions while a tick ships, between its "+
				"history and checkpoint steps, leave a backup holding them complete, before and after the "+
				"next tick", func() {
				rec := recordBackupOps(s)

				var hookErr error

				rec.afterPut = func(name string) {
					if !isPart(name) {
						return
					}

					rec.afterPut = nil
					hookErr = errors.Join(s.foldNow(), s.sealNow(), s.checkpoint())
				}

				So(s.backupTick(), ShouldBeNil)
				So(hookErr, ShouldBeNil)
				So(s.checkpointFrom(), ShouldBeGreaterThan, c1)

				soBackupHoldsOneCheckpoint(t, cfg.dbBkFile)
				So(completeWithCmd(restoredBackup(cfg.dbBkFile), slices.Concat(twenty, before, others)),
					ShouldResemble, jobKeys(slices.Concat(twenty, before, others)))

				resume()
				So(s.backupTick(), ShouldBeNil)

				soBackupHoldsOneCheckpoint(t, cfg.dbBkFile)
				So(backupCheckpoints(cfg.dbBkFile), ShouldResemble, []uint32{s.checkpointFrom()})
				So(completeWithCmd(restoredBackup(cfg.dbBkFile), slices.Concat(twenty, before, others)),
					ShouldResemble, jobKeys(slices.Concat(twenty, before, others)))
			})
		})

	Convey("Given a log store in production deployment with a page-sized backup pace", t, func() {
		withManualBackupTicks()
		pauseLogFolder()

		origBytes, origHook := backupCopySyncBytes, backupPaceHook
		backupCopySyncBytes = int64(os.Getpagesize())
		backupPaceHook = func() { incTestPaces.Add(1) }

		Reset(func() { backupCopySyncBytes, backupPaceHook = origBytes, origHook })

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		archiveIncTestJobs(s, addIncTestJobs(ctx, s, "inc pace", 200))
		foldOverlay(s)

		Convey("a tick paces its copy of the sealed segment once a page, and a second with no seal between "+
			"copies none", func() {
			rec := recordBackupOps(s)

			So(s.backupTick(), ShouldBeNil)

			name := filepath.Base(histSegmentPath("", 1))
			n := rec.putBytes[name]
			So(n, ShouldBeGreaterThan, 2*os.Getpagesize())
			So(rec.paces[name], ShouldBeGreaterThanOrEqualTo, int(n)/os.Getpagesize()-1)

			rec.recorded()
			So(s.backupTick(), ShouldBeNil)
			So(opsNamed(rec.recorded(), "put", func(name string) bool { return !isPart(name) }), ShouldBeEmpty)
		})
	})

	Convey("Given a log store in production deployment whose backup holds a sealed segment, and whose newer "+
		"segment a tick will copy with a page-sized pace while archives wait to be folded", t, func() {
		withManualBackupTicks()
		pauseLogFolder()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		jobs := addIncTestJobs(ctx, s, "inc fold during copy", 200)
		archiveIncTestJobs(s, jobs[:50])
		foldOverlay(s)
		So(s.backupTick(), ShouldBeNil)

		archiveIncTestJobs(s, jobs[50:100])
		foldOverlay(s)
		archiveIncTestJobs(s, jobs[100:150])

		origBytes, origHook := backupCopySyncBytes, backupPaceHook
		backupCopySyncBytes = int64(os.Getpagesize())

		Reset(func() { backupCopySyncBytes, backupPaceHook = origBytes, origHook })

		Convey("a seal and a checkpoint during that copy are not credited to it: the tick records the "+
			"position the backup's segments hold, and after the next tick the backup restores with "+
			"every job held and the 150 archived complete", func() {
			var (
				fired   atomic.Bool
				hookErr error
			)

			// the seal and checkpoint pace their own writes, so call this
			// hook again, which must then do nothing
			backupPaceHook = func() {
				if fired.CompareAndSwap(false, true) {
					hookErr = errors.Join(s.foldNow(), s.sealNow(), s.checkpoint())
				}
			}

			So(s.backupTick(), ShouldBeNil)
			So(hookErr, ShouldBeNil)
			So(s.inc.shippedFolded(), ShouldResemble, backupHistFolded(t, cfg.dbBkFile))
			So(s.inc.shippedFolded(), ShouldNotResemble, s.segs().folded)

			backupPaceHook = origHook

			So(s.backupTick(), ShouldBeNil)

			restored := restoredBackup(cfg.dbBkFile)
			So(heldIn(restored, jobs), ShouldHaveLength, len(jobs))
			So(completeWithCmd(restored, jobs[:150]), ShouldResemble, jobKeys(jobs[:150]))
		})
	})

	Convey("Given a log store in production deployment whose backup holds a segment, and a newer one", t,
		func() {
			withManualBackupTicks()
			pauseLogFolder()

			cfg := incBackupConfig(t, internal.Production)
			s := openIncBackupStore(ctx, cfg)

			jobs := addIncTestJobs(ctx, s, "inc history copy fails", 100)
			archiveIncTestJobs(s, jobs[:50])
			foldOverlay(s)
			So(s.backupTick(), ShouldBeNil)

			first := filepath.Join(cfg.dbBkFile, filepath.Base(histSegmentPath("", 1)))
			before := sha256Of(first)

			archiveIncTestJobs(s, jobs[50:])
			foldOverlay(s)

			Convey("a tick whose copy of the newer one fails part-way, as a full disk fails it, fails and "+
				"leaves the backup with its earlier segment and no part of the newer, with no .tmp beside it, "+
				"and the next tick ships it whole", func() {
				second := filepath.Base(histSegmentPath("", 2))
				rec := recordBackupOps(s)
				rec.failPartWay = second

				err := s.backupTick()
				So(err, ShouldNotBeNil)
				So(err.Error(), ShouldContainSubstring, errIncTestNoSpace.Error())
				So(sha256Of(first), ShouldEqual, before)
				So(filepath.Join(cfg.dbBkFile, second), shouldNotExist)
				So(filepath.Join(cfg.dbBkFile, second)+storeTmpExt, shouldNotExist)

				rec.failPartWay = ""

				So(s.backupTick(), ShouldBeNil)
				So(sha256Of(filepath.Join(cfg.dbBkFile, second)), ShouldEqual,
					sha256Of(histSegmentPath(s.dir, 2)))
				So(completeWithCmd(restoredBackup(cfg.dbBkFile), jobs), ShouldResemble, jobKeys(jobs))
			})
		})

	Convey("Given a log store in production deployment with a checkpoint no tick has shipped", t, func() {
		withManualBackupTicks()
		pauseLogFolder()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		addIncTestJobs(ctx, s, "inc held", 10)
		So(s.backupTick(), ShouldBeNil)

		archiveIncTestJobs(s, addIncTestJobs(ctx, s, "inc held archived", 10))
		So(s.checkpoint(), ShouldBeNil)
		foldOverlay(s)

		held := s.checkpointFrom()

		Convey("a checkpoint made while the next tick ships, which would delete it, leaves it for the tick to "+
			"ship", func() {
			rec := recordBackupOps(s)

			var hookErr error

			rec.afterPut = func(name string) {
				if filepath.Ext(name) != histFileExt {
					return
				}

				rec.afterPut = nil
				hookErr = errors.Join(s.foldNow(), s.checkpoint())
			}

			So(s.backupTick(), ShouldBeNil)
			So(hookErr, ShouldBeNil)
			So(s.checkpointFrom(), ShouldBeGreaterThan, held)
			So(backupCheckpoints(cfg.dbBkFile), ShouldResemble, []uint32{held})
			So(checkpointPath(s.dir, held), shouldNotExist)
		})
	})

	Convey("Given a log store in production deployment and a checkpoint sealing wal file w before a tick "+
		"shipped its last 10 adds", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		addIncTestJobs(ctx, s, "inc sealed early", 10)
		So(s.backupTick(), ShouldBeNil)

		w, _ := s.w.Durable()
		ten := addIncTestJobs(ctx, s, "inc sealed", 10)
		So(s.checkpoint(), ShouldBeNil)
		So(s.checkpointFrom(), ShouldBeGreaterThan, w)

		Convey("w is kept until the next tick, which deletes it, and restoring the backup yields the 10 live",
			func() {
				So(wal.SegmentPath(s.dir, w), shouldExist)

				So(s.backupTick(), ShouldBeNil)
				So(wal.SegmentPath(s.dir, w), shouldNotExist)
				So(liveIn(restoredBackup(cfg.dbBkFile), ten), ShouldResemble, jobKeys(ten))
			})
	})

	Convey("Given a log store in production deployment closed as a crash would leave it, after a checkpoint "+
		"sealed wal file w before a tick shipped its last 10 adds", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		addIncTestJobs(ctx, s, "inc sealed early", 10)
		So(s.backupTick(), ShouldBeNil)

		w, _ := s.w.Durable()
		ten := addIncTestJobs(ctx, s, "inc sealed", 10)
		So(s.checkpoint(), ShouldBeNil)
		So(s.checkpointFrom(), ShouldBeGreaterThan, w)

		closeAsCrashed(ctx, s)

		Convey("w is still there once it reopens, until its first tick deletes it, and restoring the backup "+
			"yields the 10 live", func() {
			reopened := openIncBackupStore(ctx, cfg)
			So(wal.SegmentPath(cfg.dbFile, w), shouldExist)

			So(reopened.backupTick(), ShouldBeNil)
			So(wal.SegmentPath(cfg.dbFile, w), shouldNotExist)
			So(liveIn(restoredBackup(cfg.dbBkFile), ten), ShouldResemble, jobKeys(ten))
		})
	})

	Convey("Given a log store in production deployment whose tick shipped a new checkpoint and crashed before "+
		"deleting anything", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		first := addIncTestJobs(ctx, s, "inc need", 100)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)

		archiveIncTestJobs(s, first)
		durFile, _ := s.w.Durable()
		addUntilFoldedPast(ctx, s, durFile)
		So(s.checkpoint(), ShouldBeNil)

		ckpt := filepath.Base(checkpointPath("", s.checkpointFrom()))
		rec := recordBackupOps(s)
		rec.afterPut = func(name string) {
			if name == ckpt {
				rec.failFromNextOp()
			}
		}

		So(s.backupTick(), ShouldWrap, errIncTestCrash)
		So(backupCheckpoints(cfg.dbBkFile), ShouldContain, s.checkpointFrom())
		So(s.close(ctx), ShouldBeNil)

		Convey("its first tick after it reopens deletes the local wal files below the backup's checkpoint's "+
			"walFrom, whose backlog holds what the backup's history has yet to fold, so at least those below "+
			"the lesser of that walFrom and its history's folded position's file", func() {
			reopened := openIncBackupStore(ctx, cfg)

			files, errw := walFileNumbers(cfg.dbFile)
			So(errw, ShouldBeNil)
			So(files[0], ShouldBeLessThan, slices.Max(backupCheckpoints(cfg.dbBkFile)))

			So(reopened.backupTick(), ShouldBeNil)

			need := min(slices.Max(backupCheckpoints(cfg.dbBkFile)), backupHistFolded(t, cfg.dbBkFile).file)
			So(need, ShouldBeGreaterThan, files[0])

			files, errw = walFileNumbers(cfg.dbFile)
			So(errw, ShouldBeNil)
			So(files[0], ShouldBeGreaterThanOrEqualTo, need)
		})
	})
}

// withManualBackupTicks makes periodic ticks an hour apart until the Convey
// block ends, so that a test makes every tick itself.
func withManualBackupTicks() {
	old := logBackupEvery.Load()
	logBackupEvery.Store(int64(time.Hour))

	Reset(func() { logBackupEvery.Store(old) })
}

// incBackupConfig returns the config of a log store at "queue.db" in a new
// temporary directory of deployment, its backup at "db_bk" beside it.
func incBackupConfig(t *testing.T, deployment string) storeConfig {
	t.Helper()

	dir := t.TempDir()

	return storeConfig{
		dbFile:     filepath.Join(dir, "queue.db"),
		dbBkFile:   filepath.Join(dir, incTestBackupName),
		deployment: deployment,
	}
}

// openIncBackupStore opens the log store cfg names, under its lock, closed
// when the Convey block ends.
func openIncBackupStore(ctx context.Context, cfg storeConfig) *logStore {
	s, err := openLogStoreLocked(ctx, cfg)
	So(err, ShouldBeNil)

	Reset(func() { So(s.close(ctx), ShouldBeNil) })

	return s
}

// addIncTestJobs adds n jobs named for prefix to s and returns them.
func addIncTestJobs(ctx context.Context, s *logStore, prefix string, n int) []*Job {
	jobs := testLogJobs(prefix, incTestRepGroup, n)

	_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
	So(err, ShouldBeNil)

	return jobs
}

// walFileSizes returns the size of each wal file in dir, by number.
func walFileSizes(dir string) map[uint32]int64 {
	files, err := walFileNumbers(dir)
	So(err, ShouldBeNil)

	sizes := make(map[uint32]int64, len(files))

	for _, n := range files {
		info, errs := os.Stat(wal.SegmentPath(dir, n))
		So(errs, ShouldBeNil)

		sizes[n] = info.Size()
	}

	return sizes
}

// archiveIncTestJobs archives each of jobs in s.
func archiveIncTestJobs(s *logStore, jobs []*Job) {
	errs := make([]error, 0, len(jobs))

	for _, job := range jobs {
		errs = append(errs, archiveBackupTestJob(s, job))
	}

	So(errors.Join(errs...), ShouldBeNil)
}

// opsNamed returns the ops of kind ("put" or "remove") on names matching
// keep.
func opsNamed(ops []string, kind string, keep func(name string) bool) []string {
	var out []string

	for _, op := range ops {
		if name, ok := strings.CutPrefix(op, kind+" "); ok && keep(name) {
			out = append(out, name)
		}
	}

	return out
}

// isPart reports whether name is a wal part's.
func isPart(name string) bool {
	_, _, ok := parseBackupPart(name)

	return ok
}

// backupCheckpoints returns the numbers of the checkpoints in the backup
// directory dir.
func backupCheckpoints(dir string) []uint32 {
	var ckpts []uint32

	for _, name := range backupNames(dir) {
		if n, ok := checkpointNumber(name); ok {
			ckpts = append(ckpts, n)
		}
	}

	return ckpts
}

// backupNames returns the names of the files in the backup directory dir.
func backupNames(dir string) []string {
	entries, err := os.ReadDir(dir)
	So(err, ShouldBeNil)

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	return names
}

// restoredBackup restores the backup at path into a store in a new temporary
// directory, as E2 restores a missing db file from it, closed when the Convey
// block ends.
func restoredBackup(path string) *logStore {
	inspector, closeFiles, err := openLogBackupFileInspector(path)
	So(err, ShouldBeNil)

	Reset(func() { So(closeFiles(), ShouldBeNil) })

	restored, ok := inspector.(*logStore)
	So(ok, ShouldBeTrue)

	return restored
}

// completeWithCmd returns the keys of those of jobs s holds complete with the
// Cmd they were added with.
func completeWithCmd(s *logStore, jobs []*Job) []string {
	var keys []string

	for _, job := range jobs {
		complete, found, err := s.completeJob(job.Key())
		So(err, ShouldBeNil)

		if found && complete.State == JobStateComplete && complete.Cmd == job.Cmd {
			keys = append(keys, job.Key())
		}
	}

	return keys
}

// retargetBackup makes s's next tick back up to target as a new store's first
// tick would, reading what it holds afresh.
func retargetBackup(s *logStore, target backupTarget) {
	s.inc.tickMu.Lock()
	defer s.inc.tickMu.Unlock()

	s.inc.target = target
	s.inc.prepared = false
}

// heldIn returns the keys, sorted, of those of jobs live or complete in s.
func heldIn(s *logStore, jobs []*Job) []string {
	keys := slices.Concat(liveIn(s, jobs), completeWithCmd(s, jobs))
	slices.Sort(keys)

	return slices.Compact(keys)
}

// liveIn returns the keys of those of jobs live in s.
func liveIn(s *logStore, jobs []*Job) []string {
	var keys []string

	for _, job := range jobs {
		live, err := s.checkIfLive(job.Key())
		So(err, ShouldBeNil)

		if live {
			keys = append(keys, job.Key())
		}
	}

	return keys
}

// heldPrefix returns how many of jobs, from the first, s holds live or
// complete before the first it holds neither.
func heldPrefix(s *logStore, jobs []*Job) int {
	for i, job := range jobs {
		if len(heldIn(s, []*Job{job})) == 0 {
			return i
		}
	}

	return len(jobs)
}

// backupParts returns the parts of wal file n in the backup directory dir,
// sorted by offset.
func backupParts(dir string, n uint32) []backupPart {
	var parts []backupPart

	for _, name := range backupNames(dir) {
		file, off, ok := parseBackupPart(name)
		if !ok || file != n {
			continue
		}

		info, err := os.Stat(filepath.Join(dir, name))
		So(err, ShouldBeNil)

		parts = append(parts, backupPart{name: name, off: off, size: info.Size()})
	}

	return sortedParts(parts)
}

// partFilesIn returns the names of the wal parts in dir that are not whole
// wal files.
func partFilesIn(dir string) []string {
	var parts []string

	for _, name := range backupNames(dir) {
		if isPart(name) && !strings.HasSuffix(name, wal.SegmentExt) {
			parts = append(parts, name)
		}
	}

	return parts
}

// soLinkKept asserts that link is still a symbolic link to target, a
// directory whose precious.txt still holds "precious", so that nothing
// removed, replaced or wrote through the link.
func soLinkKept(link, target string) {
	got, err := os.Readlink(link)
	So(err, ShouldBeNil)
	So(got, ShouldEqual, target)

	data, err := os.ReadFile(filepath.Join(target, "precious.txt"))
	So(err, ShouldBeNil)
	So(string(data), ShouldEqual, "precious")

	entries, err := os.ReadDir(target)
	So(err, ShouldBeNil)
	So(entries, ShouldHaveLength, 1)
}

// jobWALFiles returns the wal files holding the spec records of jobs live in
// s.
func jobWALFiles(s *logStore, jobs []*Job) []uint32 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	files := make(map[uint32]bool)

	for _, job := range jobs {
		k, err := parseLogKey(job.Key())
		So(err, ShouldBeNil)

		if e := s.state.live[k]; e != nil && e.spec.File&checkpointRefFlag == 0 {
			files[e.spec.File] = true
		}
	}

	return slices.Sorted(maps.Keys(files))
}

// backupHistFolded returns the folded position of the history the backup
// directory dir holds: its last sealed segment's, else the log's start.
func backupHistFolded(t *testing.T, dir string) historyPos {
	t.Helper()

	numbers, err := histSegmentNumbers(dir)
	So(err, ShouldBeNil)

	if len(numbers) == 0 {
		return historyPos{}
	}

	footer, _, _, err := readHistFooter(dir, numbers[len(numbers)-1])
	So(err, ShouldBeNil)

	return footer.folded
}

// soBackupHoldsOneCheckpoint asserts that the backup directory dir holds one
// checkpoint, whose histFrom is at or below its history's folded position.
func soBackupHoldsOneCheckpoint(t *testing.T, dir string) {
	t.Helper()

	ckpts := backupCheckpoints(dir)
	So(ckpts, ShouldHaveLength, 1)
	So(checkpointHistFrom(dir, ckpts[0]).after(backupHistFolded(t, dir)), ShouldBeFalse)
}

// checkpointHistFrom returns the histFrom of checkpoint n in dir.
func checkpointHistFrom(dir string, n uint32) historyPos {
	header, _, f, err := openCheckpoint(dir, n)
	So(err, ShouldBeNil)
	So(f.Close(), ShouldBeNil)

	return header.histFrom
}

func TestLogStoreIncrementalBackupOfConverted(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a store converted from bbolt in production deployment and a bbolt file at db_bk", t, func() {
		withManualBackupTicks()

		boltFile, snapshot := boltRestoreBackup(t)

		logPath, logCtx := managerLogContext(t, ctx)
		cfg := incBackupConfig(t, internal.Production)
		copyTestFile(boltFile, cfg.dbFile)
		copyTestFile(boltFile, cfg.dbBkFile)

		boltSum := sha256Of(cfg.dbBkFile)
		pre := cfg.dbBkFile + storeBoltPreInfix + convertVersion()

		s := openIncBackupStore(logCtx, cfg)
		So(s.upgradedOnOpen(), ShouldBeTrue)

		Convey("its checkpoint's histFrom is at convertWalFrom's start, and the first tick moves the bbolt "+
			"file aside and makes db_bk a directory that opens as the store", func() {
			So(checkpointHistFrom(s.dir, convertWalFrom), ShouldResemble, historyPos{file: convertWalFrom})

			So(s.backupTick(), ShouldBeNil)

			So(sha256Of(pre), ShouldEqual, boltSum)

			info, err := os.Stat(cfg.dbBkFile)
			So(err, ShouldBeNil)
			So(info.IsDir(), ShouldBeTrue)
			So(backupCheckpoints(cfg.dbBkFile), ShouldResemble, []uint32{convertWalFrom})
			So(snapshotOf(restoredBackup(cfg.dbBkFile)), ShouldResemble, snapshot)
		})

		Convey("with db_bk.bolt-pre-dev already there, 2 ticks within a minute ship nothing, change neither "+
			"file, and log one error naming it", func() {
			So(os.WriteFile(pre, []byte("an earlier conversion's"), dbFilePermission), ShouldBeNil)
			preSum := sha256Of(pre)

			s.periodicBackupTick()
			s.periodicBackupTick()

			So(sha256Of(cfg.dbBkFile), ShouldEqual, boltSum)
			So(sha256Of(pre), ShouldEqual, preSum)

			lines := logLinesContaining(readLogFile(t, logPath), backupFailedLogMsg)
			So(lines, ShouldHaveLength, 1)
			So(lines[0], ShouldContainSubstring, "lvl=eror")
			So(lines[0], ShouldContainSubstring, pre)
			So(lines[0], ShouldContainSubstring, errBoltPreExists.Error())

			Convey("and a close within that minute logs its final tick's failure too", func() {
				So(s.close(logCtx), ShouldBeNil)

				lines = logLinesContaining(readLogFile(t, logPath), backupFailedLogMsg)
				So(lines, ShouldHaveLength, 2)
				So(lines[1], ShouldContainSubstring, errBoltPreExists.Error())
			})

			Convey("and a third tick more than a minute after the logged failure logs it again", func() {
				s.inc.logMu.Lock()
				s.inc.errTime = s.inc.errTime.Add(-backupFailedLogEvery - time.Second)
				s.inc.logMu.Unlock()

				s.periodicBackupTick()

				lines = logLinesContaining(readLogFile(t, logPath), backupFailedLogMsg)
				So(lines, ShouldHaveLength, 2)
				So(lines[1], ShouldContainSubstring, "lvl=eror")
				So(lines[1], ShouldContainSubstring, errBoltPreExists.Error())
			})
		})
	})

	Convey("Given a log store in production deployment and a regular file that is not bbolt at a local db_bk",
		t, func() {
			withManualBackupTicks()

			const notBolt = "not a bbolt file"

			cfg := incBackupConfig(t, internal.Production)
			s := openIncBackupStore(ctx, cfg)
			So(os.WriteFile(cfg.dbBkFile, []byte(notBolt), dbFilePermission), ShouldBeNil)
			addIncTestJobs(ctx, s, "inc not bolt", 5)

			Convey("a tick fails wrapping errNotABackup, leaves the file in place and ships nothing", func() {
				So(s.backupTick(), ShouldWrap, errNotABackup)
				So(cfg.dbBkFile+storeBoltPreInfix+convertVersion(), shouldNotExist)

				got, err := os.ReadFile(cfg.dbBkFile)
				So(err, ShouldBeNil)
				So(string(got), ShouldEqual, notBolt)
			})
		})

	Convey("Given a log store in production deployment whose local db_bk is configured through a symbolic "+
		"link and a \"..\", so it reaches a path other than its text", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		other := t.TempDir()
		So(os.Mkdir(filepath.Join(other, "sub"), logStoreDirPerm), ShouldBeNil)

		link := filepath.Join(filepath.Dir(cfg.dbFile), "link")
		So(os.Symlink(filepath.Join(other, "sub"), link), ShouldBeNil)

		cfg.dbBkFile = link + "/../" + incTestBackupName
		reached := filepath.Join(other, incTestBackupName)

		soNamesConfigured := func(err error) {
			So(err.Error(), ShouldContainSubstring, cfg.dbBkFile)
			So(err.Error(), ShouldNotContainSubstring, reached)
		}

		s := openIncBackupStore(ctx, cfg)
		addIncTestJobs(ctx, s, "inc reached", 5)

		Convey("a tick finding a regular file that is not bbolt there fails naming the backup as configured",
			func() {
				So(os.WriteFile(reached, []byte("not a bbolt file"), dbFilePermission), ShouldBeNil)

				err := s.backupTick()
				So(err, ShouldWrap, errNotABackup)
				soNamesConfigured(err)
			})

		Convey("a tick finding a named pipe there fails naming the backup as configured", func() {
			So(syscall.Mkfifo(reached, dbFilePermission), ShouldBeNil)

			err := s.backupTick()
			So(err, ShouldWrap, errNotABackup)
			soNamesConfigured(err)
		})
	})

	Convey("Given a log store in production deployment and an object that is not bbolt at an S3 db_bk", t,
		func() {
			withManualBackupTicks()

			fake := withFakeS3Objects()

			cfg := incBackupConfig(t, internal.Production)
			cfg.dbBkFile = storeWipeS3Backup
			s := openIncBackupStore(ctx, cfg)

			// put after the open, whose restore (E2) would refuse it first
			fake.putData(storeWipeS3ProdKey, []byte("not a bbolt file"))
			addIncTestJobs(ctx, s, "inc s3 not bolt", 5)

			Convey("a tick fails wrapping errNotABackup, naming the object, leaves it in place, ships "+
				"nothing and downloads none of it", func() {
				err := s.backupTick()
				So(err, ShouldWrap, errNotABackup)
				So(err.Error(), ShouldContainSubstring, "s3 backup file "+storeWipeS3ProdKey+" is not a bbolt file")
				So(fake.keys(), ShouldResemble, []string{storeWipeS3ProdKey})
				So(fake.downloaded(), ShouldBeEmpty)
			})

			Convey("a tick that fails to read it fails with that error, and the next, reading it, refuses it",
				func() {
					fake.failDownloading(errStoreWipeUnreachable, storeWipeS3ProdKey)

					So(s.backupTick(), ShouldWrap, errStoreWipeUnreachable)

					fake.failDownloading(nil, storeWipeS3ProdKey)

					So(s.backupTick(), ShouldWrap, errNotABackup)
				})
		})

	Convey("Given a log store in production deployment and a 32MiB object that is neither bbolt nor a tar "+
		"at an S3 db_bk", t, func() {
		withManualBackupTicks()

		fake := withFakeS3Objects()

		cfg := incBackupConfig(t, internal.Production)
		cfg.dbBkFile = storeWipeS3Backup
		s := openIncBackupStore(ctx, cfg)

		const bigSize = 32 << 20

		fake.putData(storeWipeS3ProdKey, make([]byte, bigSize))
		addIncTestJobs(ctx, s, "inc s3 big not bolt", 5)

		getsBefore, _ := fake.getsOf()

		Convey("each tick fails wrapping errNotABackup with the same message, reading a few KiB of it, "+
			"downloading none of it, and only the first opens any GET of it", func() {
			first := s.backupTick()
			So(first, ShouldWrap, errNotABackup)

			firstGets, _ := fake.getsOf()
			So(firstGets-getsBefore, ShouldBeGreaterThan, 1)

			for range 2 {
				err := s.backupTick()
				So(err, ShouldWrap, errNotABackup)
				So(err.Error(), ShouldEqual, first.Error())
			}

			gets, closed := fake.getsOf()
			So(gets, ShouldEqual, firstGets)
			So(closed, ShouldEqual, gets)
			So(fake.keys(), ShouldResemble, []string{storeWipeS3ProdKey})
			So(fake.downloaded(), ShouldBeEmpty)
			So(fake.servedOf(storeWipeS3ProdKey), ShouldBeLessThanOrEqualTo, 2*boltMinPageSize)

			Convey("and once the object is replaced by another of its size, the next tick reads it again",
				func() {
					fake.putData(storeWipeS3ProdKey, bytes.Repeat([]byte("x"), bigSize))

					So(s.backupTick(), ShouldWrap, errNotABackup)

					again, _ := fake.getsOf()
					So(again-gets, ShouldEqual, firstGets-getsBefore)
				})

			Convey("and once it is replaced by another of its size and content, listed without an MD5, the "+
				"next tick reads it again", func() {
				fake.dropETags()
				So(s.backupTick(), ShouldWrap, errNotABackup)

				listed, _ := fake.getsOf()
				So(listed-gets, ShouldEqual, firstGets-getsBefore)

				fake.putData(storeWipeS3ProdKey, make([]byte, bigSize))

				So(s.backupTick(), ShouldWrap, errNotABackup)

				again, _ := fake.getsOf()
				So(again-listed, ShouldEqual, firstGets-getsBefore)
			})

			Convey("and once it is replaced by a bbolt object, the next tick moves that aside and ships the "+
				"store", func() {
				boltFile, _ := boltRestoreBackup(t)
				putFileObject(fake, boltFile, storeWipeS3ProdKey)

				So(s.backupTick(), ShouldBeNil)

				keys := fake.keys()
				So(keys, ShouldContain, storeWipeS3ProdKey+storeBoltPreInfix+convertVersion())
				So(keys, ShouldNotContain, storeWipeS3ProdKey)
			})
		})
	})

	Convey("Given a log store in production deployment and its self-contained backup at a local db_bk", t,
		func() {
			withManualBackupTicks()

			cfg := incBackupConfig(t, internal.Production)
			s := openIncBackupStore(ctx, cfg)
			addIncTestJobs(ctx, s, "inc tar", 5)

			var tarball bytes.Buffer
			So(s.backup(&tarball), ShouldBeNil)
			So(os.WriteFile(cfg.dbBkFile, tarball.Bytes(), dbFilePermission), ShouldBeNil)

			Convey("each tick fails naming it a self-contained backup to move aside, leaving it in place and "+
				"shipping nothing", func() {
				for range 2 {
					soSelfContainedRefused(s.backupTick(), "backup file "+cfg.dbBkFile)
				}

				So(cfg.dbBkFile+storeBoltPreInfix+convertVersion(), shouldNotExist)

				got, err := os.ReadFile(cfg.dbBkFile)
				So(err, ShouldBeNil)
				So(got, ShouldResemble, tarball.Bytes())
			})
		})

	Convey("Given a log store in production deployment and its self-contained backup at an S3 db_bk", t,
		func() {
			withManualBackupTicks()

			fake := withFakeS3Objects()

			cfg := incBackupConfig(t, internal.Production)
			cfg.dbBkFile = storeWipeS3Backup
			s := openIncBackupStore(ctx, cfg)
			addIncTestJobs(ctx, s, "inc s3 tar", 5)

			var tarball bytes.Buffer
			So(s.backup(&tarball), ShouldBeNil)
			fake.putData(storeWipeS3ProdKey, tarball.Bytes())

			Convey("each tick fails naming it a self-contained backup to move aside, leaving it in place, "+
				"shipping nothing, downloading none of it and reading it on the first tick only", func() {
				getsBefore, _ := fake.getsOf()

				for range 3 {
					soSelfContainedRefused(s.backupTick(), "s3 backup file "+storeWipeS3ProdKey)
				}

				gets, _ := fake.getsOf()
				So(gets-getsBefore, ShouldEqual, 1)
				So(fake.keys(), ShouldResemble, []string{storeWipeS3ProdKey})
				So(fake.downloaded(), ShouldBeEmpty)
				So(tarball.Len(), ShouldBeGreaterThan, boltMinPageSize)
				So(fake.servedOf(storeWipeS3ProdKey), ShouldEqual, boltMinPageSize)
			})
		})

	Convey("Given a store converted from bbolt in production deployment and no backup", t, func() {
		withManualBackupTicks()

		boltFile, snapshot := boltRestoreBackup(t)

		cfg := incBackupConfig(t, internal.Production)
		copyTestFile(boltFile, cfg.dbFile)

		s := openIncBackupStore(ctx, cfg)
		So(s.upgradedOnOpen(), ShouldBeTrue)

		Convey("a crash at any point in its first tick leaves a backup that either fails to restore or "+
			"restores to the store", func() {
			crashes := 0
			base := t.TempDir()

			for k := range incTestCrashPoints {
				dir := filepath.Join(base, fmt.Sprintf("crash%d", k))
				retargetBackup(s, newRecordingTarget(dirTarget{path: dir}, k))

				err := s.backupTick()
				if err == nil {
					break
				}

				So(err, ShouldWrap, errIncTestCrash)

				crashes++

				inspector, closeFiles, err := openLogBackupFileInspector(dir)
				if err != nil {
					continue
				}

				restored, ok := inspector.(*logStore)
				So(ok, ShouldBeTrue)

				got := snapshotOf(restored)

				So(closeFiles(), ShouldBeNil)
				So(got, ShouldResemble, snapshot)
			}

			So(crashes, ShouldBeGreaterThan, 3)
			So(crashes, ShouldBeLessThan, incTestCrashPoints)
			So(snapshotOf(restoredBackup(filepath.Join(base, fmt.Sprintf("crash%d", crashes)))),
				ShouldResemble, snapshot)
		})
	})

	Convey("Given a store converted from bbolt in production deployment and a bbolt object at an S3 db_bk", t,
		func() {
			withManualBackupTicks()

			fake := withFakeS3Objects()
			boltFile, snapshot := boltRestoreBackup(t)

			cfg := incBackupConfig(t, internal.Production)
			cfg.dbBkFile = storeWipeS3Backup
			copyTestFile(boltFile, cfg.dbFile)
			putFileObject(fake, boltFile, storeWipeS3ProdKey)

			s := openIncBackupStore(ctx, cfg)

			Convey("the first tick copies the object to db_bk.bolt-pre-dev and ships the store under db_bk/",
				func() {
					So(s.backupTick(), ShouldBeNil)

					preKey := storeWipeS3ProdKey + storeBoltPreInfix + convertVersion()
					keys := fake.keys()
					So(keys, ShouldContain, preKey)
					So(keys, ShouldNotContain, storeWipeS3ProdKey)

					preFile := filepath.Join(t.TempDir(), "pre")
					So(fake.DownloadFile(preKey, preFile), ShouldBeNil)
					So(sha256Of(preFile), ShouldEqual, sha256Of(boltFile))

					target, err := backupTargetAt(storeWipeS3Backup, internal.Production)
					So(err, ShouldBeNil)

					dir := filepath.Join(t.TempDir(), "restored")
					So(restoreLogStore(ctx, storeConfig{dbFile: dir, configuredDBFile: dir}, target), ShouldBeNil)

					restored := openLogStoreIn(ctx, dir)

					Reset(func() { So(restored.close(ctx), ShouldBeNil) })

					So(snapshotOf(restored), ShouldResemble, snapshot)
				})

			preKey := storeWipeS3ProdKey + storeBoltPreInfix + convertVersion()

			Convey("with its first meta page's magic damaged, as bbolt then opens it from its second, the "+
				"first tick still copies it to db_bk.bolt-pre-dev and ships the store under db_bk/", func() {
				data, err := os.ReadFile(boltFile)
				So(err, ShouldBeNil)

				data[boltMetaMagicOffset] ^= 0xff
				fake.putData(storeWipeS3ProdKey, data)

				So(s.backupTick(), ShouldBeNil)

				keys := fake.keys()
				So(keys, ShouldContain, preKey)
				So(keys, ShouldNotContain, storeWipeS3ProdKey)
				So(keys, ShouldContain, storeWipeS3ProdKey+"/"+storeVersionFile)

				preFile := filepath.Join(t.TempDir(), "pre")
				So(fake.DownloadFile(preKey, preFile), ShouldBeNil)

				got, err := os.ReadFile(preFile)
				So(err, ShouldBeNil)
				So(got, ShouldResemble, data)
			})

			Convey("with db_bk.bolt-pre-dev already a copy of it, as a crash between that copy and the delete "+
				"leaves, the first tick finishes the move and ships the store under db_bk/", func() {
				putFileObject(fake, boltFile, preKey)

				So(s.backupTick(), ShouldBeNil)

				keys := fake.keys()
				So(keys, ShouldContain, preKey)
				So(keys, ShouldNotContain, storeWipeS3ProdKey)
				So(keys, ShouldContain, storeWipeS3ProdKey+"/"+storeVersionFile)
			})

			Convey("with a db_bk.bolt-pre-dev of the same size but other bytes already there, the tick fails "+
				"naming it and changes neither object", func() {
				data, err := os.ReadFile(boltFile)
				So(err, ShouldBeNil)

				data[len(data)/2] ^= 0xff
				fake.putData(preKey, data)

				err = s.backupTick()
				So(err, ShouldWrap, errBoltPreExists)
				So(err.Error(), ShouldContainSubstring, preKey)
				So(fake.keys(), ShouldResemble, []string{storeWipeS3ProdKey, preKey})

				first := fake.downloaded()
				So(first, ShouldNotBeEmpty)

				Convey("2 more ticks fail the same way, downloading neither again while neither changes", func() {
					for range 2 {
						errt := s.backupTick()
						So(errt, ShouldWrap, errBoltPreExists)
						So(errt.Error(), ShouldEqual, err.Error())
					}

					So(fake.downloaded(), ShouldResemble, first)
					So(fake.keys(), ShouldResemble, []string{storeWipeS3ProdKey, preKey})

					Convey("and once db_bk.bolt-pre-dev is replaced by a copy of db_bk, the next tick finishes "+
						"the move and ships the store under db_bk/", func() {
						putFileObject(fake, boltFile, preKey)

						So(s.backupTick(), ShouldBeNil)

						keys := fake.keys()
						So(keys, ShouldContain, preKey)
						So(keys, ShouldNotContain, storeWipeS3ProdKey)
						So(keys, ShouldContain, storeWipeS3ProdKey+"/"+storeVersionFile)
					})

					Convey("and once db_bk is replaced by a copy of db_bk.bolt-pre-dev, the next tick finishes "+
						"the move", func() {
						fake.putData(storeWipeS3ProdKey, data)

						So(s.backupTick(), ShouldBeNil)

						keys := fake.keys()
						So(keys, ShouldContain, preKey)
						So(keys, ShouldNotContain, storeWipeS3ProdKey)
					})
				})
			})

			Convey("with a db_bk.bolt-pre-dev of another size already there, as an older wr writing db_bk again "+
				"after a crash between the copy and the delete leaves, the tick fails naming it from the "+
				"listings alone and changes neither object", func() {
				data, err := os.ReadFile(boltFile)
				So(err, ShouldBeNil)

				fake.putData(preKey, append(data, make([]byte, 4096)...))

				err = s.backupTick()
				So(err, ShouldWrap, errBoltPreExists)
				So(err.Error(), ShouldContainSubstring, preKey)
				So(fake.keys(), ShouldResemble, []string{storeWipeS3ProdKey, preKey})
				So(fake.downloaded(), ShouldBeEmpty)
			})

			Convey("with the upload of db_bk.bolt-pre-dev failing, the tick fails with that error and leaves "+
				"the bbolt object at db_bk", func() {
				fake.failUploading(errIncTestNoSpace, preKey)

				So(s.backupTick(), ShouldWrap, errIncTestNoSpace)
				So(fake.keys(), ShouldResemble, []string{storeWipeS3ProdKey})
			})
		})
}

// soSelfContainedRefused asserts that err is a tick's refusal of the
// self-contained backup at the backup location it calls name: it says what the
// file is and to move it aside, not that it is not bbolt.
func soSelfContainedRefused(err error, name string) {
	So(err, ShouldWrap, errBackupSelfContained)
	So(err.Error(), ShouldContainSubstring, name+" ")
	So(err.Error(), ShouldContainSubstring, "move it aside")
	So(err.Error(), ShouldNotContainSubstring, "not a bbolt file")
}

func TestLogStoreIncrementalBackupAfterRecoveryCut(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed log store in production deployment whose last wal file n's parts were shipped", t,
		func() {
			withManualBackupTicks()
			smallWALSegments()

			cfg := incBackupConfig(t, internal.Production)
			s, err := openLogStoreLocked(ctx, cfg)
			So(err, ShouldBeNil)

			jobs := addIncTestJobs(ctx, s, "inc cut", 2000)
			So(s.backupTick(), ShouldBeNil)
			addIncTestJobs(ctx, s, "inc cut more", 5)
			So(s.close(ctx), ShouldBeNil)

			files, err := walFileNumbers(cfg.dbFile)
			So(err, ShouldBeNil)
			So(len(files), ShouldBeGreaterThan, 1)

			n := files[len(files)-1]
			So(backupParts(cfg.dbBkFile, n), ShouldNotBeEmpty)

			reopenAndShip := func() *logStore {
				reopened := openIncBackupStore(ctx, cfg)

				addIncTestJobs(ctx, reopened, "inc cut after", 5)
				So(reopened.backupTick(), ShouldBeNil)

				return reopened
			}

			Convey("with its header damaged and the rest zeroed, so recovery removes it and reuses n, a tick "+
				"makes the backup restore to what the store holds", func() {
				tornWALFile(wal.SegmentPath(cfg.dbFile, n))

				reopened := reopenAndShip()

				So(wal.SegmentPath(cfg.dbFile, n), shouldExist)
				So(tiledEnd(backupParts(cfg.dbBkFile, n)), ShouldEqual, walFileSizes(cfg.dbFile)[n])
				So(snapshotOfRepGroup(restoredBackup(cfg.dbBkFile)), ShouldResemble, snapshotOfRepGroup(reopened))
			})

			Convey("with a record damaged, so recovery truncates it, a tick makes the backup restore to what "+
				"the store holds", func() {
				size := walFileSizes(cfg.dbFile)[n]
				flipByteAt(wal.SegmentPath(cfg.dbFile, n), size/2)

				reopened := reopenAndShip()

				So(walFileSizes(cfg.dbFile)[n], ShouldBeLessThan, size)
				So(snapshotOfRepGroup(restoredBackup(cfg.dbBkFile)), ShouldResemble, snapshotOfRepGroup(reopened))
			})

			Convey("with its header damaged and the rest zeroed, and the run that removes and reuses n ending "+
				"as a crash would before its first tick, the next run's tick makes the backup restore to what the "+
				"store holds", func() {
				tornWALFile(wal.SegmentPath(cfg.dbFile, n))

				crashed, err := openLogStoreLocked(ctx, cfg)
				So(err, ShouldBeNil)

				addIncTestJobs(ctx, crashed, "inc cut crashed", 400)
				closeAsCrashed(ctx, crashed)

				reopened := reopenAndShip()

				So(snapshotOfRepGroup(restoredBackup(cfg.dbBkFile)), ShouldResemble, snapshotOfRepGroup(reopened))
			})

			Convey("with its header damaged and the rest zeroed, and the run that removes and reuses n ending "+
				"as a crash would before its first tick, then a record of the reused n damaged, so the next "+
				"recovery truncates it, the next run's tick makes the backup restore to what the store holds",
				func() {
					tornWALFile(wal.SegmentPath(cfg.dbFile, n))

					crashed, err := openLogStoreLocked(ctx, cfg)
					So(err, ShouldBeNil)

					for i := range 30 {
						addIncTestJobs(ctx, crashed, fmt.Sprintf("inc cut crashed %d", i), 3)
					}

					closeAsCrashed(ctx, crashed)

					size := walFileSizes(cfg.dbFile)[n]
					flipByteAt(wal.SegmentPath(cfg.dbFile, n), size-10)

					reopened := reopenAndShip()

					So(walFileSizes(cfg.dbFile)[n], ShouldBeLessThan, size)
					So(snapshotOfRepGroup(restoredBackup(cfg.dbBkFile)), ShouldResemble,
						snapshotOfRepGroup(reopened))
				})

			Convey("with its header damaged and the rest zeroed, so recovery removes it and reuses n, a later "+
				"tick of the same run that reads the backup afresh, its mark gone, leaves n's parts as they were",
				func() {
					tornWALFile(wal.SegmentPath(cfg.dbFile, n))

					reopened := reopenAndShip()
					addIncTestJobs(ctx, reopened, "inc cut after more", 5)
					So(reopened.backupTick(), ShouldBeNil)

					before := backupParts(cfg.dbBkFile, n)
					So(len(before), ShouldBeGreaterThan, 1)

					So(os.Remove(filepath.Join(cfg.dbBkFile, backupMarkFile)), ShouldBeNil)
					So(reopened.backupTick(), ShouldBeNil)

					So(backupParts(cfg.dbBkFile, n), ShouldResemble, before)
					So(snapshotOfRepGroup(restoredBackup(cfg.dbBkFile)), ShouldResemble,
						snapshotOfRepGroup(reopened))
				})

			Convey("with its header damaged and the rest zeroed, the first tick after deletes backup-cuts, and "+
				"a later run's first tick deletes no part from the backup", func() {
				tornWALFile(wal.SegmentPath(cfg.dbFile, n))

				r2, err := openLogStoreLocked(ctx, cfg)
				So(err, ShouldBeNil)
				So(filepath.Join(cfg.dbFile, recoveryCutsFile), shouldExist)

				addIncTestJobs(ctx, r2, "inc cut r2", 50)
				So(r2.backupTick(), ShouldBeNil)
				So(filepath.Join(cfg.dbFile, recoveryCutsFile), shouldNotExist)
				So(r2.close(ctx), ShouldBeNil)

				r3 := openIncBackupStore(ctx, cfg)
				rec := recordBackupOps(r3)
				So(r3.backupTick(), ShouldBeNil)

				So(opsNamed(rec.recorded(), "remove", isPart), ShouldBeEmpty)
				So(snapshotOfRepGroup(restoredBackup(cfg.dbBkFile)), ShouldResemble, snapshotOfRepGroup(r3))
			})

			Convey("with a record damaged, so recovery truncates it, a first tick that fails syncing the "+
				"backup after deleting the parts past the cut leaves backup-cuts in place", func() {
				size := walFileSizes(cfg.dbFile)[n]
				flipByteAt(wal.SegmentPath(cfg.dbFile, n), size/2)

				reopened := openIncBackupStore(ctx, cfg)
				rec := recordBackupOps(reopened)
				rec.failOn = incTestSyncOp

				So(reopened.backupTick(), ShouldWrap, errIncTestCrash)
				So(filepath.Join(cfg.dbFile, recoveryCutsFile), shouldExist)
			})

			Convey("with its header damaged and the rest zeroed, so recovery removes it and reuses n, a first "+
				"tick whose fsync of the store directory fails after it deleted backup-cuts fails, and the next "+
				"tick of the same run succeeds and makes the backup restore to what the store holds", func() {
				tornWALFile(wal.SegmentPath(cfg.dbFile, n))

				reopened := openIncBackupStore(ctx, cfg)
				addIncTestJobs(ctx, reopened, "inc cut after", 5)

				info, errs := os.Stat(cfg.dbFile)
				So(errs, ShouldBeNil)

				restoreMode := func() { So(os.Chmod(cfg.dbFile, info.Mode().Perm()), ShouldBeNil) }

				Reset(restoreMode)

				// without read permission the directory cannot be opened to
				// fsync it, but files in it can still be removed.
				rec := recordBackupOps(reopened)
				rec.afterSync = func() {
					rec.afterSync = nil

					So(os.Chmod(cfg.dbFile, 0o300), ShouldBeNil)
				}

				So(reopened.backupTick(), ShouldWrap, fs.ErrPermission)
				restoreMode()
				So(filepath.Join(cfg.dbFile, recoveryCutsFile), shouldNotExist)

				So(reopened.backupTick(), ShouldBeNil)
				So(snapshotOfRepGroup(restoredBackup(cfg.dbBkFile)), ShouldResemble, snapshotOfRepGroup(reopened))
			})

			Convey("with a record damaged, and a run without backups that truncates it, then checkpoints past "+
				"it and deletes it, a later run's ticks succeed and make the backup restore to what the store "+
				"holds", func() {
				size := walFileSizes(cfg.dbFile)[n]
				flipByteAt(wal.SegmentPath(cfg.dbFile, n), size*3/4)

				unbacked := cfg
				unbacked.dbBkFile = ""

				r2, err := openLogStoreLocked(ctx, unbacked)
				So(err, ShouldBeNil)
				So(filepath.Join(cfg.dbFile, recoveryCutsFile), shouldExist)

				archiveIncTestJobs(r2, jobs)

				durFile, _ := r2.w.Durable()
				addUntilFoldedPast(ctx, r2, durFile)
				So(r2.checkpoint(), ShouldBeNil)
				So(wal.SegmentPath(cfg.dbFile, n), shouldNotExist)
				So(r2.close(ctx), ShouldBeNil)

				r3 := openIncBackupStore(ctx, cfg)
				So(r3.backupTick(), ShouldBeNil)
				So(r3.backupTick(), ShouldBeNil)
				So(filepath.Join(cfg.dbFile, recoveryCutsFile), shouldNotExist)
				So(snapshotOfRepGroup(restoredBackup(cfg.dbBkFile)), ShouldResemble, snapshotOfRepGroup(r3))
			})
		})

	Convey("Given a closed log store in production deployment whose backup holds the parts of its last wal "+
		"file n, of many records, to its end", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		for i := range 20 {
			addIncTestJobs(ctx, s, fmt.Sprintf("inc cut earlier %d", i), 100)
		}

		So(s.backupTick(), ShouldBeNil)
		addIncTestJobs(ctx, s, "inc cut earlier more", 5)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		files, err := walFileNumbers(cfg.dbFile)
		So(err, ShouldBeNil)

		n := files[len(files)-1]
		size := walFileSizes(cfg.dbFile)[n]
		So(tiledEnd(backupParts(cfg.dbBkFile, n)), ShouldEqual, size)

		Convey("with a record damaged, so recovery truncates n at a, by an open that dies before its first "+
			"tick, then a record before a damaged, so the next recovery truncates n earlier, that run's tick "+
			"succeeds and makes the backup restore to what the store holds", func() {
			flipByteAt(wal.SegmentPath(cfg.dbFile, n), size*3/4)

			died := func() error { return errRecoverRun }
			logWALTruncatedHook.Store(&died)
			Reset(func() { logWALTruncatedHook.Store(nil) })

			_, err = openLogStoreLocked(ctx, cfg)
			So(err, ShouldWrap, errRecoverRun)

			logWALTruncatedHook.Store(nil)

			a := walFileSizes(cfg.dbFile)[n]
			So(a, ShouldBeLessThan, size)
			flipByteAt(wal.SegmentPath(cfg.dbFile, n), a/2)

			reopened := openIncBackupStore(ctx, cfg)
			So(walFileSizes(cfg.dbFile)[n], ShouldBeLessThan, a)

			addIncTestJobs(ctx, reopened, "inc cut earlier after", 5)
			So(reopened.backupTick(), ShouldBeNil)
			So(snapshotOfRepGroup(restoredBackup(cfg.dbBkFile)), ShouldResemble, snapshotOfRepGroup(reopened))
		})
	})

	Convey("Given a closed log store in production deployment whose backup holds its checkpoint and the parts "+
		"of that checkpoint's walFrom file, its last, the first part just its header", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		jobs := addIncTestJobs(ctx, s, "inc torn walFrom crash", 2000)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)
		addIncTestJobs(ctx, s, "inc torn walFrom crash more", 50)
		So(s.backupTick(), ShouldBeNil)
		addIncTestJobs(ctx, s, "inc torn walFrom crash yet more", 50)
		So(s.backupTick(), ShouldBeNil)

		walFrom := s.checkpointFrom()
		So(s.close(ctx), ShouldBeNil)

		files, err := walFileNumbers(cfg.dbFile)
		So(err, ShouldBeNil)
		So(files[len(files)-1], ShouldEqual, walFrom)
		So(backupCheckpoints(cfg.dbBkFile), ShouldResemble, []uint32{walFrom})

		parts := backupParts(cfg.dbBkFile, walFrom)
		So(len(parts), ShouldBeGreaterThan, 2)
		So(parts[1].off, ShouldEqual, wal.FrameHeader+wal.HeaderLen)

		tornWALFile(wal.SegmentPath(cfg.dbFile, walFrom))

		Convey("with that file torn, a crash at any point in the first tick after recovery removes and reuses "+
			"it leaves a backup that restores every job its checkpoint holds live, and the tick that completes "+
			"deletes the old parts after the first before it replaces the first, and leaves only parts of the "+
			"file that tile the reused file", func() {
			crashes := crashAtEachFirstTickOp(ctx, t, cfg, func(reopened *logStore) {
				addIncTestJobs(ctx, reopened, "inc torn walFrom crash after", 5)
			}, func(reopened *logStore, crashCfg storeConfig, ops []string, done bool) {
				So(len(liveIn(restoredBackup(crashCfg.dbBkFile), jobs)), ShouldEqual, len(jobs))

				if !done {
					return
				}

				// a put of the first part before the deletes would leave the
				// reused file's header beside the old file's later parts, the
				// second starting where the header ends: one file of both
				put := slices.Index(ops, "put "+parts[0].name)
				So(put, ShouldBeGreaterThan, 0)

				for _, p := range parts[1:] {
					So(slices.Index(ops, "remove "+p.name), ShouldBeBetween, -1, put)
				}

				So(tiledEnd(backupParts(crashCfg.dbBkFile, walFrom)), ShouldEqual,
					walFileSizes(crashCfg.dbFile)[walFrom])
			})

			So(crashes, ShouldBeGreaterThan, 2)
		})

		Convey("with that file torn, and the run that removes and reuses it adding until it seals it, then "+
			"ending as a crash would before its first tick, a crash at any point in the next run's first tick "+
			"leaves a backup that restores every job its checkpoint holds live", func() {
			crashed, err := openLogStoreLocked(ctx, cfg)
			So(err, ShouldBeNil)

			for i := range 40 {
				addIncTestJobs(ctx, crashed, fmt.Sprintf("inc torn walFrom sealed %d", i), 50)
			}

			closeAsCrashed(ctx, crashed)

			files, err := walFileNumbers(cfg.dbFile)
			So(err, ShouldBeNil)
			So(files[len(files)-1], ShouldBeGreaterThan, walFrom)

			crashes := crashAtEachFirstTickOp(ctx, t, cfg, func(*logStore) {},
				func(_ *logStore, crashCfg storeConfig, _ []string, _ bool) {
					So(len(liveIn(restoredBackup(crashCfg.dbBkFile), jobs)), ShouldEqual, len(jobs))
				})

			So(crashes, ShouldBeGreaterThan, 2)
		})
	})

	Convey("Given a closed log store in production deployment whose backup holds 2000 jobs live and 50 "+
		"complete, its history.bolt folded into the store's last wal file n", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		jobs := addIncTestJobs(ctx, s, "inc torn folded", 2000)
		So(s.checkpoint(), ShouldBeNil)
		archived := addIncTestJobs(ctx, s, "inc torn folded archived", 50)
		archiveIncTestJobs(s, archived)
		So(s.flush(), ShouldBeNil)
		foldOverlay(s)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		files, err := walFileNumbers(cfg.dbFile)
		So(err, ShouldBeNil)

		n := files[len(files)-1]
		folded := backupHistFolded(t, cfg.dbBkFile)
		So(folded.file, ShouldEqual, n)
		So(folded.off, ShouldBeGreaterThan, wal.FrameHeader+wal.HeaderLen)

		Convey("with n torn, a crash at any point in the first tick of a run that archives 30 of the 2000 and "+
			"adds and archives 60 more leaves a backup holding each of the 2000 live or complete, the 50 "+
			"complete, and all or none of the 60", func() {
			tornWALFile(wal.SegmentPath(cfg.dbFile, n))

			var after []*Job

			crashes := crashAtEachFirstTickOp(ctx, t, cfg, func(reopened *logStore) {
				archiveIncTestJobs(reopened, jobs[:30])
				after = addIncTestJobs(ctx, reopened, "inc torn folded after", 60)
				archiveIncTestJobs(reopened, after)
				So(reopened.flush(), ShouldBeNil)
			}, func(_ *logStore, crashCfg storeConfig, _ []string, _ bool) {
				restored := restoredBackup(crashCfg.dbBkFile)

				So(heldIn(restored, jobs), ShouldHaveLength, len(jobs))
				So(completeWithCmd(restored, archived), ShouldResemble, jobKeys(archived))
				So(len(heldIn(restored, after)), ShouldBeIn, []int{0, len(after)})
			})

			So(crashes, ShouldBeGreaterThan, 2)
		})
	})

	Convey("Given a closed log store in production deployment whose backup's history folded into its last wal "+
		"file n, past its checkpoint's walFrom, so that an open makes no checkpoint", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		addArchiveSingly := func(store *logStore, prefix string, k int) []*Job {
			var jobs []*Job

			for i := range k {
				j := addIncTestJobs(ctx, store, fmt.Sprintf("%s%d", prefix, i), 1)
				So(store.flush(), ShouldBeNil)
				archiveIncTestJobs(store, j)
				So(store.flush(), ShouldBeNil)

				jobs = append(jobs, j...)
			}

			return jobs
		}

		base := addIncTestJobs(ctx, s, "inc torn reused base", 20)
		So(s.checkpoint(), ShouldBeNil)
		_, err = s.rotate()
		So(err, ShouldBeNil)
		addArchiveSingly(s, "inc torn reused folded", 4)
		foldOverlay(s)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		files, err := walFileNumbers(cfg.dbFile)
		So(err, ShouldBeNil)

		n := files[len(files)-1]
		folded := backupHistFolded(t, cfg.dbBkFile)
		So(folded.file, ShouldEqual, n)

		Convey("with n torn, a crash at any point of the first tick of a run that reuses n, writing past "+
			"that folded position, leaves a backup restoring a prefix of what the run added, as the tick ships "+
			"only n's header until its history step", func() {
			tornWALFile(wal.SegmentPath(cfg.dbFile, n))

			var after []*Job

			partial := []string{}

			crashes := crashAtEachFirstTickOp(ctx, t, cfg, func(reopened *logStore) {
				after = addArchiveSingly(reopened, "inc torn reused after", 4)

				for i := range 4 {
					after = append(after, addIncTestJobs(ctx, reopened, fmt.Sprintf("inc torn reused added%d", i), 1)...)
					So(reopened.flush(), ShouldBeNil)
				}
			}, func(_ *logStore, crashCfg storeConfig, ops []string, _ bool) {
				restored := restoredBackup(crashCfg.dbBkFile)
				So(heldIn(restored, base), ShouldHaveLength, len(base))

				// the run added and completed after[:4] in order, then added
				// after[4:]: a restore may hold a prefix of them, never a later
				// job without every earlier one
				heldKeys := heldIn(restored, after)
				want := jobKeys(after[:len(heldKeys)])
				slices.Sort(want)

				if !slices.Equal(heldKeys, want) {
					partial = append(partial, fmt.Sprintf("after %d ops %v: held %d of %d, not a prefix", len(ops),
						ops[max(0, len(ops)-3):], len(heldKeys), len(after)))
				}
			})

			So(crashes, ShouldBeGreaterThan, 2)
			So(partial, ShouldBeEmpty)
		})
	})

	Convey("Given a closed log store in production deployment whose backup holds the archives of 40 jobs, "+
		"unfolded, in a part of its last wal file n after one ending at a", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		addIncTestJobs(ctx, s, "inc truncated", 2000)
		So(s.checkpoint(), ShouldBeNil)
		forty := addIncTestJobs(ctx, s, "inc truncated forty", 40)
		So(s.backupTick(), ShouldBeNil)

		files, err := walFileNumbers(cfg.dbFile)
		So(err, ShouldBeNil)

		n := files[len(files)-1]
		a := tiledEnd(backupParts(cfg.dbBkFile, n))

		archiveIncTestJobs(s, forty)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		files, err = walFileNumbers(cfg.dbFile)
		So(err, ShouldBeNil)
		So(files[len(files)-1], ShouldEqual, n)
		So(tiledEnd(backupParts(cfg.dbBkFile, n)), ShouldBeGreaterThan, a)

		Convey("with the record at a damaged, an open that dies once recovery has truncated n there leaves "+
			"backup-cuts holding that cut, and a crash at any point in the next run's first tick leaves a "+
			"backup holding each of the 40 live or complete", func() {
			flipByteAt(wal.SegmentPath(cfg.dbFile, n), a+wal.FrameHeader+1)

			died := func() error { return errRecoverRun }
			logWALTruncatedHook.Store(&died)
			Reset(func() { logWALTruncatedHook.Store(nil) })

			_, err = openLogStoreLocked(ctx, cfg)
			So(err, ShouldWrap, errRecoverRun)

			logWALTruncatedHook.Store(nil)

			So(walFileSizes(cfg.dbFile)[n], ShouldEqual, a)

			cuts, err := os.ReadFile(filepath.Join(cfg.dbFile, recoveryCutsFile))
			So(err, ShouldBeNil)
			So(string(cuts), ShouldEqual, fmt.Sprintf("%0*x %d\n", wal.SegmentDigits, n, a))

			crashes := crashAtEachFirstTickOp(ctx, t, cfg, func(reopened *logStore) {
				more := addIncTestJobs(ctx, reopened, "inc truncated more", 60)
				archiveIncTestJobs(reopened, more)
				So(reopened.flush(), ShouldBeNil)
			}, func(_ *logStore, crashCfg storeConfig, _ []string, _ bool) {
				So(heldIn(restoredBackup(crashCfg.dbBkFile), forty), ShouldHaveLength, len(forty))
			})

			So(crashes, ShouldBeGreaterThan, 2)
		})
	})

	Convey("Given a closed log store in production deployment whose backup holds 2000 jobs in its checkpoint "+
		"and the archives of 100 more in a part of its last wal file n", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		jobs := addIncTestJobs(ctx, s, "inc unbacked", 2000)
		So(s.checkpoint(), ShouldBeNil)
		hundred := addIncTestJobs(ctx, s, "inc unbacked hundred", 100)
		So(s.backupTick(), ShouldBeNil)

		files, err := walFileNumbers(cfg.dbFile)
		So(err, ShouldBeNil)

		n := files[len(files)-1]
		a := tiledEnd(backupParts(cfg.dbBkFile, n))

		archiveIncTestJobs(s, hundred)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		files, err = walFileNumbers(cfg.dbFile)
		So(err, ShouldBeNil)
		So(files[len(files)-1], ShouldEqual, n)
		So(tiledEnd(backupParts(cfg.dbBkFile, n)), ShouldBeGreaterThan, a)

		held := slices.Concat(jobs, hundred)

		runUnbackedPastN := func() {
			unbacked := cfg
			unbacked.dbBkFile = ""

			r2, errr := openLogStoreLocked(ctx, unbacked)
			So(errr, ShouldBeNil)

			durFile, _ := r2.w.Durable()
			addUntilFoldedPast(ctx, r2, durFile)
			So(r2.checkpoint(), ShouldBeNil)
			So(wal.SegmentPath(cfg.dbFile, n), shouldNotExist)
			So(r2.close(ctx), ShouldBeNil)
		}

		Convey("with the record at the start of that part damaged, and a run without backups that truncates "+
			"n there, folds past n, checkpoints and deletes n, a crash at any op of the next run's first tick "+
			"leaves a backup that either refuses to restore, saying to move it aside, or holds every job it "+
			"held, live or complete, and every history entry complete", func() {
			flipByteAt(wal.SegmentPath(cfg.dbFile, n), a+wal.FrameHeader+1)
			runUnbackedPastN()

			crashEachOpHoldsOrRefuses(ctx, t, cfg, held)
		})

		Convey("with a run without backups that folds past n, checkpoints and deletes n and the files before "+
			"it, and its checkpoint's walFrom file then cut inside its header, so the next run cannot ship that "+
			"checkpoint, a crash at any op of that run's first tick, or none, leaves a backup that either "+
			"refuses to restore, saying to move it aside, or holds every job it held", func() {
			runUnbackedPastN()

			ckpts, errc := checkpointNumbers(cfg.dbFile)
			So(errc, ShouldBeNil)
			So(ckpts, ShouldHaveLength, 1)
			So(os.Truncate(wal.SegmentPath(cfg.dbFile, ckpts[0]), int64(wal.LenFlagsLen+1)), ShouldBeNil)

			crashEachOpHoldsOrRefuses(ctx, t, cfg, held)
		})

		Convey("with a run without backups that folds past n, checkpoints and deletes n and the files before "+
			"it, a crash at any op of the next run's first tick leaves a backup that either refuses to "+
			"restore, saying to move it aside, or holds every job it held, live or complete; each run logs at "+
			"warn that it started the backup again, and deletes VERSION durably before shipping anything",
			func() {
				runUnbackedPastN()

				logPath, logCtx := managerLogContext(t, ctx)

				ops := crashEachOpHoldsOrRefuses(logCtx, t, cfg, held)
				So(ops, ShouldNotBeEmpty)
				So(ops[:min(3, len(ops))], ShouldResemble, []string{"remove " + storeVersionFile, incTestSyncOp,
					"put " + filepath.Base(histSegmentPath("", 1))})

				lines := logLinesContaining(readLogFile(t, logPath), backupStartedAgainLogMsg)
				So(lines, ShouldNotBeEmpty)
				So(slices.ContainsFunc(lines, func(l string) bool { return !strings.Contains(l, "lvl=warn") }),
					ShouldBeFalse)
			})

		Convey("with a run without backups that folds past n, checkpoints and deletes n and the files before "+
			"it, and a backup also holding the store's first local wal file whole, which backup-cuts says "+
			"recovery cut short, the next run's first tick deletes VERSION, durably, before it makes the "+
			"backup's copy of that file match the cut", func() {
			runUnbackedPastN()

			files, errw := walFileNumbers(cfg.dbFile)
			So(errw, ShouldBeNil)

			first := files[0]
			local, errr := os.ReadFile(wal.SegmentPath(cfg.dbFile, first))
			So(errr, ShouldBeNil)
			So(os.WriteFile(filepath.Join(cfg.dbBkFile, backupPartName(first, 0)), local, 0o600), ShouldBeNil)
			So(os.WriteFile(filepath.Join(cfg.dbFile, recoveryCutsFile),
				fmt.Appendf(nil, "%0*x %d\n", wal.SegmentDigits, first, len(local)/2), 0o600), ShouldBeNil)

			reopened := openIncBackupStore(ctx, cfg)
			rec := recordBackupOps(reopened)
			So(reopened.backupTick(), ShouldBeNil)

			ops := rec.recorded()
			matched := slices.Index(ops, "put "+backupPartName(first, 0))
			So(matched, ShouldBeGreaterThan, 1)
			So(ops[:2], ShouldResemble, []string{"remove " + storeVersionFile, incTestSyncOp})
			So(snapshotOfRepGroup(restoredBackup(cfg.dbBkFile)), ShouldResemble, snapshotOfRepGroup(reopened))
		})
	})

	Convey("Given a closed log store in production deployment whose backup holds 2050 jobs and the first bytes "+
		"of its last wal file n, and that added more to n, checkpointed past n and crashed before its next "+
		"tick, so n's last bytes were never shipped", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		jobs := addIncTestJobs(ctx, s, "inc unshipped", 2000)
		So(s.checkpoint(), ShouldBeNil)
		fifty := addIncTestJobs(ctx, s, "inc unshipped fifty", 50)
		So(s.backupTick(), ShouldBeNil)

		files, err := walFileNumbers(cfg.dbFile)
		So(err, ShouldBeNil)

		n := files[len(files)-1]
		shipped := tiledEnd(backupParts(cfg.dbBkFile, n))

		addIncTestJobs(ctx, s, "inc unshipped tail", 10)
		So(s.flush(), ShouldBeNil)
		So(s.checkpoint(), ShouldBeNil)
		closeAsCrashed(ctx, s)

		So(walFileSizes(cfg.dbFile)[n], ShouldBeGreaterThan, shipped)

		Convey("a run without backups that only opens and closes, so deletes n, and a crash at any op of the "+
			"next run's first tick, leave a backup that either refuses to restore, saying to move it aside, "+
			"or holds every job it held, live or complete", func() {
			unbacked := cfg
			unbacked.dbBkFile = ""

			r2, errr := openLogStoreLocked(ctx, unbacked)
			So(errr, ShouldBeNil)

			prevFile, prevEnd, whole, errh := r2.walHeader(n + 1)
			So(errh, ShouldBeNil)
			So(r2.close(ctx), ShouldBeNil)

			So(wal.SegmentPath(cfg.dbFile, n), shouldNotExist)
			So(whole, ShouldBeTrue)
			So(prevFile, ShouldEqual, n)
			So(prevEnd, ShouldBeGreaterThan, shipped)

			crashEachOpHoldsOrRefuses(ctx, t, cfg, slices.Concat(jobs, fifty))
		})

		Convey("a run without backups that only opens and closes, so deletes n, then VERSION gone from the "+
			"backup, as a crash just after an earlier start-again removed it leaves, let the next run's first "+
			"tick start the backup again and succeed, leaving a backup that holds every job it held", func() {
			unbacked := cfg
			unbacked.dbBkFile = ""

			r2, errr := openLogStoreLocked(ctx, unbacked)
			So(errr, ShouldBeNil)
			So(r2.close(ctx), ShouldBeNil)

			So(os.Remove(filepath.Join(cfg.dbBkFile, storeVersionFile)), ShouldBeNil)

			r3 := openIncBackupStore(ctx, cfg)
			So(r3.backupTick(), ShouldBeNil)

			So(heldIn(restoredBackup(cfg.dbBkFile), slices.Concat(jobs, fifty)), ShouldHaveLength,
				len(jobs)+len(fifty))
		})
	})

	Convey("Given a closed log store in production deployment whose backup holds 500 jobs", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		jobs := addIncTestJobs(ctx, s, "inc backed only", 500)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		Convey("a crash at any op of a later run's tick, whose local checkpoints delete the wal files the "+
			"backup is done with as it ships them, then a reopen, make a first tick that neither starts the "+
			"backup again nor deletes VERSION, and leaves a backup holding every job", func() {
			logPath, logCtx := managerLogContext(t, ctx)

			crashes, versionRemoved, refused := crashBackedTickWithLocalCheckpoints(ctx, logCtx, t, cfg, jobs)

			So(crashes, ShouldBeGreaterThan, 2)
			So(versionRemoved, ShouldEqual, 0)
			So(refused, ShouldEqual, 0)
			So(logLinesContaining(readLogFile(t, logPath), backupStartedAgainLogMsg), ShouldBeEmpty)
		})
	})

	Convey("Given a closed log store in production deployment whose backup-cuts file is damaged", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		addIncTestJobs(ctx, s, "inc damaged cuts", 5)
		So(s.close(ctx), ShouldBeNil)

		cuts := filepath.Join(cfg.dbFile, recoveryCutsFile)
		So(os.WriteFile(cuts, []byte("not a cut\n"), dbFilePermission), ShouldBeNil)

		Convey("opening it fails with an error naming the file and saying what to do", func() {
			_, err = openLogStoreLocked(ctx, cfg)
			So(err, ShouldNotBeNil)
			So(err.Error(), ShouldContainSubstring, cuts)
			So(err.Error(), ShouldContainSubstring, "move the backup aside")
			So(cuts, shouldExist)
		})
	})

	Convey("Given a closed log store in production deployment whose last wal file is its checkpoint's walFrom, "+
		"shipped", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		addIncTestJobs(ctx, s, "inc torn walFrom", 5)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)

		walFrom := s.checkpointFrom()
		So(s.close(ctx), ShouldBeNil)
		So(backupParts(cfg.dbBkFile, walFrom), ShouldNotBeEmpty)

		Convey("cut inside its header, an open that dies once recovery has removed it, then a reopen, leave "+
			"a tick that makes the backup restore to what the store holds", func() {
			So(os.Truncate(wal.SegmentPath(cfg.dbFile, walFrom), int64(wal.LenFlagsLen+1)), ShouldBeNil)

			died := func() error { return errRecoverRun }
			logTornRemovedHook.Store(&died)
			Reset(func() { logTornRemovedHook.Store(nil) })

			_, err = openLogStoreLocked(ctx, cfg)
			So(err, ShouldWrap, errRecoverRun)

			logTornRemovedHook.Store(nil)

			reopened := openIncBackupStore(ctx, cfg)
			addIncTestJobs(ctx, reopened, "inc torn walFrom after", 5)
			So(reopened.backupTick(), ShouldBeNil)

			So(snapshotOfRepGroup(restoredBackup(cfg.dbBkFile)), ShouldResemble, snapshotOfRepGroup(reopened))
		})
	})

	Convey("Given a backup made by one log store and another store whose recovery cut a wal file that backup "+
		"holds parts of", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		cfgA := incBackupConfig(t, internal.Production)
		a, err := openLogStoreLocked(ctx, cfgA)
		So(err, ShouldBeNil)

		addIncTestJobs(ctx, a, "inc foreign", 300)
		addIncTestJobs(ctx, a, "inc foreign more", 2000)
		So(a.backupTick(), ShouldBeNil)
		So(a.close(ctx), ShouldBeNil)

		cfgB := incBackupConfig(t, internal.Production)
		b, err := openLogStoreLocked(ctx, cfgB)
		So(err, ShouldBeNil)

		addIncTestJobs(ctx, b, "inc foreign other", 100)
		So(b.close(ctx), ShouldBeNil)

		size := walFileSizes(cfgB.dbFile)[1]
		flipByteAt(wal.SegmentPath(cfgB.dbFile, 1), size/2)

		So(os.WriteFile(filepath.Join(cfgA.dbBkFile, "x"+storeTmpExt), []byte("left over"), dbFilePermission),
			ShouldBeNil)

		before := backupSums(cfgA.dbBkFile)

		Convey("the other store's first tick with that backup fails with errBackupAhead and leaves every file "+
			"of it byte-identical", func() {
			cfgB.dbBkFile = cfgA.dbBkFile
			s := openIncBackupStore(ctx, cfgB)

			So(s.backupTick(), ShouldWrap, errBackupAhead)
			So(backupSums(cfgA.dbBkFile), ShouldResemble, before)
		})
	})

	Convey("Given a closed log store in production deployment whose backup holds parts of a wal file it has "+
		"not reached", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)

		first, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		addIncTestJobs(ctx, first, "inc ahead", 5)
		So(first.close(ctx), ShouldBeNil)

		ahead := filepath.Join(cfg.dbBkFile, backupPartName(9, 0))
		So(os.WriteFile(ahead, []byte("another store's"), dbFilePermission), ShouldBeNil)

		names := backupNames(cfg.dbBkFile)
		So(names, ShouldContain, filepath.Base(ahead))

		s := openIncBackupStore(ctx, cfg)

		Convey("a tick after it reopens ships nothing and leaves the backup as it was", func() {
			addIncTestJobs(ctx, s, "inc ahead more", 5)
			So(s.backupTick(), ShouldWrap, errBackupAhead)
			So(backupNames(cfg.dbBkFile), ShouldResemble, names)
		})
	})

	Convey("Given a closed log store in production deployment that made a backup", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)

		first, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		addIncTestJobs(ctx, first, "inc ahead", 5)
		So(first.checkpoint(), ShouldBeNil)

		walFrom := first.checkpointFrom()
		So(first.close(ctx), ShouldBeNil)

		files, err := walFileNumbers(cfg.dbFile)
		So(err, ShouldBeNil)

		soAheadUntouched := func() {
			before := backupSums(cfg.dbBkFile)
			s := openIncBackupStore(ctx, cfg)

			So(s.backupTick(), ShouldWrap, errBackupAhead)
			So(backupSums(cfg.dbBkFile), ShouldResemble, before)
		}

		Convey("a backup also holding a checkpoint after its own makes its next tick fail with errBackupAhead, "+
			"leaving the backup as it was", func() {
			newer := filepath.Join(cfg.dbBkFile, filepath.Base(checkpointPath("", walFrom+1)))
			So(os.WriteFile(newer, []byte("another store's"), dbFilePermission), ShouldBeNil)

			soAheadUntouched()
		})

		Convey("a backup also holding a part of the wal file it will write first after it reopens makes its "+
			"next tick fail with errBackupAhead, leaving the backup as it was", func() {
			next := files[len(files)-1] + 1
			part := filepath.Join(cfg.dbBkFile, backupPartName(next, 0))
			So(os.WriteFile(part, []byte("another store's"), dbFilePermission), ShouldBeNil)

			soAheadUntouched()
		})

		Convey("a backup also holding a history segment after the store's last makes its next tick fail with "+
			"errBackupAhead, leaving the backup as it was", func() {
			segment := filepath.Join(cfg.dbBkFile, filepath.Base(histSegmentPath("", 1)))
			So(os.WriteFile(segment, []byte("another store's"), dbFilePermission), ShouldBeNil)

			soAheadUntouched()
		})
	})
}

// tornWALFile damages the header CRC of the wal file at path and zeroes what
// follows its header, which recovery takes for a header never made durable.
func tornWALFile(path string) {
	data, err := os.ReadFile(path)
	So(err, ShouldBeNil)

	data[wal.LenFlagsLen] ^= 0x01
	clear(data[wal.FrameHeader+wal.HeaderLen:])

	So(os.WriteFile(path, data, dbFilePermission), ShouldBeNil)
}

// tiledEnd returns the end of parts, sorted by offset, if they tile from 0
// with none left over, else -1.
func tiledEnd(parts []backupPart) int64 {
	var end int64

	for _, p := range parts {
		if p.off != end {
			return -1
		}

		end = p.end()
	}

	return end
}

// snapshotOfRepGroup returns the keys and Cmds of the jobs of incTestRepGroup
// live in s, sorted.
func snapshotOfRepGroup(s *logStore) []string {
	live, _, err := s.recoverIncompleteJobs()
	So(err, ShouldBeNil)

	var out []string

	for _, job := range live {
		if job.RepGroup == incTestRepGroup {
			out = append(out, job.Key()+" "+job.Cmd)
		}
	}

	slices.Sort(out)

	return out
}

// flipByteAt flips the bits of the byte at off in the file at path.
func flipByteAt(path string, off int64) {
	data, err := os.ReadFile(path)
	So(err, ShouldBeNil)

	data[off] ^= 0xff

	So(os.WriteFile(path, data, dbFilePermission), ShouldBeNil)
}

// crashEachOpHoldsOrRefuses crashes a first tick of a copy of the closed store
// cfg names at each op in turn (see crashAtEachFirstTickOp), opening each copy
// with ctx, and requires the backup each crash leaves to either refuse to
// restore or hold each of held (see backupHoldsOrRefuses). It requires more
// than two crashes and at least one refusal, and returns the ops of the tick
// that completed.
func crashEachOpHoldsOrRefuses(ctx context.Context, t *testing.T, cfg storeConfig, held []*Job) []string {
	t.Helper()

	refused := 0

	var doneOps []string

	crashes := crashAtEachFirstTickOp(ctx, t, cfg, func(*logStore) {},
		func(_ *logStore, crashCfg storeConfig, ops []string, done bool) {
			if done {
				doneOps = ops
			}

			if backupHoldsOrRefuses(crashCfg.dbBkFile, held) {
				refused++
			}
		})

	So(crashes, ShouldBeGreaterThan, 2)
	So(refused, ShouldBeGreaterThan, 0)

	return doneOps
}

// backupHoldsOrRefuses requires the backup at path to either refuse to
// restore, saying to move it aside, or hold each of held, live or complete,
// with every history entry complete. It reports whether it refused.
func backupHoldsOrRefuses(path string, held []*Job) bool {
	inspector, closeFiles, err := openLogBackupFileInspector(path)
	if err != nil {
		So(err, ShouldWrap, errNotABackup)
		So(err.Error(), ShouldContainSubstring, "move it aside")

		return true
	}

	restored, ok := inspector.(*logStore)
	So(ok, ShouldBeTrue)

	heldKeys := heldIn(restored, held)
	complete, errc := restored.retrieveCompleteJobsByRepGroup(incTestRepGroup)

	So(closeFiles(), ShouldBeNil)
	So(heldKeys, ShouldHaveLength, len(held))
	So(errc, ShouldBeNil)
	So(slices.ContainsFunc(complete, func(j *Job) bool { return j.State != JobStateComplete }), ShouldBeFalse)

	return false
}

// backupSums returns the sha256 of each file in the backup directory dir, by
// name.
func backupSums(dir string) map[string]string {
	sums := make(map[string]string)

	for _, name := range backupNames(dir) {
		sums[name] = sha256Of(filepath.Join(dir, name))
	}

	return sums
}

func TestLogStoreIncrementalBackupShipsWhatItLacks(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment whose tick shipped its checkpoint", t, func() {
		withManualBackupTicks()
		pauseLogFolder()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		addIncTestJobs(ctx, s, "inc ckpt once", 10)
		So(s.checkpoint(), ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)
		So(backupCheckpoints(cfg.dbBkFile), ShouldResemble, []uint32{s.checkpointFrom()})

		Convey("a tick with nothing new ships nothing, not that checkpoint again", func() {
			rec := recordBackupOps(s)

			So(s.backupTick(), ShouldBeNil)
			So(rec.recorded(), ShouldBeEmpty)
		})
	})

	Convey("Given a closed log store in production deployment whose ticks shipped two sealed segments", t,
		func() {
			withManualBackupTicks()
			pauseLogFolder()

			cfg := incBackupConfig(t, internal.Production)

			first, err := openLogStoreLocked(ctx, cfg)
			So(err, ShouldBeNil)

			for i := range 2 {
				archiveIncTestJobs(first, addIncTestJobs(ctx, first, fmt.Sprintf("inc segment %d", i), 10))
				foldOverlay(first)
				So(first.backupTick(), ShouldBeNil)
			}

			So(first.close(ctx), ShouldBeNil)

			Convey("its first tick after it reopens ships neither again, but a segment sealed since", func() {
				s := openIncBackupStore(ctx, cfg)
				rec := recordBackupOps(s)

				jobs := addIncTestJobs(ctx, s, "inc segment after", 10)
				archiveIncTestJobs(s, jobs)
				foldOverlay(s)
				So(s.backupTick(), ShouldBeNil)

				So(opsNamed(rec.recorded(), "put", func(name string) bool { return filepath.Ext(name) == histFileExt }),
					ShouldResemble, []string{filepath.Base(histSegmentPath("", 3))})
				So(completeWithCmd(restoredBackup(cfg.dbBkFile), jobs), ShouldResemble, jobKeys(jobs))
			})
		})

	Convey("Given a log store in production deployment whose tick failed to put the last part of sealed wal "+
		"file w after a checkpoint sealed it", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		addIncTestJobs(ctx, s, "inc sealed early", 10)
		So(s.backupTick(), ShouldBeNil)

		w, _ := s.w.Durable()
		shipped := tiledEnd(backupParts(cfg.dbBkFile, w))

		sealed := addIncTestJobs(ctx, s, "inc sealed", 10)
		So(s.checkpoint(), ShouldBeNil)
		So(s.checkpointFrom(), ShouldBeGreaterThan, w)

		rec := recordBackupOps(s)
		rec.failOn = "put " + backupPartName(w, shipped)

		So(s.backupTick(), ShouldWrap, errIncTestCrash)

		Convey("a later checkpoint keeps w, whose last part the backup still lacks", func() {
			addIncTestJobs(ctx, s, "inc sealed later", 10)
			So(s.checkpoint(), ShouldBeNil)
			So(wal.SegmentPath(s.dir, w), shouldExist)
		})

		Convey("once it is closed, exporting and reading it keep w, and a tick of the store reopened makes a "+
			"backup that restores its jobs", func() {
			So(s.close(ctx), ShouldBeNil)

			So(ExportStore(cfg.dbFile, io.Discard), ShouldBeNil)
			So(wal.SegmentPath(cfg.dbFile, w), shouldExist)

			So(ReadStore(cfg.dbFile, readStoreNothing), ShouldBeNil)
			So(wal.SegmentPath(cfg.dbFile, w), shouldExist)

			s = openIncBackupStore(ctx, cfg)
			So(s.backupTick(), ShouldBeNil)

			restored := restoredBackup(cfg.dbBkFile)
			live := 0

			for _, job := range sealed {
				_, isLive, err := restored.liveJob(job.Key())
				So(err, ShouldBeNil)

				if isLive {
					live++
				}
			}

			So(live, ShouldEqual, len(sealed))
		})
	})
}

func TestLogStoreIncrementalBackupBetweenSeals(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment with 10 completions folded and checkpointed, whose first "+
		"tick seals its open segment to ship that checkpoint, then 10 more folded into the open segment and "+
		"checkpointed again", t, func() {
		withManualBackupTicks()
		pauseLogFolder()

		logPath, logCtx := managerLogContext(t, ctx)
		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(logCtx, cfg)

		first := addIncTestJobs(ctx, s, "inc seals", 10)
		archiveIncTestJobs(s, first)
		So(s.foldNow(), ShouldBeNil)

		c1 := checkpointed(s)
		So(s.backupTick(), ShouldBeNil)
		So(backupCheckpoints(cfg.dbBkFile), ShouldResemble, []uint32{c1})

		sealed, err := histSegmentNumbers(cfg.dbBkFile)
		So(err, ShouldBeNil)
		So(sealed, ShouldResemble, []uint32{1})

		second := addIncTestJobs(ctx, s, "inc seals more", 10)
		archiveIncTestJobs(s, second)
		So(s.foldNow(), ShouldBeNil)

		c2 := checkpointed(s)
		So(checkpointHistFrom(s.dir, c2).after(s.segs().folded), ShouldBeTrue)

		Convey("a tick keeps the backup's checkpoint, without a warn, as the open segment holds what lies "+
			"after it, and the backup restores with all 20 complete", func() {
			So(s.backupTick(), ShouldBeNil)
			So(backupCheckpoints(cfg.dbBkFile), ShouldResemble, []uint32{c1})
			So(logLinesContaining(readLogFile(t, logPath), backupCheckpointKeptLogMsg), ShouldBeEmpty)

			restored := restoredBackup(cfg.dbBkFile)
			So(completeWithCmd(restored, append(first, second...)), ShouldHaveLength, 20)
		})

		Convey("once the open segment seals, and 10 more are folded and checkpointed, the store keeps the "+
			"checkpoint made before the seal, a tick ships it, and the backup restores with all 30 complete",
			func() {
				So(s.sealNow(), ShouldBeNil)

				third := addIncTestJobs(ctx, s, "inc seals third", 10)
				archiveIncTestJobs(s, third)
				So(s.foldNow(), ShouldBeNil)

				c3 := checkpointed(s)
				So(c3, ShouldBeGreaterThan, c2)
				So(checkpointPath(s.dir, c2), shouldExist)
				So(checkpointPath(s.dir, c1), shouldNotExist)

				So(s.backupTick(), ShouldBeNil)
				So(backupCheckpoints(cfg.dbBkFile), ShouldResemble, []uint32{c2})

				restored := restoredBackup(cfg.dbBkFile)
				So(completeWithCmd(restored, slices.Concat(first, second, third)), ShouldHaveLength, 30)
			})

		Convey("once the open segment seals, and two more checkpoints follow, each after 10 more folded, the "+
			"store keeps the checkpoint made before the seal, not the newer one past it, and a tick ships it",
			func() {
				So(s.sealNow(), ShouldBeNil)

				third := addIncTestJobs(ctx, s, "inc seals third", 10)
				archiveIncTestJobs(s, third)
				So(s.foldNow(), ShouldBeNil)

				c3 := checkpointed(s)
				So(checkpointHistFrom(s.dir, c3).after(s.segs().folded), ShouldBeTrue)

				fourth := addIncTestJobs(ctx, s, "inc seals fourth", 10)
				archiveIncTestJobs(s, fourth)
				So(s.foldNow(), ShouldBeNil)

				c4 := checkpointed(s)
				So(c4, ShouldBeGreaterThan, c3)
				So(checkpointPath(s.dir, c2), shouldExist)

				So(s.backupTick(), ShouldBeNil)
				So(backupCheckpoints(cfg.dbBkFile), ShouldResemble, []uint32{c2})

				restored := restoredBackup(cfg.dbBkFile)
				So(completeWithCmd(restored, slices.Concat(first, second, third, fourth)), ShouldHaveLength, 40)
			})

		Convey("once the open segment seals and 10 more are folded and checkpointed, a seal and a checkpoint "+
			"while a tick ships the checkpoint made before the first seal leave it for the tick to ship, and "+
			"the backup restores with all 30 complete", func() {
			So(s.sealNow(), ShouldBeNil)

			third := addIncTestJobs(ctx, s, "inc seals third", 10)
			archiveIncTestJobs(s, third)
			So(s.foldNow(), ShouldBeNil)

			c3 := checkpointed(s)
			So(checkpointPath(s.dir, c2), shouldExist)

			rec := recordBackupOps(s)

			var hookErr error

			rec.afterPut = func(name string) {
				if !isPart(name) {
					return
				}

				rec.afterPut = nil
				hookErr = errors.Join(s.foldNow(), s.sealNow(), s.checkpoint())
			}

			So(s.backupTick(), ShouldBeNil)
			So(hookErr, ShouldBeNil)
			So(s.checkpointFrom(), ShouldBeGreaterThan, c3)
			So(backupCheckpoints(cfg.dbBkFile), ShouldResemble, []uint32{c2})

			restored := restoredBackup(cfg.dbBkFile)
			So(completeWithCmd(restored, slices.Concat(first, second, third)), ShouldHaveLength, 30)
		})
	})
}

func TestLogStoreIncrementalBackupFailingTicksSealOnce(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment with a new backup, lacking VERSION, and 10 "+
		"completions folded and checkpointed, whose ticks fail once they have read the backup", t, func() {
		withManualBackupTicks()
		pauseLogFolder()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		jobs := addIncTestJobs(ctx, s, "inc failing ticks", 10)
		archiveIncTestJobs(s, jobs)
		So(s.foldNow(), ShouldBeNil)
		checkpointed(s)

		rec := recordBackupOps(s)
		rec.failOn = "put " + filepath.Base(histSegmentPath("", 1))

		Convey("three failing ticks, with 5 more completions folded before each, seal the open segment "+
			"once, and a tick that then succeeds leaves a backup restoring with all 25 complete", func() {
			for i := range 3 {
				more := addIncTestJobs(ctx, s, fmt.Sprintf("inc failing ticks %d", i), 5)
				archiveIncTestJobs(s, more)
				So(s.foldNow(), ShouldBeNil)
				So(s.backupTick(), ShouldWrap, errIncTestCrash)

				jobs = append(jobs, more...)
			}

			sealed, err := histSegmentNumbers(s.dir)
			So(err, ShouldBeNil)
			So(sealed, ShouldResemble, []uint32{1})

			rec.failOn = ""

			So(s.backupTick(), ShouldBeNil)

			restored := restoredBackup(cfg.dbBkFile)
			So(completeWithCmd(restored, jobs), ShouldHaveLength, 25)
		})

		Convey("after a failing tick that seals, 5 more completions folded and checkpointed, and the backup "+
			"started again from that checkpoint's walFrom, the next tick seals again, as only a checkpoint "+
			"from there on gives the backup VERSION, which that tick ships", func() {
			more := addIncTestJobs(ctx, s, "inc failing ticks again", 5)
			archiveIncTestJobs(s, more)
			So(s.foldNow(), ShouldBeNil)
			So(s.backupTick(), ShouldWrap, errIncTestCrash)

			more = addIncTestJobs(ctx, s, "inc failing ticks again more", 5)
			archiveIncTestJobs(s, more)
			So(s.foldNow(), ShouldBeNil)

			c2 := checkpointed(s)

			// marked, as a tick that started the backup again would leave it,
			// so that the next tick goes on from these notes rather than
			// reading the backup afresh after the failing ones
			s.inc.tickMu.Lock()
			err := errors.Join(s.startBackupAgain(c2), s.markBackup())
			s.inc.tickMu.Unlock()
			So(err, ShouldBeNil)

			rec.failOn = ""

			So(s.backupTick(), ShouldBeNil)

			sealed, err := histSegmentNumbers(s.dir)
			So(err, ShouldBeNil)
			So(sealed, ShouldResemble, []uint32{1, 2})
			So(filepath.Join(cfg.dbBkFile, storeVersionFile), shouldExist)
		})
	})
}

func TestLogStoreIncrementalBackupStartedAgainReshipsSegments(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed log store in production deployment whose backup holds sealed segment 1, then 2, "+
		"holding 10 completions made after a self-contained backup of it was taken", t, func() {
		withManualBackupTicks()
		smallWALSegments()

		resume := pauseLogFolder()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		archiveIncTestJobs(s, addIncTestJobs(ctx, s, "inc again first", 10))
		foldOverlay(s)
		So(s.backupTick(), ShouldBeNil)

		tarPath := filepath.Join(t.TempDir(), "self-contained.tar")
		f, err := os.Create(tarPath)
		So(err, ShouldBeNil)
		So(s.backup(f), ShouldBeNil)
		So(f.Close(), ShouldBeNil)

		lost := addIncTestJobs(ctx, s, "inc again lost", 10)
		archiveIncTestJobs(s, lost)
		foldOverlay(s)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)
		So(backupNames(cfg.dbBkFile), ShouldContain, filepath.Base(histSegmentPath("", 2)))

		Convey("restored from the self-contained backup, run without backups until it seals segment 2 "+
			"anew and checkpoints past the backup, then backed up to it again, its backup restores to its "+
			"history, without the 10 completions it never made", func() {
			So(os.RemoveAll(cfg.dbFile), ShouldBeNil)
			So(os.Rename(tarPath, cfg.dbFile), ShouldBeNil)
			resume()

			unbacked := cfg
			unbacked.dbBkFile = ""

			r2, errr := openLogStoreLocked(ctx, unbacked)
			So(errr, ShouldBeNil)

			made := addIncTestJobs(ctx, r2, "inc again made", 10)
			archiveIncTestJobs(r2, made)
			foldOverlay(r2)

			durFile, _ := r2.w.Durable()
			addUntilFoldedPast(ctx, r2, durFile)
			foldOverlay(r2)
			So(r2.checkpoint(), ShouldBeNil)

			segs := r2.segs().segs
			So(len(segs), ShouldBeGreaterThanOrEqualTo, 2)
			So(r2.close(ctx), ShouldBeNil)

			pauseLogFolder()

			reopened, erro := openLogStoreLocked(ctx, cfg)
			So(erro, ShouldBeNil)

			sealed := make([]string, 0, len(segs))
			for _, seg := range reopened.segs().segs {
				sealed = append(sealed, filepath.Base(histSegmentPath("", seg.n)))
			}

			isSegment := func(name string) bool { return filepath.Ext(name) == histFileExt }

			rec := recordBackupOps(reopened)
			So(reopened.backupTick(), ShouldBeNil)

			ops := rec.recorded()
			So(ops[:min(2, len(ops))], ShouldResemble, []string{"remove " + storeVersionFile, incTestSyncOp})
			So(opsNamed(ops, "put", isSegment), ShouldResemble, sealed)

			So(reopened.backupTick(), ShouldBeNil)
			So(opsNamed(rec.recorded(), "put", isSegment), ShouldBeEmpty)
			So(reopened.close(ctx), ShouldBeNil)

			restored := restoredBackup(cfg.dbBkFile)
			So(completeWithCmd(restored, made), ShouldResemble, jobKeys(made))
			So(heldIn(restored, lost), ShouldBeEmpty)
		})
	})
}

// crashAtEachFirstTickOp copies the closed store cfg names, and its backup,
// once for each op of a first tick: it opens the copy, calls run with it, then
// ticks, crashing at that op, calls check with the store, its config, the ops
// the tick made and whether it completed, and closes the store as a crash
// would. It stops once a tick completes, returning how many crashed.
func crashAtEachFirstTickOp(ctx context.Context, t *testing.T, cfg storeConfig, run func(s *logStore),
	check func(s *logStore, crashCfg storeConfig, ops []string, done bool),
) int {
	t.Helper()

	base := t.TempDir()

	for k := range incTestCrashPoints {
		crashCfg := cfg
		crashCfg.dbFile = filepath.Join(base, fmt.Sprintf("store%d", k))
		crashCfg.dbBkFile = filepath.Join(base, fmt.Sprintf("backup%d", k))
		So(os.CopyFS(crashCfg.dbFile, os.DirFS(cfg.dbFile)), ShouldBeNil)
		So(os.CopyFS(crashCfg.dbBkFile, os.DirFS(cfg.dbBkFile)), ShouldBeNil)

		s, err := openLogStoreLocked(ctx, crashCfg)
		So(err, ShouldBeNil)

		run(s)

		rec := newRecordingTarget(dirTarget{path: crashCfg.dbBkFile}, k)
		retargetBackup(s, rec)

		errt := s.backupTick()
		check(s, crashCfg, rec.recorded(), errt == nil)
		closeAsCrashed(ctx, s)

		if errt == nil {
			return k
		}

		So(errt, ShouldWrap, errIncTestCrash)
	}

	So(fmt.Sprintf("no tick completed in %d tries", incTestCrashPoints), ShouldBeEmpty)

	return incTestCrashPoints
}

// crashBackedTickWithLocalCheckpoints copies the closed store cfg names, and
// its backup, once for each op of a tick: it opens the copy, ticks, adds and
// archives jobs with a local checkpoint after each batch, then ticks, with a
// local checkpoint after each wal part it puts, crashing at that op. It closes
// the store as a crash would, reopens it with reopenCtx and ticks. It stops
// once the crashing tick completes, and returns how many crashed, how many of
// the reopened ticks deleted VERSION, and how many of the backups they left
// refused to restore; each other one must hold every job of held and those
// added (see backupHoldsOrRefuses).
func crashBackedTickWithLocalCheckpoints(ctx, reopenCtx context.Context, t *testing.T, cfg storeConfig,
	held []*Job,
) (crashes, versionRemoved, refused int) {
	t.Helper()

	base := t.TempDir()

	for k := range incTestCrashPoints {
		kc := cfg
		kc.dbFile = filepath.Join(base, fmt.Sprintf("store%d", k))
		kc.dbBkFile = filepath.Join(base, fmt.Sprintf("backup%d", k))
		So(os.CopyFS(kc.dbFile, os.DirFS(cfg.dbFile)), ShouldBeNil)
		So(os.CopyFS(kc.dbBkFile, os.DirFS(cfg.dbBkFile)), ShouldBeNil)

		s, err := openLogStoreLocked(ctx, kc)
		So(err, ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)

		all := slices.Clone(held)

		for i := range 4 {
			batch := addIncTestJobs(ctx, s, fmt.Sprintf("inc backed only %d %d", k, i), 100)
			archiveIncTestJobs(s, batch[:30])
			So(s.flush(), ShouldBeNil)
			So(s.checkpoint(), ShouldBeNil)

			all = append(all, batch...)
		}

		all = append(all, addIncTestJobs(ctx, s, fmt.Sprintf("inc backed only tail %d", k), 50)...)
		So(s.flush(), ShouldBeNil)

		rec := newRecordingTarget(dirTarget{path: kc.dbBkFile}, k)
		rec.afterPut = func(name string) {
			if isPart(name) {
				So(s.checkpoint(), ShouldBeNil)
			}
		}

		s.inc.tickMu.Lock()
		s.inc.target = rec
		s.inc.tickMu.Unlock()

		errt := s.backupTick()
		closeAsCrashed(ctx, s)

		reopened, err := openLogStoreLocked(reopenCtx, kc)
		So(err, ShouldBeNil)

		reopenedRec := recordBackupOps(reopened)
		So(reopened.backupTick(), ShouldBeNil)

		if slices.Contains(reopenedRec.recorded(), "remove "+storeVersionFile) {
			versionRemoved++
		}

		So(reopened.close(ctx), ShouldBeNil)

		if backupHoldsOrRefuses(kc.dbBkFile, all) {
			refused++
		}

		if errt == nil {
			return crashes, versionRemoved, refused
		}

		So(errt, ShouldWrap, errIncTestCrash)

		crashes++
	}

	So(fmt.Sprintf("no tick completed in %d tries", incTestCrashPoints), ShouldBeEmpty)

	return crashes, versionRemoved, refused
}

// closeAsCrashed closes s as a crash before its next tick would leave it and
// its backup: its final tick fails before changing anything.
func closeAsCrashed(ctx context.Context, s *logStore) {
	retargetBackup(s, newRecordingTarget(s.inc.target, 0))
	So(s.close(ctx), ShouldBeNil)
}

// tickGapsWhileShipping adds a job to s every tick interval while its ticker
// ships each tick's new wal bytes as one part, whose put takes
// incTestSlowPut, so each tick takes longer than the interval. Once
// incTestTickGaps+1 parts are put it returns the first incTestTickGaps gaps
// from the end of one such put to the start of the next, which hold the
// ticker's whole wait between those ticks. It returns fewer if the parts are
// not put within incTestTickWait.
func tickGapsWhileShipping(ctx context.Context, s *logStore) []time.Duration {
	rec := recordBackupOps(s)

	var (
		mu     sync.Mutex
		starts []time.Time
		ends   []time.Time
	)

	noteNow := func(times *[]time.Time) {
		mu.Lock()
		defer mu.Unlock()

		*times = append(*times, time.Now())
	}

	rec.mu.Lock()
	rec.afterPut = func(name string) {
		if !isPart(name) {
			return
		}

		noteNow(&starts)
		<-time.After(incTestSlowPut)
		noteNow(&ends)
	}
	rec.mu.Unlock()

	stop := make(chan struct{})
	done := make(chan error)

	go func() {
		var errs []error

		for i := 0; ; i++ {
			select {
			case <-stop:
				done <- errors.Join(errs...)

				return
			case <-time.After(incTestTickEvery):
			}

			_, err := s.storeNewJobsGuarded(ctx, testLogJobs(fmt.Sprintf("inc spacing %d", i), incTestRepGroup, 1),
				false, nil)
			errs = append(errs, err)
		}
	}()

	deadline := time.Now().Add(incTestTickWait)

	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(ends)
		mu.Unlock()

		if n > incTestTickGaps {
			break
		}

		<-time.After(incTestTickEvery)
	}

	close(stop)
	So(<-done, ShouldBeNil)

	mu.Lock()
	defer mu.Unlock()

	n := max(min(incTestTickGaps, len(starts)-1, len(ends)), 0)
	gaps := make([]time.Duration, 0, n)

	for i := range n {
		gaps = append(gaps, starts[i+1].Sub(ends[i]))
	}

	return gaps
}

// TestLogStoreIncrementalBackupUnreadableBolt covers a tick that cannot read
// the one-file backup it would move aside: it starts no manager, so it gives
// no advice to start wr again.
func TestLogStoreIncrementalBackupUnreadableBolt(t *testing.T) {
	if runnermode || servermode {
		return
	}

	dbUnreadableSkipIfRoot(t)

	ctx := context.Background()

	Convey("Given a log store in production deployment and a regular file that cannot be read at a local "+
		"db_bk", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)
		So(os.WriteFile(cfg.dbBkFile, make([]byte, 8192), dbFilePermission), ShouldBeNil)
		addIncTestJobs(ctx, s, "inc unreadable", 5)

		Reset(func() { So(os.Chmod(cfg.dbBkFile, dbFilePermission), ShouldBeNil) })

		So(os.Chmod(cfg.dbBkFile, 0), ShouldBeNil)

		Convey("a tick fails with ErrDBUnreadable, with no advice about starting wr, and leaves the file in "+
			"place", func() {
			err := s.backupTick()
			So(err, ShouldWrap, ErrDBUnreadable)
			So(err.Error(), ShouldEqual, ErrDBUnreadable.Error()+" "+cfg.dbBkFile+" (open "+cfg.dbBkFile+
				": permission denied); it has been left untouched")
			So(cfg.dbBkFile+storeBoltPreInfix+convertVersion(), shouldNotExist)

			info, err := os.Stat(cfg.dbBkFile)
			So(err, ShouldBeNil)
			So(info.Mode().IsRegular(), ShouldBeTrue)
			So(info.Size(), ShouldEqual, 8192)
		})
	})
}

func TestLogStoreIncrementalBackupS3DownloadKilled(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a store converted from bbolt in production deployment whose ticks downloaded an S3 backup's "+
		"bbolt object, its copy, VERSION and IDENTITY, and the part file a download killed part way leaves "+
		"at each place one was staged", t, func() {
		withManualBackupTicks()

		fake := withFakeS3Objects()
		boltFile, _ := boltRestoreBackup(t)

		cfg := incBackupConfig(t, internal.Production)
		cfg.dbBkFile = storeWipeS3Backup
		copyTestFile(boltFile, cfg.dbFile)
		putFileObject(fake, boltFile, storeWipeS3ProdKey)
		putFileObject(fake, boltFile, storeWipeS3ProdKey+storeBoltPreInfix+convertVersion())

		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		s, err = openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)
		So(s.backupTick(), ShouldBeNil)
		So(s.close(ctx), ShouldBeNil)

		preKey := storeWipeS3ProdKey + storeBoltPreInfix + convertVersion()
		downloaded := fake.downloaded()

		for _, key := range []string{storeWipeS3ProdKey, preKey, storeWipeS3ProdKey + "/" + storeVersionFile,
			storeWipeS3ProdKey + "/" + storeIdentityFile} {
			So(downloaded, ShouldContain, key)
		}

		soOnlyStoreFiles(t, cfg.dbFile)

		parts := fake.stagedParts()
		So(parts, ShouldHaveLength, len(downloaded))

		for _, part := range parts {
			So(part, ShouldStartWith, cfg.dbFile+string(filepath.Separator))
			plantFile(part)
		}

		Convey("recovery removes them all", func() {
			openIncBackupStore(ctx, cfg)

			soNoneExist(parts)
			soOnlyStoreFiles(t, cfg.dbFile)
		})

		Convey("a development wipe removes them with the store, and the open makes a new store", func() {
			cfg.deployment = internal.Development
			cfg.wipeDevDB = true

			result := openStoreBounded(ctx, cfg)
			closeOpenResult(ctx, result)

			So(result.err, ShouldBeNil)
			soNoneExist(parts)
		})

		Convey("a store whose VERSION is gone is restored from the backup, not refused as holding them", func() {
			So(os.Remove(filepath.Join(cfg.dbFile, storeVersionFile)), ShouldBeNil)

			openIncBackupStore(ctx, cfg)

			soNoneExist(parts)
		})
	})
}

// soOnlyStoreFiles asserts that the directory dir holds only files a store
// keeps (see isStoreFileName).
func soOnlyStoreFiles(t *testing.T, dir string) {
	t.Helper()

	So(slices.ContainsFunc(dirNames(t, dir), func(name string) bool { return !isStoreFileName(name) }),
		ShouldBeFalse)
}

// soNoneExist asserts that none of paths exists.
func soNoneExist(paths []string) {
	for _, path := range paths {
		So(path, shouldNotExist)
	}
}

// TestLogStoreIncrementalBackupCloseLackingVersion checks that the final tick
// a close makes, once its folder has stopped, on a new backup lacking VERSION
// while completions sit in the open history segment, does not fail for want of
// a seal, but still ships the wal.
func TestLogStoreIncrementalBackupCloseLackingVersion(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment with a new backup, lacking VERSION, and 10 "+
		"completions folded into the open segment and checkpointed", t, func() {
		withManualBackupTicks()
		pauseLogFolder()

		logPath, logCtx := managerLogContext(t, ctx)
		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(logCtx, cfg)

		jobs := addIncTestJobs(ctx, s, "inc close lacking version", 10)
		archiveIncTestJobs(s, jobs)
		So(s.foldNow(), ShouldBeNil)
		So(s.segs().open, ShouldNotBeNil)
		checkpointed(s)
		So(filepath.Join(cfg.dbBkFile, storeVersionFile), shouldNotExist)

		Convey("a close logs no failed backup, and its final tick ships the wal", func() {
			So(s.close(ctx), ShouldBeNil)
			So(logLinesContaining(readLogFile(t, logPath), backupFailedLogMsg), ShouldBeEmpty)

			parts := 0

			for _, name := range backupNames(cfg.dbBkFile) {
				if isPart(name) {
					parts++
				}
			}

			So(parts, ShouldBeGreaterThan, 0)
		})
	})
}

func TestLogStoreIncrementalBackupFreshLocation(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment with no db file and an existing empty backup directory, "+
		"as one made for the backup", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		So(os.MkdirAll(cfg.dbBkFile, logStoreDirPerm), ShouldBeNil)

		soFreshBackupLocation(ctx, cfg)
	})

	Convey("Given a log store in production deployment with no db file and a backup directory holding only an "+
		"empty subdirectory", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		empty := filepath.Join(cfg.dbBkFile, "empty")
		So(os.MkdirAll(empty, logStoreDirPerm), ShouldBeNil)

		soFreshBackupLocation(ctx, cfg)
		So(dirEntryNames(empty), ShouldBeEmpty)
	})

	Convey("Given a log store in production deployment whose backup location's parent directory does not "+
		"exist, as with a typo or an unmounted mount point", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		mount := filepath.Join(t.TempDir(), "no-such-mount")
		cfg.dbBkFile = filepath.Join(mount, "sub", incTestBackupName)

		s := openIncBackupStore(ctx, cfg)
		addIncTestJobs(ctx, s, "inc missing parent", 10)

		Convey("each tick fails with ENOENT, naming the backup location as configured, and makes no "+
			"directory", func() {
			for range 2 {
				err := s.backupTick()
				So(err, ShouldWrap, fs.ErrNotExist)
				So(err.Error(), ShouldContainSubstring, cfg.dbBkFile)
			}

			_, err := os.Lstat(mount)
			So(err, ShouldWrap, fs.ErrNotExist)
		})
	})

	conveyUnlessRoot("Given a log store in production deployment with no db file and a backup directory that is "+
		"a mount point holding only a lost+found it cannot read", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		lostFound := plantUnreadableLostFound(cfg.dbBkFile)

		soFreshBackupLocation(ctx, cfg)
		soLostFoundKept(lostFound)
	})

	conveyUnlessRoot("Given a log store in production deployment that has made no backup tick", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)
		addIncTestJobs(ctx, s, "inc fresh subdir only", 10)

		Convey("when its backup directory then holds only a lost+found it cannot read, a tick makes a backup "+
			"there, naming nothing it left, and leaves the lost+found as it was", func() {
			lostFound := plantUnreadableLostFound(cfg.dbBkFile)
			capture := captureLogsAtLevel("warn")

			Reset(clog.ToDefault)

			So(s.backupTick(), ShouldBeNil)
			So(filepath.Join(cfg.dbBkFile, storeVersionFile), shouldExist)
			So(logLinesContaining(capture.String(), backupForeignTmpKeptLogMsg), ShouldBeEmpty)
			soLostFoundKept(lostFound)
		})

		Convey("when its backup directory then holds only an empty subdirectory, a tick makes a backup there, "+
			"naming nothing it left", func() {
			So(os.MkdirAll(filepath.Join(cfg.dbBkFile, "empty"), logStoreDirPerm), ShouldBeNil)

			capture := captureLogsAtLevel("warn")

			Reset(clog.ToDefault)

			So(s.backupTick(), ShouldBeNil)
			So(filepath.Join(cfg.dbBkFile, storeVersionFile), shouldExist)
			So(logLinesContaining(capture.String(), backupForeignTmpKeptLogMsg), ShouldBeEmpty)
			So(filepath.Join(cfg.dbBkFile, "empty"), shouldExist)
		})

		Convey("when its backup directory then holds only a subdirectory holding a file, a tick refuses it as "+
			"not a backup, naming the subdirectory", func() {
			plantFile(filepath.Join(cfg.dbBkFile, "data", "precious.txt"))

			err := s.backupTick()
			So(err, ShouldWrap, errNotABackup)
			So(err.Error(), ShouldContainSubstring, "holds data/ and none")
		})

		Convey("when its backup directory then holds only a regular file named lost+found, which is not a "+
			"filesystem's, a tick refuses it as not a backup, naming the file and leaving it", func() {
			lostFound := filepath.Join(cfg.dbBkFile, "lost+found")
			plantFileHolding(lostFound, "data")

			err := s.backupTick()
			So(err, ShouldWrap, errNotABackup)
			So(err.Error(), ShouldContainSubstring, "holds lost+found and none")
			So(filepath.Join(cfg.dbBkFile, storeVersionFile), shouldNotExist)

			data, errr := os.ReadFile(lostFound)
			So(errr, ShouldBeNil)
			So(string(data), ShouldEqual, "data")
		})
	})

	Convey("Given a log store in production deployment with no db file and a backup directory holding only a "+
		"symbolic link, which is not a subdirectory", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		link := filepath.Join(cfg.dbBkFile, "link")
		So(os.MkdirAll(cfg.dbBkFile, logStoreDirPerm), ShouldBeNil)
		So(os.Symlink(filepath.Join(cfg.dbBkFile, "absent"), link), ShouldBeNil)

		Convey("an open fails as the backup holds no VERSION, creating no store and leaving the link", func() {
			result := openStoreBounded(ctx, cfg)
			closeOpenResult(ctx, result)

			So(result.s, ShouldBeNil)
			So(result.err, ShouldWrap, errNotABackup)
			So(result.err.Error(), ShouldContainSubstring, "holds no "+storeVersionFile)
			So(cfg.dbFile, shouldNotExist)

			target, err := os.Readlink(link)
			So(err, ShouldBeNil)
			So(target, ShouldEqual, filepath.Join(cfg.dbBkFile, "absent"))
		})
	})
}

// soFreshBackupLocation asserts that the backup location of cfg, whose db
// file is absent, is a new backup: an open makes a new empty store, without
// warning of anything it left out, its first tick makes a backup there, and a
// later open with the db file gone restores that backup.
func soFreshBackupLocation(ctx context.Context, cfg storeConfig) {
	capture := captureLogsAtLevel("warn")

	Reset(clog.ToDefault)

	result := openStoreBounded(ctx, cfg)
	closeOpenResult(ctx, result)
	So(result.err, ShouldBeNil)
	So(result.msg, ShouldEqual, "created new empty db file "+cfg.dbFile)

	s := openIncBackupStore(ctx, cfg)
	jobs := addIncTestJobs(ctx, s, "inc fresh location", 10)
	So(s.backupTick(), ShouldBeNil)
	So(s.close(ctx), ShouldBeNil)

	So(os.RemoveAll(cfg.dbFile), ShouldBeNil)
	So(liveIn(openIncBackupStore(ctx, cfg), jobs), ShouldResemble, jobKeys(jobs))

	So(logLinesContaining(capture.String(), backupForeignTmpKeptLogMsg), ShouldBeEmpty)
	So(logLinesContaining(capture.String(), restoreForeignSkippedLogMsg), ShouldBeEmpty)
}

// plantUnreadableLostFound makes dir a directory holding only a lost+found, as
// a new filesystem's mount point does, holding a file and made unreadable, as
// root's is to wr, until the Convey block ends. It returns the lost+found's
// path.
func plantUnreadableLostFound(dir string) string {
	lostFound := filepath.Join(dir, "lost+found")
	plantFileHolding(filepath.Join(lostFound, "orphan"), "an orphan fsck found")

	Reset(func() { So(os.Chmod(lostFound, logStoreDirPerm), ShouldBeNil) })

	So(os.Chmod(lostFound, 0), ShouldBeNil)

	return lostFound
}

// soLostFoundKept asserts that the lost+found plantUnreadableLostFound made
// still holds what it did.
func soLostFoundKept(lostFound string) {
	So(os.Chmod(lostFound, logStoreDirPerm), ShouldBeNil)

	data, err := os.ReadFile(filepath.Join(lostFound, "orphan"))
	So(err, ShouldBeNil)
	So(string(data), ShouldEqual, "an orphan fsck found")
}

func TestLogStoreIncrementalBackupKeepsCheckpoint(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment reopened with no backup after its checkpoint's walFrom "+
		"file was cut inside its header, moving history's folded position back before the checkpoint's histFrom",
		t, func() {
			withManualBackupTicks()

			logPath, logCtx := managerLogContext(t, ctx)
			cfg := incBackupConfig(t, internal.Production)

			first, err := openLogStoreLocked(logCtx, cfg)
			So(err, ShouldBeNil)

			addIncTestJobs(ctx, first, "inc kept", 5)

			// A fold and seal racing the checkpoint past its cut, as the
			// folder can, starts the checkpoint's backlog past the start of
			// its walFrom file, to which the damage below moves the folded
			// position back.
			logCheckpointCutHook.Store(checkpointCutHookFor(first, func() { foldOverlay(first) }))

			Reset(func() { logCheckpointCutHook.Store(nil) })

			So(first.checkpoint(), ShouldBeNil)

			walFrom := first.checkpointFrom()
			So(first.close(ctx), ShouldBeNil)

			So(os.RemoveAll(cfg.dbBkFile), ShouldBeNil)
			So(os.Truncate(wal.SegmentPath(cfg.dbFile, walFrom), int64(wal.LenFlagsLen+1)), ShouldBeNil)

			Convey("a tick before the open's checkpoint past the removed walFrom ships no checkpoint, and logs "+
				"at warn why", func() {
				// recovered and started as openBackedLogStore does, up to the
				// checkpoint it then makes: a periodic tick may run first.
				inc, errn := newIncBackup(cfg)
				So(errn, ShouldBeNil)

				s, errr := recoverLogStore(logCtx, cfg.dbFile, cfg.configuredDBFile, inc, deleteRedundantFiles)
				So(errr, ShouldBeNil)

				s.startBackground()

				Reset(func() { So(s.close(ctx), ShouldBeNil) })

				So(checkpointHistFrom(s.dir, walFrom).after(s.segs().folded), ShouldBeTrue)

				So(s.backupTick(), ShouldBeNil)
				So(backupCheckpoints(cfg.dbBkFile), ShouldBeEmpty)

				lines := logLinesContaining(readLogFile(t, logPath), backupCheckpointKeptLogMsg)
				So(lines, ShouldHaveLength, 1)
				So(lines[0], ShouldContainSubstring, "lvl=warn")

				_, _, err = openLogBackupFileInspector(cfg.dbBkFile)
				So(err, ShouldWrap, errNotABackup)
			})

			Convey("the open's checkpoint past the removed walFrom is one a tick ships, with no warning", func() {
				s := openIncBackupStore(logCtx, cfg)

				So(s.checkpointFrom(), ShouldBeGreaterThan, walFrom)
				So(checkpointHistFrom(s.dir, s.checkpointFrom()).after(s.segs().folded), ShouldBeFalse)

				So(s.backupTick(), ShouldBeNil)
				So(backupCheckpoints(cfg.dbBkFile), ShouldResemble, []uint32{s.checkpointFrom()})
				So(logLinesContaining(readLogFile(t, logPath), backupCheckpointKeptLogMsg), ShouldBeEmpty)

				_, closeInspector, errb := openLogBackupFileInspector(cfg.dbBkFile)
				So(errb, ShouldBeNil)
				So(closeInspector(), ShouldBeNil)
			})
		})
}

func TestLogStoreIncrementalBackupAfterUnswappedCheckpoint(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment whose second checkpoint failed, finding Refs below its "+
		"cut it has no copy of, so kept the older checkpoint and the wal files", t, func() {
		withManualBackupTicks()
		pauseLogFolder()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		jobs := addIncTestJobs(ctx, s, "inc unswapped", 2)

		first := checkpointed(s)
		So(s.backupTick(), ShouldBeNil)

		files := walFilesAtOrAfter(s.dir, first)

		k, err := parseLogKey(jobs[0].Key())
		So(err, ShouldBeNil)

		s.mu.RLock()
		stale := *s.state.live[k]
		s.mu.RUnlock()

		So(s.deleteLiveJobs(ctx, []string{jobs[0].Key()}), ShouldBeNil)

		diverged := func() error { //nolint:unparam // a logCheckpointRenameHook, which can fail
			s.mu.Lock()
			s.state.live[k] = &stale
			s.mu.Unlock()

			return nil
		}

		logCheckpointRenameHook.Store(&diverged)

		Reset(func() {
			logCheckpointRenameHook.Store(nil)

			s.mu.Lock()
			delete(s.state.live, k)
			s.mu.Unlock()
		})

		So(s.checkpoint(), ShouldWrap, errCheckpointRefsUnswapped)
		So(checkpointFiles(s.dir)[0], ShouldEqual, first)

		Convey("the next tick deletes neither, so the job its memory still has live still reads", func() {
			So(s.backupTick(), ShouldBeNil)

			So(checkpointFiles(s.dir)[0], ShouldEqual, first)
			So(walFilesAtOrAfter(s.dir, first)[:len(files)], ShouldResemble, files)

			_, _, err = s.liveJob(jobs[0].Key())
			So(err, ShouldBeNil)

			Convey("and once memory agrees with the log again, the next checkpoint deletes the wal file the "+
				"failed one sealed, which the backup has", func() {
				logCheckpointRenameHook.Store(nil)

				s.mu.Lock()
				delete(s.state.live, k)
				s.mu.Unlock()

				So(s.checkpoint(), ShouldBeNil)
				So(wal.SegmentPath(s.dir, first), shouldNotExist)
			})
		})
	})
}

func TestLogStoreIncrementalBackupSkipsInvalidCheckpoint(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment at the target of a link at the db file, reopened from its "+
		"newest checkpoint past a newer checkpoint file with no valid trailer", t, func() {
		withManualBackupTicks()
		pauseLogFolder()

		logPath, logCtx := managerLogContext(t, ctx)
		cfg := incBackupConfig(t, internal.Production)
		target := filepath.Join(t.TempDir(), "target.db")
		So(os.Symlink(target, cfg.dbFile), ShouldBeNil)

		first, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		addIncTestJobs(ctx, first, "inc invalid a", 5)
		checkpointed(first)
		So(first.backupTick(), ShouldBeNil)
		addIncTestJobs(ctx, first, "inc invalid b", 5)

		newest := checkpointed(first)
		So(first.close(ctx), ShouldBeNil)

		bad := checkpointPath(target, newest+1)
		So(os.WriteFile(bad, []byte("not a checkpoint"), 0o600), ShouldBeNil)

		s := openIncBackupStore(logCtx, cfg)
		So(s.checkpointFrom(), ShouldEqual, newest)

		jobs := addIncTestJobs(ctx, s, "inc invalid c", 5)

		skipped := func() []string {
			return logLinesContaining(readLogFile(t, logPath), checkpointInvalidSkippedLogMsg)
		}

		loggedOnce := func() {
			lines := skipped()
			So(lines, ShouldHaveLength, 1)
			So(lines[0], ShouldContainSubstring, "lvl=warn")
			So(logLineValue(lines[0], "file"), ShouldEqual, checkpointPath(cfg.dbFile, newest+1))
		}

		Convey("a checkpoint deletes it with the files before its cut, logging it at warn under the db file, "+
			"and ticks succeed", func() {
			So(s.checkpoint(), ShouldBeNil)
			So(bad, shouldNotExist)
			So(s.backupTick(), ShouldBeNil)
			So(s.backupTick(), ShouldBeNil)

			So(checkpointFiles(s.dir), ShouldResemble, []uint32{s.checkpointFrom()})
			loggedOnce()
		})

		Convey("while a checkpoint that failed with Refs unswapped keeps it, ticks succeed and log it once, and "+
			"the next checkpoint deletes it", func() {
			undo := divergeLiveJob(ctx, s, jobs[0])

			So(s.checkpoint(), ShouldWrap, errCheckpointRefsUnswapped)

			for range 3 {
				So(s.backupTick(), ShouldBeNil)
			}

			So(bad, shouldExist)
			loggedOnce()

			undo()

			So(s.checkpoint(), ShouldBeNil)
			So(bad, shouldNotExist)
			So(s.backupTick(), ShouldBeNil)
			So(checkpointFiles(s.dir), ShouldResemble, []uint32{s.checkpointFrom()})
			loggedOnce()
		})

		Convey("one that cannot be read fails each tick with the error reading it, logging no skip", func() {
			Reset(func() { So(os.Chmod(bad, 0o600), ShouldBeNil) })

			So(os.Chmod(bad, 0), ShouldBeNil)

			divergeLiveJob(ctx, s, jobs[0])

			So(s.checkpoint(), ShouldWrap, errCheckpointRefsUnswapped)
			So(s.backupTick(), ShouldWrap, fs.ErrPermission)
			So(skipped(), ShouldBeEmpty)
		})
	})
}

// divergeLiveJob deletes job from s, then makes each checkpoint of s put its
// live entry back in memory before swapping Refs, so that the checkpoint fails
// with errCheckpointRefsUnswapped, until the returned func or the end of the
// Convey block undoes it.
func divergeLiveJob(ctx context.Context, s *logStore, job *Job) func() {
	k, err := parseLogKey(job.Key())
	So(err, ShouldBeNil)

	s.mu.RLock()
	stale := *s.state.live[k]
	s.mu.RUnlock()

	So(s.deleteLiveJobs(ctx, []string{job.Key()}), ShouldBeNil)

	diverged := func() error { //nolint:unparam // a logCheckpointRenameHook, which can fail
		s.mu.Lock()
		s.state.live[k] = &stale
		s.mu.Unlock()

		return nil
	}

	logCheckpointRenameHook.Store(&diverged)

	undo := func() {
		logCheckpointRenameHook.CompareAndSwap(&diverged, nil)

		s.mu.Lock()
		delete(s.state.live, k)
		s.mu.Unlock()
	}

	Reset(undo)

	return undo
}

func TestLogStoreIncrementalBackupDamagedLiveCheckpoint(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store with incremental backups at the target of a link at the db file, whose newest "+
		"checkpoint is not yet shipped", t, func() {
		withManualBackupTicks()
		pauseLogFolder()

		cfg := incBackupConfig(t, internal.Production)
		target := filepath.Join(t.TempDir(), "target.db")
		So(os.Symlink(target, cfg.dbFile), ShouldBeNil)

		s := openIncBackupStore(ctx, cfg)

		addIncTestJobs(ctx, s, "inc damaged a", 5)
		checkpointed(s)
		So(s.backupTick(), ShouldBeNil)
		addIncTestJobs(ctx, s, "inc damaged b", 5)

		ckpt := checkpointed(s)
		path := checkpointPath(target, ckpt)

		soCorruptNaming := func(err error, cause error) {
			So(err, ShouldWrap, errStoreCorrupt)
			So(err, ShouldWrap, cause)
			So(err.Error(), ShouldContainSubstring, checkpointPath(cfg.dbFile, ckpt))
		}

		Convey("once its trailer is damaged, each tick and a checkpoint fail with errStoreCorrupt naming its "+
			"file under the db file", func() {
			damageTrailerFrame(path)

			for range 2 {
				soCorruptNaming(s.backupTick(), errCheckpointInvalid)
			}

			addIncTestJobs(ctx, s, "inc damaged c", 5)
			soCorruptNaming(s.checkpoint(), errCheckpointInvalid)
		})

		Convey("once a block is damaged, a checkpoint fails with errStoreCorrupt naming its file under the db "+
			"file", func() {
			f, err := os.Open(path)
			So(err, ShouldBeNil)

			offsets, err := readCheckpointTrailer(f)
			So(errors.Join(err, f.Close()), ShouldBeNil)

			flipByteAt(path, int64(offsets[0])+wal.FrameHeader) //nolint:gosec // an offset

			addIncTestJobs(ctx, s, "inc damaged c", 5)
			soCorruptNaming(s.checkpoint(), wal.ErrBadRef)
		})
	})

	Convey("Given a log store with incremental backups at the target of a link at the db file, whose backup "+
		"lacks VERSION, with folded history in its open segment, and whose only checkpoint has its trailer "+
		"damaged", t, func() {
		withManualBackupTicks()
		pauseLogFolder()

		logPath, logCtx := managerLogContext(t, ctx)
		cfg := incBackupConfig(t, internal.Production)
		target := filepath.Join(t.TempDir(), "target.db")
		So(os.Symlink(target, cfg.dbFile), ShouldBeNil)

		s := openIncBackupStore(logCtx, cfg)

		jobs := addIncTestJobs(ctx, s, "inc damaged live a", 5)
		So(archiveConcurrently(s, jobs, segTestEnd), ShouldBeNil)
		So(s.foldNow(), ShouldBeNil)

		ckpt := checkpointed(s)
		damageTrailerFrame(checkpointPath(target, ckpt))

		sealed := sealedFolded(s)

		Convey("each tick and checkpoint fails with errStoreCorrupt naming its file under the db file, sealing "+
			"no history and logging no skip of it", func() {
			for range 2 {
				err := s.backupTick()
				So(err, ShouldWrap, errStoreCorrupt)
				So(err, ShouldWrap, errCheckpointInvalid)
				So(err.Error(), ShouldContainSubstring, checkpointPath(cfg.dbFile, ckpt))

				err = s.checkpoint()
				So(err, ShouldWrap, errStoreCorrupt)
				So(err.Error(), ShouldContainSubstring, checkpointPath(cfg.dbFile, ckpt))
			}

			So(checkpointPath(target, ckpt), shouldExist)
			So(sealedFolded(s), ShouldResemble, sealed)
			So(logLinesContaining(readLogFile(t, logPath), checkpointInvalidSkippedLogMsg), ShouldBeEmpty)
		})
	})
}

func TestLogStoreIncrementalBackupTicker(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment with a short tick interval", t, func() {
		old := logBackupEvery.Load()
		logBackupEvery.Store(int64(incTestTickEvery))

		Reset(func() { logBackupEvery.Store(old) })

		pauseLogFolder()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		Convey("it backs up on its own, its backup getting VERSION within many intervals", func() {
			addIncTestJobs(ctx, s, "inc ticker", 10)

			So(waitForFile(filepath.Join(cfg.dbBkFile, storeVersionFile), incTestTickWait), ShouldBeTrue)
		})

		Convey("ticks that take longer than the interval are spaced by how long they took", func() {
			gaps := tickGapsWhileShipping(ctx, s)
			So(gaps, ShouldHaveLength, incTestTickGaps)
			So(slices.Min(gaps), ShouldBeGreaterThanOrEqualTo, incTestSlowPut)
		})

		Convey("a close begun once the ticker's timer fired, before its tick began, returns only after that "+
			"tick finished, and no file changes after it returns", func() {
			parked, release := parkNextBackupTick()

			addIncTestJobs(ctx, s, "inc ticker close", 10)
			So(closedWithin(parked, incTestTickWait), ShouldBeTrue)

			var closeErr error

			closeDone := make(chan struct{})

			go func() {
				closeErr = s.close(ctx)
				close(closeDone)
			}()

			So(closedWithin(s.inc.stop, incTestTickWait), ShouldBeTrue)
			So(closedWithin(closeDone, incTestCloseWait), ShouldBeFalse)

			release()

			So(closedWithin(closeDone, incTestTickWait), ShouldBeTrue)

			tickFinished := false

			select {
			case <-s.inc.exited:
				tickFinished = true
			default:
			}

			So(tickFinished, ShouldBeTrue)
			So(closeErr, ShouldBeNil)

			local, backup := storeDirIdentity(t, cfg.dbFile), storeDirIdentity(t, cfg.dbBkFile)

			So(closedWithin(s.inc.exited, incTestTickWait), ShouldBeTrue)
			So(storeDirIdentity(t, cfg.dbFile), ShouldResemble, local)
			So(storeDirIdentity(t, cfg.dbBkFile), ShouldResemble, backup)
		})
	})
}

// waitForFile reports whether path exists within wait, polling for it.
func waitForFile(path string, wait time.Duration) bool {
	deadline := time.Now().Add(wait)

	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return true
		}

		<-time.After(incTestTickEvery)
	}

	return false
}

// parkNextBackupTick makes the ticker's next tick wait, once its timer has
// fired and before it begins, until the returned release is called, which the
// Convey block's end also does, so that a failed test cannot hang its store's
// close. No timeout releases it, so however long the host stalls a test, the
// tick stays parked until the test releases it. parked is closed once that
// tick waits.
func parkNextBackupTick() (parked <-chan struct{}, release func()) {
	parkedCh := make(chan struct{})
	releaseCh := make(chan struct{})

	var parkOnce, releaseOnce sync.Once

	park := func() {
		parkOnce.Do(func() {
			close(parkedCh)

			<-releaseCh
		})
	}

	release = func() { releaseOnce.Do(func() { close(releaseCh) }) }

	logBackupTickHook.Store(&park)

	Reset(func() {
		logBackupTickHook.Store(nil)
		release()
	})

	return parkedCh, release
}

func TestLogStoreIncrementalBackupOfSpentWALFile(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment that has made a backup tick", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		first := addIncTestJobs(ctx, s, "inc spent first", 10)
		So(s.backupTick(), ShouldBeNil)

		Convey("a wal file its writer spends (spec B2) and a tick seals, holding nothing, is in the backup, "+
			"which restores with every job live", func() {
			spent := spendNextWALFile(s, nil)
			second := addAfterSpentWALFile(ctx, s)

			So(s.backupTick(), ShouldBeNil)
			So(backupParts(cfg.dbBkFile, spent), ShouldResemble,
				[]backupPart{{name: backupPartName(spent, 0)}})

			restored := restoredBackup(cfg.dbBkFile)
			So(liveIn(restored, first), ShouldResemble, jobKeys(first))
			So(liveIn(restored, second), ShouldResemble, jobKeys(second))

			So(s.checkpoint(), ShouldBeNil)
			So(s.checkpointFrom(), ShouldBeGreaterThan, spent)
			So(s.backupTick(), ShouldBeNil)
			So(wal.SegmentPath(cfg.dbFile, spent), shouldNotExist)

			So(s.close(ctx), ShouldBeNil)
		})

		Convey("a spent wal file just before the store's first local one, held by the backup as its empty part, "+
			"leaves the backup continued after a crash, so the next run's first tick does not start it again, "+
			"and it restores with every job live", func() {
			spent := spendNextWALFile(s, nil)
			second := addAfterSpentWALFile(ctx, s)

			So(s.backupTick(), ShouldBeNil)
			So(backupParts(cfg.dbBkFile, spent), ShouldResemble,
				[]backupPart{{name: backupPartName(spent, 0)}})

			So(s.checkpoint(), ShouldBeNil)

			files, errw := walFileNumbers(cfg.dbFile)
			So(errw, ShouldBeNil)
			So(files[0], ShouldEqual, spent+1)

			prevFile, _, whole, errh := s.walHeader(files[0])
			So(errh, ShouldBeNil)
			So(whole, ShouldBeTrue)
			So(prevFile, ShouldEqual, spent-1)

			closeAsCrashed(ctx, s)

			capture := captureLogsAtLevel("warn")
			reopened := openIncBackupStore(ctx, cfg)
			rec := recordBackupOps(reopened)

			So(reopened.backupTick(), ShouldBeNil)
			So(capture.String(), ShouldNotContainSubstring, backupStartedAgainLogMsg)
			So(opsNamed(rec.recorded(), "remove", func(name string) bool { return name == storeVersionFile }),
				ShouldBeEmpty)

			restored := restoredBackup(cfg.dbBkFile)
			So(liveIn(restored, first), ShouldResemble, jobKeys(first))
			So(liveIn(restored, second), ShouldResemble, jobKeys(second))
		})

		Convey("a backup lacking the empty part of a spent wal file just before the store's first local one "+
			"is not continued by it, so the next run's first tick starts it again, and it restores with every "+
			"job live", func() {
			spent := spendNextWALFile(s, nil)
			second := addAfterSpentWALFile(ctx, s)

			So(s.backupTick(), ShouldBeNil)
			So(s.checkpoint(), ShouldBeNil)
			closeAsCrashed(ctx, s)

			So(os.Remove(filepath.Join(cfg.dbBkFile, backupPartName(spent, 0))), ShouldBeNil)

			capture := captureLogsAtLevel("warn")
			reopened := openIncBackupStore(ctx, cfg)

			So(reopened.backupTick(), ShouldBeNil)
			So(capture.String(), ShouldContainSubstring, backupStartedAgainLogMsg)

			restored := restoredBackup(cfg.dbBkFile)
			So(liveIn(restored, first), ShouldResemble, jobKeys(first))
			So(liveIn(restored, second), ShouldResemble, jobKeys(second))
		})

		Convey("a spent wal file holding a torn header, in a backup that is a copy of the store directory, "+
			"which recovery then truncates to empty, is in the backup whatever op of the first tick after "+
			"a crash ends it at, so the backup restores with every job live", func() {
			spent := spendNextWALFile(s, make([]byte, wal.FrameHeader))
			second := addAfterSpentWALFile(ctx, s)

			So(s.close(ctx), ShouldBeNil)
			So(os.RemoveAll(cfg.dbBkFile), ShouldBeNil)
			So(os.CopyFS(cfg.dbBkFile, os.DirFS(cfg.dbFile)), ShouldBeNil)
			So(walFileSizes(cfg.dbBkFile)[spent], ShouldEqual, wal.FrameHeader)

			all := slices.Concat(first, second)

			crashAtEachFirstTickOp(ctx, t, cfg, func(s *logStore) {
				So(walFileSizes(s.dir)[spent], ShouldEqual, 0)
				So(s.recoveryCuts, ShouldResemble, map[uint32]int64{spent: 0})
			}, func(_ *logStore, crashCfg storeConfig, _ []string, _ bool) {
				inspector, closeFiles, erri := openLogBackupFileInspector(crashCfg.dbBkFile)
				So(erri, ShouldBeNil)

				restored, ok := inspector.(*logStore)
				So(ok, ShouldBeTrue)

				live := liveIn(restored, all)

				So(closeFiles(), ShouldBeNil)
				So(live, ShouldResemble, jobKeys(all))
			})
		})
	})
}

// spendNextWALFile makes the next wal file s's writer opens one it spends
// (spec B2), by making a file of that number holding content first, so the
// writer's exclusive create fails. A checkpoint then has the writer try it,
// and its failure is the writer's. It returns the spent file's number.
func spendNextWALFile(s *logStore, content []byte) uint32 {
	durFile, _ := s.w.Durable()
	spent := durFile + 1

	So(os.WriteFile(wal.SegmentPath(s.dir, spent), content, dbFilePermission), ShouldBeNil)
	So(s.checkpoint(), ShouldNotBeNil)

	return spent
}

// addAfterSpentWALFile adds 10 jobs to s once its writer has moved past the
// wal file it spent, retrying while the writer's failure fails the adds, and
// returns them.
func addAfterSpentWALFile(ctx context.Context, s *logStore) []*Job {
	for i := range incTestCrashPoints {
		jobs := testLogJobs(fmt.Sprintf("inc spent second %d", i), incTestRepGroup, 10)
		if _, err := s.storeNewJobsGuarded(ctx, jobs, false, nil); err == nil {
			return jobs
		}
	}

	So("no add succeeded after the spent wal file", ShouldBeEmpty)

	return nil
}

func TestLogStoreIncrementalBackupAfterRestore(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment holding 5 jobs", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s, err := openLogStoreLocked(ctx, cfg)
		So(err, ShouldBeNil)

		before := addIncTestJobs(ctx, s, "inc restore before", 5)

		reopenedBacksUp := func() {
			reopened, erro := openLogStoreLocked(ctx, cfg)
			So(erro, ShouldBeNil)

			after := addIncTestJobs(ctx, reopened, "inc restore after", 5)
			So(reopened.close(ctx), ShouldBeNil)

			restored := restoredBackup(cfg.dbBkFile)
			So(liveIn(restored, before), ShouldResemble, jobKeys(before))
			So(liveIn(restored, after), ShouldResemble, jobKeys(after))
		}

		Convey("restored from a self-contained backup of it at its db file, with no backup, it goes on "+
			"backing up, its close leaving a backup with all 10 jobs live", func() {
			tarPath := filepath.Join(filepath.Dir(cfg.dbFile), "self-contained.tar")
			f, errc := os.Create(tarPath)
			So(errc, ShouldBeNil)
			So(s.backup(f), ShouldBeNil)
			So(f.Close(), ShouldBeNil)
			So(s.close(ctx), ShouldBeNil)
			So(os.RemoveAll(cfg.dbBkFile), ShouldBeNil)
			So(os.RemoveAll(cfg.dbFile), ShouldBeNil)
			So(os.Rename(tarPath, cfg.dbFile), ShouldBeNil)

			reopenedBacksUp()
		})

		Convey("restored from its backup for a missing db file, it goes on backing up, its close leaving a "+
			"backup with all 10 jobs live", func() {
			So(s.close(ctx), ShouldBeNil)
			So(os.RemoveAll(cfg.dbFile), ShouldBeNil)

			reopenedBacksUp()
		})

		Convey("restored from its backup for a corrupt db file, it goes on backing up, its close leaving a "+
			"backup with all 10 jobs live", func() {
			So(s.close(ctx), ShouldBeNil)
			So(os.RemoveAll(cfg.dbFile), ShouldBeNil)
			writeGarbage(cfg.dbFile)

			reopenedBacksUp()
		})
	})
}

func TestLogStoreRestoreAfterCrashMidSegmentPut(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store in production deployment whose backup holds a sealed segment of 10 completions "+
		"and 10 more jobs live, and the backup as a crash left it partway through putting the segment "+
		"those 10 then completed in", t, func() {
		withManualBackupTicks()
		pauseLogFolder()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)

		first := addIncTestJobs(ctx, s, "inc crash put first", 10)
		archiveIncTestJobs(s, first)
		foldOverlay(s)

		later := addIncTestJobs(ctx, s, "inc crash put later", 10)
		So(s.backupTick(), ShouldBeNil)

		crashed := filepath.Join(t.TempDir(), "crashed")
		So(os.CopyFS(crashed, os.DirFS(cfg.dbBkFile)), ShouldBeNil)

		archiveIncTestJobs(s, later)
		So(s.foldNow(), ShouldBeNil)

		open := s.segs().open
		So(open, ShouldNotBeNil)

		putSoFar := open.mark().end

		So(s.sealNow(), ShouldBeNil)

		sealed, err := os.ReadFile(histSegmentPath(s.dir, open.seg.n))
		So(err, ShouldBeNil)
		So(len(sealed), ShouldBeGreaterThan, putSoFar)

		staged := filepath.Join(crashed, filepath.Base(histSegmentPath("", open.seg.n))+storeTmpExt)
		So(os.WriteFile(staged, sealed[:putSoFar], dbFilePermission), ShouldBeNil)

		Convey("a restore from it holds the first 10 complete and the later 10 live, as the backup "+
			"stood before the crashed put", func() {
			restored := restoredBackup(crashed)

			So(completeWithCmd(restored, first), ShouldResemble, jobKeys(first))
			So(liveIn(restored, later), ShouldResemble, jobKeys(later))
			So(completeWithCmd(restored, later), ShouldBeEmpty)
		})
	})
}

// TestLogStoreRestoreLeavesOutSegmentTmp proves that a restore from a store
// backup leaves out a sealed segment's .tmp, as a put a crash cut short leaves
// it, so the restored store does not take it as its open history segment,
// holding history past the backup's log.
func TestLogStoreRestoreLeavesOutSegmentTmp(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a closed store whose directory backup holds sealed segments 1 to 3, copied aside", t, func() {
		pauseLogFolder()
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		done := closedBackedStoreOfSegments(ctx, cfg, 3)

		older := filepath.Join(t.TempDir(), "older")
		So(os.CopyFS(older, os.DirFS(cfg.dbBkFile)), ShouldBeNil)

		Convey("and the store then sealing segment 4 of 20 more completions, a copy of which is put in the "+
			"older backup as 4's .tmp, a restore from it holds the first 60 completions and none of the 20", func() {
			s, err := openLogStoreLocked(ctx, cfg)
			So(err, ShouldBeNil)

			more := addIncTestJobs(ctx, s, "inc tmp batch 4", compactBackedJobs)
			archiveIncTestJobs(s, more)
			foldOverlay(s)
			So(s.close(ctx), ShouldBeNil)

			seg, err := os.ReadFile(histSegmentPath(cfg.dbFile, 4))
			So(err, ShouldBeNil)
			So(os.WriteFile(filepath.Join(older, histName(4)+storeTmpExt), seg, dbFilePermission), ShouldBeNil)

			capture := captureLogsAtLevel("warn")

			Reset(clog.ToDefault)

			restored := restoredBackup(older)
			So(completeWithCmd(restored, done), ShouldResemble, jobKeys(done))
			So(completeWithCmd(restored, more), ShouldBeEmpty)
			So(logLinesContaining(capture.String(), restoreForeignSkippedLogMsg), ShouldBeEmpty)
		})
	})
}

// TestLogStoreBackupTickRefusalsUnderName proves that a tick's refusal of
// something other than a regular file at a name it writes in the store's
// directory names it under the db file as configured, not the target of a
// symbolic link at it, as the open's refusal does.
func TestLogStoreBackupTickRefusalsUnderName(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store backed up to S3 at the target of a symbolic link at the db file", t, func() {
		withManualBackupTicks()
		withFakeS3Objects()

		cfg := incBackupConfig(t, internal.Development)
		target := filepath.Join(t.TempDir(), "target.db")
		So(os.Symlink(target, cfg.dbFile), ShouldBeNil)
		cfg.dbBkFile = storeWipeS3Backup
		cfg.forceBackups = true

		s := openIncBackupStore(ctx, cfg)
		addIncTestJobs(ctx, s, "tick names", 3)

		Convey("a tick refuses a dangling symbolic link put at its upload name, naming it under the db file",
			func() {
				So(s.checkpoint(), ShouldBeNil)
				So(os.Symlink(filepath.Join(t.TempDir(), "absent"), filepath.Join(target, backupUploadName)),
					ShouldBeNil)

				err := s.backupTick()
				So(err, ShouldWrap, errStoreNameTaken)
				So(err.Error(), ShouldEqual, errStoreNameTaken.Error()+": "+
					filepath.Join(cfg.dbFile, backupUploadName)+"; move them aside")
			})

		Convey("once ticked and reopened with a file put at its backup stage's name, the first tick refuses "+
			"it, naming it under the db file", func() {
			So(s.backupTick(), ShouldBeNil)
			So(s.close(ctx), ShouldBeNil)

			plantFileHolding(filepath.Join(target, backupStageName), "precious")

			reopened := openIncBackupStore(ctx, cfg)

			err := reopened.backupTick()
			So(err, ShouldWrap, errBackupStageTaken)
			So(err.Error(), ShouldEqual, errBackupStageTaken.Error()+": "+filepath.Join(cfg.dbFile, backupStageName))
		})
	})
}

func TestLogStoreIncrementalBackupWarningsNameFiles(t *testing.T) {
	ctx := context.Background()

	Convey("Given a log store in production deployment that has made a backup directory", t, func() {
		withManualBackupTicks()

		cfg := incBackupConfig(t, internal.Production)
		s := openIncBackupStore(ctx, cfg)
		addIncTestJobs(ctx, s, "inc names", 3)
		So(s.backupTick(), ShouldBeNil)

		capture := captureLogsAtLevel("warn")

		Convey("its tick warnings name that directory and the files they are about as they are named on disk, "+
			"with no shipped folded file while no history segment has been shipped",
			func() {
				So(s.inc.shippedFolded(), ShouldResemble, historyPos{})

				s.warnSegmentsKept([]uint32{0x1a})
				So(s.startBackupAgain(0x1b), ShouldBeNil)
				s.keepCheckpoint(0x1c, historyPos{file: 0x1d, off: 1})

				logged := capture.String()
				So(logged, ShouldContainSubstring, "backup directory "+cfg.dbBkFile)
				So(logged, ShouldNotContainSubstring, "backup file")
				So(logged, ShouldContainSubstring, filepath.Base(histSegmentPath("", 0x1a)))
				So(logged, ShouldContainSubstring, "first_wal_file="+wal.SegmentPath("", 0x1b))
				So(logged, ShouldContainSubstring, "checkpoint="+filepath.Base(checkpointPath("", 0x1c)))
				So(logged, ShouldContainSubstring, "hist_from_file="+wal.SegmentPath("", 0x1d))

				kept := logLinesContaining(logged, backupCheckpointKeptLogMsg)
				So(kept, ShouldHaveLength, 1)
				So(logLineValue(kept[0], "folded_file"), ShouldEqual, "none")
				So(logLineValue(kept[0], "folded_offset"), ShouldBeEmpty)
			})

		Convey("its kept checkpoint warning names the shipped history's folded file and offset once a history "+
			"segment has been shipped", func() {
			So(s.flush(), ShouldBeNil)
			So(s.backupTick(), ShouldBeNil)

			shipped := s.inc.shippedFolded()
			So(shipped.file, ShouldBeGreaterThan, 0)

			s.keepCheckpoint(0x1c, historyPos{file: 0x1d, off: 1})

			kept := logLinesContaining(capture.String(), backupCheckpointKeptLogMsg)
			So(kept, ShouldHaveLength, 1)
			So(logLineValue(kept[0], "folded_file"), ShouldEqual, wal.SegmentPath("", shipped.file))
			So(logLineValue(kept[0], "folded_offset"), ShouldEqual, strconv.FormatUint(shipped.off, 10))
		})
	})
}
