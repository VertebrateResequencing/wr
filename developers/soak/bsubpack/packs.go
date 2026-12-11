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
	"slices"
	"time"
)

const (
	// submitBackoff is how long the daemon waits after a failed pack bsub.
	submitBackoff = 30 * time.Second

	// missingGrace is how long after its submission bjobs may say a pack is
	// not found before it is taken as gone (bjobs can lag a submission).
	missingGrace = 2 * time.Minute

	// surplusAge is how long a queued pack must have been surplus to the
	// pending elements before the daemon bkills it.
	surplusAge = 5 * time.Minute
)

// packLauncher submits, watches and kills the real pack jobs.
type packLauncher interface {
	// submit submits n packs to queue, returning their ids.
	submit(ctx context.Context, n int, queue string) ([]string, error)

	// states returns the LSF state of each of the given packs that LSF lists,
	// and packNotFound for each that LSF says it does not know. It errors,
	// rather than leaving packs out, when LSF does not answer.
	states(ctx context.Context, ids []string) (map[string]string, error)

	// kill kills the given packs.
	kill(ctx context.Context, ids []string)
}

// surplus returns the newest queued packs whose slots the pending elements do
// not need.
func (c capacity) surplus() []*pack {
	excess := c.free - c.pending

	var packs []*pack

	for _, p := range c.queued {
		if excess < p.Slots {
			break
		}

		excess -= p.Slots
		packs = append(packs, p)
	}

	return packs
}

// lasted records in since when a condition that holds began, returning
// whether it has held for longer than wait.
func lasted(since *time.Time, holds bool, now time.Time, wait time.Duration) bool {
	if !holds {
		*since = time.Time{}

		return false
	}

	if since.IsZero() {
		*since = now
	}

	return now.Sub(*since) > wait
}

// provision submits enough packs for the pending elements once they have been
// short of slots for one provisioning interval, or bkills each of the newest
// packs still queued once it has been surplus to them for surplusAge. Both waits
// stop wr's bsub and bkill churn from swapping queued packs, which keep their
// places in LSF's queue, for new ones at the back of it.
func (d *daemon) provision(ctx context.Context) {
	d.provisionAt(ctx, time.Now())
}

// capacity is the room for pending elements on live packs.
type capacity struct {
	free    int // free slots on packs that are queued or taking elements
	live    int // packs queued or up
	pending int // pending elements
	queue   string
	queued  []*pack // packs queued in LSF, newest (last in LSF's queue) first
}

// measure works out the capacity. Callers hold mu.
func (d *daemon) measure(now time.Time) capacity {
	c := capacity{queue: d.set.queue}

	for _, e := range d.st.sortedElements() {
		if e.State != statePend {
			continue
		}

		if c.pending++; c.queue == "" {
			c.queue = d.st.Arrays[e.ID].Queue
		}
	}

	loads := d.packLoads()

	for _, p := range d.sortedPacks() {
		c.add(p, loads[p.ID], now, d.set.packMaxAge)
	}

	slices.Reverse(c.queued)

	return c
}

func (c *capacity) add(p *pack, load int, now time.Time, maxAge time.Duration) {
	if !p.live() {
		return
	}

	c.live++

	switch {
	case p.State == packQueued:
		c.free += p.Slots
		c.queued = append(c.queued, p)
	case p.taking(now, maxAge):
		c.free += max(p.Slots-load, 0)
	}
}

// provisionAt is provision as of now.
func (d *daemon) provisionAt(ctx context.Context, now time.Time) {
	d.mu.Lock()
	n, queue := d.packsNeeded(now)
	d.mu.Unlock()

	if n == 0 {
		d.trimQueued(ctx, now)

		return
	}

	began := time.Now()
	ids, err := d.launcher.submit(ctx, n, queue)
	now = now.Add(time.Since(began)) // a real bsub can take a while

	d.mu.Lock()
	defer d.mu.Unlock()

	if err != nil {
		d.log.Error("submitting packs failed", "n", n, "err", err)
		d.backoff = now.Add(submitBackoff)

		return
	}

	for _, id := range ids {
		d.st.Packs[id] = &pack{ID: id, State: packQueued, Slots: d.set.slots, Submitted: now}
	}

	d.dirty = true
	d.log.Info("submitted packs", "ids", ids, "queue", queue)
}

