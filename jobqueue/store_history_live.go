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

// This file is what history has folded of the store's pending keys: those
// with a record history has yet to fold (an overlay entry, an rglookup or a
// modify) and the live keys with a history entry (jobs run again). A count of
// a rep group's archived jobs takes the sum of history's count deltas and
// corrects it for the keys whose answer differs from what history has folded,
// which are pending keys (see historyRead.classCounts); and a commit derives
// what it changes from what history held of each key it folds, which is a
// pending key too (see histFoldDelta.derive). So the store keeps, of each
// pending key, its folded rep groups and newest folded completion, indexed by
// rep group, so that neither searches the segments for them.
//
// The reducer tracks a key as it becomes pending and forgets it once it is
// not; recovery resolves every pending key in one pass of the segments, the
// folder resolves those that became pending since its last chunk, and a count
// those it finds if many have; each commit replaces what it holds of each key
// the commit touches with what the commit's derivation found, once it has
// changed the open segment. A count of rep group R corrects for the pending
// keys folded under R that are not live with a history entry (byRG), R's
// unfolded rglookups and the unresolved keys, and takes out of the sums, in
// one go, what history holds of the others folded under R (adj), so that its
// cost is that of R's own pending keys, however many other rep groups' there
// are, and of the live keys run again. Commits go on while it reads them:
// histPending logs what each changes while a count watches (see histWatch),
// so that the count corrects for them rather than being taken again.
//
// History of the problem: the 2g.3 fix's review (2026-12-11) found a count
// that corrected for each live key with a history entry, store-wide,
// searching every segment for each: 2.6s a count with 20,000 of them in 300
// segments. Its second (2026-12-13) found each count still did so for the keys
// the folder had yet to resolve, after a reopen or a burst of re-adds; its
// third, that a count waited for the whole of a fold, holding foldMu (40s
// with a backlog of 1M jobs after a reopen); its fourth (2026-12-14), that
// each count copied, sorted and searched the segments for every overlay key,
// whatever its rep group (30.9s a count with a backlog of 1M jobs over 200 rep
// groups), held the open segment's lock across that search so that adds
// stalled behind the folder waiting for it (8s), and that a commit's
// derivation searched every segment for each key it folded, making a backlog's
// fold 2.6 times as slow; its fifth (2026-12-14), that a count of a rep group
// whose own backlog the folder was folding was overtaken by every commit, so
// its last try held off the folder for as long as a count of the backlog
// took (seconds at 1M jobs), and a limit query filtered and sorted every
// attribution of the open segment holding its lock, stalling the folder and
// the adds behind it.

import (
	"iter"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	// histPendingBatch is how many keys a reader or writer of histPending, or
	// of the store's state with it, handles per hold of their locks, so that
	// no other, such as the reducer on a job's path, waits long for one: each
	// key costs several lookups of maps as big as a backlog, and the reducer
	// waits for histPending's lock holding the store's, which the adds and
	// archives behind it wait for.
	histPendingBatch = 256

	// histShrinkRatio is how many times fewer keys than its peak a map of
	// histPending's holds before it is made again, if it held at least
	// histShrinkMin (see shrinkDue).
	histShrinkRatio = 8
	histShrinkMin   = 1024
)

// histFolded is what history has folded of a key: the rep groups its
// rglookups that no modify has dropped are under, and its newest completion,
// if it has one (has).
type histFolded struct {
	rgs []string
	histEntryFacts
	has bool
}

// completion returns the facts of f's newest completion, or nil if it has
// none.
func (f *histFolded) completion() *histEntryFacts {
	if !f.has {
		return nil
	}

	return &f.histEntryFacts
}

// contribute adds delta to counts of the class of f's completion, if f
// counts in repGroup: it has a completion and an rglookup under repGroup.
func (f *histFolded) contribute(counts map[histClass]int64, repGroup string, delta int64) {
	if f.has && slices.Contains(f.rgs, repGroup) {
		counts[f.class] += delta
	}
}

// histKeyFolded is what a commit makes history hold folded of key, and what
// history held folded of it before the commit (see histFoldDelta.derive).
type histKeyFolded struct {
	key logKey
	histFolded
	before histFolded
}

// histCommitted is a commit's record in histPending's log (see histWatch):
// what it made history hold folded of each key it touched, of which endCommit
// has applied the first set to histPending.
type histCommitted struct {
	folded []histKeyFolded
	set    int
}

// histLogPos is a position in histPending's log: past the records before
// rec, and the first off keys of record rec, both counted from the first
// record histPending ever logged.
type histLogPos struct {
	rec, off int
}

