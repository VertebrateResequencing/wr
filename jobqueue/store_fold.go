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

// This file is the log store's folder (spec "Folder and history"): one
// background goroutine, never on a reply path, that at least once a second
// reads the log from where it last read to up to the writer's durable end and
// folds into the open history segment (see store_seal.go) every complete
// record (with its spec), rglookup, modify and removed deps record, and the
// learned-requirement samples of complete and exitstat records. It also holds
// the log store's learned requirements, which it invalidates as it folds new
// samples.

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue/scheduler"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
)

const (
	// foldFailedLogMsg is logged, at most once per foldFailedLogEvery, while
	// folds fail.
	foldFailedLogMsg = "history fold failed"

	// foldFailedLogEvery is the least time between foldFailedLogMsg lines.
	foldFailedLogEvery = time.Minute

	// foldWriterName is the writer= value of the folder's "db writer" line.
	foldWriterName = "fold"

	// foldInterval is the most time between the end of one fold and the start
	// of the next, while folds succeed.
	foldInterval = time.Second

	// foldChunkRecords is how many log records one fold chunk reads before it
	// ends, at the next frame (see foldNow), so that a backlog's fold holds its
	// records in memory a chunk at a time. It is about 2,000 archives (a
	// complete and a delete record each), sized when each chunk was a
	// history.bolt commit: with 64 writers archiving as fast as they can, a
	// fold of 4,096 took about 170ms and left the slowest archive near what it
	// is with no folder (35ms against up to 26ms), where 16,384 made it 70ms
	// and 65,536 170ms, while 1,024 bought no more throughput for four times
	// the commits.
	foldChunkRecords = 4096
)

// errFoldChunkFull stops a fold's reading of the log at a frame once it has
// read its chunk's records.
var errFoldChunkFull = errors.New("fold chunk full")

// Test seams, nil outside tests. They are atomic, as the folder goroutines of
// stores a test is not looking at read them too.
var (
	// logFoldHook is called by the folder goroutine before each fold; false
	// skips that fold, so a hook can pause the folder, or block it.
	logFoldHook atomic.Pointer[func() bool] //nolint:gochecknoglobals // a test seam

	// logFoldReadHook is called by each fold once it has read its chunk of the
	// log, before it folds it.
	logFoldReadHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam

	// logFoldWrittenHook is called by each fold once it has written its
	// records into the open history segment, before it publishes their
	// learned-requirement samples or moves the folder's position; an error it
	// returns fails the fold.
	logFoldWrittenHook atomic.Pointer[func() error] //nolint:gochecknoglobals // a test seam

	// logFoldBatchHook is called by each fold after each batch of its changes
	// to the in-memory state, with the store's lock released (see
	// foldHistory).
	logFoldBatchHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam

	// logFoldChunkRecords, if above 0, replaces foldChunkRecords.
	logFoldChunkRecords atomic.Int64 //nolint:gochecknoglobals // a test seam
)

// compareReqStatValues orders sample values as their keys sort (see
// reqStatKey): by value if neither is negative.
func compareReqStatValues(a, b int) int {
	if a >= 0 && b >= 0 {
		return cmp.Compare(a, b)
	}

	return bytes.Compare(reqStatKey("", a), reqStatKey("", b))
}

// foldComplete is a complete record a fold read: its key, seq and body after
// the key, and the latest spec record of its key its chunk read before it, if
// any.
type foldComplete struct {
	key      logKey
	seq      uint64
	body     []byte
	readSpec wal.Ref
	hasSpec  bool
}

// specOf returns the spec record of c's history entry: the one the reducer
// paired with c, if c applied as its key's overlay entry, whether or not a
// later complete record of its key has replaced it since (logState.replaced);
// else, as c has not applied yet, the one it will pair c with, which no write
// of the key's spec can change first, as each claims the key until it has
// applied (spec "Write path", claims): the latest of its key read before it in
// its chunk, else its key's live spec, else its overlay entry's.
//
// The chunk's own spec records suffice. Every earlier write of c's key has
// applied (claims), so if the key is live its live spec is the one; if it is
// not, c's write is an archive of a key not live, a single write the log
// makes as one block, which holds the key's spec record too and which no
// chunk splits.
func (st *logState) specOf(c *foldComplete) (wal.Ref, bool) {
	if h := st.appliedAs(c); h != nil {
		return h.spec, true
	}

	switch e, h := st.live[c.key], st.overlay[c.key]; {
	case c.hasSpec:
		return c.readSpec, true
	case e != nil:
		return e.spec, true
	case h != nil:
		return h.spec, true
	default:
		return wal.Ref{}, false
	}
}

