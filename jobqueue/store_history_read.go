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

// This file is the log store's history queries (spec "Folder and history"):
// each answers from the history segments, sealed and open, and the in-memory
// overlay of completions not yet folded into them, filtering live keys exactly
// where the bbolt store's did.
//
// A query copies the overlay before it takes the segment index. The folder
// commits a fold to the open segment, which the index holds, before it drops
// what it folded from the overlay, so a completion is in the copy, the index,
// or both, and never in neither. Where both hold a key, the copy's entry is
// used. A key's liveness is not copied, so before it reads an entry a query
// that skips live keys checks, under the store's lock, that the key is not
// live and the entry is the newest completion the store holds of it, and
// skips the key otherwise (see historyRead.skips): an older entry would
// answer for a re-run that was live at the copy and has completed since.
// Copying the whole overlay is O(overlay), which the folder keeps to about a
// second of completions.

import (
	"bytes"
	"container/heap"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/VertebrateResequencing/wr/jobqueue/wal"
)

// historyBoltFile names history.bolt, the history of a store converted, or
// folded, by a wr built from this branch before 2026-11-29, which no release
// wrote. This wr refuses a store holding one (see refuseHistoryBolt).
const historyBoltFile = "history.bolt"

// errStoreHistoryBolt is the error of opening a store that holds
// history.bolt. It is not errStoreCorrupt, so nothing is restored over the
// store, which can be the only copy of its jobs.
var errStoreHistoryBolt = errors.New("store written by a pre-release wr that kept history in history.bolt")

// sampleReqGroups returns the req group of each of samples, once each.
func sampleReqGroups(samples []histSample) []string {
	reqGroups := make([]string, len(samples))
	for i, sample := range samples {
		reqGroups[i] = sample.reqGroup
	}

	slices.Sort(reqGroups)

	return slices.Compact(reqGroups)
}

// historyPos is a position in the log: a wal file and an offset in it. The
// folded position is the end of the log the folder has folded.
type historyPos struct {
	file uint32
	off  uint64
}

// covers reports whether ref's record is before p, so folded if p is the
// folded position.
func (p historyPos) covers(ref wal.Ref) bool {
	return ref.File < p.file || (ref.File == p.file && ref.Off < p.off)
}

// after reports whether p is later in the log than q.
func (p historyPos) after(q historyPos) bool {
	return p.file > q.file || (p.file == q.file && p.off > q.off)
}

// historyRecent is an archived job retrieveCompleteJobsRecent returns, with
// its endTimeToKey key, which orders them.
type historyRecent struct {
	order []byte
	job   *Job
}

// retrieveCompleteJobsRecent returns the archived jobs that are not live and
// ended at or after cutoff, in ascending end time order (then key order), as
// the bbolt store's endTimeToKey walk gave them.
func (s *logStore) retrieveCompleteJobsRecent(cutoff time.Time) (_ []*Job, retErr error) {
	defer s.nameErr(&retErr)

	var recent []historyRecent

	err := s.viewHistory("", func(r *historyRead) error {
		var err error

		if recent, err = r.overlayRecent(cutoff); err != nil {
			return err
		}

		more, err := r.segRecent(cutoff)
		recent = append(recent, more...)

		return err
	})

	slices.SortFunc(recent, func(a, b historyRecent) int { return bytes.Compare(a.order, b.order) })

	jobs := make([]*Job, len(recent))
	for i := range recent {
		jobs[i] = recent[i].job
	}

	return jobs, err
}

// decodableSegJobs returns, by key, a job of the history entry in r's segments
// of each of keys for each time keys holds its key, reading each segment block
// once (see histIndex.eachRecord), and none of an entry that cannot be decoded.
func (r *historyRead) decodableSegJobs(keys []logKey) (map[logKey][]*Job, error) {
	wanted := make(map[logKey]int)

	var refs []histRef

	for _, k := range keys {
		if ref, ok := r.segRef(k); ok {
			refs = append(refs, ref)
			wanted[k]++
		}
	}

	jobs := make(map[logKey][]*Job, len(wanted))

	err := r.segs.eachRecord(refs, func(rec histJobRecord) error {
		return r.addDecodableSegJobs(jobs, rec, wanted[rec.key])
	})

	return jobs, err
}

// addDecodableSegJobs adds to jobs, under rec's key, n jobs of rec, a record of
// r's segments, each decoded on its own, or none if it cannot be decoded.
func (r *historyRead) addDecodableSegJobs(jobs map[logKey][]*Job, rec histJobRecord, n int) error {
	for range n {
		job, err := r.decodableSegJob(rec)
		if err != nil {
			return err
		}

		if job != nil {
			jobs[rec.key] = append(jobs[rec.key], job)
		}
	}

	return nil
}

// decodableSegJob returns the job of rec, a record of r's segments, counting it
// in s.archivedDecodes, or nil if it cannot be decoded.
func (r *historyRead) decodableSegJob(rec histJobRecord) (*Job, error) {
	r.s.archivedDecodes.Add(1)

	job, err := jobOfFlat(slices.Clone(rec.spec), slices.Clone(rec.state), r.s.ch)
	if errors.Is(err, errFlatMalformed) {
		return nil, nil //nolint:nilnil // an entry that cannot be decoded is skipped, not an error
	}

	return job, err
}

// decodableJob returns the job of k's history entry, taking it from segJobs,
// the next of those decodableSegJobs gave, unless k is in r's overlay copy, or
// nil if k has no entry or its entry cannot be decoded.
func (r *historyRead) decodableJob(k logKey, segJobs map[logKey][]*Job) (*Job, error) {
	if _, ok := r.overlay[k]; !ok {
		got := segJobs[k]
		if len(got) == 0 {
			return nil, nil //nolint:nilnil // no decodable entry is skipped, not an error
		}

		segJobs[k] = got[1:]

		return got[0], nil
	}

	job, err := r.job(k)
	if errors.Is(err, errFlatMalformed) {
		return nil, nil //nolint:nilnil // an entry that cannot be decoded is skipped, not an error
	}

	return job, err
}

