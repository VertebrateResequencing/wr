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
	"net/http"
	"time"
)

// runInfo is an element a pack's agent is running.
type runInfo struct {
	Key   string
	Pid   int
	Start time.Time
}

// endInfo is an element whose process a pack's agent saw end.
type endInfo struct {
	Key  string
	Exit int
	End  time.Time
}

// syncReq is a pack agent's report: what it runs, what ended since its last
// acknowledged report, the last reply sequence it received, and whether it has
// been idle long enough to want to exit.
type syncReq struct {
	Pack     string
	Host     string
	Slots    int
	Running  []runInfo
	Finished []endInfo
	AckSeq   uint64
	WantExit bool
	Exiting  bool // the agent is exiting regardless
}

// exitReason says why the pack may exit, when it has nothing on it and its
// agent is exiting or wants to exit with no work waiting, or the pack can take
// no more work; otherwise it returns "". Callers hold mu.
func (d *daemon) exitReason(p *pack, req *syncReq, now time.Time) string {
	if len(req.Running) > 0 || d.st.packLoad(p.ID) > 0 {
		return ""
	}

	switch {
	case req.Exiting:
		return "agent exiting"
	case req.WantExit:
		return "agent idle"
	case d.stopping:
		return "stopping"
	case !p.taking(now, d.set.packMaxAge):
		return "too old"
	}

	return ""
}

// startOrder is an element a pack's agent must start.
type startOrder struct {
	Key   string
	ID    int64
	Index int
	Array bool
	Spec  string
	Cmd   string
	Env   []string
	Cwd   string
	Out   string
	Err   string
}

// syncResp is the daemon's reply to an agent: elements to start, the keys of
// elements whose processes it must kill, and whether it must exit.
type syncResp struct {
	Seq   uint64
	Start []startOrder
	Kill  []string
	Exit  bool
}

func (d *daemon) handleSync(w http.ResponseWriter, r *http.Request) {
	var req syncReq
	if !decodeJSON(w, r, &req) {
		return
	}

	encodeJSON(w, d.sync(r.Context(), &req))
}