// appliedAs returns the overlay entry c applied as, its key's current one or
// one a later one replaced, or nil if c has not applied as one.
func (st *logState) appliedAs(c *foldComplete) *logHistory {
	if h := st.overlay[c.key]; h != nil && h.seq == c.seq {
		return h
	}

	for _, h := range st.replaced[c.key] {
		if h.seq == c.seq {
			return h
		}
	}

	return nil
}

// foldRead is one fold's reading of the log, a chunk of foldNow's: the
// records it folds, in log order, the latest spec record of each key it has
// read, how many records it has read, the most it reads before ending at a
// frame, and, reading a checkpoint's backlog, the position in the wal of the
// frame of the last record it read.
type foldRead struct {
	s         *logStore
	completes []foldComplete
	lookups   []historyLookup
	samples   []jobExitData
	removed   []historyRemovedDeps
	specs     map[logKey]wal.Ref
	records   int
	chunk     int
	lastFrame historyPos
}

// newFoldRead returns an empty foldRead of s.
func newFoldRead(s *logStore) *foldRead {
	chunk := foldChunkRecords
	if n := logFoldChunkRecords.Load(); n > 0 {
		chunk = int(n)
	}

	return &foldRead{s: s, specs: make(map[logKey]wal.Ref), chunk: chunk}
}

// readFile reads wal file files[i] from from, if it is from's file, or its
// start, to durEnd, if it is durFile, or else to its valid end. If it reaches
// a frame once r has read its chunk's records, it stops there, before that
// frame, and returns where.
func (r *foldRead) readFile(files []uint32, i int, from historyPos, durFile uint32,
	durEnd int64) (*historyPos, error) {
	n := files[i]

	limit, err := r.s.foldLimit(files, i, durFile, durEnd)
	if err != nil {
		return nil, err
	}

	var start int64
	if n == from.file {
		start = int64(from.off) //nolint:gosec // an offset
	}

	if limit <= start {
		return nil, nil //nolint:nilnil // nothing to read is not an error
	}

	return r.scanFile(n, start, limit)
}

// scanFile reads wal file n from start to limit, for readFile.
func (r *foldRead) scanFile(n uint32, start, limit int64) (*historyPos, error) {
	f, err := r.s.segmentFile(n)
	if err != nil {
		return nil, err
	}

	end, err := wal.Scan(io.NewSectionReader(f, start, limit-start), func(ref wal.Ref, rec []byte) error {
		ref.File, ref.Off = n, ref.Off+uint64(start) //nolint:gosec // an offset

		return r.record(ref, rec)
	})

	switch {
	case errors.Is(err, errFoldChunkFull):
		return &historyPos{file: n, off: uint64(start + end)}, nil //nolint:gosec // an offset
	case err == nil && end != limit-start:
		err = fmt.Errorf("%w: wal file %08x is damaged at %d, before its durable end %d",
			errStoreCorrupt, n, start+end, limit)
	}

	return nil, err
}

// record notes rec, at ref, if a fold folds it or needs it: a spec record, as
// the spec of a complete record of its key after it, and the records the fold
// folds. A wal file's header, its first frame, is skipped. It returns
// errFoldChunkFull at the first record of a frame after a header once r has
// read its chunk's records, so a chunk never ends inside a block.
func (r *foldRead) record(ref wal.Ref, rec []byte) error {
	if ref.Off == 0 {
		return nil
	}

	if ref.Idx == 0 && r.records >= r.chunk {
		return errFoldChunkFull
	}

	r.records++

	parsed, err := parseLogRecord(rec)
	if err == nil {
		err = r.note(ref, &parsed)
	}

	if err != nil {
		return fmt.Errorf("%w: wal file %08x at %d: %w", errStoreCorrupt, ref.File, ref.Off, err)
	}

	return nil
}

