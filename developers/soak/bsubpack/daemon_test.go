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

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

var (
	errTestRefused    = errors.New("test LSF refuses jobs")
	errTestClientGone = errors.New("test client has gone")
)

const (
	testSlots = 2
	testWait  = 30 * time.Second
	testPoll  = 50 * time.Millisecond
	testHost  = "testhost"
	stateWait = 2*syncWait + minSyncGap // an agent's sync and the next
	firstID   = "900000001"
	secondID  = "900000002"

	// savingSlowElements finished elements make a save take long enough to
	// race an agent's sync.
	savingSlowElements = 400000
	submittedHome      = "/submitted/home"
	sleepingCmd        = "echo $LSB_JOBID $LSB_JOBINDEX $LSB_JOBNAME > %[1]s/$LSB_JOBID.$LSB_JOBINDEX.env; " +
		"echo $BSUBPACK_PACK > %[1]s/$LSB_JOBID.$LSB_JOBINDEX.pack; echo $$ > %[1]s/$LSB_JOBID.$LSB_JOBINDEX.pid; " +
		"exec sleep 60"
)

func TestDaemonNeedsToken(t *testing.T) {
	Convey("A request to the daemon without its token is refused", t, func() {
		d := newDaemon(&settings{dir: t.TempDir()}, nil, slog.New(slog.DiscardHandler))
		d.token = "secret"

		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/status",
			strings.NewReader("{}"))
		d.mux().ServeHTTP(rec, req)
		So(rec.Code, ShouldEqual, http.StatusForbidden)
	})
}

func TestLockDir(t *testing.T) {
	Convey("Given a work dir whose daemon lock is held", t, func() {
		dir := t.TempDir()
		unlock, err := lockDir(dir)
		So(err, ShouldBeNil)

		Reset(unlock)

		Convey("a second daemon's lockDir returns errLocked at once, so it exits rather than waiting", func() {
			done := make(chan error, 1)

			go func() {
				_, errl := lockDir(dir)
				done <- errl
			}()

			select {
			case errl := <-done:
				So(errl, ShouldWrap, errLocked)
			case <-time.After(testWait):
				So("lockDir waited for the held lock", ShouldBeBlank)
			}
		})
	})
}

func TestComparePackIDs(t *testing.T) {
	Convey("comparePackIDs orders by array id, then by index numerically", t, func() {
		So(comparePackIDs("5[2]", "5[10]"), ShouldBeLessThan, 0)
		So(comparePackIDs("5[10]", "5[2]"), ShouldBeGreaterThan, 0)
		So(comparePackIDs("5[10]", "6[2]"), ShouldBeLessThan, 0)
		So(comparePackIDs("5[2]", "5[2]"), ShouldEqual, 0)
	})
}

func TestWaitOffPacksHonoursLimit(t *testing.T) {
	Convey("waitOffPacks returns after its limit with an element still on a pack whose agent never reports",
		t, func() {
			d := newDaemon(&settings{}, nil, slog.New(slog.DiscardHandler))
			e := &element{ID: firstFakeID, State: stateRun, Pack: "1[1]"}
			d.st.Elements[e.key()] = e

			done := make(chan struct{})

			go func() {
				d.waitOffPacks(context.Background(), testPoll)
				close(done)
			}()

			select {
			case <-done:
				So(d.onPackCount(), ShouldEqual, 1)
			case <-time.After(testWait):
				So("waitOffPacks waited past its limit", ShouldBeBlank)
			}
		})
}

// testLauncher runs packs as in-process agents, and lets a test say a pack
// ended as LSF would.
type testLauncher struct {
	set    *settings
	mu     sync.Mutex
	seq    int
	packs  map[string]*testPack
	refuse bool // submit fails, as when LSF takes no more jobs
}

type testPack struct {
	cancel context.CancelFunc
	done   chan struct{}
	ended  bool
}