// sync applies an agent's report and replies. When it has nothing new for the
// agent it waits up to syncWait for news first, so agents can sync in a loop.
func (d *daemon) sync(ctx context.Context, req *syncReq) *syncResp {
	d.mu.Lock()
	now := time.Now()
	p := d.packFor(req, now)
	d.applyReports(p, req, now)
	resp, news := d.reply(p, req, now)
	wake := d.wake
	d.mu.Unlock()

	if news {
		return resp
	}

	timer := time.NewTimer(syncWait)
	defer timer.Stop()

	select {
	case <-wake:
	case <-timer.C:
	case <-ctx.Done():
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	resp, _ = d.reply(p, req, time.Now())

	return resp
}

// packFor returns the agent's pack, recording that it is up. Callers hold mu.
func (d *daemon) packFor(req *syncReq, now time.Time) *pack {
	p := d.st.Packs[req.Pack]
	if p == nil {
		p = &pack{ID: req.Pack, State: packQueued, Submitted: now}
		d.st.Packs[req.Pack] = p
	}

	if p.State == packQueued {
		p.State, p.Started = packUp, now
		d.dirty = true
	}

	p.Host, p.Slots, p.LastSeen = req.Host, req.Slots, now

	// a restarted daemon may have saved an older sequence than it last replied
	// with; never hand out one the agent already acknowledged
	if req.AckSeq > p.Seq {
		p.Seq = req.AckSeq
	}

	return p
}

// applyReports records what the agent runs and what ended, and settles the
// pack's elements it did not mention. Callers hold mu.
func (d *daemon) applyReports(p *pack, req *syncReq, now time.Time) {
	reported := make(map[string]bool, len(req.Running)+len(req.Finished))

	for _, r := range req.Running {
		reported[r.Key] = true
		d.applyRunning(p, r)
	}

	for _, f := range req.Finished {
		reported[f.Key] = true
		d.applyFinished(p, f)
	}

	for _, e := range d.st.Elements {
		if e.Pack == p.ID && e.onPack() && !reported[e.key()] {
			d.settleUnreported(e, req.AckSeq, now)
		}
	}
}

func (d *daemon) applyFinished(p *pack, f endInfo) {
	if e := d.st.Elements[f.Key]; e != nil && e.Pack == p.ID {
		e.finish(f.Exit, f.End)

		d.dirty = true
	}
}

// applyRunning records that the pack runs the element. An element a reply
// handed out but then took back as lost (see settleUnreported) is taken from
// the pending queue again, as the agent did get it.
func (d *daemon) applyRunning(p *pack, r runInfo) {
	e := d.st.Elements[r.Key]
	if e == nil || !e.live() || (e.Pack != p.ID && e.State != statePend) {
		return
	}

	if e.State != stateRun || e.Pid != r.Pid {
		d.dirty = true
	}

	e.State, e.Pack, e.Host, e.Pid, e.Start = stateRun, p.ID, p.Host, r.Pid, r.Start
}

// settleUnreported deals with an element on the pack its agent did not
// mention: one handed out in a reply the agent never acknowledged goes back to
// the pending queue, as that reply was lost; any other the agent has lost
// track of, so it ended.
func (d *daemon) settleUnreported(e *element, ackSeq uint64, now time.Time) {
	d.dirty = true

	if e.State == stateAssigned && e.Seq > ackSeq {
		e.State, e.Pack, e.Host = statePend, "", ""
		d.pendQ = append([]string{e.key()}, d.pendQ...)

		return
	}

	e.finish(exitPackGone, now)
}

// reply builds the reply to an agent, returning whether it holds anything the
// agent has not been told. Callers hold mu.
func (d *daemon) reply(p *pack, req *syncReq, now time.Time) (*syncResp, bool) {
	resp := &syncResp{}
	news := d.addKills(p, req, resp)

	if d.mayAssign(p, req, now) {
		resp.Start = d.assign(p)
	}

	if how := d.exitReason(p, req, now); len(resp.Start) == 0 && how != "" {
		d.endPack(p, packClosed, now, how)

		resp.Exit = true
	}

	resp.Seq = p.Seq

	return resp, news || resp.Exit || len(resp.Start) > 0
}

// mayAssign is true when the pack may be handed more elements. Callers hold mu.
func (d *daemon) mayAssign(p *pack, req *syncReq, now time.Time) bool {
	return p.taking(now, d.set.packMaxAge) && !d.stopping && !req.Exiting
}

// addKills tells the agent to kill each element it runs that bkill asked to
// kill, that has already ended here, or that is not its own. It returns whether
// any of those is news to the agent.
func (d *daemon) addKills(p *pack, req *syncReq, resp *syncResp) bool {
	news := false

	for _, r := range req.Running {
		e := d.st.Elements[r.Key]
		if e != nil && e.live() && e.Pack == p.ID && !e.Kill {
			continue
		}

		resp.Kill = append(resp.Kill, r.Key)

		if !d.killSent[r.Key] {
			d.killSent[r.Key], news = true, true
		}
	}

	return news
}

// assign hands the pack pending elements, oldest first, up to its free slots.
// Callers hold mu.
func (d *daemon) assign(p *pack) []startOrder {
	free := p.Slots - d.st.packLoad(p.ID)
	seq := p.Seq + 1

	var orders []startOrder

	for free > 0 && len(d.pendQ) > 0 {
		key := d.pendQ[0]
		d.pendQ = d.pendQ[1:]

		e := d.st.Elements[key]
		if e == nil || e.State != statePend {
			continue
		}

		e.State, e.Pack, e.Host, e.Seq = stateAssigned, p.ID, p.Host, seq
		orders = append(orders, d.orderFor(e))
		free--
	}

	if len(orders) > 0 {
		p.Seq = seq
		d.dirty = true
	}

	return orders
}

func (d *daemon) orderFor(e *element) startOrder {
	a := d.st.Arrays[e.ID]

	return startOrder{
		Key: e.key(), ID: e.ID, Index: e.Index, Array: e.Array, Spec: a.Spec, Cmd: a.Cmd,
		Env: d.st.Envs[a.EnvKey], Cwd: a.Cwd, Out: a.Out, Err: a.Err,
	}
}
