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
	"cmp"
	"slices"
	"strconv"
	"time"
)

// LSF states bjobs reports for a fake element. stateAssigned is internal: an
// element handed to a pack whose agent has not yet said it started, which
// bjobs reports as RUN, as LSF reports a dispatched job.
const (
	statePend     = "PEND"
	stateAssigned = "ASSIGNED"
	stateRun      = "RUN"
	stateDone     = "DONE"
	stateExit     = "EXIT"
)

// Pack states. A pack is queued from its real bsub until its agent first
// syncs, up while its agent syncs, closed once its agent exited idle, and dead
// once LSF says its job ended any other way.
const (
	packQueued = "QUEUED"
	packUp     = "UP"
	packClosed = "CLOSED"
	packDead   = "DEAD"
)

// firstFakeID is the first fake job id bsub hands out, far above the real ids
// farm22 gives, so the two are not confused in logs.
const firstFakeID = 900000001

// exitKilledPending is the exit code of an element killed before it started,
// and exitPackGone that of one whose pack ended under it.
const (
	exitKilledPending = 130
	exitPackGone      = 137
)

// array is one fake bsub: a job array, or a single job.
type array struct {
	ID       int64
	Name     string // the -J value without an index list
	Spec     string // the -J value as given
	Queue    string
	MemMB    int
	Cmd      string
	EnvKey   string
	Cwd      string
	Out      string
	Err      string
	User     string
	FromHost string
	Submit   time.Time
}

// element is one fake job (an array element, or a whole non-array job with
// Index 0).
type element struct {
	ID    int64
	Index int
	Array bool
	State string
	Pack  string
	Host  string
	Pid   int
	Start time.Time
	End   time.Time
	Exit  int
	Kill  bool   // bkill asked for it; the pack's agent is told until it ends
	Seq   uint64 // the pack's sync reply that handed it out
	Order uint64 // submission order, for first-in first-out hand-out
}

// key is the element's LSF id: id[index] for an array element, else id.
func (e *element) key() string {
	return elementKey(e.ID, e.Index, e.Array)
}

func elementKey(id int64, index int, isArray bool) string {
	s := strconv.FormatInt(id, 10)
	if isArray {
		s += "[" + strconv.Itoa(index) + "]"
	}

	return s
}

// live is true while the element is pending or running.
func (e *element) live() bool {
	return e.State == statePend || e.onPack()
}

// onPack is true while a pack has the element.
func (e *element) onPack() bool {
	return e.State == stateAssigned || e.State == stateRun
}

// finish ends the element with the given exit code, unless it already ended.
func (e *element) finish(code int, now time.Time) {
	if !e.live() {
		return
	}

	e.State = stateExit
	if code == 0 {
		e.State = stateDone
	}

	e.Exit, e.End = code, now
}

// pack is one real LSF job (array element) running a bsubpack agent.
type pack struct {
	ID        string // the real LSF id, id[index]
	State     string
	Slots     int
	Host      string
	Submitted time.Time
	Started   time.Time
	LastSeen  time.Time
	Ended     time.Time
	Seq       uint64 // the last sync reply sequence handed to its agent
}

// taking is true while the pack may be handed new elements.
func (p *pack) taking(now time.Time, maxAge time.Duration) bool {
	return p.State == packUp && now.Sub(p.Started) < maxAge
}

// live is true while the pack is queued or up.
func (p *pack) live() bool {
	return p.State == packQueued || p.State == packUp
}

// state is everything the daemon persists.
type state struct {
	NextID    int64
	NextOrder uint64
	PackSeq   int
	Arrays    map[int64]*array
	Envs      map[string][]string
	Elements  map[string]*element
	Packs     map[string]*pack
}

func newState() *state {
	return &state{
		NextID:   firstFakeID,
		Arrays:   map[int64]*array{},
		Envs:     map[string][]string{},
		Elements: map[string]*element{},
		Packs:    map[string]*pack{},
	}
}

// sortedElements returns the elements ordered by id then index.
func (st *state) sortedElements() []*element {
	els := make([]*element, 0, len(st.Elements))
	for _, e := range st.Elements {
		els = append(els, e)
	}

	slices.SortFunc(els, func(a, b *element) int {
		return cmp.Or(cmp.Compare(a.ID, b.ID), cmp.Compare(a.Index, b.Index))
	})

	return els
}

// packLoad returns how many of the given pack's elements are on it.
func (st *state) packLoad(packID string) int {
	n := 0

	for _, e := range st.Elements {
		if e.Pack == packID && e.onPack() {
			n++
		}
	}

	return n
}