// notBefore reports whether pos is at or after at.
func (pos histLogPos) notBefore(at histLogPos) bool {
	return pos.rec > at.rec || (pos.rec == at.rec && pos.off >= at.off)
}

// histWatch is a count's watch of the commits that come after it began (see
// logStore.watchCounts): from at, histPending's log holds what each commit
// changes, until the count stops watching. unset is what the commit in hand
// when it began, which the segments' sums the count took hold, had yet to
// apply to histPending then, which at is at the first of.
type histWatch struct {
	at      histLogPos
	movesAt int
	unset   []histKeyFolded
}

// histPendingKey is what histPending holds of a pending key: why it is
// pending (unfolded, for a record history has yet to fold, and liveHist, for
// being live with a history entry), whether it is resolved, and, once it is,
// its folded rep groups (rgs, an index in histPending.sets, 0 for none) and
// whether it has a folded completion, whose facts histPending.done holds.
type histPendingKey struct {
	rgs                               uint32
	resolved, unfolded, liveHist, has bool
}

// counted reports whether a count takes e's key out of the sums by
// histPending.adj, rather than correcting for it (see histPending).
func (e *histPendingKey) counted() bool {
	return e.liveHist && !e.unfolded
}

// histDone is what histPending holds of a resolved key's newest folded
// completion: its facts, its class an index in histPending.classes.
type histDone struct {
	seq        uint64
	start, end histTime
	class      uint32
}

// histRGSet is a set of rep groups histPending holds, and how many of its
// keys have it.
type histRGSet struct {
	names []string
	refs  int
}

// histClassRef is a class histPending holds, the class's interned pointer
// (see internedHistClass), and how many of its keys' completions are of it.
type histClassRef struct {
	class    histClass
	interned *histClass
	refs     int
}

// histPendingWhy is why a key is pending (see histPendingKey).
type histPendingWhy struct {
	unfolded, liveHist bool
}

// histCommitSpan is what a commit logged made history hold folded of the
// keys it touched from at, as far as endCommit has applied them.
type histCommitSpan struct {
	at     histLogPos
	folded []histKeyFolded
}

// histPending is what history has folded of the store's pending keys (see
// the top of this file): of each, a histPendingKey in keys, and, of those with
// a folded completion, a histDone in done; the keys not yet resolved
// (unresolved); the resolved keys a count corrects for, by each rep group they
// are folded under (byRG), and the class sums of the others with a folded
// completion, by rep group (adj). A key is in byRG unless it is live with a
// history entry and has no record history has yet to fold, so that it is in
// no count's corrections and in adj only. Its rep group sets and classes are
// interned (sets, classes), each held until no key has it, so that a key's
// entries hold no pointer the collector scans. keys, done and byRG's maps are
// made again once they hold far fewer keys than they once did (see shrink),
// as a map keeps the room it once needed.
//
// A commit changes the open segment, holding its lock, then what p holds of
// the keys it touched, a batch at a time, so that the segment's lock, which
// adds wait for, is not held while p changes. As it changes the segment, it
// logs what history holds folded of each key before and after it (log, whose
// first record is the logBase'th ever logged), and notes in the record, in
// the same batches as it changes p, how many of them p holds (set), so that
// the log and what p holds agree at every hold of mu, and a count reads what
// each commit since it began changed rather than being taken again (see
// logStore.viewCounting). Each commit lets go of the records no watch needs
// any more, so that, while no count watches, the log holds only the last
// commit's.
//
// gate makes commits and resolves one at a time: each commit applies, and
// each resolve installs, holding it. applyMu keeps a count's start from a
// commit's change of the open segment and its log record: a commit makes
// both holding it (see applyCommit), and a count holds it shared only to take
// the sums of the segments' count deltas and start its watch, so that the
// sums hold each commit logged before the watch, and a count waits for no
// more than a commit's change of the open segment, never for its change of
// p: it takes out of the sums what the commit in hand, if one is, has yet to
// apply to p (see histWatch.unset), and reads the rest from the log.
//
// mu's holders take no other lock but watchMu, then movesMu, a leaf. gate is
// taken before applyMu, and applyMu before the open segment's lock and mu.
type histPending struct {
	mu         sync.RWMutex
	keys       map[logKey]histPendingKey
	done       map[logKey]histDone
	unresolved map[logKey]struct{}
	byRG       map[string]map[logKey]struct{}
	adj        map[string]map[histClass]int64

	sets      []histRGSet
	setIdx    map[string]uint32
	freeSets  []uint32
	classes   []histClassRef
	classIdx  map[histClass]uint32
	freeClass []uint32
	lastClass uint32

	// peak is the most keys that keys has held since it was made, and rgPeak
	// the most each of byRG's maps has (see shrinkDue).
	peak   int
	rgPeak map[string]int

	log     []*histCommitted
	logBase int

	// moves are the keys whose standing in byRG or unresolved, or in the
	// store's unfolded rglookups, changed while a count watched, the first
	// the movesBase'th ever noted, so that a count gathers its keys a batch
	// at a time and then takes again those that moved meanwhile (see
	// logStore.countView); movesMu, a leaf, guards them, as the reducer notes
	// moves holding the store's lock and a commit holding mu; watching is how
	// many watch.
	movesMu   sync.Mutex
	moves     []logKey
	movesBase int
	watching  atomic.Int64

	// watches are the counts' watches (see histWatch), which watchMu guards,
	// so that a count's end takes no lock a count's batches or the reducer
	// hold.
	watchMu sync.Mutex
	watches map[*histWatch]struct{}

	gate    sync.RWMutex
	applyMu sync.RWMutex
}