// completedAs returns, by key, the RepGroup and EndTime of the job of the
// history entry of each of keys that has one, as r.jobs reads them, each
// segment block once, but keeping no job, as an add can check millions. Each
// distinct RepGroup of r's segments is cloned once, as the jobs' strings alias
// the blocks of the cache, and the RepGroups are few.
func (r *historyRead) completedAs(keys []logKey) (map[logKey]completedElsewhere, error) {
	as := make(map[logKey]completedElsewhere, len(keys))

	refs, err := r.segRefsElseJobs(keys, func(k logKey, job *Job) {
		as[k] = completedElsewhere{repGroup: job.RepGroup, endTime: job.EndTime}
	})
	if err != nil {
		return nil, err
	}

	repGroups := make(map[string]string)

	err = r.segs.eachRecord(refs, func(rec histJobRecord) error {
		r.s.archivedDecodes.Add(1)

		job, errj := jobOfFlat(rec.spec, rec.state, r.s.ch)
		if errj != nil {
			return errj
		}

		as[rec.key] = completedElsewhere{repGroup: interned(repGroups, job.RepGroup), endTime: job.EndTime}

		return nil
	})

	return as, err
}

// interned returns the copy of name in names, cloning it into names if it has
// none.
func interned(names map[string]string, name string) string {
	if got, ok := names[name]; ok {
		return got
	}

	name = strings.Clone(name)
	names[name] = name

	return name
}

// unlinked returns those of checks that completedUnder does not link to their
// RepGroups.
func (r *historyRead) unlinked(checks []elsewhereCheck) ([]elsewhereCheck, error) {
	var unlinked []elsewhereCheck

	for _, c := range checks {
		under, err := r.completedUnder(c.k, c.repGroup)
		if err != nil {
			return nil, err
		}

		if !under {
			unlinked = append(unlinked, c)
		}
	}

	return unlinked, nil
}

// skips reports whether r skips k rather than answer for it with its
// completion of seq, the complete record r is about to read: it answers only
// if, at once under s.mu, k is not live and seq is the newest complete record
// the store holds of k: the higher of its history key index entry and its
// newest entry in the store's segments (see segsNewest). So its answer for k
// is the store's at that moment, not an older completion of a re-run of k
// that was live at r's copy and has completed since, however that completion
// has been applied or folded meanwhile.
//
// segSeq is the seq of k's entry in r's segments, as the caller looked it up
// before calling, or 0 if they hold none.
func (r *historyRead) skips(k logKey, seq, segSeq uint64) bool {
	r.s.mu.RLock()
	defer r.s.mu.RUnlock()

	if _, live := r.s.state.live[k]; live {
		return true
	}

	return max(r.s.state.history[k], r.segsNewest(k, segSeq)) != seq
}

// segsNewest returns the seq of k's newest entry in the store's segments, or
// 0 if they hold none, given segSeq, that of its entry in r's segments as a
// lookup of them gave it. Sealed segments never change, so only r's open
// segment, once a commit has changed it, the store's open segment and the
// segments sealed since r took its index, numbered after r's last sealed one
// (r's open segment, once sealed, among them), can hold a newer one: it reads
// those alone, so a key costs the same however many segments the store has.
func (r *historyRead) segsNewest(k logKey, segSeq uint64) uint64 {
	cur := r.s.segs()
	if cur == r.segs {
		if r.segs.open == nil || r.segs.open.commits.Load() == r.openCommits {
			return segSeq
		}

		return max(segSeq, openEntrySeq(r.segs.open, k))
	}

	newest := max(segSeq, r.sealedSinceSeq(cur, k))
	if cur.open != nil {
		newest = max(newest, openEntrySeq(cur.open, k))
	}

	return newest
}

// openEntrySeq returns the seq of k's entry in open segment o, or 0 if it has
// none.
func openEntrySeq(o *histOpen, k logKey) uint64 {
	entry, _ := o.entry(k)

	return entry.seq
}

// sealedSinceSeq returns the seq of k's entry in the newest of x's sealed
// segments numbered after r's last sealed one that holds k, or 0 if none
// does.
func (r *historyRead) sealedSinceSeq(x *histIndex, k logKey) uint64 {
	for _, seg := range slices.Backward(x.segs) {
		if seg.n <= r.lastSealed {
			return 0
		}

		if entry, found := seg.entry(k); found {
			return entry.seq
		}
	}

	return 0
}

// segSkips is skips for k's entry in r's segments that ref names, the one a
// lookup of k in r's segments gives.
func (r *historyRead) segSkips(k logKey, ref histRef) bool {
	return r.skips(k, ref.entry.seq, ref.entry.seq)
}

// overlaySkips is skips for k's entry h in r's overlay copy.
func (r *historyRead) overlaySkips(k logKey, h *logHistory) bool {
	var segSeq uint64
	if ref, ok := r.segs.lookup(k); ok {
		segSeq = ref.entry.seq
	}

	return r.skips(k, h.seq, segSeq)
}

// takeSegs takes the store's segment index for r, noting how many commits its
// open segment has had and its last sealed segment's number (see
// segsNewest).
func (r *historyRead) takeSegs() {
	r.segs = r.s.segs()

	if r.segs.open != nil {
		r.openCommits = r.segs.open.commits.Load()
	}

	if n := len(r.segs.segs); n > 0 {
		r.lastSealed = r.segs.segs[n-1].n
	}
}

// archivedJobsByKey returns archivedJob of each of keys that is not nil, by
// key, reading the entries in r's segments first, each block once.
func (r *historyRead) archivedJobsByKey(keys []logKey) (map[logKey]*Job, error) {
	jobs := make(map[logKey]*Job, len(keys))
	if err := r.segJobs(r.segRefs(keys, true), jobs); err != nil {
		return nil, err
	}

	for _, k := range keys {
		if _, ok := jobs[k]; ok {
			continue
		}

		job, err := r.archivedJob(k)
		if err != nil {
			return nil, err
		}

		if job != nil {
			jobs[k] = job
		}
	}

	return jobs, nil
}

// overlayOfSelected sets r's overlay copy, of a counting view, to the overlay
// entries its count read of keys, which a selection decodes.
func (r *historyRead) overlayOfSelected(keys []logKey) {
	r.overlay = make(map[logKey]*logHistory, len(keys))

	for _, k := range keys {
		if i, ok := r.counting.cset[k]; ok && i >= 0 && r.counting.keys[i].h != nil {
			r.overlay[k] = r.counting.keys[i].h
		}
	}
}

