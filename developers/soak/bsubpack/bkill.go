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
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	bkillInProgress = "The requested operation is in progress.\n"
	bkillFinished   = "Job has already finished"
	bkillNoMatch    = "No matching job found"
)

var errBkillOption = errors.New("bsubpack bkill: unsupported option")

// bkillArgs is what bsubpack understands of a bkill command line.
type bkillArgs struct {
	bulk    bool
	remove  bool
	pattern string
	ids     []string
}

func parseBkill(args []string) (*bkillArgs, error) {
	b := &bkillArgs{}

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-b":
			b.bulk = true
		case "-r":
			b.remove = true
		case "-J", "-s", "-q", "-u":
			if !b.valued(args[i], args[i+1:]) {
				return nil, fmt.Errorf("%w %s", errBkillOption, args[i])
			}

			i++
		default:
			if strings.HasPrefix(args[i], "-") {
				return nil, fmt.Errorf("%w %s", errBkillOption, args[i])
			}

			b.ids = append(b.ids, args[i])
		}
	}

	return b, nil
}

// valued applies an option that takes a value, the first of rest, returning
// false if rest is empty. Only -J's value is used.
func (b *bkillArgs) valued(opt string, rest []string) bool {
	if len(rest) == 0 {
		return false
	}

	if opt == "-J" {
		b.pattern = rest[0]
	}

	return true
}

// killOutcome is what a bkill did to the elements one id named.
type killOutcome int

const (
	killedSome killOutcome = iota
	allFinished
	noneMatched
)

// bkill kills fake elements as LSF's bkill would: a pending one at once, a
// running one by asking its pack's agent to kill its process, which it stays
// RUN until (-r reports it EXIT at once).
func (d *daemon) bkill(req *cmdReq) cmdResp {
	b, err := parseBkill(req.Args)
	if err != nil {
		return lsfError(err)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	groups := d.killGroups(b)
	now := time.Now()
	outcomes := make([]killOutcome, len(groups))

	for i, g := range groups {
		outcomes[i] = d.killAll(g.els, b.remove, now)
	}

	d.notify()

	if b.bulk {
		return bulkKillResp(outcomes)
	}

	return perIDKillResp(groups, outcomes)
}

// killGroup is the elements one bkill id names, and how bkill reports them.
type killGroup struct {
	label string
	els   []*element
}

// killGroups resolves bkill's ids to elements. With -J, the id 0 (or none)
// names every element of the arrays whose name matches, each reported on its
// own. As LSF's bkill does, -J is ignored when an id other than 0 is given.
func (d *daemon) killGroups(b *bkillArgs) []killGroup {
	sorted := d.st.sortedElements()

	if b.pattern != "" && !slices.ContainsFunc(b.ids, func(id string) bool { return id != "0" }) {
		return d.killGroupsByName(sorted, b.pattern)
	}

	groups := make([]killGroup, 0, len(b.ids))
	for _, id := range b.ids {
		groups = append(groups, killGroup{label: id, els: matchID(sorted, id)})
	}

	return groups
}

func (d *daemon) killGroupsByName(sorted []*element, pattern string) []killGroup {
	var groups []killGroup

	for _, e := range sorted {
		if e.live() && nameMatches(pattern, d.st.Arrays[e.ID].Name) {
			groups = append(groups, killGroup{label: e.key(), els: []*element{e}})
		}
	}

	if len(groups) == 0 {
		groups = append(groups, killGroup{label: pattern})
	}

	return groups
}

// killAll kills the live elements of els, saying what it did.
func (d *daemon) killAll(els []*element, remove bool, now time.Time) killOutcome {
	if len(els) == 0 {
		return noneMatched
	}

	outcome := allFinished

	for _, e := range els {
		if d.killElement(e, remove, now) {
			outcome = killedSome
		}
	}

	return outcome
}

// killElement kills a live element, returning false if it had already ended.
// Callers hold mu.
func (d *daemon) killElement(e *element, remove bool, now time.Time) bool {
	switch {
	case e.State == statePend:
		e.finish(exitKilledPending, now)
	case e.onPack():
		e.Kill = true

		if remove {
			e.finish(exitKilledPending, now)
		}
	default:
		return false
	}

	return true
}

// bulkKillResp is bkill -b's single report for the whole invocation, as
// farm22's LSF gives it.
func bulkKillResp(outcomes []killOutcome) cmdResp {
	switch {
	case slices.Contains(outcomes, killedSome):
		return cmdResp{Stderr: bkillInProgress}
	case len(outcomes) == 0, slices.Contains(outcomes, noneMatched):
		return cmdResp{Stderr: bkillNoMatch + "\n", Exit: exitLSF}
	}

	return cmdResp{Stderr: bkillFinished + "\n", Exit: exitLSF}
}

// perIDKillResp is plain bkill's report, a line per id.
func perIDKillResp(groups []killGroup, outcomes []killOutcome) cmdResp {
	var resp cmdResp

	for i, g := range groups {
		switch outcomes[i] {
		case killedSome:
			resp.Stdout += fmt.Sprintf("Job <%s> is being terminated\n", g.label)
		case allFinished:
			resp.Stderr += fmt.Sprintf("Job <%s>: %s\n", g.label, bkillFinished)
			resp.Exit = exitLSF
		case noneMatched:
			resp.Stderr += fmt.Sprintf("Job <%s>: %s\n", g.label, bkillNoMatch)
			resp.Exit = exitLSF
		}
	}

	return resp
}
