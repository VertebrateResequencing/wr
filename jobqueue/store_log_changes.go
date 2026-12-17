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

package jobqueue

// This file is the log store's change queue (see logChangeQueue): the state
// records of job changes the server makes with its queue locked, which one
// goroutine at a time encodes and appends, so the server never waits for them.

import (
	"context"
	"runtime/debug"
	"sync"
	"sync/atomic"

	"github.com/VertebrateResequencing/wr/clog"
)

// logQueuedChange is a state record of k, with seq and run state rs, whose
// write calls finished once it has finished or failed to append.
type logQueuedChange struct {
	k        logKey
	seq      uint64
	rs       logRunState
	finished func()
}

// closeChanges marks s closed, reporting whether it already was, and, if it
// was not, appends the records queued in its change queue. It marks s closed
// and takes them in one hold of the queue's lock, so every record pushed
// before s was closed is appended, even one pushed once close had waited for
// the drain (a server queue callback can change a job as the store closes),
// and every record pushed after is left to the drain that push starts, which
// finds s closed and fails it. The caller holds closeMu's write lock, so no
// write or drain is appending meanwhile.
func (s *logStore) closeChanges() bool {
	q := &s.changes

	q.appendMu.Lock()
	defer q.appendMu.Unlock()

	q.mu.Lock()

	already := s.closed.Swap(true)

	var pending []logQueuedChange
	if !already {
		pending, q.pending = q.pending, nil
	}

	q.mu.Unlock()

	s.appendChanges(pending)

	return already
}

// appendChanges appends pending, records taken from s's change queue, in
// order. The caller holds the queue's appendMu.
func (s *logStore) appendChanges(pending []logQueuedChange) {
	for i := range pending {
		s.appendChange(&pending[i])
		s.writing.Add(-1)
		s.changes.queued.Add(-1)
	}
}

// appendChange encodes and appends c, without waiting for it; the caller holds
// closeMu, its read lock or, closing, its write lock, and the change queue's
// appendMu. A panic doing so is logged with its stack and treated as a failed
// append, as the store treats a failed write: the record is lost, its key is
// no longer noted as written (finished), and the drain goes on to the next, so
// the store is never left with records it will not write, a writing count
// that never falls, or a drain that close waits for in vain.
func (s *logStore) appendChange(c *logQueuedChange) {
	finished := sync.OnceFunc(c.finished)

	var counted, returned bool

	defer func() {
		if r := recover(); r != nil {
			s.changePanicked(r, finished, counted && !returned)
		}
	}()

	if fn := logChangeAppendHook.Load(); fn != nil {
		(*fn)(s)
	}

	var f logFrames

	s.addStateAt(&f, logRecState, c.seq, c.k, &c.rs)

	// One record takes writeFramesCounted's single-frame path, which returns
	// no error; a failure of the write itself is the write's, not this call's.
	_, _ = s.writeFramesCounted(&f, finished, &counted) //nolint:errcheck // never fails, as said above
	returned = true
}

// queueJobChange makes change to job under its write lock, then takes the seq
// of job's state record and the run state it records, under job's read lock,
// so a later change of job, or its next reservation, takes a later seq, and
// recovery sees whichever was made last. It leaves the record to be encoded and
// appended by the store's change appender (see logChangeQueue), without waiting
// for it.
//
// The server calls it with its queue locked: once per job of a kick, resume or
// suspend, and in releaseAbandonedItem, under ReleaseWith. The less it does
// there, the sooner a reserve waiting on the queue gets in.
func (s *logStore) queueJobChange(ctx context.Context, job *Job, change func(*Job)) {
	job.Lock()
	change(job)
	job.Unlock()

	k, err := parseLogKey(job.Key())
	if err != nil {
		clog.Error(ctx, "Database operation updateJobAfterChange failed", "err", s.underName(err))

		return
	}

	if s.lockIfNotReviving(job, k) != nil {
		s.changes.startReviving()

		go s.queueRevivingChange(job, k)

		return
	}

	c := logQueuedChange{k: k}
	c.rs, c.seq, c.finished = s.takeStateLocked(job, k)

	s.changes.push(s, c)
}

// queueRevivingChange is queueJobChange of job, as k, for a key a write in
// flight is making live: once no write is, it takes the record's seq and run
// state, as queueJobChange does, and pushes it to the change queue, before the
// change stops counting in the queue's reviving, so close waits for it.
func (s *logStore) queueRevivingChange(job *Job, k logKey) {
	defer s.changes.endReviving()

	s.lockUnlessReviving(job, k)

	c := logQueuedChange{k: k}
	c.rs, c.seq, c.finished = s.takeStateLocked(job, k)

	if logRevivingPushHook != nil {
		logRevivingPushHook()
	}

	s.changes.push(s, c)
}