// newHistPending returns a histPending of no keys.
func newHistPending() *histPending {
	p := &histPending{watches: make(map[*histWatch]struct{})}
	p.clear()

	return p
}

// moved notes k as a move (see histPending.moves), if a count watches. The
// reducer calls it as it changes the store's unfolded rglookups of k, holding
// the store's lock, and p as it changes byRG or unresolved, holding mu. A move
// that a watch begun meanwhile does not see changed the maps before the count
// gathers from them.
func (p *histPending) moved(k logKey) {
	if p.watching.Load() == 0 {
		return
	}

	p.movesMu.Lock()
	p.moves = append(p.moves, k)
	p.movesMu.Unlock()
}

// movesSince returns the moves noted since at, and where the moves are now.
// The caller holds the store's lock and mu, so that none is noted meanwhile,
// and watches from at or before.
func (p *histPending) movesSince(at int) ([]logKey, int) {
	p.movesMu.Lock()
	defer p.movesMu.Unlock()

	return p.moves[at-p.movesBase:], p.movesBase + len(p.moves)
}

// clear forgets every key and interned set and class.
func (p *histPending) clear() {
	p.keys, p.done, p.unresolved = make(map[logKey]histPendingKey), make(map[logKey]histDone),
		make(map[logKey]struct{})
	p.byRG, p.adj = make(map[string]map[logKey]struct{}), make(map[string]map[histClass]int64)
	p.peak, p.rgPeak = 0, make(map[string]int)
	p.sets, p.setIdx, p.freeSets = []histRGSet{{}}, make(map[string]uint32), nil
	p.classes, p.classIdx, p.freeClass = nil, make(map[histClass]uint32), nil
}

// reset tracks the keys of liveHist, live with a history entry, and those of
// each of unfolded, with a record history has yet to fold, and nothing else,
// as recovery finds them, and returns them, sorted. They are unresolved, but
// not in unresolved: recovery resolves them all (see
// logStore.resolveRecovered) before the store is used.
func (p *histPending) reset(liveHist iter.Seq[logKey], unfolded []iter.Seq[logKey]) []logKey {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.clear()

	for k := range liveHist {
		p.keys[k] = histPendingKey{liveHist: true}
	}

	for _, keys := range unfolded {
		for k := range keys {
			e := p.keys[k]
			e.unfolded = true
			p.keys[k] = e
		}
	}

	p.peak = len(p.keys)

	return keysOfSet(p.keys)
}

// keysOfSet returns the keys of set, sorted.
func keysOfSet[V any](set map[logKey]V) []logKey {
	keys := make([]logKey, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}

	sortByLogKey(keys, func(k logKey) logKey { return k })

	return keys
}

// committedSpans returns what each commit logged since at made history hold
// folded of the keys it touched, as far as endCommit has applied them. The
// caller watches from at or before.
func (p *histPending) committedSpans(at histLogPos) []histCommitSpan {
	p.mu.RLock()
	defer p.mu.RUnlock()

	var spans []histCommitSpan

	for i := at.rec - p.logBase; i < len(p.log); i++ {
		rec, from := p.log[i], 0
		if p.logBase+i == at.rec {
			from = at.off
		}

		if rec.set > from {
			spans = append(spans, histCommitSpan{at: histLogPos{rec: p.logBase + i, off: from},
				folded: rec.folded[from:rec.set]})
		}
	}

	return spans
}