// note notes parsed, the record at ref, if a fold folds it or needs it.
func (r *foldRead) note(ref wal.Ref, parsed *logRecord) error {
	switch parsed.typ {
	case logRecSpec:
		r.specs[parsed.key] = ref
	case logRecComplete:
		readSpec, hasSpec := r.specs[parsed.key]
		r.completes = append(r.completes, foldComplete{key: parsed.key, seq: parsed.seq,
			body: append([]byte(nil), parsed.body...), readSpec: readSpec, hasSpec: hasSpec})
	case logRecRGLookup:
		r.lookups = append(r.lookups, historyLookup{repGroup: strings.Clone(parsed.name), key: parsed.key,
			seq: parsed.seq})
	case logRecModify:
		r.lookups = append(r.lookups, historyLookup{key: parsed.key, seq: parsed.seq, dropped: true})
	default:
		return r.noteOther(parsed)
	}

	return nil
}

// noteOther is note of parsed, a record of a type other than spec, complete,
// rglookup and modify: it notes an exitstat record's samples and a removed
// deps record's postings.
func (r *foldRead) noteOther(parsed *logRecord) error {
	switch parsed.typ {
	case logRecExitStat:
		exit, err := parseExitStat(parsed.body)
		if err != nil {
			return err
		}

		r.samples = append(r.samples, exit)
	case logRecRemovedDeps:
		r.removed = append(r.removed, historyRemovedDeps{key: parsed.key, seq: parsed.seq,
			depDeps: logSpecIndex{depDeps: parsed.names}.cloned().depDeps})
	default:
	}

	return nil
}

// fold returns the fold of what r read, to position to: each complete record
// with the job of its history entry, made of its spec (see specOf) and its
// body.
func (r *foldRead) fold(to historyPos) (*historyFold, error) {
	f := &historyFold{lookups: r.lookups, samples: r.samples, removedDeps: r.removed, to: to}

	specRefs, gen := r.specRefs()

	callHook(&logFoldSpecsHook)

	bodies, err := r.s.readRecordBodies(maps.Values(specRefs))

	r.s.releaseRefs(gen)

	if err != nil {
		return nil, err
	}

	for i, c := range r.completes {
		ref, ok := specRefs[i]
		if !ok {
			continue
		}

		job, errj := r.s.jobOf(bodies[ref], c.body)
		if errj != nil {
			return nil, errj
		}

		f.complete = append(f.complete, historyFolded{key: c.key, seq: c.seq, job: job})
	}

	return f, nil
}

// specRefs returns the Ref of the spec of each of r's complete records, by
// index, leaving out one with none, which the reducer drops too (see
// applyComplete), and the hold (see holdRefs) to release once they are read, so
// that no checkpoint deletes a file they name meanwhile.
func (r *foldRead) specRefs() (map[int]wal.Ref, uint64) {
	refs := make(map[int]wal.Ref, len(r.completes))

	r.s.mu.RLock()
	defer r.s.mu.RUnlock()

	for i := range r.completes {
		if ref, ok := r.s.state.specOf(&r.completes[i]); ok {
			refs[i] = ref
		}
	}

	return refs, r.s.holdRefs()
}

// readFiles reads, as readFile does, each of files between positions from and
// to, returning where it stopped: to, or the end of its chunk.
func (r *foldRead) readFiles(files []uint32, from, to historyPos) (historyPos, error) {
	for i, n := range files {
		if n < from.file || n > to.file {
			continue
		}

		stop, err := r.readFile(files, i, from, to.file, int64(to.off)) //nolint:gosec // an offset
		if err != nil {
			return to, err
		}

		if stop != nil {
			return *stop, nil
		}
	}

	return to, nil
}

// callHook calls the func h holds, if any.
func callHook(h *atomic.Pointer[func()]) {
	if fn := h.Load(); fn != nil {
		(*fn)()
	}
}

