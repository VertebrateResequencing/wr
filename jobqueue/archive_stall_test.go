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
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/VertebrateResequencing/wr/queue"
	. "github.com/smartystreets/goconvey/convey"
)

// This file covers .docs/bugfixes/260928-archive-stall-rerun.md: a job whose
// command exited 0 ran again, with no manager crash, because its archive was
// waiting on a stalled database commit. The manager marked a job Exited when it
// accepted the runner's success report, before the archive's write was
// durable, and its TTR callback sent every Exited job in the run queue to the
// delay queue as if it had been released. The runner stops touching once its
// command ends, so a commit that stalled for longer than the TTR (the 1m52s one
// in prodsim-1790591410, when the database's filesystem filled up) let the job
// time out, go through delay to ready and be reserved by a fresh runner while
// the first run's archive was still queued.

const (
	// archiveStallTTR is the manager's ItemTTR in these tests: short, so the
	// stall below outlasts it several times over.
	archiveStallTTR = time.Second

	// archiveStallHold is how long the archive's write is kept from being
	// durable, its wal syncs held: several TTRs plus the delay, so a job the TTR
	// callback lets go has time to come back through ready and be reserved
	// again.
	archiveStallHold = 5 * time.Second

	// archiveStallReserveWait is how long each attempt by the second runner to
	// reserve the job waits.
	archiveStallReserveWait = 200 * time.Millisecond

	// archiveStallExecuteWait bounds how long the first run's Execute is given to
	// return once the stall is released.
	archiveStallExecuteWait = 30 * time.Second

	// archiveStallRepGroup names the one job these tests add.
	archiveStallRepGroup = "archive_stall"
)

// waitForServerJob reports whether the server's copy of the keyed job satisfies
// cond, which is called with the job read-locked, within timeout.
func waitForServerJob(server *Server, key string, timeout time.Duration, cond func(*Job) bool) bool {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		if serverJobMeets(server, key, cond) {
			return true
		}

		time.Sleep(startDurabilityPollTime)
	}

	return false
}

// serverJobMeets reports whether the server's copy of the keyed job exists and
// satisfies cond, which is called with the job read-locked.
func serverJobMeets(server *Server, key string, cond func(*Job) bool) bool {
	item, err := server.q.Get(key)
	if err != nil {
		return false
	}

	job, ok := item.Data().(*Job)
	if !ok {
		return false
	}

	job.RLock()
	defer job.RUnlock()

	return cond(job)
}

// failArmedWALSyncs installs, for the rest of the Convey block, a wal sync hook
// that fails each sync of a log store's segment with EIO while the returned
// flag is set, as a failing disk would, so the writes in that batch fail. Call
// it before the server opens its store: a wal writer copies the hook when made.
func failArmedWALSyncs() *atomic.Bool {
	var armed atomic.Bool

	Reset(wal.SetTestSyncHook(func(path string) error {
		if armed.Load() && strings.HasSuffix(path, wal.SegmentExt) {
			return syscall.EIO
		}

		return nil
	}))

	return &armed
}

// TestKillLostRunLeavesPendingArchive proves that neither confirming a lost run
// dead nor a user's kill releases the job while a successful completion of it is
// being archived: the command has exited 0, so releasing it would run it again.
// It also proves that an archive whose write fails does not leave that hold in
// place, so the job cannot be stuck in the run queue for ever.
func TestKillLostRunLeavesPendingArchive(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a reserved job that the manager has declared lost", t, func() {
		_, serverConfig, addr, standardReqs, clientConnectTime := startDurabilityConfig(t)

		failSyncs := failArmedWALSyncs()

		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		inserts, _, err := jq.Add([]*Job{{
			Cmd: "echo archive stall kill", Cwd: testCwd, RepGroup: archiveStallRepGroup,
			ReqGroup: archiveStallRepGroup, Requirements: standardReqs, Retries: 3,
		}}, os.Environ(), true)
		So(err, ShouldBeNil)
		So(inserts, ShouldEqual, 1)

		reserved, err := jq.Reserve(2 * time.Second)
		So(err, ShouldBeNil)
		So(reserved, ShouldNotBeNil)

		item, err := server.q.Get(reserved.Key())
		So(err, ShouldBeNil)

		job, ok := item.Data().(*Job)
		So(ok, ShouldBeTrue)

		lose := func(archivesPending int) pinnedBehaviours {
			job.Lock()
			defer job.Unlock()

			job.Lost = true
			job.archivesPending = archivesPending

			return job.pinBehavioursLocked()
		}

		Convey("killing it leaves it in the run queue while its archive is pending", func() {
			released, errk := server.killLostRun(ctx, lose(1))
			So(errk, ShouldBeNil)
			So(released, ShouldBeFalse)
			So(item.Stats().State, ShouldEqual, queue.ItemStateRun)
		})

		Convey("killing it releases it when no archive is pending", func() {
			released, errk := server.killLostRun(ctx, lose(0))
			So(errk, ShouldBeNil)
			So(released, ShouldBeTrue)
			So(item.Stats().State, ShouldNotEqual, queue.ItemStateRun)
		})

		Convey("a user's kill neither marks nor releases it while its archive is pending", func() {
			lose(1)

			killed, errk := server.killJob(ctx, reserved.Key())
			So(errk, ShouldBeNil)
			So(killed, ShouldBeFalse)
			So(item.Stats().State, ShouldEqual, queue.ItemStateRun)

			job.RLock()
			defer job.RUnlock()

			So(job.killCalled, ShouldBeFalse)
		})

		Convey("an archive whose write fails releases its hold, so a TTR expiry can release the job", func() {
			job.Lock()
			job.StartTime = time.Now()
			job.Unlock()

			failSyncs.Store(true)

			_, srerr, _ := server.handleArchive(ctx, &clientRequest{
				Method: "jarchive", Keys: []string{reserved.Key()}, ClientID: jq.clientid,
				JobEndState: &JobEndState{Exited: true, EndTime: time.Now()},
			})

			failSyncs.Store(false)

			So(srerr, ShouldEqual, ErrDBError)
			So(item.Stats().State, ShouldEqual, queue.ItemStateRun)
			So(serverJobMeets(server, reserved.Key(), func(j *Job) bool {
				return j.Exited && !j.archivePendingLocked()
			}), ShouldBeTrue)
			So(server.ttrCallback(ctx, job), ShouldEqual, queue.SubQueueDelay)
		})
	})
}