func (l *testLauncher) submit(_ context.Context, n int, _ string) ([]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.refuse {
		return nil, errTestRefused
	}

	l.seq++

	ids := make([]string, 0, n)

	for i := range n {
		id := fmt.Sprintf("%d[%d]", 1000+l.seq, i+1)
		ids = append(ids, id)

		a := newAgent(l.set, id, testHost)
		a.grace = 200 * time.Millisecond
		a.log = slog.New(slog.DiscardHandler)

		ctx, cancel := context.WithCancel(context.Background())
		p := &testPack{cancel: cancel, done: make(chan struct{})}
		l.packs[id] = p

		go func() {
			a.run(ctx)
			close(p.done)
		}()
	}

	return ids, nil
}

func (l *testLauncher) states(_ context.Context, ids []string) (map[string]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	states := map[string]string{}

	for _, id := range ids {
		p := l.packs[id]
		if p == nil {
			continue
		}

		states[id] = stateRun

		select {
		case <-p.done:
			states[id] = stateDone
		default:
		}

		if p.ended {
			states[id] = stateExit
		}
	}

	return states, nil
}

func (l *testLauncher) kill(_ context.Context, ids []string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for _, id := range ids {
		if p := l.packs[id]; p != nil {
			p.cancel()
		}
	}
}

// refuseSubmits makes later submits fail.
func (l *testLauncher) refuseSubmits() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.refuse = true
}

// endPack makes the pack look ended to states, as LSF says of a killed job.
func (l *testLauncher) endPack(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.packs[id].ended = true
}

func (l *testLauncher) ids() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	ids := make([]string, 0, len(l.packs))
	for id := range l.packs {
		ids = append(ids, id)
	}

	return ids
}

// stopAll ends every agent and waits for them, so no element's process is
// left behind.
func (l *testLauncher) stopAll() {
	l.mu.Lock()
	packs := make([]*testPack, 0, len(l.packs))

	for _, p := range l.packs {
		p.cancel()
		packs = append(packs, p)
	}
	l.mu.Unlock()

	for _, p := range packs {
		select {
		case <-p.done:
		case <-time.After(testWait):
		}
	}
}

