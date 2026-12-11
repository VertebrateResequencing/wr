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
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	agentSyncTimeout = 30 * time.Second
	agentRetry       = 2 * time.Second
	minSyncGap       = 200 * time.Millisecond
	orphanAfter      = 10 * time.Minute
	killGrace        = 10 * time.Second
	treeEvery        = 5 * time.Second
	finalSyncTimeout = 10 * time.Second
	exitNotStarted   = 127
	exitSignalBase   = 128
	outputMode       = 0o644
	jobShell         = "/bin/bash"
)

var errNoPack = errors.New("bsubpack agent: not in an LSF job (no LSB_JOBID)")

// kid is an element's process the agent started.
type kid struct {
	pid     int
	killing bool
}

// agent runs in a pack job: it syncs with the daemon in a loop, starting the
// elements it is handed as its own children and killing those it is told to.
type agent struct {
	set     *settings
	pack    string
	host    string
	slots   int
	grace   time.Duration
	idle    time.Duration
	packEnv []string // the pack job's own LSB_ variables, less its job ids, and HOME
	log     *slog.Logger

	mu       sync.Mutex
	kids     map[string]*kid
	finished []endInfo
	ackSeq   uint64
	lastBusy time.Time
	reapers  sync.WaitGroup
	killers  sync.WaitGroup
	stopping atomic.Bool // the pack is ending, so its elements are being killed
	// trees holds, per element, its process tree as last seen (see
	// watchTrees), kept after the element ends until the next look.
	trees map[string][]proc
}

// runAgent is `bsubpack agent <workdir>`, run as a pack job's command.
func runAgent(args []string) int {
	set, err := settingsFor(firstArg(args))
	if err != nil {
		return fail(err)
	}

	pack := lsfJobID()
	if pack == "" {
		return fail(errNoPack)
	}

	ctx, stop := signal.NotifyContext(context.Background(),
		syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGUSR2)
	defer stop()

	return newAgent(set, pack, shortHost()).run(ctx)
}

// lsfJobID is this LSF job's id[index], or id when not in an array.
func lsfJobID() string {
	id, index := os.Getenv("LSB_JOBID"), os.Getenv("LSB_JOBINDEX")
	if id == "" || index == "" || index == "0" {
		return id
	}

	return id + "[" + index + "]"
}

func newAgent(set *settings, pack, host string) *agent {
	a := &agent{
		set: set, pack: pack, host: host, slots: set.slots, grace: killGrace, idle: set.agentIdle,
		log:  slog.New(slog.NewTextHandler(os.Stderr, nil)).With("pack", pack),
		kids: map[string]*kid{}, lastBusy: time.Now(), trees: map[string][]proc{},
	}

	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "LSB_") && !strings.HasPrefix(kv, "LSB_JOB") && !strings.HasPrefix(kv, "LSB_BATCH_JID") {
			a.packEnv = append(a.packEnv, kv)
		}
	}

	// LSF gives a job the user's own home dir whatever HOME bsub had
	if home, ok := os.LookupEnv("HOME"); ok {
		a.packEnv = append(a.packEnv, "HOME="+home)
	}

	return a
}

// run syncs until the daemon says to exit or ctx ends, then kills any elements
// still running.
func (a *agent) run(ctx context.Context) int {
	defer a.finish() //nolint:contextcheck // ctx is done by then; finish makes its own

	defer a.watch(ctx)()

	lastOK := time.Now()

	for ctx.Err() == nil {
		began := time.Now()

		resp, err := a.syncOnce(ctx, false)

		switch {
		case err != nil && a.orphaned(lastOK):
			a.log.Error("daemon unreachable; exiting", "err", err)

			return exitLSF
		case err != nil:
			sleepCtx(ctx, agentRetry)

			continue
		case resp.Exit && a.kidCount() == 0:
			return exitOK
		}

		lastOK = time.Now()

		sleepCtx(ctx, minSyncGap-time.Since(began))
	}

	return exitOK
}

