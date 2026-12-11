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

	// missingGrace is how long a submitted pack may be missing from bjobs
	// before it is taken as gone (bjobs can lag a submission).
	missingGrace = 2 * time.Minute

	// surplusAge is how long a pack must have been queued in LSF before the
	// daemon bkills it as surplus to the pending elements.
	surplusAge = 5 * time.Minute
)

// packLauncher submits, watches and kills the real pack jobs.
type packLauncher interface {
	// submit submits n packs to queue, returning their ids.
	submit(ctx context.Context, n int, queue string) ([]string, error)

	// states returns the LSF state of each of the given packs that LSF still
	// knows.
	states(ctx context.Context, ids []string) (map[string]string, error)

	// kill kills the given packs.
	kill(ctx context.Context, ids []string)
}

// provision submits enough packs for the pending elements, or bkills packs
// still queued that are surplus to them.
func (d *daemon) provision(ctx context.Context) {
	d.mu.Lock()
	n, queue := d.packsNeeded(time.Now())
	d.mu.Unlock()

	if n == 0 {
		d.trimQueued(ctx)

		return
	}

	ids, err := d.launcher.submit(ctx, n, queue)
	now := time.Now()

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

// capacity is the room for pending elements on live packs.
type capacity struct {
	free     int // free slots on packs that are queued or taking elements
	live     int // packs queued or up
	pending  int // pending elements
	queue    string
	surplusQ []*pack // queued packs old enough to bkill as surplus, newest first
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

	slices.Reverse(c.surplusQ)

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

		if now.Sub(p.Submitted) > surplusAge {
			c.surplusQ = append(c.surplusQ, p)
		}
	case p.taking(now, maxAge):
		c.free += max(p.Slots-load, 0)
	}
}

// packsNeeded returns how many packs to submit, and to which queue. Callers
// hold mu.
func (d *daemon) packsNeeded(now time.Time) (int, string) {
	if d.stopping || now.Before(d.backoff) {
		return 0, ""
	}

	c := d.measure(now)

	deficit := c.pending - c.free
	if deficit <= 0 {
		return 0, ""
	}

	n := (deficit + d.set.slots - 1) / d.set.slots

	return min(n, max(d.set.maxPacks-c.live, 0)), c.queue
}

// trimQueued bkills packs queued in LSF for a while that the pending elements
// do not need.
func (d *daemon) trimQueued(ctx context.Context) {
	d.mu.Lock()

	c := d.measure(time.Now())
	excess := c.free - c.pending

	var ids []string

	for _, p := range c.surplusQ {
		if excess < p.Slots {
			break
		}

		excess -= p.Slots
		ids = append(ids, p.ID)
		d.markDead(p, time.Now())
	}

	d.mu.Unlock()

	if len(ids) > 0 {
		d.log.Info("bkilling surplus queued packs", "ids", ids)
		d.launcher.kill(ctx, ids)
	}
}

// pollPacks asks LSF about the live packs, and takes those it says ended, or
// has not known for missingGrace, as dead.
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

		stat, known := states[id]
		if (!known && now.Sub(p.Submitted) > missingGrace) || packEnded(stat) {
			d.log.Info("pack gone", "id", id, "lsfState", stat, "known", known)
			d.markDead(p, now)
		}
	}
}

func packEnded(stat string) bool {
	return stat == stateDone || stat == stateExit || stat == "ZOMBI"
}

// markDead records that the pack's job ended, and so did every element on it.
// Callers hold mu.
func (d *daemon) markDead(p *pack, now time.Time) {
	p.State, p.Ended = packDead, now

	for _, e := range d.st.Elements {
		if e.Pack == p.ID && e.onPack() {
			e.finish(exitPackGone, now)
		}
	}

	d.notify()
}

// killLivePacks bkills every pack still queued or up, returning how many.
func (d *daemon) killLivePacks(ctx context.Context) int {
	d.mu.Lock()

	var ids []string

	for _, p := range d.st.Packs {
		if p.live() {
			ids = append(ids, p.ID)
			d.markDead(p, time.Now())
		}
	}

	d.mu.Unlock()

	if len(ids) > 0 {
		d.launcher.kill(ctx, ids)
	}

	return len(ids)
}