// renote is noteLocked of k, which p tracks as e, for why, which differs,
// noting a move (see moved) if that changes whether it is counted.
func (p *histPending) renote(k logKey, e histPendingKey, why histPendingWhy) {
	counted := e.counted()

	p.index(k, &e, -1)
	e.unfolded, e.liveHist = why.unfolded, why.liveHist
	p.index(k, &e, 1)
	p.keys[k] = e

	if e.counted() != counted {
		p.moved(k)
	}
}

// histCountView is what a count of a rep group takes, as of one moment, of
// the store's pending keys (see historyRead.classCounts): adj's counts of the
// rep group, the sums of the segments' count deltas of it as history held
// them then (sums), and the keys whose answer the count corrects for: those
// in byRG under it, its unfolded rglookups and the unresolved keys (see
// logStore.countView), each by the index in keys of what the count read of it,
// or -1 if it was not pending when the count read it (cset). A key in adj
// then is not in cset, so whatever it does later, a count either takes it out
// by adj or corrects for it, never both. from is where the count's watch
// began (see histWatch), and at where histPending's log was when the view was
// taken.
type histCountView struct {
	adj      map[histClass]int64
	sums     map[histClass]int64
	cset     map[logKey]int32
	from, at histLogPos

	// keys is what the count read of each of its keys that was pending when
	// it read it, those that left its keys since marked gone.
	keys []histCountKey
}

// isDelta reports whether k is a delta key of v's count: one of its keys,
// pending when the count read it, with an overlay entry, or looked up under
// the count's rep group by an rglookup or dropped by a modify history had
// yet to fold, so that a selection takes its answer from the count, not from
// its attributions (see historyRead.isDeltaKey).
func (v *histCountView) isDelta(k logKey) bool {
	i, ok := v.cset[k]

	return ok && i >= 0 && v.keys[i].delta()
}

// foldedSince returns, of each of v's keys a commit logged since from
// touched, what history holds folded after the last such commit, and adds to
// counts, of repGroup, for each that a commit logged since v was taken (at)
// touched, what history holds folded after the last of those, less what it
// held before the first, all from one look at p's log, so that what it adds
// and what it returns agree.
func (v *histCountView) foldedSince(p *histPending, repGroup string,
	counts map[histClass]int64,
) map[logKey]*histFolded {
	last := make(map[logKey]*histFolded)

	for _, span := range p.committedSpans(v.from) {
		for i := range span.folded {
			if t := &span.folded[i]; v.holds(t.key) {
				last[t.key] = &t.histFolded
				v.addCommitted(counts, repGroup, span.at, i, t)
			}
		}
	}

	return last
}

// addCommitted adds to counts, of repGroup, what t, the ith key of a span of
// a commit logged at at, made history hold folded of its key, less what it
// held before, if it comes at or after v.at, when v was taken.
func (v *histCountView) addCommitted(counts map[histClass]int64, repGroup string, at histLogPos, i int,
	t *histKeyFolded,
) {
	if (histLogPos{rec: at.rec, off: at.off + i}).notBefore(v.at) {
		t.contribute(counts, repGroup, 1)
		t.before.contribute(counts, repGroup, -1)
	}
}

// holds reports whether k is one of v's keys.
func (v *histCountView) holds(k logKey) bool {
	_, ok := v.cset[k]

	return ok
}

// foldedOf returns what x holds folded of each of keys, which are sorted,
// searching each of its segments once for all of them.
func (x *histIndex) foldedOf(keys []logKey) ([]histFolded, error) {
	refs, found := x.newestRefs(keys)
	rgs := x.lookupRGsOf(keys, nil)
	facets := newHistFacetReader(x)
	folded := make([]histFolded, len(keys))

	for i := range keys {
		folded[i].rgs = rgs[i]

		if !found[i] {
			continue
		}

		f, err := factsAt(facets, refs[i], true)
		if err != nil {
			return nil, err
		}

		folded[i].histEntryFacts, folded[i].has = *f, true
	}

	return folded, nil
}

// resolveAll resolves each of keys, which p tracks, as history holds folded
// of it, folded, at the same index.
func (p *histPending) resolveAll(keys []logKey, folded []histFolded) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for i, k := range keys {
		e := p.keys[k]
		p.set(k, &e, &folded[i])
	}
}

// note notes that k is pending for why, or forgets it if it is pending for
// nothing. A key noted afresh is unresolved.
func (p *histPending) note(k logKey, why histPendingWhy) {
	p.mu.Lock()
	defer p.mu.Unlock()

	e, ok := p.keys[k]
	p.noteLocked(k, e, ok, why)
}