// packsNeeded returns how many packs to submit, and to which queue. Callers
// hold mu.
func (d *daemon) packsNeeded(now time.Time) (int, string) {
	if d.stopping || now.Before(d.backoff) {
		return 0, ""
	}

	c := d.measure(now)

	deficit := c.pending - c.free
	if !lasted(&d.shortfallSince, deficit > 0, now, d.every.provision) {
		return 0, ""
	}

	n := (deficit + d.set.slots - 1) / d.set.slots

	return min(n, max(d.set.maxPacks-c.live, 0)), c.queue
}

// trimQueued bkills each of the newest packs queued in LSF that the pending
// elements have not needed for surplusAge, so the older keep their queue
// places. Each pack's wait is its own, and starts again whenever the pending
// elements need it.
func (d *daemon) trimQueued(ctx context.Context, now time.Time) {
	d.mu.Lock()

	surplus := d.measure(now).surplus()
	since := make(map[string]time.Time, len(surplus))

	var ids []string

	for _, p := range surplus {
		began, ok := d.surplusSince[p.ID]
		if !ok {
			began = now
		}

		if now.Sub(began) <= surplusAge {
			since[p.ID] = began

			continue
		}

		ids = append(ids, p.ID)
		d.markDead(p, now, "surplus")
	}

	d.surplusSince = since
	d.mu.Unlock()

	if len(ids) > 0 {
		d.log.Info("bkilling surplus queued packs", "ids", ids)
		d.launcher.kill(ctx, ids)
	}
}

// pollPacks asks LSF about the live packs, and takes those it says ended, or
// says it does not know once they were submitted missingGrace ago, as dead.
// Packs LSF neither lists nor disowns are left as they are.
func (d *daemon) pollPacks(ctx context.Context) {
	d.mu.Lock()

	var ids []string

	for _, p := range d.st.Packs {
		if p.live() {
			ids = append(ids, p.ID)
		}
	}

	d.mu.Unlock()

	if len(ids) == 0 {
		return
	}

	states, err := d.launcher.states(ctx, ids)
	if err != nil {
		d.log.Error("asking LSF about packs failed", "err", err)

		return
	}

	d.applyPackStates(ids, states, time.Now())
}

func (d *daemon) applyPackStates(ids []string, states map[string]string, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()

	for _, id := range ids {
		p := d.st.Packs[id]
		if p == nil || !p.live() {
			continue
		}

		stat := states[id]
		if (stat == packNotFound && now.Sub(p.Submitted) > missingGrace) || packEnded(stat) {
			d.markDead(p, now, "lsf "+stat)
		}
	}
}

func packEnded(stat string) bool {
	return stat == stateDone || stat == stateExit || stat == "ZOMBI"
}

// markDead records that the pack's job ended, as how says, and so did every
// element on it. Callers hold mu.
func (d *daemon) markDead(p *pack, now time.Time, how string) {
	d.endPack(p, packDead, now, how)

	for _, e := range d.st.Elements {
		if e.Pack == p.ID && e.onPack() {
			e.finish(exitPackGone, now)
		}
	}

	d.notify()
}

// endPack records that the pack ended in state at now, and logs how: every
// pack end the daemon sees, whether an agent's report, bjobs or the daemon
// itself noticed it, is logged here. Callers hold mu.
func (d *daemon) endPack(p *pack, state string, now time.Time, how string) {
	p.State, p.Ended = state, now
	d.dirty = true
	d.log.Info("pack ended", "id", p.ID, "how", how, "host", p.Host)
}

// killLivePacks bkills every pack still queued or up, returning how many.
func (d *daemon) killLivePacks(ctx context.Context) int {
	d.mu.Lock()

	var ids []string

	for _, p := range d.st.Packs {
		if p.live() {
			ids = append(ids, p.ID)
			d.markDead(p, time.Now(), "stopping")
		}
	}

	d.mu.Unlock()

	if len(ids) > 0 {
		d.launcher.kill(ctx, ids)
	}

	return len(ids)
}