// viewHistoryCounting is viewHistory for a count of repGroup's archived jobs
// (see classCounts), whose historyRead takes, in place of a copy of the
// overlay, what the count needs of the store's pending keys (see
// viewCounting), having first resolved those the folder has yet to, if there
// are many (see resolvePendingForCount). A count costs about repGroup's own
// pending keys, which, while the folder folds a backlog of repGroup's jobs, is
// about that backlog, plus a search of the segments for those still
// unresolved. It is never taken again, and neither waits for a fold nor holds
// one off: it waits only for the commit or resolve in hand, if one is, as it
// starts (see watchCounts), and corrects for the commits that come while it
// reads, from histPending's log (see historyRead.correctForCommits).
func (s *logStore) viewHistoryCounting(repGroup string, fn func(r *historyRead) error) error {
	if err := s.resolvePendingForCount(); err != nil {
		return err
	}

	return s.viewCounting(repGroup, fn)
}

// viewCounting is viewHistoryCounting's view: a historyRead of repGroup whose
// counting holds the histCountView of repGroup (see histPending.view), with
// what the count needs of each of its keys (see countView), and that
// copies no overlay entry of any other key (see overlayOfSelected).
func (s *logStore) viewCounting(repGroup string, fn func(r *historyRead) error) error {
	if s.isClosed() {
		return errDBClosed
	}

	r := &historyRead{s: s, repGroup: repGroup}
	p := s.state.pending

	w, sums := s.watchCounts(repGroup)
	defer p.unwatch(w)

	callHook(&logHistWatchHook)

	var gens []uint64

	defer func() {
		for _, gen := range gens {
			s.releaseRefs(gen)
		}
	}()

	s.countView(r, w, sums, &gens)

	callHook(&logViewHistoryHook)

	r.takeSegs()

	return s.closedOr(fn(r))
}

// countView sets r's count view (see histCountView) of a count of r's rep
// group that w watches, which began when the sums of the segments' count
// deltas of the rep group were sums (see watchCounts), noting each hold of
// Refs it takes in gens. It gathers the count's keys from the maps that hold
// them (byRG under the rep group, its unfolded rglookups, the unresolved
// keys), reading what the count needs of each as it takes it (see
// countingKey), holding the store's lock, and its histPending's, a batch of
// keys at a time, so that no job's path, nor the folder, waits for all of
// them; then takes again, the same way, each key whose standing in those maps
// changed meanwhile (see histPending.moves), until none is left, the last in
// the same hold as it takes adj and the commits logged since w began, so that
// the view's keys and adj are of that moment. It then puts in the sums what
// those commits changed. A key answers by its own state alone (see
// classCounts), so that it may be read at another moment than the rest.
func (s *logStore) countView(r *historyRead, w *histWatch, sums map[histClass]int64, gens *[]uint64) {
	r.counting = &histCountView{sums: sums}
	g := &histGather{s: s, r: r, gens: gens}

	g.lock()
	g.gather()

	since := g.settle(w)

	g.unlock()

	addCommitted(sums, r.repGroup, since)
}

// countingKey returns what a count of r's rep group needs now of k, and
// whether k is pending now: if not, it has no record history has yet to fold
// and is not live with a history entry, so it answers as history holds it
// folded, live or not, and the count needs nothing of it. The caller holds the
// store's lock and p's.
func (s *logStore) countingKey(r *historyRead, p *histPending, k logKey) (histCountKey, bool) {
	e, ok := p.keys[k]
	if !ok {
		return histCountKey{}, false
	}

	st := &s.state
	c := histCountKey{key: k, h: st.overlay[k], resolved: e.resolved}
	_, c.live = st.live[k]
	_, c.looked = st.repGroupKeys[r.repGroup][k]
	_, c.unlooked = st.unlooked[k]

	if c.resolved {
		c.lookedUp = slices.Contains(p.sets[e.rgs].names, r.repGroup)

		if e.has {
			d := p.done[k]
			c.has, c.seq, c.start, c.end, c.class = true, d.seq, d.start, d.end, p.classes[d.class].interned
		}
	}

	return c, true
}

// addCommitted puts in sums, of repGroup, what history holds folded after
// since, what commits changed, and takes out what it held before them.
func addCommitted(sums map[histClass]int64, repGroup string, since [][]histKeyFolded) {
	for _, folded := range since {
		for i := range folded {
			folded[i].contribute(sums, repGroup, 1)
			folded[i].before.contribute(sums, repGroup, -1)
		}
	}
}

// viewHistory calls fn with a historyRead of the whole overlay, whose lookups
// are repGroup's, or returns errDBClosed once s is closed, also for a read of
// fn's that failed once s closed (see closedOr).
func (s *logStore) viewHistory(repGroup string, fn func(r *historyRead) error) error {
	if s.isClosed() {
		return errDBClosed
	}

	r := &historyRead{s: s, repGroup: repGroup}

	s.mu.RLock()
	r.overlay = maps.Clone(s.state.overlay)

	r.lookups = maps.Clone(s.state.repGroupKeys[repGroup])
	r.unlooked = maps.Clone(s.state.unlooked)

	gen := s.holdRefs()
	s.mu.RUnlock()

	defer s.releaseRefs(gen)

	callHook(&logViewHistoryHook)

	r.takeSegs()

	return s.closedOr(fn(r))
}

// keyCursorHeap is a heap of keyCursors, by their keys.
type keyCursorHeap struct {
	keyCursors []*keyCursor
}

// start adds c, moved to its first valid key, unless it has none.
func (h *keyCursorHeap) start(r *historyRead, c *keyCursor) {
	if len(c.keys) == 0 {
		return
	}

	if c.valid(r) || c.next(r) {
		h.keyCursors = append(h.keyCursors, c)
	}
}

// take returns the smallest key of h's cursors, moving on each cursor at it,
// or false once every cursor is spent.
func (h *keyCursorHeap) take(r *historyRead) (logKey, bool) {
	if h.Len() == 0 {
		return logKey{}, false
	}

	k := h.key()

	for h.Len() > 0 && h.key() == k {
		if h.keyCursors[0].next(r) {
			heap.Fix(h, 0)
		} else {
			heap.Pop(h)
		}
	}

	return k, true
}

// key returns the smallest key of h's cursors, of which it has at least one.
func (h *keyCursorHeap) key() logKey {
	c := h.keyCursors[0]

	return c.keys[c.i]
}