func TestDaemonCrash(t *testing.T) {
	Convey("Given a bsubpack daemon that saves its state only hourly", t, func() {
		r := newTestRigSaving(t, t.TempDir(), 10, time.Hour)
		Reset(r.cleanup)

		statePath := filepath.Join(r.set.dir, stateFile)

		Convey("a runner bsubbed just before the daemon crashes keeps running under the restarted daemon", func() {
			resp := r.bsubSleepers("wrp_c[1]")
			So(resp.Exit, ShouldEqual, 0)

			// what a daemon killed the moment it replied leaves on disk
			saved, errRead := os.ReadFile(statePath)

			So(waitFor(func() bool { return r.pidOf(1) > 0 && r.stateOf(firstID+"[1]") == stateRun }), ShouldBeTrue)

			pid := r.pidOf(1)

			So(r.stopDaemon(), ShouldBeNil)

			if errRead == nil {
				So(os.WriteFile(statePath, saved, fileMode), ShouldBeNil)
			} else {
				So(os.Remove(statePath), ShouldBeNil)
			}

			r.launcher.refuseSubmits()
			r.start(t)

			So(waitFor(func() bool { return r.stateOf(firstID+"[1]") == stateRun || !alive(pid) }), ShouldBeTrue)
			time.Sleep(stateWait)
			So(alive(pid), ShouldBeTrue)
			So(r.stateOf(firstID+"[1]"), ShouldEqual, stateRun)
		})

		Convey("a bsub whose job cannot be saved fails, and its job never runs", func() {
			So(os.Chmod(r.set.dir, 0o500), ShouldBeNil)
			Reset(func() { os.Chmod(r.set.dir, 0o700) }) //nolint:errcheck // best effort

			resp := r.bsubSleepers("wrp_f[1]")
			So(resp.Exit, ShouldEqual, exitLSF)
			So(resp.Stderr, ShouldContainSubstring, "saving")
			So(r.stateOf(firstID+"[1]"), ShouldEqual, stateExit)

			time.Sleep(stateWait)
			So(r.envOf(firstID, 1), ShouldBeEmpty)
		})

		Convey("a bsub whose save fails while a pack is up and idle, its agent waiting for news, fails, and "+
			"its job never runs", func() {
			So(r.bsubSleepers("wrp_a[1]").Exit, ShouldEqual, 0)
			So(waitFor(func() bool { return r.stateOf(firstID+"[1]") == stateRun }), ShouldBeTrue)
			time.Sleep(stateWait) // the agent's syncs settle into waiting for news

			// finished elements make the save's write take long enough for the
			// agent to be handed the new job, were it queued before the save
			r.d.mu.Lock()
			now := time.Now()

			for i := range int64(savingSlowElements) {
				e := &element{ID: 1 + i, State: stateDone, End: now, Order: uint64(i)}
				r.d.st.Elements[e.key()] = e
			}
			r.d.mu.Unlock()

			// the save's write succeeds but its rename fails
			So(os.Remove(statePath), ShouldBeNil)
			So(os.MkdirAll(filepath.Join(statePath, "x"), 0o700), ShouldBeNil)

			resp := r.bsubSleepers("wrp_b[1]")
			So(resp.Exit, ShouldEqual, exitLSF)
			So(resp.Stderr, ShouldContainSubstring, "saving")
			So(r.stateOf(secondID+"[1]"), ShouldEqual, stateExit)

			time.Sleep(stateWait)
			So(r.envOf(secondID, 1), ShouldBeEmpty)
		})
	})

	Convey("Given a bsubpack daemon whose saved state holds an up pack", t, func() {
		set := &settings{dir: t.TempDir(), slots: testSlots, maxPacks: 10, queue: defaultQueue, packMaxAge: time.Hour}
		d := newDaemon(set, &recLauncher{}, slog.New(slog.DiscardHandler))
		d.st.Packs[upPack] = &pack{ID: upPack, State: packUp, Slots: testSlots, Started: time.Now()}
		d.dirty = true
		So(d.save(), ShouldBeNil)

		Convey("a pack closed on its agent's exit is in the next periodic save, so a daemon that crashes after "+
			"it restarts with the pack closed", func() {
			resp := d.sync(context.Background(), &syncReq{Pack: upPack, Host: testHost, Slots: testSlots,
				Exiting: true})
			So(resp.Exit, ShouldBeTrue)
			So(d.save(), ShouldBeNil)

			restarted := newDaemon(set, &recLauncher{}, slog.New(slog.DiscardHandler))
			So(restarted.load(), ShouldBeNil)
			So(restarted.st.Packs, ShouldContainKey, upPack)
			So(restarted.st.Packs[upPack].State, ShouldEqual, packClosed)
		})
	})
}

// newTestRigSaving is newTestRig with the daemon's periodic save every
// saveEvery.
func newTestRigSaving(t *testing.T, dir string, maxPacks int, saveEvery time.Duration) *testRig {
	t.Helper()

	set := &settings{
		dir: dir, slots: testSlots, slotMemMB: 1, packMemMB: testSlots, packCores: 1, maxPacks: maxPacks,
		agentIdle: 300 * time.Millisecond, packMaxAge: time.Hour, keepFinished: time.Hour, daemonIdle: time.Hour,
	}

	r := &testRig{
		set: set, launcher: &testLauncher{set: set, packs: map[string]*testPack{}}, outDir: t.TempDir(),
		saveEvery: saveEvery,
	}
	r.start(t)

	return r
}

// failingWriter is an http.ResponseWriter whose client has gone: every write
// fails. It counts the status codes set after the first write.
type failingWriter struct {
	header           http.Header
	wrote            bool
	headersAfterBody int
}

func (w *failingWriter) Header() http.Header { return w.header }

func (w *failingWriter) Write([]byte) (int, error) {
	w.wrote = true

	return 0, errTestClientGone
}

func (w *failingWriter) WriteHeader(int) {
	if w.wrote {
		w.headersAfterBody++
	}
}

func TestEncodeJSON(t *testing.T) {
	Convey("A reply to a client that has gone sets no status after writing its body", t, func() {
		w := &failingWriter{header: http.Header{}}

		encodeJSON(w, cmdResp{Stdout: "Job <1> is submitted to queue <normal>.\n"})
		So(w.wrote, ShouldBeTrue)
		So(w.headersAfterBody, ShouldEqual, 0)
	})
}

