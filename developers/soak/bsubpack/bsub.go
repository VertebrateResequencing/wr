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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	defaultQueue = "normal"
	envKeyLen    = 16
)

var (
	errBsubNoCmd    = errors.New("no command given")
	errBsubNoValue  = errors.New("option needs a value")
	errBsubJobName  = errors.New("unsupported -J job name")
	errBsubStopping = errors.New("bsubpack is stopping")
)

// cmdReq is a fake LSF command's invocation, as the client sends it.
type cmdReq struct {
	Name string
	Args []string
	Env  []string
	Cwd  string
	User string
	Host string
}

// cmdResp is what the fake command prints and exits with.
type cmdResp struct {
	Stdout string
	Stderr string
	Exit   int
}

func lsfError(err error) cmdResp {
	return cmdResp{Stderr: err.Error() + "\n", Exit: exitLSF}
}

func (d *daemon) handleCmd(w http.ResponseWriter, r *http.Request) {
	var req cmdReq
	if !decodeJSON(w, r, &req) {
		return
	}

	var resp cmdResp

	switch req.Name {
	case cmdBsub:
		resp = d.bsub(&req)
	case cmdBjobs:
		resp = d.bjobs(&req)
	case cmdBkill:
		resp = d.bkill(&req)
	default:
		http.Error(w, "unknown command", http.StatusBadRequest)

		return
	}

	encodeJSON(w, resp)
}

// record adds the bsub's array and pending elements, returning their keys and
// the reply, or nil keys and an error reply. It does not queue the elements
// (see queue), so no pack is handed one before the state is saved.
func (d *daemon) record(b *bsubArgs, req *cmdReq) ([]string, cmdResp) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.stopping {
		return nil, lsfError(errBsubStopping)
	}

	a := d.newArray(b, req)
	keys := make([]string, 0, b.last-b.first+1)

	for idx := b.first; idx <= b.last; idx++ {
		e := &element{ID: a.ID, Index: idx, Array: b.isArray, State: statePend, Order: d.st.NextOrder}
		d.st.NextOrder++
		d.st.Elements[e.key()] = e
		keys = append(keys, e.key())
	}

	d.dirty = true

	return keys, cmdResp{Stdout: fmt.Sprintf("Job <%d> is submitted to queue <%s>.\n", a.ID, b.queue)}
}

// bsubArgs is what bsubpack takes from a bsub command line. Every option wr
// passes, including scheduler_misc ones, takes a value; those not named here
// are accepted and ignored.
type bsubArgs struct {
	queue   string
	memMB   int
	spec    string // the -J value as given
	name    string // the -J value without an array index list
	first   int
	last    int
	isArray bool
	out     string
	err     string
	cmd     string
}

func parseBsub(args []string) (*bsubArgs, error) {
	b := &bsubArgs{queue: defaultQueue, first: 0, last: 0}
	i := 0

	for ; i < len(args) && strings.HasPrefix(args[i], "-"); i += 2 {
		rest := args[i+1:]
		if len(rest) == 0 {
			return nil, fmt.Errorf("%w: %s", errBsubNoValue, args[i])
		}

		if err := b.option(args[i], rest[0]); err != nil {
			return nil, err
		}
	}

	if i >= len(args) {
		return nil, errBsubNoCmd
	}

	b.cmd = strings.Join(args[i:], " ")

	return b, nil
}

func (b *bsubArgs) option(flag, val string) error {
	if dst, ok := map[string]*string{"-q": &b.queue, "-o": &b.out, "-e": &b.err}[flag]; ok {
		*dst = val

		return nil
	}

	switch flag {
	case "-M":
		if b.memMB == 0 {
			b.memMB, _ = strconv.Atoi(val) //nolint:errcheck // a bad -M is just no memory
		}
	case "-R":
		if mb := rusageMem(val); mb > 0 {
			b.memMB = mb
		}
	case "-J":
		return b.jobName(val)
	}

	return nil
}

// rusageMem returns the mem=N of a -R string's rusage section, or 0.
func rusageMem(r string) int {
	m := regexp.MustCompile(`rusage\[[^\]]*mem=(\d+)`).FindStringSubmatch(r)
	if m == nil {
		return 0
	}

	n, _ := strconv.Atoi(m[1]) //nolint:errcheck // \d+

	return n
}

// jobName parses -J name or name[first-last] (with an optional %limit).
func (b *bsubArgs) jobName(val string) error {
	b.spec, b.name = val, val

	open := strings.Index(val, "[")
	if open < 0 {
		return nil
	}

	m := regexp.MustCompile(`^\[(\d+)(?:-(\d+))?\](?:%\d+)?$`).FindStringSubmatch(val[open:])
	if open == 0 || m == nil {
		return fmt.Errorf("%w: %q", errBsubJobName, val)
	}

	b.name, b.isArray = val[:open], true
	b.first, _ = strconv.Atoi(m[1]) //nolint:errcheck // \d+
	b.last = b.first

	if m[2] != "" {
		b.last, _ = strconv.Atoi(m[2]) //nolint:errcheck // \d+
	}

	if b.last < b.first {
		return fmt.Errorf("%w: %q", errBsubJobName, val)
	}

	return nil
}

// bsub records a new fake array (or job) and its pending elements, and saves
// the state before replying, so a restarted daemon knows every job it handed
// out. Only then are the elements queued for packs to take: if that save
// fails, the bsub fails and its elements, never handed out, are killed.
func (d *daemon) bsub(req *cmdReq) cmdResp {
	b, err := parseBsub(req.Args)
	if err != nil {
		return lsfError(fmt.Errorf("bsubpack bsub: %w", err))
	}

	keys, resp := d.record(b, req)
	if keys == nil {
		return resp
	}

	if err = d.save(); err != nil {
		d.killKeys(keys)

		return lsfError(fmt.Errorf("bsubpack bsub: saving state: %w", err))
	}

	d.queue(keys)

	return resp
}

func (d *daemon) newArray(b *bsubArgs, req *cmdReq) *array {
	a := &array{
		ID: d.st.NextID, Name: b.name, Spec: b.spec, Queue: b.queue, MemMB: b.memMB, Cmd: b.cmd,
		EnvKey: d.internEnv(req.Env), Cwd: req.Cwd, Out: b.out, Err: b.err, User: req.User,
		FromHost: req.Host, Submit: time.Now(),
	}
	d.st.NextID++
	d.st.Arrays[a.ID] = a

	return a
}

// queue puts the given elements, if still pending, on the pending queue, and
// tells the agents and the provisioning loop.
func (d *daemon) queue(keys []string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	for _, k := range keys {
		if e := d.st.Elements[k]; e != nil && e.State == statePend {
			d.pendQ = append(d.pendQ, k)
		}
	}

	d.notify()
	d.kickProvision()
}

// killKeys kills the given live elements, as bkill -r would.
func (d *daemon) killKeys(keys []string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	now := time.Now()

	for _, k := range keys {
		if e := d.st.Elements[k]; e != nil {
			d.killElement(e, true, now)
		}
	}

	d.notify()
}

// internEnv stores env once however many arrays share it, returning its key.
func (d *daemon) internEnv(env []string) string {
	sum := sha256.Sum256([]byte(strings.Join(env, "\x00")))
	key := hex.EncodeToString(sum[:])[:envKeyLen]
	d.st.Envs[key] = env

	return key
}
