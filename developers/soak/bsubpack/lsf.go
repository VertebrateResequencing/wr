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
	"hash/fnv"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	lsfTimeout   = 5 * time.Minute
	packLogDir   = "packlogs"
	dirMode      = 0o755
	bjobsMinCols = 3
)

// packNotFound is the state lsfLauncher.states gives a pack whose array bjobs
// says is not found.
const packNotFound = "NOTFOUND"

var (
	errBsubOutput = errors.New("unexpected real bsub output")
	errBjobs      = errors.New("real bjobs failed")

	notFoundRe = regexp.MustCompile(`^Job <(\d+)> is not found$`)
)

// lsfLauncher runs packs as real LSF job arrays, named bsubpack<tag>_<n>,
// where tag is unique to the work dir.
type lsfLauncher struct {
	set   *settings
	bsub  string
	bjobs string
	bkill string
	self  string
	tag   string
	seq   atomic.Int64
}

func newLSFLauncher(set *settings) (*lsfLauncher, error) {
	l := &lsfLauncher{set: set}

	for _, c := range []struct {
		dst  *string
		name string
	}{{&l.bsub, cmdBsub}, {&l.bjobs, cmdBjobs}, {&l.bkill, cmdBkill}} {
		path, err := set.realCommand(c.name)
		if err != nil {
			return nil, err
		}

		*c.dst = path
	}

	self, err := selfExe()
	if err != nil {
		return nil, err
	}

	h := fnv.New32a()
	h.Write([]byte(set.dir))

	l.self, l.tag = self, fmt.Sprintf("%08x", h.Sum32())
	l.seq.Store(time.Now().Unix())

	return l, os.MkdirAll(filepath.Join(set.dir, packLogDir), dirMode) //nolint:gosec // the work dir
}

// submit bsubs one real array of n packs, each running `bsubpack agent`.
func (l *lsfLauncher) submit(ctx context.Context, n int, queue string) ([]string, error) {
	mem := strconv.Itoa(l.set.packMemMB)
	name := fmt.Sprintf("bsubpack%s_%d[1-%d]", l.tag, l.seq.Add(1), n)

	args := []string{
		"-q", queue, "-M", mem, "-R", fmt.Sprintf("select[mem>%[1]s] rusage[mem=%[1]s] span[hosts=1]", mem),
		"-n", strconv.Itoa(l.set.packCores), "-J", name,
		"-o", filepath.Join(l.set.dir, packLogDir, "%J.%I.log"),
	}
	args = append(append(args, l.set.packArgs...), l.self+" agent "+l.set.dir)

	out, err := l.run(ctx, l.bsub, args)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, out)
	}

	m := regexp.MustCompile(`Job <(\d+)>`).FindStringSubmatch(out)
	if m == nil {
		return nil, fmt.Errorf("%w: %s", errBsubOutput, out)
	}

	ids := make([]string, 0, n)
	for i := range n {
		ids = append(ids, fmt.Sprintf("%s[%d]", m[1], i+1))
	}

	return ids, nil
}

// states asks bjobs -a about the packs' arrays. A pack whose array bjobs says
// is not found has state packNotFound; a pack bjobs neither lists nor says is
// not found is left out. It is an error for bjobs to time out, or to exit
// non-zero with any complaint other than "Job <id> is not found" lines, as LSF
// does when it is down, since then its silence says nothing about the packs.
func (l *lsfLauncher) states(ctx context.Context, ids []string) (map[string]string, error) {
	stdout, stderr, err := l.runSplit(ctx, l.bjobs, packStatesArgs(ids))

	notFound, onlyNotFound := parseNotFound(stderr)
	if err != nil && (!isExitError(err) || !onlyNotFound) {
		return nil, fmt.Errorf("%w: %w: %s", errBjobs, err, strings.TrimSpace(stderr))
	}

	states := parsePackStates(stdout)

	for _, id := range ids {
		if _, listed := states[id]; !listed && notFound[arrayOf(id)] {
			states[id] = packNotFound
		}
	}

	return states, nil
}

// packStatesArgs returns bjobs' args for the states of the packs' arrays.
func packStatesArgs(ids []string) []string {
	arrays := map[string]bool{}
	for _, id := range ids {
		arrays[arrayOf(id)] = true
	}

	args := make([]string, 0, len(arrays)+4) //nolint:mnd // the 4 options
	args = append(args, "-a", "-o", "jobid jobindex stat", optNoHeader)

	for a := range arrays {
		args = append(args, a)
	}

	return args
}

// parseNotFound returns the job ids of bjobs' "Job <id> is not found" stderr
// lines, and whether those are all the stderr says.
func parseNotFound(stderr string) (map[string]bool, bool) {
	ids := map[string]bool{}

	for line := range strings.Lines(stderr) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		m := notFoundRe.FindStringSubmatch(line)
		if m == nil {
			return ids, false
		}

		ids[m[1]] = true
	}

	return ids, true
}

// parsePackStates parses bjobs -o "jobid jobindex stat" lines.
func parsePackStates(out string) map[string]string {
	states := map[string]string{}

	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) >= bjobsMinCols {
			states[f[0]+"["+f[1]+"]"] = f[2]
		}
	}

	return states
}

func isExitError(err error) bool {
	exitErr, ok := errors.AsType[*exec.ExitError](err)

	return ok && exitErr != nil
}

// arrayOf returns the array id of a pack id, id[index].
func arrayOf(id string) string {
	return strings.SplitN(id, "[", 2)[0] //nolint:mnd // id[index]
}

// kill bkills the given packs, in batches.
func (l *lsfLauncher) kill(ctx context.Context, ids []string) {
	const batch = 500

	for chunk := range slices.Chunk(ids, batch) {
		args := append([]string{"-b"}, chunk...)
		if out, err := l.run(ctx, l.bkill, args); err != nil {
			fmt.Fprintf(os.Stderr, "bsubpack: bkill of packs: %s: %s\n", err, out)
		}
	}
}

// run runs a real LSF command, returning its combined output.
func (l *lsfLauncher) run(ctx context.Context, exe string, args []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, lsfTimeout)
	defer cancel()

	out, err := exec.CommandContext(ctx, exe, args...).CombinedOutput() //nolint:gosec // the real LSF command

	return string(out), err
}

// runSplit runs a real LSF command, returning its stdout and stderr. A command
// that outlives lsfTimeout or ctx is killed, and returns that as its error.
func (l *lsfLauncher) runSplit(ctx context.Context, exe string, args []string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, lsfTimeout)
	defer cancel()

	var stdout, stderr strings.Builder

	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	err := cmd.Run()
	if ctxErr := ctx.Err(); ctxErr != nil {
		err = ctxErr
	}

	return stdout.String(), stderr.String(), err
}