// testRig is a daemon serving a temp work dir, with its launcher.
type testRig struct {
	set       *settings
	launcher  *testLauncher
	d         *daemon
	cancel    context.CancelFunc
	served    chan error
	outDir    string
	saveEvery time.Duration
}

func newTestRig(t *testing.T, dir string, maxPacks int) *testRig {
	t.Helper()

	return newTestRigSaving(t, dir, maxPacks, 100*time.Millisecond)
}

func (r *testRig) start(t *testing.T) {
	t.Helper()

	d := newDaemon(r.set, r.launcher, slog.New(slog.DiscardHandler))
	r.d = d
	d.every = loopIntervals{save: r.saveEvery, provision: 100 * time.Millisecond,
		poll: 200 * time.Millisecond, prune: time.Hour}

	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	// a previous daemon's address must not be taken for this one's
	os.Remove(filepath.Join(r.set.dir, addrFile))

	ctx, cancel := context.WithCancel(context.Background())
	r.cancel, r.served = cancel, make(chan error, 1)

	go func() { r.served <- d.serveOn(ctx, ln) }()

	waitFor(func() bool {
		_, _, err := readEndpoint(r.set.dir)

		return err == nil
	})
}

// stopDaemon stops the daemon (not the agents) and waits for it to save.
func (r *testRig) stopDaemon() error {
	r.cancel()

	select {
	case err := <-r.served:
		return err
	case <-time.After(testWait):
		return context.DeadlineExceeded
	}
}

func (r *testRig) cleanup() {
	r.launcher.stopAll()
	r.stopDaemon() //nolint:errcheck // already stopped is fine
}

// fake runs a fake LSF command against the rig's daemon.
func (r *testRig) fake(name string, args ...string) cmdResp {
	var resp cmdResp

	req := cmdReq{
		Name: name, Args: args, User: "tester", Host: "submithost", Cwd: r.outDir,
		Env: []string{"PATH=/usr/bin:/bin", "HOME=" + submittedHome},
	}
	if err := callDaemon(context.Background(), r.set, "/cmd", req, &resp, false, testWait); err != nil {
		return cmdResp{Stderr: err.Error(), Exit: -1}
	}

	return resp
}

func (r *testRig) bsubSleepers(spec string) cmdResp {
	return r.fake(cmdBsub, "-q", "normal", "-M", "100", "-R", "select[mem>100] rusage[mem=100] span[hosts=1]",
		"-J", spec, "-o", os.DevNull, "-e", os.DevNull, fmt.Sprintf(sleepingCmd, r.outDir))
}

// states returns "key=STAT" for every element bjobs -a reports.
func (r *testRig) states() string {
	return strings.TrimSpace(r.fake(cmdBjobs, "-a", "-o", "jobid jobindex stat", optNoHeader).Stdout)
}

func (r *testRig) stateOf(key string) string {
	f := strings.Fields(r.fake(cmdBjobs, "-w", optNoHeader, key).Stdout)
	if len(f) < bjobsMinCols {
		return ""
	}

	return f[2]
}

// pidOf returns the pid of element index of the first array.
func (r *testRig) pidOf(index int) int {
	pid, _ := strconv.Atoi(r.fileOf(firstID, index, "pid")) //nolint:errcheck // 0 if not written yet

	return pid
}

func (r *testRig) envOf(id string, index int) string {
	return r.fileOf(id, index, "env")
}

// fileOf returns what sleepingCmd wrote to the element's file with the given
// suffix, or "" if it has not.
func (r *testRig) fileOf(id string, index int, suffix string) string {
	path := filepath.Join(r.outDir, fmt.Sprintf("%s.%d.%s", id, index, suffix))
	data, _ := os.ReadFile(path) //nolint:errcheck // none yet

	return strings.TrimSpace(string(data))
}

func fileExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

func waitFor(cond func() bool) bool {
	deadline := time.Now().Add(testWait)

	for !cond() {
		if time.Now().After(deadline) {
			return false
		}

		time.Sleep(testPoll)
	}

	return true
}

