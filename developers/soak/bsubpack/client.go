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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	cmdTimeout   = 2 * time.Minute
	stopTimeout  = 3 * time.Minute
	startTimeout = 30 * time.Second
	retryEvery   = 300 * time.Millisecond
)

var errDaemon = errors.New("bsubpack daemon")

// runFake is a fake bsub, bjobs or bkill: it hands its argv to the daemon
// (starting it if none is running) and prints what the daemon says. A bsub
// that only checks a resource string (BSUB_CHK_RESREQ, as wr's
// scheduler_misc validation runs it) goes to the real bsub.
func runFake(name string, args []string) int {
	set, err := settingsFor("")

	if name == cmdBsub && os.Getenv("BSUB_CHK_RESREQ") != "" {
		return passThrough(set, name, args)
	}

	if err != nil {
		return fail(err)
	}

	req := cmdReq{Name: name, Args: args, User: currentUser(), Host: shortHost()}
	req.Cwd, _ = os.Getwd() //nolint:errcheck // no cwd is just none

	if name == cmdBsub {
		req.Env = os.Environ()
	}

	var resp cmdResp
	if err = callDaemon(context.Background(), set, "/cmd", req, &resp, true, cmdTimeout); err != nil {
		return fail(err)
	}

	os.Stdout.WriteString(resp.Stdout)
	os.Stderr.WriteString(resp.Stderr)

	return resp.Exit
}

// passThrough execs the real LSF command.
func passThrough(set *settings, name string, args []string) int {
	if set == nil {
		set = &settings{}
	}

	realPath, err := set.realCommand(name)
	if err != nil {
		return fail(err)
	}

	return fail(syscall.Exec(realPath, append([]string{name}, args...), os.Environ())) //nolint:gosec // real LSF
}

func currentUser() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}

	return os.Getenv("USER")
}

func shortHost() string {
	host, err := os.Hostname()
	if err != nil {
		return "unknown"
	}

	short, _, _ := strings.Cut(host, ".")

	return short
}

// callDaemon posts in to the daemon's path and decodes its reply into out. If
// no daemon answers and autostart is set, it starts one and retries. A request
// is only retried when it could not have reached a daemon.
func callDaemon(ctx context.Context, set *settings, path string, in, out any, autostart bool,
	timeout time.Duration) error {
	err := postDaemon(ctx, set.dir, path, in, out, timeout)
	if err == nil || !unreachable(err) || !autostart {
		return err
	}

	//nolint:contextcheck // the daemon must outlive this command and its context
	if err = startDaemon(set); err != nil {
		return err
	}

	return retryUntilStarted(ctx, set, path, in, out, timeout)
}

// retryUntilStarted retries a request while no daemon answers, until
// startTimeout has passed.
func retryUntilStarted(ctx context.Context, set *settings, path string, in, out any, timeout time.Duration) error {
	deadline := time.Now().Add(startTimeout)

	for {
		err := postDaemon(ctx, set.dir, path, in, out, timeout)
		if err == nil || !unreachable(err) || time.Now().After(deadline) {
			return err
		}

		time.Sleep(retryEvery)
	}
}

// unreachable is true for an error from before a request reached a daemon.
func unreachable(err error) bool {
	if errors.Is(err, os.ErrNotExist) {
		return true
	}

	opErr, ok := errors.AsType[*net.OpError](err)

	return ok && opErr.Op == "dial"
}

func postDaemon(ctx context.Context, dir, path string, in, out any, timeout time.Duration) error {
	addr, token, err := readEndpoint(dir)
	if err != nil {
		return err
	}

	body, err := json.Marshal(in)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+path, bytes.NewReader(body))
	if err != nil {
		return err
	}

	req.Header.Set(tokenHeader, token)

	resp, err := http.DefaultClient.Do(req) //nolint:gosec // the daemon's own advertised address
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	return decodeReply(resp, out)
}

func decodeReply(resp *http.Response, out any) error {
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body) //nolint:errcheck // best effort

		return fmt.Errorf("%w: %s: %s", errDaemon, resp.Status, strings.TrimSpace(string(msg)))
	}

	if text, ok := out.(*string); ok {
		b, err := io.ReadAll(resp.Body)
		*text = string(b)

		return err
	}

	return json.NewDecoder(resp.Body).Decode(out)
}

// startDaemon starts `bsubpack daemon` detached, logging to the work dir, with
// none of this process's stdio, so it never holds the manager's pipes open.
func startDaemon(set *settings) error {
	self, err := selfExe()
	if err != nil {
		return err
	}

	logf, err := os.OpenFile(filepath.Join(set.dir, logFile), //nolint:gosec // own work dir
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, fileMode)
	if err != nil {
		return err
	}
	defer logf.Close()

	cmd := exec.CommandContext(context.Background(), self, "daemon", set.dir) //nolint:gosec // this binary
	cmd.Dir, cmd.Stdout, cmd.Stderr = set.dir, logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err = cmd.Start(); err != nil {
		return err
	}

	return cmd.Process.Release()
}

// runControl is `bsubpack status|stop [workdir]`.
func runControl(what string, args []string) int {
	set, err := settingsFor(firstArg(args))
	if err != nil {
		return fail(err)
	}

	timeout := cmdTimeout
	if what == "stop" {
		timeout = stopTimeout
	}

	var text string
	if err = callDaemon(context.Background(), set, "/"+what, struct{}{}, &text, false, timeout); err != nil {
		return fail(err)
	}

	os.Stdout.WriteString(text)

	return exitOK
}

// runInstall is `bsubpack install <workdir>`: it copies this binary to
// <workdir>/bin/bsubpack and hard links bsub, bjobs and bkill to it there.
// They are hard links, not symlinks, because wr's LSF scheduler resolves
// symlinks when it finds bsub, bjobs and bkill on PATH, and bsubpack tells
// which it is by the name it runs as.
func runInstall(args []string) int {
	if len(args) != 1 {
		return usage()
	}

	dir, err := filepath.Abs(args[0])
	if err != nil {
		return fail(err)
	}

	bin := filepath.Join(dir, binDir)
	if err = installBinary(bin); err != nil {
		return fail(err)
	}

	fmt.Fprintf(os.Stdout, "bsubpack installed; enable it with: export PATH=%s:$PATH\n", bin)

	return exitOK
}

func installBinary(bin string) error {
	if err := os.MkdirAll(bin, dirMode); err != nil { //nolint:gosec // the work dir we were given
		return err
	}

	self, err := selfExe()
	if err != nil {
		return err
	}

	dst := filepath.Join(bin, selfName)
	if self != dst {
		if err = copyExecutable(self, dst); err != nil {
			return err
		}
	}

	for _, name := range []string{cmdBsub, cmdBjobs, cmdBkill} {
		link := filepath.Join(bin, name)
		os.Remove(link) //nolint:gosec // in the work dir we were given; absent is fine

		if err = os.Link(dst, link); err != nil {
			return err
		}
	}

	return nil
}

// copyExecutable copies src to dst through a temp file and a rename, so a
// process already running the old dst is left alone.
func copyExecutable(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}

	tmp := dst + ".tmp"
	if err = os.WriteFile(tmp, data, dirMode); err != nil { //nolint:gosec // an executable
		return err
	}

	return os.Rename(tmp, dst) //nolint:gosec // in the work dir we were given
}