// readLog reads the log between positions from and to, from the backlog of
// checkpoint ckpt if from is before its cut, returning where it stopped.
func (r *foldRead) readLog(from, to historyPos, ckpt uint32) (historyPos, error) {
	if from.file < ckpt {
		return r.readBacklog(ckpt, from)
	}

	files, err := walFileNumbers(r.s.dir)
	if err != nil {
		return historyPos{}, err
	}

	return r.readFiles(files, from, to)
}

// frameIdxs returns the index of each of refs' records by the Ref of its frame
// (its Idx 0), and how many refs there are.
func frameIdxs(refs iter.Seq[wal.Ref]) (map[wal.Ref]map[uint32]bool, int) {
	frames := make(map[wal.Ref]map[uint32]bool)
	n := 0

	for ref := range refs {
		n++

		frame := wal.Ref{File: ref.File, Off: ref.Off}
		if frames[frame] == nil {
			frames[frame] = make(map[uint32]bool)
		}

		frames[frame][ref.Idx] = true
	}

	return frames, n
}

// mergeReqStatValues returns the distinct values of each of values, in the
// order history.bolt's keys of samples sort in (see reqStatKey).
func mergeReqStatValues(values ...[]int) []int {
	merged := slices.SortedFunc(slices.Values(slices.Concat(values...)), compareReqStatValues)

	return slices.Compact(merged)
}

// foldLimit returns where a fold reads wal file files[i] to: durEnd, if it is
// durFile, the end of the durable log, else the end recovery gives it.
func (s *logStore) foldLimit(files []uint32, i int, durFile uint32, durEnd int64) (int64, error) {
	if files[i] == durFile {
		return durEnd, nil
	}

	limit, err := s.walValidEnd(files, i)
	if err == nil && limit < 0 {
		err = fmt.Errorf("%w: wal file %08x has no recorded end, before the durable %08x",
			errStoreCorrupt, files[i], durFile)
	}

	return limit, err
}

// startFolder starts the folder goroutine, which close stops.
func (s *logStore) startFolder() {
	s.foldStop = make(chan struct{})
	s.foldExited = make(chan struct{})

	go s.runFolder()
}

// runFolder folds every foldInterval until stopped, retrying a failed fold
// with the log writer's backoff instead.
func (s *logStore) runFolder() {
	defer internal.LogPanic(s.ctx, "jobqueue log store folder", false)
	defer close(s.foldExited)

	timer := time.NewTimer(foldInterval)
	defer timer.Stop()

	failures := 0

	for {
		select {
		case <-s.foldStop:
			return
		case <-timer.C:
		}

		timer.Reset(s.foldRound(&failures))
	}
}

// foldRound is one of the folder goroutine's rounds: a fold, unless the test
// hook skips it. It returns how long to wait before the next round: the
// backoff after *failures consecutive failed folds, which it counts, else
// foldInterval. A fold that close stopped is not a failure.
func (s *logStore) foldRound(failures *int) time.Duration {
	if hook := logFoldHook.Load(); hook != nil && !(*hook)() {
		return foldInterval
	}

	err := s.foldNow()

	switch {
	case errors.Is(err, errDBClosed):
		return foldInterval
	case err != nil:
		*failures++

		s.foldFailed(err)

		return wal.RetryDelay(*failures)
	default:
		*failures = 0

		return foldInterval
	}
}

// foldFailed logs foldFailedLogMsg at most once per foldFailedLogEvery, with
// how many folds failed since the last. Only the folder goroutine calls it.
func (s *logStore) foldFailed(err error) {
	failures := s.foldFailures.Add(1)

	if time.Since(s.foldFailLogged) < foldFailedLogEvery {
		return
	}

	s.foldFailLogged = time.Now()
	s.foldFailures.Add(-failures)

	clog.Error(s.ctx, foldFailedLogMsg, "err", err, "failures", failures)
}

// stopFolder stops the folder goroutine and makes foldNow return errDBClosed,
// so nothing folds once history is to close, and closes the open history
// segment's file, which the next open keeps to its last commit.
func (s *logStore) stopFolder() error {
	close(s.foldStop)
	<-s.foldExited

	s.foldMu.Lock()
	defer s.foldMu.Unlock()

	s.foldClosed = true

	return s.closeOpen()
}