func alive(pid int) bool {
	_, _, ok := readStat(pid)

	return pid > 0 && ok && syscall.Kill(pid, 0) == nil
}

func TestDaemon(t *testing.T) {
	Convey("Given a bsubpack daemon whose packs hold 2 runners each", t, func() {
		r := newTestRig(t, t.TempDir(), 10)
		Reset(r.cleanup)

		Convey("a bsub of a 3-element array gets a fake job id, and its elements run in 2 packs with their own "+
			"LSF ids", func() {
			resp := r.bsubSleepers("wrp_x[1-3]")
			So(resp.Exit, ShouldEqual, 0)
			So(resp.Stdout, ShouldEqual, "Job <"+firstID+"> is submitted to queue <normal>.\n")

			// each element writes its pid file after its env file, and the
			// elements run on 2 packs that may start in either order
			So(waitFor(func() bool {
				return r.pidOf(1) > 0 && r.pidOf(2) > 0 && r.pidOf(3) > 0 && r.stateOf(firstID+"[3]") == stateRun
			}), ShouldBeTrue)
			So(r.envOf(firstID, 2), ShouldEqual, firstID+" 2 wrp_x[1-3]")
			So(r.launcher.ids(), ShouldHaveLength, 2)

			out := r.fake(cmdBjobs, "-w", firstID).Stdout
			So(out, ShouldStartWith, longHeader+"\n")
			So(strings.Count(out, " RUN "), ShouldEqual, 3)
			So(out, ShouldContainSubstring, firstID+"[1] tester  RUN   normal     submithost  testhost    wrp_x[1]")

			list := r.fake(cmdBjobs, "-J", "wrp_x*", "-o", "jobid job_name", optNoHeader).Stdout
			So(list, ShouldContainSubstring, firstID+" wrp_x[3]\n")

			Convey("bkill -b of one element kills exactly its process, which bjobs then reports EXIT", func() {
				pid1, pid2 := r.pidOf(1), r.pidOf(2)

				resp = r.fake(cmdBkill, "-b", firstID+"[2]")
				So(resp.Exit, ShouldEqual, 0)
				So(resp.Stderr, ShouldEqual, bkillInProgress)

				So(waitFor(func() bool { return r.stateOf(firstID+"[2]") == stateExit }), ShouldBeTrue)
				So(waitFor(func() bool { return !alive(pid2) }), ShouldBeTrue)
				So(alive(pid1), ShouldBeTrue)
				So(r.stateOf(firstID+"[1]"), ShouldEqual, stateRun)

				resp = r.fake(cmdBkill, "-b", firstID+"[2]")
				So(resp.Exit, ShouldEqual, exitLSF)
				So(resp.Stderr, ShouldEqual, bkillFinished+"\n")

				resp = r.fake(cmdBkill, "-b", "123")
				So(resp.Exit, ShouldEqual, exitLSF)
				So(resp.Stderr, ShouldEqual, bkillNoMatch+"\n")

				resp = r.fake(cmdBkill, firstID+"[1]")
				So(resp.Stdout, ShouldEqual, "Job <"+firstID+"[1]> is being terminated\n")
				So(waitFor(func() bool { return !alive(pid1) }), ShouldBeTrue)
			})

			Convey("a pack LSF says ended takes its elements with it, and their processes are killed", func() {
				packID := r.fileOf(firstID, 1, "pack")
				pid := r.pidOf(1)
				r.launcher.endPack(packID)

				So(waitFor(func() bool { return r.stateOf(firstID+"[1]") == stateExit }), ShouldBeTrue)
				So(waitFor(func() bool { return !alive(pid) }), ShouldBeTrue)
				So(r.stateOf(firstID+"[3]"), ShouldEqual, stateRun)
			})

			Convey("a restarted daemon keeps the elements and never reuses an id", func() {
				So(r.stopDaemon(), ShouldBeNil)
				r.start(t)

				So(r.stateOf(firstID+"[2]"), ShouldEqual, stateRun)

				resp = r.bsubSleepers("wrp_y")
				id, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(resp.Stdout, "Job <"),
					"> is submitted to queue <normal>.\n"), 10, 64)
				So(err, ShouldBeNil)
				So(id, ShouldBeGreaterThan, int64(firstFakeID+idGap))
			})
		})

		Convey("an element that exits 0 is DONE, one that fails is EXIT, and a non-array job has index 0 and "+
			"the pack's HOME, as LSF gives a job", func() {
			r.fake(cmdBsub, "-J", "ok", "echo $LSB_JOBINDEX $HOME > "+r.outDir+"/ok.index")
			r.fake(cmdBsub, "-J", "bad", "exit 3")

			So(waitFor(func() bool {
				return r.states() == firstID+" 0 DONE\n900000002 0 EXIT"
			}), ShouldBeTrue)

			idx, err := os.ReadFile(filepath.Join(r.outDir, "ok.index"))
			So(err, ShouldBeNil)

			home, ok := os.LookupEnv("HOME")
			if !ok {
				home = submittedHome
			}

			So(string(idx), ShouldEqual, "0 "+home+"\n")

			resp := r.fake(cmdBjobs, "-w")
			So(resp.Stdout, ShouldBeEmpty)
			So(resp.Stderr, ShouldEqual, "No unfinished job found\n")

			resp = r.fake(cmdBjobs, "-J", "nomatch*", "-o", "jobid", optNoHeader)
			So(resp.Stderr, ShouldEqual, "Job <nomatch*> is not found\n")

			Convey("and the idle packs exit", func() {
				So(waitFor(func() bool { return strings.Contains(r.status(), "packs: CLOSED=1") }), ShouldBeTrue)
			})
		})

		Convey("an element bkill kills is EXIT even if its process exits 0 on the signal", func() {
			r.fake(cmdBsub, "-J", "graceful", "trap 'exit 0' INT TERM; echo $$ > "+r.outDir+"/graceful.pid; "+
				"sleep 60 & wait")

			So(waitFor(func() bool { return r.stateOf(firstID) == stateRun }), ShouldBeTrue)
			So(waitFor(func() bool { return fileExists(filepath.Join(r.outDir, "graceful.pid")) }), ShouldBeTrue)

			r.fake(cmdBkill, firstID)
			So(waitFor(func() bool { return r.stateOf(firstID) == stateExit }), ShouldBeTrue)
		})
	})

	Convey("Given a bsubpack daemon allowed one pack of 2 runners", t, func() {
		r := newTestRig(t, t.TempDir(), 1)
		Reset(r.cleanup)

		Convey("an element beyond the pack's slots stays PEND, and bkill ends it without it ever running", func() {
			r.bsubSleepers("wrp_p[1-3]")

			So(waitFor(func() bool { return r.pidOf(1) > 0 && r.pidOf(2) > 0 }), ShouldBeTrue)
			So(r.stateOf(firstID+"[3]"), ShouldEqual, statePend)

			pend := r.fake(cmdBjobs, "-p", "-J", "wrp_p*", "-o", "jobid jobindex pend_reason", optNoHeader).Stdout
			So(pend, ShouldEqual, firstID+" 3 "+pendReason+"\n")

			resp := r.fake(cmdBkill, "-b", firstID+"[3]")
			So(resp.Exit, ShouldEqual, 0)
			So(r.stateOf(firstID+"[3]"), ShouldEqual, stateExit)

			Convey("and bkill -J <pattern> 0 kills the rest", func() {
				resp = r.fake(cmdBkill, "-J", "wrp_p*", "0")
				So(resp.Stdout, ShouldEqual, "Job <"+firstID+"[1]> is being terminated\nJob <"+firstID+
					"[2]> is being terminated\n")
				So(waitFor(func() bool { return !strings.Contains(r.states(), stateRun) }), ShouldBeTrue)
				So(r.envOf(firstID, 3), ShouldBeEmpty)
			})
		})
	})
}

func (r *testRig) status() string {
	var text string
	if err := callDaemon(context.Background(), r.set, "/status", struct{}{}, &text, false, testWait); err != nil {
		return err.Error()
	}

	return text
}
