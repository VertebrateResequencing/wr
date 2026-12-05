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

// This file reads the latest durable specs and states of live jobs in batches,
// reading each frame holding them once, into read buffers the store keeps for
// reuse.

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/VertebrateResequencing/wr/jobqueue/wal"
)

// readBufsMax is the most storage the store keeps in its read buffers for
// reuse (see putReadBufs): those grown past it to read a bigger frame are
// dropped, so that one huge frame does not pin its size for good. A var so
// tests can shrink it.
var readBufsMax = 64 << 20 //nolint:gochecknoglobals // tuning knob, varied by tests

// jobRecordTypes are the types of the records a jobRecord's which names.
var jobRecordTypes = [2]logRecordType{logRecSpec, logRecState} //nolint:gochecknoglobals // a constant table

// jobRecord is a record readJobBodies reads: the spec (which 0) or state
// (which 1) record of its job'th job, at ref.
type jobRecord struct {
	ref   wal.Ref
	job   int
	which int
}

// readJobBodies returns a copy of the body after the key of the spec and state
// records at each of refs whose live is true, nil for one not read. It reads
// the frames holding them in file and offset order, each once. It returns
// errDBClosed once s is closed (see isClosed), including when a close closes
// a file under it (see closedOr).
func (s *logStore) readJobBodies(refs [][2]wal.Ref, live []bool) ([][2][]byte, error) {
	if s.isClosed() {
		return nil, errDBClosed
	}

	recs := make([]jobRecord, 0, 2*len(refs)) //nolint:mnd // a spec and a state each

	for i, r := range refs {
		if live[i] {
			recs = append(recs, jobRecord{ref: r[0], job: i}, jobRecord{ref: r[1], job: i, which: 1})
		}
	}

	slices.SortFunc(recs, func(a, b jobRecord) int {
		return cmp.Or(cmp.Compare(a.ref.File, b.ref.File), cmp.Compare(a.ref.Off, b.ref.Off),
			cmp.Compare(a.ref.Idx, b.ref.Idx))
	})

	bodies := make([][2][]byte, len(refs))

	for len(recs) > 0 {
		n := frameRun(recs)
		if err := s.readFrameJobBodies(recs[:n], bodies); err != nil {
			return nil, s.closedOr(err)
		}

		recs = recs[n:]
	}

	return bodies, nil
}

// frameRun returns how many of recs, sorted by Ref, from the first are of the
// first's frame.
func frameRun(recs []jobRecord) int {
	n := 1
	for n < len(recs) && recs[n].ref.File == recs[0].ref.File && recs[n].ref.Off == recs[0].ref.Off {
		n++
	}

	return n
}

// readFrameJobBodies sets in bodies a copy of the body after the key of each
// of recs, records of one frame in index order, reading the frame once. One
// the frame does not hold is left nil.
func (s *logStore) readFrameJobBodies(recs []jobRecord, bodies [][2][]byte) error {
	f, err := s.segmentFile(recs[0].ref.File)
	if err != nil {
		return err
	}

	callHook(&logFrameReadHook)

	bufs := s.takeReadBufs()
	defer s.putReadBufs(bufs)

	return wal.ReadFrameInto(f, recs[0].ref.Off, bufs, func(ref wal.Ref, rec []byte) error {
		var errt error

		recs, errt = takeJobBodies(recs, ref.Idx, rec, bodies)

		return errt
	})
}

// takeJobBodies sets in bodies a copy of the body after the key of rec, the
// record at index idx of its frame, for each of recs, in index order, at idx,
// and returns those after idx: those before it the frame does not hold, so they
// are left nil. A copy, as rec is only valid until wal.ReadFrame's fn returns.
func takeJobBodies(recs []jobRecord, idx uint32, rec []byte, bodies [][2][]byte) ([]jobRecord, error) {
	for ; len(recs) > 0 && recs[0].ref.Idx <= idx; recs = recs[1:] {
		if recs[0].ref.Idx < idx {
			continue
		}

		body, err := keyedBody(rec, recs[0].ref, jobRecordTypes[recs[0].which])
		if err != nil {
			return recs, err
		}

		bodies[recs[0].job][recs[0].which] = slices.Clone(body)
	}

	return recs, nil
}

// liveJobsOf returns the job of each of keys, as its latest durable spec and
// state, or nil for one that is not live. It reads each frame holding their
// records once (see readJobBodies), since a block's records can only be read
// by decompressing the whole block: reading each through its Ref would cost a
// block per record, quadratic in the jobs one add stored in one block. It
// returns errDBClosed once s is closed (see readJobBodies).
func (s *logStore) liveJobsOf(keys []logKey) ([]*Job, error) {
	refs, live, gen := s.liveRefsOf(keys)
	defer s.releaseRefs(gen)

	bodies, err := s.readJobBodies(refs, live)
	if err != nil {
		return nil, err
	}

	jobs := make([]*Job, len(keys))

	for i := range keys {
		if !live[i] {
			continue
		}

		b := bodies[i]
		if b[0] == nil || b[1] == nil {
			return nil, fmt.Errorf("%w: live job %s has no record", errStoreCorrupt, keys[i])
		}

		if jobs[i], err = s.jobOf(b[0], b[1]); err != nil {
			return nil, err
		}
	}

	return jobs, nil
}

// liveRefsOf returns the Refs of the spec and state records of each of keys,
// and whether it is live (its Refs are zero if not), with the hold (see
// holdRefs) the caller releases once it has read them.
func (s *logStore) liveRefsOf(keys []logKey) ([][2]wal.Ref, []bool, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	refs := make([][2]wal.Ref, len(keys))
	live := make([]bool, len(keys))

	for i, k := range keys {
		if e := s.state.live[k]; e != nil {
			refs[i], live[i] = [2]wal.Ref{e.spec, e.state}, true
		}
	}

	return refs, live, s.holdRefs()
}

// takeReadBufs returns the store's kept read buffers, for the caller alone
// until it gives them back with putReadBufs, or new ones if another reader has
// them. Reading a frame into kept buffers saves allocating storage as big as
// the frame and its decompressed block on every read, which for an add's
// dependents is a block holding all of them.
func (s *logStore) takeReadBufs() *wal.FrameBuffers {
	s.readBufsMu.Lock()
	defer s.readBufsMu.Unlock()

	bufs := s.readBufs
	s.readBufs = nil

	if bufs == nil {
		bufs = new(wal.FrameBuffers)
	}

	return bufs
}

// putReadBufs keeps bufs, which takeReadBufs returned and the caller no longer
// uses, for the next reader, unless the store already keeps some, or they have
// grown past readBufsMax, when they are dropped.
func (s *logStore) putReadBufs(bufs *wal.FrameBuffers) {
	if bufs.Size() > readBufsMax {
		return
	}

	s.readBufsMu.Lock()
	defer s.readBufsMu.Unlock()

	if s.readBufs == nil {
		s.readBufs = bufs
	}
}