// noteLocked is note of k, whose entry, if p tracks it (ok), is e. The caller
// holds mu.
func (p *histPending) noteLocked(k logKey, e histPendingKey, ok bool, why histPendingWhy) {
	switch {
	case !why.unfolded && !why.liveHist:
		if ok {
			p.forget(k, &e)
		}
	case !ok:
		p.keys[k] = histPendingKey{unfolded: why.unfolded, liveHist: why.liveHist}
		p.unresolved[k] = struct{}{}
		p.moved(k)
		p.peak = max(p.peak, len(p.keys))
	case e.unfolded != why.unfolded || e.liveHist != why.liveHist:
		p.renote(k, e, why)
	}
}

// noteDropped is note of k, if p tracks it, once a fold has dropped what it
// folded of k, as unfolded says whether it still has a record history has yet
// to fold, and as live with a history entry if p holds it so.
func (p *histPending) noteDropped(k logKey, unfolded func() bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	e, ok := p.keys[k]
	if !ok {
		return
	}

	p.noteLocked(k, e, ok, histPendingWhy{unfolded: unfolded(), liveHist: e.liveHist})
}

// forget forgets k, whose entry is e, making keys and done again once they
// hold far fewer keys than they once did (see shrinkDue).
func (p *histPending) forget(k logKey, e *histPendingKey) {
	if e.resolved && !e.counted() {
		p.moved(k)
	}

	p.index(k, e, -1)
	p.release(k, e)
	delete(p.keys, k)
	p.resolved(k)

	if shrinkDue(len(p.keys), p.peak) {
		p.keys, p.done, p.peak = remade(p.keys), remade(p.done), len(p.keys)
	}
}

// shrinkDue reports whether a map of n keys that once held peak is to be
// made again, as a map keeps the room it once needed: it holds an eighth of
// its peak or fewer, which costs a copy of those, once each time it shrinks
// eightfold, and its peak was at least histShrinkMin keys.
func shrinkDue(n, peak int) bool {
	return peak >= histShrinkMin && n*histShrinkRatio <= peak
}

// remade returns a map of m's entries with room for them alone: maps.Clone
// keeps whatever room m has.
func remade[K comparable, V any](m map[K]V) map[K]V {
	r := make(map[K]V, len(m))
	for k, v := range m {
		r[k] = v
	}

	return r
}

// index adds delta, 1 or -1, of resolved key k, whose entry is e, to byRG or
// adj (see histPending).
func (p *histPending) index(k logKey, e *histPendingKey, delta int64) {
	if !e.resolved || e.rgs == 0 {
		return
	}

	names := p.sets[e.rgs].names

	switch {
	case !e.counted():
		p.indexByRG(names, k, delta)
	case e.has:
		p.addAdj(names, p.classes[p.done[k].class].class, delta)
	}
}

// indexByRG adds k to byRG under each of rgs, if delta is 1, or takes it out
// of them, if -1, making a rep group's map again once it holds far fewer keys
// than it once did (see shrunk).
func (p *histPending) indexByRG(rgs []string, k logKey, delta int64) {
	for _, rg := range rgs {
		if delta < 0 {
			p.unindexByRG(rg, k)
		} else {
			p.indexInRG(rg, k)
		}
	}
}

// indexInRG adds k to byRG under rg.
func (p *histPending) indexInRG(rg string, k logKey) {
	keys := p.byRG[rg]
	if keys == nil {
		keys = make(map[logKey]struct{})
		p.byRG[rg] = keys
	}

	keys[k] = struct{}{}
	p.rgPeak[rg] = max(p.rgPeak[rg], len(keys))
}

// unindexByRG takes k out of byRG under rg.
func (p *histPending) unindexByRG(rg string, k logKey) {
	keys := p.byRG[rg]
	delete(keys, k)

	switch {
	case len(keys) == 0:
		delete(p.byRG, rg)
		delete(p.rgPeak, rg)
	case shrinkDue(len(keys), p.rgPeak[rg]):
		p.byRG[rg], p.rgPeak[rg] = remade(keys), len(keys)
	}
}

// addAdj adds delta to adj of each of rgs by class cl.
func (p *histPending) addAdj(rgs []string, cl histClass, delta int64) {
	for _, rg := range rgs {
		counts := p.adj[rg]
		if counts == nil {
			counts = make(map[histClass]int64)
			p.adj[rg] = counts
		}

		if counts[cl] += delta; counts[cl] == 0 {
			delete(counts, cl)
		}

		if len(counts) == 0 {
			delete(p.adj, rg)
		}
	}
}