func (h *keyCursorHeap) Len() int { return len(h.keyCursors) }

func (h *keyCursorHeap) Less(i, j int) bool {
	a, b := h.keyCursors[i], h.keyCursors[j]

	return compareLogKeys(a.keys[a.i], b.keys[b.i]) < 0
}

func (h *keyCursorHeap) Swap(i, j int) {
	h.keyCursors[i], h.keyCursors[j] = h.keyCursors[j], h.keyCursors[i]
}

// Push is never called: start adds cursors before heap.Init.
func (h *keyCursorHeap) Push(any) {}

func (h *keyCursorHeap) Pop() any {
	last := h.keyCursors[len(h.keyCursors)-1]
	h.keyCursors = h.keyCursors[:len(h.keyCursors)-1]

	return last
}

// historyRead is one history query's view: a copy of the overlay (of its
// entries' pointers, as entries are replaced, never changed), of the
// overlay's rglookups of repGroup, and of the keys whose folded rglookups a
// modify not yet folded dropped (unlooked), taken before segs, the store's
// index of its history segments. A fold commits into the open segment, which
// segs holds, before the overlay drops what it folded, and a seal publishes
// its segment in place of the open one, so a completion is in the copy, segs
// or both.
type historyRead struct {
	s        *logStore
	segs     *histIndex
	overlay  map[logKey]*logHistory
	repGroup string
	lookups  map[logKey]uint64
	unlooked map[logKey]uint64

	// openCommits is the count of commits to segs' open segment when r took
	// segs, and lastSealed the number of segs' last sealed segment, or 0 (see
	// segsNewest).
	openCommits uint64
	lastSealed  uint32

	// counting is what a count of the rep group took of the store's pending
	// keys (see classCounts), nil unless r is a counting view (see
	// viewHistoryCounting), whose overlay copy, lookups and unlooked hold
	// nothing, or, once a selection has chosen the jobs it decodes, the
	// overlay copy holds their entries (see overlayOfSelected).
	counting *histCountView

	// records holds the records of overlay entries the read has read, by Ref,
	// and unread the index of each of the others by its frame's Ref (see
	// overlayRecord).
	records map[wal.Ref][]byte
	unread  map[wal.Ref]map[uint32]bool
}

// repGroupKeys returns, in key order, the keys eachRepGroupKey gives.
func (r *historyRead) repGroupKeys() ([]logKey, error) {
	var keys []logKey

	err := r.eachRepGroupKey(func(k logKey) error {
		keys = append(keys, k)

		return nil
	})

	return keys, err
}

// eachRepGroupKey calls fn with each key looked up under r's rep group, once,
// in key order as bbolt's repgroupToKey walk gave them, skipping those r's
// segments hold of a key a modify not yet folded dropped, until fn returns an
// error. It merges the sealed segments' postings, sorted already, with the
// overlay's and the open segment's keys, which it sorts, so it allocates
// nothing per key of a sealed segment.
func (r *historyRead) eachRepGroupKey(fn func(k logKey) error) error {
	cursors, err := r.repGroupKeyCursors()
	if err != nil {
		return err
	}

	for k, ok := cursors.take(r); ok; k, ok = cursors.take(r) {
		if err = fn(k); err != nil {
			return err
		}
	}

	return nil
}

// repGroupKeyCursors returns a heap of a cursor over each source of
// eachRepGroupKey's keys, each at its first key.
func (r *historyRead) repGroupKeyCursors() (*keyCursorHeap, error) {
	cursors := &keyCursorHeap{}

	overlay := slices.SortedFunc(maps.Keys(r.lookups), compareLogKeys)
	cursors.start(r, &keyCursor{keys: overlay})

	for _, n := range r.segs.repGroups[r.repGroup] {
		keys, err := r.segs.repGroupPosting(n, r.repGroup)
		if err != nil {
			return nil, err
		}

		cursors.start(r, &keyCursor{keys: keys, seg: n, sealed: true, segKeys: true})
	}

	if r.segs.open != nil {
		open := r.segs.open.lookedUp(r.repGroup)
		slices.SortFunc(open, compareLogKeys)
		cursors.start(r, &keyCursor{keys: open, segKeys: true})
	}

	heap.Init(cursors)

	return cursors, nil
}

// job returns k's history entry's job, from the overlay, else r's segments
// (see segRef), or nil if it has none, counting each it decodes in
// s.archivedDecodes.
func (r *historyRead) job(k logKey) (*Job, error) {
	if h, ok := r.overlay[k]; ok {
		r.s.archivedDecodes.Add(1)

		return r.overlayJob(h)
	}

	if ref, ok := r.segRef(k); ok {
		return r.segJob(ref)
	}

	return nil, nil //nolint:nilnil // no history entry is not an error
}

// archivedJobs returns archivedJob of each of keys that is not nil, in keys'
// order (see archivedJobsByKey).
func (r *historyRead) archivedJobs(keys []logKey) ([]*Job, error) {
	byKey, err := r.archivedJobsByKey(keys)
	if err != nil {
		return nil, err
	}

	var jobs []*Job

	for _, k := range keys {
		if job := byKey[k]; job != nil {
			jobs = append(jobs, job)
		}
	}

	return jobs, nil
}

// archivedJob is job, but nil for a key r skips (see skips) with the entry it
// would read, such as one that is live (being re-run), as the bbolt store's
// decodeArchivedJob skipped those.
func (r *historyRead) archivedJob(k logKey) (*Job, error) {
	if h, ok := r.overlay[k]; ok {
		if r.overlaySkips(k, h) {
			return nil, nil //nolint:nilnil // a skipped key is not an error
		}

		r.s.archivedDecodes.Add(1)

		return r.overlayJob(h)
	}

	ref, ok := r.segRef(k)
	if !ok || r.segSkips(k, ref) {
		return nil, nil //nolint:nilnil // as above
	}

	return r.segJob(ref)
}