// foldNow folds the log from where the folder last read to, to the writer's
// durable end as it is when foldNow starts, so that writes meanwhile never
// keep it from returning, as the folder does, and returns once that fold is
// done. Folds are made one at a time, each from where the last ended. A fold
// of more than foldChunkRecords records is made in chunks, each ending at a
// frame and written into the open history segment, which is sealed once due
// (see store_seal.go), so that it holds its records in memory a chunk at a
// time. Once close has asked the folder to stop, it returns errDBClosed after
// the chunk it is folding, so that close never waits for a backlog's fold: the
// next open folds the open segment's records, and the rest, again from the
// folded position.
func (s *logStore) foldNow() error {
	s.foldMu.Lock()
	defer s.foldMu.Unlock()

	if s.foldClosed {
		return errDBClosed
	}

	began := time.Now()
	if s.foldLagFrom.IsZero() {
		s.foldLagFrom = began
	}

	durFile, durEnd := s.w.Durable()
	to := historyPos{file: durFile, off: uint64(durEnd)} //nolint:gosec // an offset

	for {
		done, err := s.foldChunk(to, began)
		if err != nil || done {
			return err
		}

		select {
		case <-s.foldStop:
			return errDBClosed
		default:
		}
	}
}

// foldChunk freezes the open history segment's keys if due (see freezeOpen),
// then folds the log's next chunk towards to (see foldNow), noting how
// long its oldest record may have waited, since foldLagFrom, and reports true,
// having noted that a fold that began at began reached its target, and sealed
// the open segment if it is due, if there was none.
func (s *logStore) foldChunk(to historyPos, began time.Time) (bool, error) {
	s.freezeOpen()

	f, err := s.readFold(to)
	if err != nil {
		return false, err
	}

	if f == nil {
		s.foldLagFrom = began

		return true, s.sealIfDue()
	}

	s.foldStats.observeLag(time.Since(s.foldLagFrom))

	return false, s.foldIntoSegment(f)
}

// readFold reads the log from where the folder last read to, foldTo, to to,
// the writer's durable end, into the fold of it, or of its first chunk (see
// foldNow), or returns nil if foldTo is there already. The caller holds
// foldMu. Before the newest checkpoint's cut it
// reads the checkpoint's backlog, as the wal files before the cut may be gone
// (see readBacklog). A wal file followed by another is read only up to the end
// recovery gives it (see walValidEnd), so an abandoned batch is never folded.
// It holds the Refs of what it reads until it has read the specs of its
// complete records, so that no checkpoint deletes their files meanwhile.
func (s *logStore) readFold(to historyPos) (*historyFold, error) {
	from := s.foldTo

	s.mu.RLock()
	ckpt := s.ckptFrom
	gen := s.holdRefs()
	s.mu.RUnlock()

	defer s.releaseRefs(gen)

	if !to.after(from) {
		return nil, nil //nolint:nilnil // nothing to fold is not an error
	}

	r := newFoldRead(s)

	end, err := r.readLog(from, to, ckpt)
	if err != nil {
		return nil, err
	}

	callHook(&logFoldReadHook)

	return r.fold(end)
}

// readRecordBodies returns the body after the key of each record refs name,
// reading each frame once, so a block holding several is decompressed once.
// The caller holds refs (see holdRefs).
func (s *logStore) readRecordBodies(refs iter.Seq[wal.Ref]) (map[wal.Ref][]byte, error) {
	frames, n := frameIdxs(refs)
	bodies := make(map[wal.Ref][]byte, n)

	keep := func(ref wal.Ref, rec []byte) error {
		parsed, err := parseLogRecord(rec)
		if err != nil {
			return err
		}

		bodies[ref] = append([]byte(nil), parsed.body...)

		return nil
	}

	for frame, idxs := range frames {
		if err := s.readFrameRecords(frame, idxs, keep); err != nil {
			return nil, err
		}
	}

	return bodies, nil
}