// release lets go of the rep group set and class of k, whose entry is e,
// forgetting its histDone.
func (p *histPending) release(k logKey, e *histPendingKey) {
	if e.rgs != 0 {
		s := &p.sets[e.rgs]
		if s.refs--; s.refs == 0 {
			delete(p.setIdx, histRGSetKey(s.names))
			s.names = nil

			p.freeSets = append(p.freeSets, e.rgs)
		}
	}

	if e.has {
		cl := p.done[k].class

		c := &p.classes[cl]
		if c.refs--; c.refs == 0 {
			delete(p.classIdx, c.class)
			c.class = histClass{}

			p.freeClass = append(p.freeClass, cl)
		}

		delete(p.done, k)
	}

	e.rgs, e.has = 0, false
}

// histRGSetKey returns the key by which histPending.setIdx holds a set of rep
// groups sorted as rgs: a lone rep group is its own key, and several are each
// prefixed with its length, so that no two sets share one.
func histRGSetKey(rgs []string) string {
	if len(rgs) == 1 {
		return rgs[0]
	}

	var b strings.Builder

	for _, rg := range rgs {
		b.WriteString(strconv.Itoa(len(rg)))
		b.WriteByte(':')
		b.WriteString(rg)
	}

	return b.String()
}

// set makes f what k, whose entry is e, resolved, holds folded, indexing it.
func (p *histPending) set(k logKey, e *histPendingKey, f *histFolded) {
	wasResolved, rgsBefore := e.resolved, p.sets[e.rgs].names

	p.index(k, e, -1)
	p.release(k, e)

	e.rgs, e.has, e.resolved = p.takeSet(f.rgs), f.has, true

	if f.has {
		p.done[k] = histDone{seq: f.seq, start: f.start, end: f.end, class: p.takeClass(f.class)}
	}

	p.index(k, e, 1)
	p.keys[k] = *e
	p.resolved(k)

	if wasResolved && !e.counted() && !slices.Equal(rgsBefore, p.sets[e.rgs].names) {
		p.moved(k)
	}
}

// resolved takes k out of unresolved, which it replaces once empty, as a map
// keeps the room it once needed, and a count copies it (see view).
func (p *histPending) resolved(k logKey) {
	if _, ok := p.unresolved[k]; !ok {
		return
	}

	delete(p.unresolved, k)
	p.moved(k)

	if len(p.unresolved) == 0 {
		p.unresolved = make(map[logKey]struct{})
	}
}

// takeSet returns the index in sets of rgs, as a set, adding it, its
// strings its own, if p holds none, and counting one more key with it.
func (p *histPending) takeSet(rgs []string) uint32 {
	if len(rgs) == 0 {
		return 0
	}

	if len(rgs) > 1 && !slices.IsSorted(rgs) {
		rgs = slices.Sorted(slices.Values(rgs))
	}

	key := histRGSetKey(rgs)

	if i, ok := p.setIdx[key]; ok {
		p.sets[i].refs++

		return i
	}

	return p.addSet(rgs, key)
}

// addSet adds rgs, as a set with one key, its strings its own, under key in
// setIdx, returning its index in sets.
func (p *histPending) addSet(rgs []string, key string) uint32 {
	names := make([]string, len(rgs))
	for j, rg := range rgs {
		names[j] = strings.Clone(rg)
	}

	set := histRGSet{names: names, refs: 1}

	var i uint32

	if n := len(p.freeSets); n > 0 {
		i, p.freeSets = p.freeSets[n-1], p.freeSets[:n-1]
		p.sets[i] = set
	} else {
		i = uint32(len(p.sets)) //nolint:gosec // far fewer sets than that
		p.sets = append(p.sets, set)
	}

	p.setIdx[strings.Clone(key)] = i

	return i
}

// takeClass returns the index in classes of cl, adding it, its strings its
// own, if p holds none, and counting one more completion of it.
func (p *histPending) takeClass(cl histClass) uint32 {
	if i := p.lastClass; int(i) < len(p.classes) && p.classes[i].refs > 0 && p.classes[i].class == cl {
		p.classes[i].refs++

		return i
	}

	if i, ok := p.classIdx[cl]; ok {
		p.classes[i].refs++
		p.lastClass = i

		return i
	}

	cl = cl.owned()
	ref := histClassRef{class: cl, interned: internedHistClass(cl), refs: 1}

	var i uint32

	if n := len(p.freeClass); n > 0 {
		i, p.freeClass = p.freeClass[n-1], p.freeClass[:n-1]
		p.classes[i] = ref
	} else {
		i = uint32(len(p.classes)) //nolint:gosec // far fewer classes than that
		p.classes = append(p.classes, ref)
	}

	p.classIdx[cl] = i
	p.lastClass = i

	return i
}