// decodeSelected decodes the selected candidates into page.jobs, counting how
// many fell in each group, checking each entry it decodes as the selection
// did (see archivedJob), so leaving out one r skips by now, and taking that
// one out of page.counted too.
func (r *historyRead) decodeSelected(selected []archivedJobCandidate, page *completeJobsPage) error {
	keys := make([]logKey, len(selected))

	for i := range selected {
		keys[i] = selected[i].key
	}

	if r.counting != nil {
		r.overlayOfSelected(keys)
	}

	jobs, err := r.archivedJobsByKey(keys)
	if err != nil {
		return err
	}

	page.jobs = make([]*Job, 0, len(selected))

	for i, k := range keys {
		job := jobs[k]
		if job == nil {
			// a candidate that became live since selectOldest counted it must
			// leave counted as well as fetched, or the difference between
			// them would add a phantom to its group's Similar.
			page.counted[selected[i].group]--

			continue
		}

		page.jobs = append(page.jobs, job)
		page.fetched[selected[i].group]++
	}

	return nil
}

// addStatus adds k's history entry to summary, unless r skips k or it has no
// entry. With includeDetails, it adds the usage of an entry in r's segments
// read through usages.
func (r *historyRead) addStatus(summary *RepGroupStatus, k logKey, includeDetails bool, usages *segUsages) error {
	if h, ok := r.overlay[k]; ok {
		if r.overlaySkips(k, h) {
			return nil
		}

		return r.addOverlayStatus(summary, k, includeDetails)
	}

	ref, ok := r.segRef(k)
	if !ok || r.segSkips(k, ref) {
		return nil
	}

	return r.addSegStatus(summary, k, ref, includeDetails, usages)
}

// addSegStatus is addStatus for k's entry in r's segments, which ref names.
func (r *historyRead) addSegStatus(summary *RepGroupStatus, k logKey, ref histRef, includeDetails bool,
	usages *segUsages,
) error {
	if !includeDetails {
		summary.AddState(JobStateComplete, 1)

		return nil
	}

	usage, err := usages.usage(k, ref)
	if err != nil {
		return err
	}

	summary.addCompleteUsage(&usage)

	return nil
}

// addOverlayStatus is addStatus for k's overlay entry.
func (r *historyRead) addOverlayStatus(summary *RepGroupStatus, k logKey, includeDetails bool) error {
	if !includeDetails {
		summary.AddState(JobStateComplete, 1)

		return nil
	}

	job, err := r.job(k)
	if err != nil {
		return err
	}

	summary.AddCompleteJob(job)

	return nil
}

// overlayRecent returns the overlay's archived jobs that ended at or after
// cutoff and r does not skip.
func (r *historyRead) overlayRecent(cutoff time.Time) ([]historyRecent, error) {
	var recent []historyRecent

	seek := endTimeSeekKey(cutoff)

	for k, h := range r.overlay {
		end := endTimeToBytes(h.endTime.UnixNano())
		if bytes.Compare(end, seek) < 0 {
			continue
		}

		job, err := r.archivedJob(k)
		if err != nil {
			return nil, err
		}

		if job != nil {
			recent = append(recent, historyRecent{order: endTimeIndexKey(end, []byte(k.String())), job: job})
		}
	}

	return recent, nil
}

// archivedBytes returns how many bytes spendArchivedBytesByRepGroup charges for
// k's entry in r's overlay copy (see archivedFlatPrice), or 0 if it has none
// there.
func (r *historyRead) archivedBytes(k logKey) (int, error) {
	h, ok := r.overlay[k]
	if !ok {
		return 0, nil
	}

	spec, err := r.overlayRecord(h.spec)
	if err != nil {
		return 0, err
	}

	complete, err := r.overlayRecord(h.complete)
	header := logRecordHeader + logKeyLen

	return archivedFlatPrice(len(spec)-header, len(complete)-header), err
}

// overlayJob returns the job made of overlay entry h's spec and complete
// records.
func (r *historyRead) overlayJob(h *logHistory) (*Job, error) {
	spec, err := r.overlayRecord(h.spec)
	if err != nil {
		return nil, err
	}

	complete, err := r.overlayRecord(h.complete)
	if err != nil {
		return nil, err
	}

	specBody, err := keyedBody(spec, h.spec, logRecSpec)
	if err != nil {
		return nil, err
	}

	completeBody, err := keyedBody(complete, h.complete, logRecComplete)
	if err != nil {
		return nil, err
	}

	return r.s.jobOf(specBody, completeBody)
}

// overlayRecord returns the record at ref, the spec or complete record of one
// of r's overlay entries. The first time it needs one of a frame's records, it
// reads the frame once for all the overlay entries' records it holds, since a
// block's records can only be read by decompressing the whole block: reading
// each through its Ref would cost a block per record, quadratic in the jobs
// one add stored in one block when a query reads many of them. It keeps a copy
// of every overlay entry's record in each frame it reads, whether or not the
// query asks for it, for as long as r lives, so a query's memory grows with
// the overlay records sharing frames with those it reads, at most the whole
// overlay.
func (r *historyRead) overlayRecord(ref wal.Ref) ([]byte, error) {
	if rec, ok := r.records[ref]; ok {
		return rec, nil
	}

	if r.records == nil {
		r.indexOverlay()
	}

	frame := wal.Ref{File: ref.File, Off: ref.Off}
	idxs := r.unread[frame]
	delete(r.unread, frame)

	err := r.s.readFrameRecords(frame, idxs, func(got wal.Ref, rec []byte) error {
		r.records[got] = slices.Clone(rec)

		return nil
	})
	if err != nil {
		return nil, err
	}

	rec, ok := r.records[ref]
	if !ok {
		return nil, fmt.Errorf("%w: %+v", wal.ErrBadRef, ref)
	}

	return rec, nil
}

// indexOverlay notes, as unread, the index of the spec and complete records of
// each of r's overlay entries by its frame's Ref.
func (r *historyRead) indexOverlay() {
	r.records = make(map[wal.Ref][]byte)
	r.unread, _ = frameIdxs(func(yield func(wal.Ref) bool) {
		for _, h := range r.overlay {
			if !yield(h.spec) || !yield(h.complete) {
				return
			}
		}
	})
}