// readFrameRecords calls keep with each record of the frame at frame whose
// index is in idxs, and its Ref, reading the frame once. rec is only valid
// until keep returns.
func (s *logStore) readFrameRecords(frame wal.Ref, idxs map[uint32]bool,
	keep func(ref wal.Ref, rec []byte) error,
) error {
	f, err := s.segmentFile(frame.File)
	if err != nil {
		return err
	}

	bufs := s.takeReadBufs()
	defer s.putReadBufs(bufs)

	return wal.ReadFrameInto(f, frame.Off, bufs, func(ref wal.Ref, rec []byte) error {
		if !idxs[ref.Idx] {
			return nil
		}

		ref.File = frame.File

		return keep(ref, rec)
	})
}

// cachedReqGroupRecs returns reqGroup's last loaded learned requirements (nil
// if never loaded) and whether they are current. It does no I/O.
func (s *logStore) cachedReqGroupRecs(reqGroup string) (*scheduler.Requirements, bool) {
	return s.reqStats.cached(reqGroup)
}

// refreshReqGroupRecs loads reqGroup's learned requirements if they are not
// current (the folder invalidates them as it folds new samples), the last load
// started at least the refresh interval ago, and no load is in flight; it
// returns the cached value afterwards.
func (s *logStore) refreshReqGroupRecs(reqGroup string) *scheduler.Requirements {
	return s.reqStats.refresh(reqGroup, s.loadReqGroupRecs)
}

// refreshReqGroupRecsLater is refreshReqGroupRecs in the background, started
// only when a load is due, and not once the store has started closing. As the
// bbolt store's, it takes no context.
//
//nolint:contextcheck,nolintlint // see above
func (s *logStore) refreshReqGroupRecsLater(reqGroup string) {
	s.reqStats.refreshLater(reqGroup, s.loadReqGroupRecs)
}

// warmReqGroupRecs calls refreshReqGroupRecs once for each distinct ReqGroup of
// jobs.
//
//nolint:contextcheck,nolintlint // as refreshReqGroupRecsLater
func (s *logStore) warmReqGroupRecs(jobs []*Job) {
	s.reqStats.warm(jobs, s.loadReqGroupRecs)
}

// reqStatChanges returns the learned-requirements cache's change stamp.
func (s *logStore) reqStatChanges() uint32 {
	return s.reqStats.changes.Load()
}

// setReqStatRefreshInterval sets the least time between loads of one ReqGroup's
// learned requirements.
func (s *logStore) setReqStatRefreshInterval(d time.Duration) {
	s.reqStats.interval = d
}

// setRecRounding sets the rounding, in seconds and MBs, of recommended reserve
// times and memory/disk.
func (s *logStore) setRecRounding(secRound, mbRound int) {
	s.recSecRound = secRound
	s.recMBRound = mbRound
}

// loadReqGroupRecs reads reqGroup's learned requirements from the samples
// history holds: those a conversion copied into history.bolt (or Phase 1's
// folder folded there), those of the sealed segments and those the folder has
// published of the open one, each distinct value once, in the order
// history.bolt's keys sort them in.
func (s *logStore) loadReqGroupRecs(reqGroup string) (*scheduler.Requirements, error) {
	secRound := recommendationRound(s.recSecRound, RecSecRound)
	mbRound := recommendationRound(s.recMBRound, RecMBRound)

	return loadLearnedReqsWith(reqGroup, secRound, mbRound, func(kind histSampleKind, round int) (int, error) {
		// taken as each kind is read, once the load has begun (see
		// loadLearnedReqsWith), so that it reads every sample published before
		// then, as the invalidation that made it due expects
		segs, open := s.segs(), s.openSampled()

		if segs.samples[reqGroup] == nil && open[reqGroup] == nil {
			return recommendedReqGroupStat(s.history.bolt, histSampleBuckets[kind], reqGroup, round)
		}

		values, err := s.boltSampleValues(histSampleBuckets[kind], reqGroup)
		if err != nil {
			return 0, err
		}

		w := newReqStatWindow()
		for _, v := range mergeReqStatValues(values, segs.sampleValues(reqGroup, kind), open.values(reqGroup, kind)) {
			w.add(v)
		}

		return roundRecommendation(w.recommendation, w.maxVal, round), nil
	})
}