// foldedLocked returns what p holds folded of k, whose entry is e, resolved.
// The caller holds mu. Its rep groups are p's, which it must not change.
func (p *histPending) foldedLocked(k logKey, e *histPendingKey) histFolded {
	f := histFolded{rgs: p.sets[e.rgs].names, has: e.has}

	if e.has {
		d := p.done[k]
		f.histEntryFacts = histEntryFacts{seq: d.seq, start: d.start, end: d.end, class: p.classes[d.class].class}
	}

	return f
}

// foldedOf returns what p holds folded of each of keys it has resolved, and
// whether it has, at the same index, holding mu a batch of keys at a time.
// Their rep groups are p's, which the caller must not change.
func (p *histPending) foldedOf(keys []logKey) ([]histFolded, []bool) {
	folded, known := make([]histFolded, len(keys)), make([]bool, len(keys))

	for start := 0; start < len(keys); start += histPendingBatch {
		p.mu.RLock()

		for i := start; i < min(start+histPendingBatch, len(keys)); i++ {
			if e, ok := p.keys[keys[i]]; ok && e.resolved {
				folded[i], known[i] = p.foldedLocked(keys[i], &e), true
			}
		}

		p.mu.RUnlock()
	}

	return folded, known
}

// endCommit makes what p holds of each pending key a commit touched what
// history now holds folded of it, as its record, rec, says, resolving it if
// it was not, a batch of keys at a time, noting in rec, in the same batches,
// how many it has (see histPending). The caller holds the gate, and has
// applied the commit to the open segment and logged rec (see applyCommit).
func (p *histPending) endCommit(rec *histCommitted) {
	for start := 0; start < len(rec.folded); start += histPendingBatch {
		end := min(start+histPendingBatch, len(rec.folded))

		p.mu.Lock()
		p.setTouched(rec.folded[start:end])
		rec.set = end
		p.mu.Unlock()

		callHook(&logHistCommitBatchHook)
	}
}

// applyCommit calls apply, a commit's change of the open segment, and logs
// the commit's record of touched, what it makes history hold folded of each
// key it touched, holding applyMu (see histPending), so that a count's sums
// hold the change if and only if the log holds the record when its watch
// begins. It returns the record, for endCommit. The caller holds the gate.
func (p *histPending) applyCommit(apply func(), touched []histKeyFolded) *histCommitted {
	p.applyMu.Lock()
	defer p.applyMu.Unlock()

	apply()

	rec := &histCommitted{folded: touched}

	p.mu.Lock()
	p.trimLog()
	p.log = append(p.log, rec)
	p.mu.Unlock()

	return rec
}

// setTouched makes what p holds of each of touched it tracks what history
// holds folded of it. The caller holds mu.
func (p *histPending) setTouched(touched []histKeyFolded) {
	for i := range touched {
		t := &touched[i]

		if e, ok := p.keys[t.key]; ok {
			p.set(t.key, &e, &t.histFolded)
		}
	}
}

// watch starts a watch of the commits that come after now: from the first
// key the commit in hand, if one is, has yet to apply to p (see
// histWatch.unset), else from the log's end. The caller holds applyMu shared,
// so that no commit logs a record meanwhile.
func (p *histPending) watch() *histWatch {
	p.mu.RLock()
	defer p.mu.RUnlock()

	p.watchMu.Lock()
	defer p.watchMu.Unlock()

	p.movesMu.Lock()
	defer p.movesMu.Unlock()

	w := &histWatch{at: histLogPos{rec: p.logBase + len(p.log)}, movesAt: p.movesBase + len(p.moves)}
	if n := len(p.log); n > 0 && p.log[n-1].set < len(p.log[n-1].folded) {
		last := p.log[n-1]
		w.at = histLogPos{rec: p.logBase + n - 1, off: last.set}
		w.unset = last.folded[last.set:]
	}

	p.watches[w] = struct{}{}
	p.watching.Add(1)

	return w
}

// unwatch stops w. The next commit lets go of the log's records and the moves
// no other watch needs (see trimLog).
func (p *histPending) unwatch(w *histWatch) {
	p.watchMu.Lock()
	defer p.watchMu.Unlock()

	delete(p.watches, w)
	p.watching.Add(-1)
}