// completedElsewhere does what the bbolt store's
// checkIfCompleteUnderRepGroupTx did for each of checks, whose history entries
// no overlay rglookup links to their RepGroups, setting the elsewhere of its
// job's completions entry, unless an rglookup in r's segments links it (and no
// modify not yet folded dropped that), or it has no entry, or its entry's rep
// group is its RepGroup, to that rep group and the entry's EndTime.
func (r *historyRead) completedElsewhere(checks []elsewhereCheck, completions []addCompletion) error {
	unlinked, err := r.unlinked(checks)
	if err != nil {
		return err
	}

	completedAs, err := r.completedAs(checkKeys(unlinked))
	if err != nil {
		return err
	}

	for _, c := range unlinked {
		if as, ok := completedAs[c.k]; ok && as.repGroup != c.repGroup {
			completions[c.i].elsewhere = &as
		}
	}

	return nil
}

// completedUnder reports whether an rglookup in r's segments links k to
// repGroup, unless a modify not yet folded dropped that, or k's overlay entry
// is of repGroup.
func (r *historyRead) completedUnder(k logKey, repGroup string) (bool, error) {
	if h, ok := r.overlay[k]; ok && h.repGroup == repGroup {
		return true, nil
	}

	if _, dropped := r.unlooked[k]; dropped {
		return false, nil
	}

	return r.segs.lookedUpUnder(k, repGroup)
}

// addRepGroupStatus adds to summary each archived job of r's rep group that is
// not live (see addStatus): without includeDetails, their count alone (see
// classCounts), else each one, in key order, the usage of those in r's
// segments read from their facets (see segUsages).
func (r *historyRead) addRepGroupStatus(summary *RepGroupStatus, includeDetails bool) error {
	if !includeDetails {
		counts, _, err := r.classCounts(newHistFacetReader(r.segs), false)
		summary.AddState(JobStateComplete, int(counts[histClass{}]))

		return err
	}

	keys, err := r.repGroupKeys()
	if err != nil {
		return err
	}

	usages := r.newSegUsages(keys)

	for _, k := range keys {
		if err = r.addStatus(summary, k, includeDetails, usages); err != nil {
			return err
		}
	}

	return nil
}

// spend charges budget for k's entry in r's overlay copy (see archivedBytes).
func (r *historyRead) spend(k logKey, budget *archivedBytesBudget) error {
	n, err := r.archivedBytes(k)
	if err != nil {
		return err
	}

	return budget.spendLen(n)
}

// historyJobs returns the history entry's job of each of keys that has one, by
// key, in one read, so that the overlay entries' frames and segment blocks are
// each read once (see historyRead.jobs).
func (s *logStore) historyJobs(keys []logKey) (map[logKey]*Job, error) {
	var jobs map[logKey]*Job

	err := s.viewHistoryKeys(keys, func(r *historyRead) error {
		var err error

		jobs, err = r.jobs(keys)

		return err
	})

	return jobs, err
}

// retrieveCompleteJobsByKeys returns the history entry's job of each of keys
// that has one, live or not, in keys' order. A key that is not a job's key, or
// whose entry cannot be decoded, is skipped, as the bbolt store skipped it;
// any other failure to read an entry, such as a corrupt block or an I/O error,
// is returned, so that it is not taken for the job having no entry.
func (s *logStore) retrieveCompleteJobsByKeys(keys []string) (_ []*Job, retErr error) {
	defer s.nameErr(&retErr)

	parsed := make([]logKey, 0, len(keys))

	for _, key := range keys {
		if k, err := parseLogKey(key); err == nil {
			parsed = append(parsed, k)
		}
	}

	var jobs []*Job

	err := s.viewHistoryKeys(parsed, func(r *historyRead) error {
		var err error

		jobs, err = r.decodableJobs(parsed)

		return err
	})
	if err != nil {
		return nil, err
	}

	return jobs, nil
}

// decodableJobs returns the job of each of keys' history entries, in keys'
// order, skipping a key with no entry or one whose entry cannot be decoded. It
// reads the entries in r's segments first, each block once, decoding a job for
// each time keys holds a key, as a read of each would.
func (r *historyRead) decodableJobs(keys []logKey) ([]*Job, error) {
	segJobs, err := r.decodableSegJobs(keys)
	if err != nil {
		return nil, err
	}

	var jobs []*Job

	for _, k := range keys {
		job, err := r.decodableJob(k, segJobs)
		if err != nil {
			return nil, err
		}

		if job != nil {
			jobs = append(jobs, job)
		}
	}

	return jobs, nil
}

// viewHistoryKeys calls fn with a historyRead of the overlay entries, and
// unlooked keys, of keys alone, or returns errDBClosed once s is closed, also
// for a read of fn's that failed once s closed (see closedOr).
func (s *logStore) viewHistoryKeys(keys []logKey, fn func(r *historyRead) error) error {
	if s.isClosed() {
		return errDBClosed
	}

	r := &historyRead{s: s, overlay: make(map[logKey]*logHistory), unlooked: make(map[logKey]uint64)}

	s.mu.RLock()

	for _, k := range keys {
		if h := s.state.overlay[k]; h != nil {
			r.overlay[k] = h
		}

		if seq, ok := s.state.unlooked[k]; ok {
			r.unlooked[k] = seq
		}
	}

	gen := s.holdRefs()
	s.mu.RUnlock()

	defer s.releaseRefs(gen)

	callHook(&logViewHistoryHook)

	r.takeSegs()

	return s.closedOr(fn(r))
}

// retrieveCompleteJobsByRepGroup returns the history entry's job of each key
// looked up under repgroup that is not live, in key order.
func (s *logStore) retrieveCompleteJobsByRepGroup(repgroup string) (_ []*Job, retErr error) {
	defer s.nameErr(&retErr)

	var jobs []*Job

	err := s.viewHistory(repgroup, func(r *historyRead) error {
		keys, err := r.repGroupKeys()
		if err != nil {
			return err
		}

		jobs, err = r.archivedJobs(keys)

		return err
	})

	return jobs, err
}

// retrieveOldestCompleteJobsByRepGroup is retrieveCompleteJobsByRepGroup with
// query's limits pushed down, as the bbolt store's was: it counts every
// archived job query keeps and decodes only the oldest-started it can use. It
// counts folded records from history's count deltas, and finds the
// oldest-started from its attributions (see store_history_select.go), so its
// cost does not grow with the rep group's history.
func (s *logStore) retrieveOldestCompleteJobsByRepGroup(repgroup string,
	query completeJobsQuery,
) (_ *completeJobsPage, retErr error) {
	defer s.nameErr(&retErr)

	page := &completeJobsPage{fetched: make(map[string]int), counted: make(map[string]int)}

	err := s.viewHistoryCounting(repgroup, func(r *historyRead) error {
		page = &completeJobsPage{fetched: make(map[string]int), counted: make(map[string]int)}

		selected, err := r.selectOldest(query, page.counted)
		if err != nil {
			return err
		}

		return r.decodeSelected(selected, page)
	})

	return page, err
}