// orphaned is true when the agent has nothing running and has not reached the
// daemon for orphanAfter.
func (a *agent) orphaned(lastOK time.Time) bool {
	return a.kidCount() == 0 && time.Since(lastOK) > orphanAfter
}

func sleepCtx(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}

	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// syncOnce reports to the daemon and acts on its reply.
func (a *agent) syncOnce(ctx context.Context, exiting bool) (*syncResp, error) {
	req := a.request(exiting)

	var resp syncResp
	if err := callDaemon(ctx, a.set, "/sync", req, &resp, false, agentSyncTimeout); err != nil {
		return nil, err
	}

	a.mu.Lock()
	a.finished = a.finished[len(req.Finished):]
	a.ackSeq = resp.Seq
	a.mu.Unlock()

	for _, o := range resp.Start {
		a.start(o) //nolint:contextcheck // an element must outlive the sync that started it
	}

	for _, key := range resp.Kill {
		a.kill(key)
	}

	return &resp, nil
}

func (a *agent) request(exiting bool) *syncReq {
	a.mu.Lock()
	defer a.mu.Unlock()

	req := &syncReq{
		Pack: a.pack, Host: a.host, Slots: a.slots, AckSeq: a.ackSeq, Exiting: exiting,
		Finished: append([]endInfo(nil), a.finished...),
		WantExit: len(a.kids) == 0 && time.Since(a.lastBusy) > a.idle,
	}

	for key, k := range a.kids {
		req.Running = append(req.Running, runInfo{Key: key, Pid: k.pid})
	}

	return req
}

func (a *agent) kidCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()

	return len(a.kids)
}

// start starts an element's command as LSF would run a job's: through the
// shell, in the submission's cwd and environment, with the element's own LSF
// job id, index and name.
func (a *agent) start(o startOrder) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if _, running := a.kids[o.Key]; running {
		return
	}

	cmd := exec.CommandContext(context.Background(), jobShell, "-c", o.Cmd) //nolint:gosec // the submitted job
	cmd.Env, cmd.Dir = a.envFor(o), existingDir(o.Cwd)
	files := setOutputs(cmd, o)

	a.lastBusy = time.Now()

	if err := cmd.Start(); err != nil {
		closeAll(files)
		a.log.Error("starting element failed", "key", o.Key, "err", err)
		a.finished = append(a.finished, endInfo{Key: o.Key, Exit: exitNotStarted, End: time.Now()})

		return
	}

	a.kids[o.Key] = &kid{pid: cmd.Process.Pid}

	a.reapers.Go(func() { a.reap(o.Key, cmd, files) })
}

// reap waits for an element's process and records how it ended.
func (a *agent) reap(key string, cmd *exec.Cmd, files []io.Closer) {
	err := cmd.Wait()

	closeAll(files)

	code := exitCode(cmd.ProcessState)
	if cmd.ProcessState == nil && err != nil {
		code = exitNotStarted
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	// LSF reports a job it killed as EXIT, even one that exited 0 on the signal
	// (as a wr runner does), and a signal ending the pack reaches its elements
	// too, before or as the agent kills them
	if k := a.kids[key]; k != nil && (k.killing || a.stopping.Load()) && code == 0 {
		code = exitSignalBase + int(syscall.SIGTERM)
	}

	delete(a.kids, key)
	a.finished = append(a.finished, endInfo{Key: key, Exit: code, End: time.Now()})
	a.lastBusy = time.Now()
}

func exitCode(ps *os.ProcessState) int {
	if ps == nil {
		return exitNotStarted
	}

	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() { //nolint:misspell // syscall's spelling
		return exitSignalBase + int(ws.Signal())
	}

	return ps.ExitCode()
}

// kill kills an element's process and its descendants, as bkill would.
func (a *agent) kill(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	k := a.kids[key]
	if k == nil || k.killing {
		return
	}

	k.killing = true

	tree := a.trees[key]

	a.killers.Go(func() { terminate(k.pid, a.grace, tree) })
}

// watch starts recording element process trees, and notes when ctx ends that
// the pack is ending. It returns a func that stops the noting.
func (a *agent) watch(ctx context.Context) func() bool {
	go a.watchTrees(ctx)

	return context.AfterFunc(ctx, func() { a.stopping.Store(true) })
}

// watchTrees records every element's process tree every treeEvery until ctx
// ends, so a kill reaches processes an element's runner started even if the
// runner exits first, as LSF kills all of a job's processes.
func (a *agent) watchTrees(ctx context.Context) {
	t := time.NewTicker(treeEvery)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.recordTrees()
		}
	}
}