// logChangeQueue holds the state records queueJobChange has taken the
// seqs and run states of, until one goroutine at a time, started by the push
// that finds none running, encodes and appends them. A record appended after
// a later seq's is no different from one appended before it: recovery and the
// store's state rank a key's state records by seq. Any other write appends
// the records queued before it first (see write), so it is durable no earlier
// than they are. Each pushed record counts in the store's writing until it has
// been appended, so flush waits for it, and close waits for the queue to be
// drained, and for the changes queueJobChange queues from goroutines of their
// own (see queueRevivingChange), before it closes the writer.
type logChangeQueue struct {
	mu      sync.Mutex
	pending []logQueuedChange
	drained chan struct{} // closed once the running drain stops; nil if none

	// appendMu is held by whoever appends queued records, for as long as it
	// appends a batch it has taken, so a write that appends those queued
	// before it (see logStore.write) waits for a batch being appended.
	appendMu sync.Mutex

	// queued counts the records pushed and not yet appended (or failed).
	queued atomic.Int64

	// reviving counts the changes queueRevivingChange has yet to push;
	// revived is closed once it falls to zero, and nil while it is.
	reviving int
	revived  chan struct{}
}

// push queues c, starting a drain of s's queue if none is running.
func (q *logChangeQueue) push(s *logStore, c logQueuedChange) {
	s.writing.Add(1)
	q.queued.Add(1)

	q.mu.Lock()
	defer q.mu.Unlock()

	q.pending = append(q.pending, c)

	if q.drained == nil {
		q.drained = make(chan struct{})

		go s.drainChanges()
	}
}

// take returns the queued records, leaving none queued.
func (q *logChangeQueue) take() []logQueuedChange {
	q.mu.Lock()
	defer q.mu.Unlock()

	pending := q.pending
	q.pending = nil

	return pending
}

// endDrainIfEmpty ends the running drain and returns true if no records are
// queued.
func (q *logChangeQueue) endDrainIfEmpty() bool {
	q.mu.Lock()
	defer q.mu.Unlock()

	if len(q.pending) != 0 {
		return false
	}

	close(q.drained)
	q.drained = nil

	return true
}

// startReviving counts a change queueRevivingChange will push.
func (q *logChangeQueue) startReviving() {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.reviving == 0 {
		q.revived = make(chan struct{})
	}

	q.reviving++
}

// endReviving uncounts a change queueRevivingChange has pushed.
func (q *logChangeQueue) endReviving() {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.reviving--

	if q.reviving == 0 {
		close(q.revived)
		q.revived = nil
	}
}

// wait returns once the count of reviving changes, if not zero when called,
// next falls to zero, which can include changes counted after the call, and
// then the drain running, if any, has stopped.
func (q *logChangeQueue) wait() {
	q.mu.Lock()
	revived := q.revived
	q.mu.Unlock()

	if revived != nil {
		<-revived
	}

	q.mu.Lock()
	drained := q.drained
	q.mu.Unlock()

	if drained != nil {
		<-drained
	}
}

// changePanicked handles a panic, r, appending a queued change: it logs it with
// its stack, gives back the write's count in writing if the write had counted
// itself and could not finish (uncounted), and calls finished, recovering a
// panic of its own, so the panic never escapes the drain.
func (s *logStore) changePanicked(r any, finished func(), uncounted bool) {
	clog.Crit(s.ctx, "jobqueue log store change appender panic", "err", r, "panic_stack", string(debug.Stack()))

	if uncounted {
		s.writing.Add(-1)
	}

	defer func() {
		if rf := recover(); rf != nil {
			clog.Crit(s.ctx, "jobqueue log store change appender panic finishing a change", "err", rf)
		}
	}()

	finished()
}

// drainChanges appends the records queued in s's change queue until it is
// empty.
//
// It takes closeMu's read lock before the queue's appendMu, as a write that
// appends the queued records itself does, so it never holds appendMu while
// waiting behind a close for closeMu. Once the store is closed, the records
// it finds are failed, as an append after close is.
func (s *logStore) drainChanges() {
	if fn := logChangeDrainHook.Load(); fn != nil {
		(*fn)(s)
	}

	for {
		s.closeMu.RLock()

		if s.closed.Load() {
			s.failQueuedChanges()
		} else {
			s.appendQueuedChanges()
		}

		s.closeMu.RUnlock()

		if s.changes.endDrainIfEmpty() {
			return
		}
	}
}

// appendQueuedChanges appends the records queued in s's change queue, in the
// order they were queued, once any batch being appended has been. The caller
// holds closeMu's read lock and the store is not closed.
func (s *logStore) appendQueuedChanges() {
	q := &s.changes

	q.appendMu.Lock()
	defer q.appendMu.Unlock()

	s.appendChanges(q.take())
}

// failQueuedChanges drops the records queued in s's change queue, as an append
// after close fails, finishing each, and logs how many it dropped: one line,
// not one per record, as one drain can drop many.
func (s *logStore) failQueuedChanges() {
	q := &s.changes

	q.appendMu.Lock()
	defer q.appendMu.Unlock()

	pending := q.take()
	for _, c := range pending {
		c.finished()
		s.writing.Add(-1)
		q.queued.Add(-1)
	}

	if len(pending) != 0 {
		clog.Error(s.ctx, "Database operation updateJobAfterChange failed",
			"err", errDBClosed, "changes", len(pending))
	}
}