// retrieveCompleteJobStatusByRepGroup returns a status summary of the archived
// jobs of repgroup that are not live: their count, from history's count
// deltas (see classCounts), or, with includeDetails, their usage too, read
// from folded records' usage fields alone, visiting each.
func (s *logStore) retrieveCompleteJobStatusByRepGroup(repgroup string,
	includeDetails bool,
) (_ *RepGroupStatus, retErr error) {
	defer s.nameErr(&retErr)

	summary := NewRepGroupStatus()

	view := s.viewHistoryCounting
	if includeDetails {
		view = s.viewHistory
	}

	err := view(repgroup, func(r *historyRead) error {
		summary = NewRepGroupStatus()

		return r.addRepGroupStatus(summary, includeDetails)
	})

	return summary, err
}

// spendArchivedBytesByRepGroup charges budget for every key looked up under
// repgroup, live or not, as the bbolt store's did: an overlay or segment
// entry's archivedFlatPrice, and nothing, though it is still counted, for a
// key with no history entry. It decodes nothing. It charges the others in key
// order, as the bbolt store did, then the segment entries in the order they
// are in the segments, reading each block once, so when the budget trips, how
// many it has priced can differ from how many the bbolt store had, as the
// prices can.
func (s *logStore) spendArchivedBytesByRepGroup(repgroup string, budget *archivedBytesBudget) (retErr error) {
	defer s.nameErr(&retErr)

	return s.viewHistory(repgroup, func(r *historyRead) error {
		keys, err := r.repGroupKeys()
		if err != nil {
			return err
		}

		var refs []histRef

		for _, k := range keys {
			if ref, ok := r.segRef(k); ok {
				refs = append(refs, ref)
			} else if err = r.spend(k, budget); err != nil {
				return err
			}
		}

		return r.spendSegments(refs, budget)
	})
}

// keyCursor walks sorted keys of one source of eachRepGroupKey's: those of
// r's segments (segKeys) skip a key a modify not yet folded dropped, and
// those of sealed segment seg also one a modify in a later segment dropped
// (see histIndex.droppedSince).
type keyCursor struct {
	keys    []logKey
	i       int
	seg     uint32
	sealed  bool
	segKeys bool
}

// valid reports whether the cursor's key is one eachRepGroupKey gives.
func (c *keyCursor) valid(r *historyRead) bool {
	if !c.segKeys {
		return true
	}

	k := c.keys[c.i]
	if _, dropped := r.unlooked[k]; dropped {
		return false
	}

	return !c.sealed || !r.segs.droppedSince(k, c.seg)
}

// next moves the cursor to its next valid key, reporting whether it has one.
func (c *keyCursor) next(r *historyRead) bool {
	for c.i++; c.i < len(c.keys); c.i++ {
		if c.valid(r) {
			return true
		}
	}

	return false
}

// histGather is a gathering, by a count of rep group r's archived jobs, of
// its keys (see logStore.countView), which holds the store's lock, and its
// histPending's, for histPendingBatch keys at a time.
type histGather struct {
	s    *logStore
	r    *historyRead
	held int
	gens *[]uint64
}

// lock takes the store's lock, then its histPending's, shared.
func (g *histGather) lock() {
	g.s.mu.RLock()
	g.s.state.pending.mu.RLock()
}

// unlock lets go of what lock took, noting a hold of the Refs the keys it
// read copied.
func (g *histGather) unlock() {
	*g.gens = append(*g.gens, g.s.holdRefs())

	g.s.state.pending.mu.RUnlock()
	g.s.mu.RUnlock()
}

// gather takes every key the maps that hold the count's keys hold (see
// logStore.countView), then lets go of the locks and takes them again. The
// caller holds the locks.
func (g *histGather) gather() {
	st, p, rg := &g.s.state, g.s.state.pending, g.r.repGroup
	v := g.r.counting

	n := len(p.byRG[rg]) + len(st.repGroupKeys[rg]) + len(p.unresolved)
	v.cset, v.keys = make(map[logKey]int32, n), make([]histCountKey, 0, n)

	for k := range p.byRG[rg] {
		g.take(k)
	}

	for k := range st.repGroupKeys[rg] {
		g.take(k)
	}

	for k := range p.unresolved {
		g.take(k)
	}

	g.relock()
}

// take makes k one of the count's keys, reading what it needs of it now (see
// countingKey), unless it is one already, letting go of the locks after each
// batch of keys.
func (g *histGather) take(k logKey) {
	if _, ok := g.r.counting.cset[k]; !ok {
		g.read(k)
	}

	if g.held++; g.held >= histPendingBatch {
		g.relock()
	}
}

// read reads what the count needs now of k, one of its keys. The caller holds
// the locks.
func (g *histGather) read(k logKey) {
	v := g.r.counting

	c, pending := g.s.countingKey(g.r, g.s.state.pending, k)
	if !pending {
		v.cset[k] = -1

		return
	}

	v.cset[k] = int32(len(v.keys)) //nolint:gosec // far fewer keys than that
	v.keys = append(v.keys, c)

	g.s.countKeyReads.Add(1)
}

// relock lets go of the locks and takes them again.
func (g *histGather) relock() {
	g.held = 0

	g.unlock()
	callHook(&logHistCountBatchHook)
	g.lock()
}

// settle takes again each key that moved since w began (see
// histPending.moves), a batch at a time, until none is left, the last batch
// in the same hold as it takes adj and the commits logged since w began,
// returning those, and setting the view's from and at. The caller holds the
// locks.
func (g *histGather) settle(w *histWatch) [][]histKeyFolded {
	p := g.s.state.pending

	for at := w.movesAt; ; {
		moved, now := p.movesSince(at)
		if len(moved) > histPendingBatch {
			moved, now = moved[:histPendingBatch], at+histPendingBatch
		}

		for _, k := range moved {
			g.retake(k)
		}

		if at = now; at == p.movesBase+len(p.moves) {
			break
		}

		g.relock()
	}

	v := g.r.counting
	v.adj = maps.Clone(p.adj[g.r.repGroup])

	var since [][]histKeyFolded

	since, v.at = p.committedSinceLocked(w.at)
	v.from = w.at

	return since
}