func (a *agent) recordTrees() {
	table := scanProcs()

	a.mu.Lock()
	defer a.mu.Unlock()

	a.trees = make(map[string][]proc, len(a.kids))
	for key, k := range a.kids {
		a.trees[key] = table.tree(k.pid)
	}
}

// finish kills every element still running, waits for them, and makes a last
// report so the daemon need not wait for LSF to learn that they ended.
func (a *agent) finish() {
	for _, key := range a.kidKeys() {
		a.kill(key)
	}

	a.killExitedTrees()

	done := make(chan struct{})

	go func() {
		a.reapers.Wait()
		a.killers.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(a.grace + killGrace):
	}

	ctx, cancel := context.WithTimeout(context.Background(), finalSyncTimeout)
	defer cancel()

	if _, err := a.syncOnce(ctx, true); err != nil {
		a.log.Error("final report failed", "err", err)
	}
}

// killExitedTrees kills what is left of the trees of elements that exited
// since the last look, such as a runner that exited on the signal that is
// ending this pack, leaving its job's command behind.
func (a *agent) killExitedTrees() {
	a.mu.Lock()
	defer a.mu.Unlock()

	for key, tree := range a.trees {
		if _, running := a.kids[key]; !running && len(tree) > 0 {
			a.killers.Go(func() { terminate(tree[0].pid, a.grace, tree) })
		}
	}
}

func (a *agent) kidKeys() []string {
	a.mu.Lock()
	defer a.mu.Unlock()

	keys := make([]string, 0, len(a.kids))
	for k := range a.kids {
		keys = append(keys, k)
	}

	return keys
}

// envFor is the element's environment: the submission's, less any LSB_
// variables, plus the pack job's LSB_ variables and HOME (which LSF sets to the
// user's home dir), plus the element's own job id, index and name. Later
// entries win.
func (a *agent) envFor(o startOrder) []string {
	env := make([]string, 0, len(o.Env)+len(a.packEnv)+4) //nolint:mnd // the 4 below

	for _, kv := range o.Env {
		if !strings.HasPrefix(kv, "LSB_") {
			env = append(env, kv)
		}
	}

	env = append(env, a.packEnv...)

	return append(env, "LSB_JOBID="+strconv.FormatInt(o.ID, 10), "LSB_JOBINDEX="+strconv.Itoa(o.Index),
		"LSB_JOBNAME="+o.Spec, "BSUBPACK_PACK="+a.pack)
}

func existingDir(dir string) string {
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		return dir
	}

	return os.TempDir()
}

// setOutputs points the command's stdout and stderr at the submission's -o and
// -e files (stderr going to -o when there is no -e, as LSF does), returning the
// files to close.
func setOutputs(cmd *exec.Cmd, o startOrder) []io.Closer {
	var files []io.Closer

	if f := openOutput(o.Out, o); f != nil {
		cmd.Stdout, cmd.Stderr = f, f
		files = append(files, f)
	}

	if f := openOutput(o.Err, o); f != nil {
		cmd.Stderr = f
		files = append(files, f)
	}

	return files
}

func openOutput(path string, o startOrder) *os.File {
	if path == "" || path == os.DevNull {
		return nil
	}

	path = strings.NewReplacer("%J", strconv.FormatInt(o.ID, 10), "%I", strconv.Itoa(o.Index)).Replace(path)

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, outputMode)
	if err != nil {
		return nil
	}

	return f
}

func closeAll(files []io.Closer) {
	for _, f := range files {
		f.Close()
	}
}