// trimLog lets go of the log's records, and the moves, that no watch needs.
// The caller holds the gate, applyMu and mu.
func (p *histPending) trimLog() {
	p.watchMu.Lock()
	p.movesMu.Lock()

	oldest, oldestMove := p.logBase+len(p.log), p.movesBase+len(p.moves)
	for w := range p.watches {
		oldest, oldestMove = min(oldest, w.at.rec), min(oldestMove, w.movesAt)
	}

	if drop := oldestMove - p.movesBase; drop > 0 {
		p.moves, p.movesBase = slices.Clone(p.moves[drop:]), oldestMove
	}

	p.movesMu.Unlock()
	p.watchMu.Unlock()

	if drop := oldest - p.logBase; drop > 0 {
		clear(p.log[:drop])
		p.log, p.logBase = p.log[drop:], oldest
	}

	if len(p.log) == 0 {
		p.log = nil
	}
}

// committedSinceLocked returns what each commit logged since at made history
// hold folded of the keys it touched, as far as endCommit has applied them,
// and where the log is now. The caller holds mu, and watches from at or
// before.
func (p *histPending) committedSinceLocked(at histLogPos) ([][]histKeyFolded, histLogPos) {
	var since [][]histKeyFolded

	for i := at.rec - p.logBase; i < len(p.log); i++ {
		rec, from := p.log[i], 0
		if p.logBase+i == at.rec {
			from = at.off
		}

		if rec.set > from {
			since = append(since, rec.folded[from:rec.set])
		}

		at = histLogPos{rec: p.logBase + i, off: rec.set}
	}

	return since, at
}

// unresolvedKeys returns p's unresolved keys, sorted.
func (p *histPending) unresolvedKeys() []logKey {
	p.mu.RLock()
	defer p.mu.RUnlock()

	return keysOfSet(p.unresolved)
}

// unresolvedCount returns how many keys p holds unresolved.
func (p *histPending) unresolvedCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()

	return len(p.unresolved)
}

// install resolves each of keys still unresolved, as history holds folded of
// it, folded, at the same index.
func (p *histPending) install(keys []logKey, folded []histFolded) {
	for start := 0; start < len(keys); start += histPendingBatch {
		p.mu.Lock()

		for i := start; i < min(start+histPendingBatch, len(keys)); i++ {
			if _, ok := p.unresolved[keys[i]]; ok {
				e := p.keys[keys[i]]
				p.set(keys[i], &e, &folded[i])
			}
		}

		p.mu.Unlock()
	}
}

// resolvePendingForCount resolves the pending keys the store's histPending
// holds unresolved, as the folder does each chunk (see resolvePending), if
// it holds at least histCountResolveMin: after a burst of adds or archives,
// before the folder's next chunk, every count would otherwise search the
// segments for each of them (see historyRead.classCounts). So the first count
// pays for one search, as the folder would, and those that come meanwhile
// wait for it, then find them resolved. It waits for no fold, only for the
// commit or resolve holding histPending.gate, if one does. Below
// histCountResolveMin, a count's search for them costs less than a resolve. A
// count racing close fails with errDBClosed, whatever reading history once
// the store has closed fails with.
func (s *logStore) resolvePendingForCount() error {
	if s.state.pending.unresolvedCount() < histCountResolveMin {
		return nil
	}

	return s.closedOr(s.resolvePending())
}

// resolveRecovered resolves keys, every pending key the store tracks once
// recovery has applied the log (see logState.findLiveHist), searching each
// segment once for all of them, so that no count or fold searches the
// segments for them, nor waits for their resolve.
func (s *logStore) resolveRecovered(keys []logKey) error {
	folded, err := s.segs().foldedOf(keys)
	if err != nil {
		return s.underName(err)
	}

	s.state.pending.resolveAll(keys, folded)

	return nil
}

// resolvePending resolves the pending keys the store's histPending holds
// unresolved, as history holds them folded, holding the histPending's gate:
// no commit changes what history holds folded but under it, so it is the
// same when they are resolved as when they were read.
func (s *logStore) resolvePending() error {
	p := s.state.pending
	if p.unresolvedCount() == 0 {
		return nil
	}

	p.gate.Lock()
	defer p.gate.Unlock()

	keys := p.unresolvedKeys()
	if len(keys) == 0 {
		return nil
	}

	callHook(&logHistResolveHook)

	folded, err := s.segs().foldedOf(keys)
	if err != nil {
		return s.underName(err)
	}

	callHook(&logHistResolveReadHook)

	p.install(keys, folded)

	return nil
}