// retake makes k one of the count's keys, reading it if it is not, if one of
// the maps that hold them holds it now, else not. The caller holds the
// locks.
func (g *histGather) retake(k logKey) {
	v := g.r.counting
	i, held := v.cset[k]

	switch inKeys := g.inKeys(k); {
	case inKeys && !held:
		g.read(k)
	case !inKeys && held:
		if i >= 0 {
			v.keys[i].gone = true
		}

		delete(v.cset, k)
	}
}

// inKeys reports whether one of the maps that hold the count's keys (see
// logStore.countView) holds k now. The caller holds the locks.
func (g *histGather) inKeys(k logKey) bool {
	p, rg := g.s.state.pending, g.r.repGroup

	_, inByRG := p.byRG[rg][k]
	_, looked := g.s.state.repGroupKeys[rg][k]
	_, unresolved := p.unresolved[k]

	return inByRG || looked || unresolved
}

// watchCounts starts a count of repGroup: it returns a watch of the commits
// that come after now (see histWatch) and, by class, the sums of the
// segments' count deltas of repGroup now, holding the store's histPending's
// applyMu shared, so that the sums hold each commit logged before the watch
// (see histPending). It takes out of the sums, holding no lock, what the
// commit in hand, if one is, has yet to apply to the histPending (see
// histWatch.unset), so that they agree with what the histPending holds as of
// the watch. It waits for no more than the change of the open segment of the
// commit in hand, and holds off the next commit only while it takes the sums,
// which cost about repGroup's classes.
func (s *logStore) watchCounts(repGroup string) (*histWatch, map[histClass]int64) {
	p := s.state.pending

	p.applyMu.RLock()
	defer p.applyMu.RUnlock()

	sums := make(map[histClass]int64)

	if segs := s.segs(); segs != nil {
		maps.Copy(sums, segs.counts[repGroup])

		if o := segs.open; o != nil {
			o.addCounts(repGroup, sums)
		}
	}

	callHook(&logHistSumsHook)

	w := p.watch()

	for i := range w.unset {
		w.unset[i].contribute(sums, repGroup, -1)
		w.unset[i].before.contribute(sums, repGroup, 1)
	}

	return w, sums
}

// closedOr returns errDBClosed in place of err, a history or live read's
// error, once s is closed: the read checked isClosed before it began, but takes
// no closeMu (see isClosed), so a close can overtake it and close the file it
// reads.
func (s *logStore) closedOr(err error) error {
	if err != nil && s.isClosed() {
		return errDBClosed
	}

	return err
}

// foldedReverseDeps calls fn with the key of each reverse dep group posting
// under depGroup that the segments' index, sealed or open, holds and no modify
// a segment holds has dropped since (see histIndex.reverseDeps).
func (s *logStore) foldedReverseDeps(depGroup string, fn func(k logKey)) error {
	return s.segs().reverseDeps(depGroup, fn)
}

// historyJob returns the keyed job's history entry's job and true, or false if
// it has none.
func (s *logStore) historyJob(k logKey) (*Job, bool, error) {
	jobs, err := s.historyJobs([]logKey{k})
	job := jobs[k]

	return job, job != nil, err
}

// isClosed reports whether s has been closed. A history query, and a live read
// of job bodies or std (see readJobBodies and readStd), checks it first and
// fails with errDBClosed: much of what they read, such as the in-memory
// indexes and sealed segments, stays readable after close, but a closed store
// must not answer as if it were open, as develop's closed bbolt database did
// not. It takes no closeMu, as an add's put-back reads history with closeMu's
// read lock held (appendAdd), and a second read lock would wait behind a close
// waiting for closeMu, which waits for the first.
func (s *logStore) isClosed() bool {
	return s.closed.Load()
}

// retrieveLastCompletionTimeByRepGroup returns, as UTC instants to the second,
// the latest EndTime of a completion under each of repGroups that has one,
// live or not, or errDBClosed once s is closed.
func (s *logStore) retrieveLastCompletionTimeByRepGroup(repGroups []string) (_ map[string]time.Time, retErr error) {
	defer s.nameErr(&retErr)

	if s.isClosed() {
		return nil, errDBClosed
	}

	latest := s.overlayLastCompletions(repGroups)

	segs := s.segs()

	for _, rg := range repGroups {
		if end, ok := segs.groupEnd(rg); ok {
			noteLatest(latest, rg, end)
		}
	}

	times := make(map[string]time.Time, len(latest))
	for rg, end := range latest {
		times[rg] = time.Unix(end, 0).UTC()
	}

	return times, nil
}

// overlayLastCompletions returns overlayEnds of each of repGroups that has
// one.
func (s *logStore) overlayLastCompletions(repGroups []string) map[string]int64 {
	latest := make(map[string]int64, len(repGroups))

	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, rg := range repGroups {
		if end, ok := s.state.overlayEnds[rg]; ok {
			latest[rg] = end
		}
	}

	return latest
}

// repGroupHasHistory says whether any job has completed under repGroup, or
// false once s is closed.
func (s *logStore) repGroupHasHistory(repGroup string) bool {
	if s.isClosed() {
		return false
	}

	s.mu.RLock()
	_, inOverlay := s.state.overlayEnds[repGroup]
	s.mu.RUnlock()

	_, inSegments := s.segs().groupEnd(repGroup)

	return inOverlay || inSegments
}

// retrieveRepGroups returns, sorted, the rep group of every rglookup record:
// every rep group a job has ever been added under; or errDBClosed once s is
// closed.
func (s *logStore) retrieveRepGroups() (_ []string, retErr error) {
	defer s.nameErr(&retErr)

	if s.isClosed() {
		return nil, errDBClosed
	}

	s.mu.RLock()
	rgs := slices.Collect(maps.Keys(s.state.lookedUpRGs))
	s.mu.RUnlock()

	segs := s.segs()
	rgs = slices.AppendSeq(rgs, maps.Keys(segs.repGroups))

	if segs.open != nil {
		rgs = append(rgs, segs.open.repGroups()...)
	}

	slices.Sort(rgs)

	return slices.Compact(rgs), nil
}
