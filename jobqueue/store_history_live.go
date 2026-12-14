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
// changed the open segment (see histPending.vers). A count of rep group R
// corrects for the pending keys folded under R that are not live with a
// history entry (byRG), R's unfolded rglookups and the unresolved keys, and
// takes out of the sums, in one go, what history holds of the others folded
// under R (adj), so that its cost is that of R's own pending keys, however
// many other rep groups' there are, and of the live keys run again.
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
// fold 2.6 times as slow.

import (
	"iter"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	// histPendingVersMax is how many rep groups' vers histPending keeps
	// before it forgets them all (see verOf), so that they do not grow with
	// every rep group ever committed.
	histPendingVersMax = 1 << 16

	// histPendingBatch is how many keys a reader or writer of histPending, or
	// of the store's state with it, handles per hold of their locks, so that
	// no other, such as the reducer on a job's path, waits long for one.
	histPendingBatch = 1024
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

// classIf returns f's class, or, without classes, the zero class.
func (f *histFolded) classIf(classes bool) histClass {
	if !classes {
		return histClass{}
	}

	return f.class
}

// histKeyFolded is what a commit makes history hold folded of key (see
// histFoldDelta.derive).
type histKeyFolded struct {
	key logKey
	histFolded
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

// histClassRef is a class histPending holds, and how many of its keys'
// completions are of it.
type histClassRef struct {
	class histClass
	refs  int
}

// histPendingWhy is why a key is pending (see histPendingKey).
type histPendingWhy struct {
	unfolded, liveHist bool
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
// entries hold no pointer the collector scans.
//
// vers count the commits applied to history by each rep group whose count
// each may change: a commit sets the ver of each to a new number as it
// begins, and again once it ends, noting each meanwhile in committing, so a
// count of a rep group that reads its ver the same before and after, and
// finds it not in committing before, read history unchanged between, as far
// as its count goes, whatever commits of other rep groups came meanwhile. A
// rep group with no ver has verFloor, the number after which vers were last
// forgotten. A commit changes the open segment between, holding its lock, and
// what p holds of its keys after, so that the segment's lock, which adds wait
// for, is not held while p changes.
//
// gate is what makes a commit wait for a count, and a count wait for a
// commit, never for a fold: each commit applies, and each resolve installs,
// holding it, and a count that commits have overtaken too often (see
// logStore.viewHistoryCounting) holds it shared, so that none can, and waits
// only for the commit or resolve in hand.
//
// mu is a leaf: its holders take no other lock. gate is taken before the
// store's lock, the open segment's lock and mu.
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

	vers              map[string]uint64
	commits, verFloor uint64
	committing        map[string]struct{}

	gate sync.RWMutex
}

// newHistPending returns a histPending of no keys.
func newHistPending() *histPending {
	p := &histPending{vers: make(map[string]uint64), committing: make(map[string]struct{})}
	p.clear()

	return p
}

// clear forgets every key and interned set and class.
func (p *histPending) clear() {
	p.keys, p.done, p.unresolved = make(map[logKey]histPendingKey), make(map[logKey]histDone),
		make(map[logKey]struct{})
	p.byRG, p.adj = make(map[string]map[logKey]struct{}), make(map[string]map[histClass]int64)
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

// histCountView is what a count of a rep group takes, at one moment, of the
// store's pending keys (see historyRead.classCounts): adj's counts of the rep
// group, its ver (see verOf), and the keys whose answer the count corrects
// for (cands): those in byRG under it, its unfolded rglookups and the
// unresolved keys. A key in adj then is in none of cands, so whatever it does
// later, a count either takes it out by adj or corrects for it, never both.
type histCountView struct {
	adj   map[histClass]int64
	ver   uint64
	cands []logKey

	// dirty is whether a commit that may change the count was in hand, so
	// that history and p may not agree (see histPending.vers).
	dirty bool

	// keys is what the count read of each of cands that was pending when it
	// read it (see logStore.countingKeys).
	keys []histCountKey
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
	case e.unfolded != why.unfolded || e.liveHist != why.liveHist:
		p.index(k, &e, -1)
		e.unfolded, e.liveHist = why.unfolded, why.liveHist
		p.index(k, &e, 1)
		p.keys[k] = e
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

// forget forgets k, whose entry is e.
func (p *histPending) forget(k logKey, e *histPendingKey) {
	p.index(k, e, -1)
	p.release(k, e)
	delete(p.keys, k)
	p.resolved(k)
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
// of them, if -1.
func (p *histPending) indexByRG(rgs []string, k logKey, delta int64) {
	for _, rg := range rgs {
		keys := p.byRG[rg]

		if delta < 0 {
			delete(keys, k)

			if len(keys) == 0 {
				delete(p.byRG, rg)
			}

			continue
		}

		if keys == nil {
			keys = make(map[logKey]struct{})
			p.byRG[rg] = keys
		}

		keys[k] = struct{}{}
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
	p.index(k, e, -1)
	p.release(k, e)

	e.rgs, e.has, e.resolved = p.takeSet(f.rgs), f.has, true

	if f.has {
		p.done[k] = histDone{seq: f.seq, start: f.start, end: f.end, class: p.takeClass(f.class)}
	}

	p.index(k, e, 1)
	p.keys[k] = *e
	p.resolved(k)
}

// resolved takes k out of unresolved, which it replaces once empty, as a map
// keeps the room it once needed, and a count copies it (see view).
func (p *histPending) resolved(k logKey) {
	if _, ok := p.unresolved[k]; !ok {
		return
	}

	delete(p.unresolved, k)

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
	ref := histClassRef{class: cl, refs: 1}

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

// beginCommit counts a commit in the vers of rgs, the rep groups whose counts
// it may change, and notes it as in hand until endCommit, so that a count of
// one of them that reads history while the commit changes it, a part at a
// time, is taken again (see histCountView.dirty). The caller holds the gate.
func (p *histPending) beginCommit(rgs []string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.bumpVers(rgs)

	for _, rg := range rgs {
		if _, ok := p.committing[rg]; !ok {
			p.committing[strings.Clone(rg)] = struct{}{}
		}
	}
}

// endCommit makes what p holds of each pending key a commit touched what
// history now holds folded of it, as touched says, resolving it if it was
// not, a batch of keys at a time, then counts the commit in the vers of rgs
// again, and notes it as no longer in hand. The caller holds the gate, and
// has applied the commit to the open segment since beginCommit.
func (p *histPending) endCommit(touched []histKeyFolded, rgs []string) {
	for start := 0; start < len(touched); start += histPendingBatch {
		p.mu.Lock()

		for i := start; i < min(start+histPendingBatch, len(touched)); i++ {
			t := &touched[i]

			if e, ok := p.keys[t.key]; ok {
				p.set(t.key, &e, &t.histFolded)
			}
		}

		p.mu.Unlock()
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	p.bumpVers(rgs)

	for _, rg := range rgs {
		delete(p.committing, rg)
	}
}

// bumpVers sets the vers of rgs to a new commit number, forgetting every ver
// once there are too many. The caller holds mu.
func (p *histPending) bumpVers(rgs []string) {
	p.commits++

	for _, rg := range rgs {
		if _, ok := p.vers[rg]; !ok {
			rg = strings.Clone(rg)
		}

		p.vers[rg] = p.commits
	}

	if len(p.vers) > histPendingVersMax {
		p.vers, p.verFloor = make(map[string]uint64), p.commits
	}
}

// verOf returns the number of the last commit that may have changed the
// count of repGroup, or one after which none has.
func (p *histPending) verOf(repGroup string) uint64 {
	p.mu.RLock()
	defer p.mu.RUnlock()

	return p.verOfLocked(repGroup)
}

// verOfLocked is verOf, the caller holding mu.
func (p *histPending) verOfLocked(repGroup string) uint64 {
	if v, ok := p.vers[repGroup]; ok {
		return v
	}

	return p.verFloor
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

// view returns p's histCountView of repGroup, whose unfolded rglookups are
// lookups. The caller holds the store's lock, which the reducer changes p and
// lookups under, so that they agree. It copies maps, which is fast, and
// reads none of their keys' entries, which a count does later in batches (see
// logStore.countKeys).
func (p *histPending) view(repGroup string, lookups map[logKey]uint64) (*histCountView, map[logKey]uint64,
	map[logKey]struct{}, map[logKey]struct{},
) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	_, dirty := p.committing[repGroup]
	v := &histCountView{adj: maps.Clone(p.adj[repGroup]), ver: p.verOfLocked(repGroup), dirty: dirty}

	return v, clonedUnlessEmpty(lookups), clonedUnlessEmpty(p.byRG[repGroup]), clonedUnlessEmpty(p.unresolved)
}

// clonedUnlessEmpty returns a clone of m, or nil if m is empty, whose clone
// would hold as much room as m, however much it once needed.
func clonedUnlessEmpty[V any](m map[logKey]V) map[logKey]V {
	if len(m) == 0 {
		return nil
	}

	return maps.Clone(m)
}

// resolvePendingForCount resolves the pending keys the store's histPending
// holds unresolved, as the folder does each chunk (see resolvePending), if
// it holds at least histCountResolveMin: after a burst of adds or archives,
// before the folder's next chunk, every count would otherwise search the
// segments for each of them (see historyRead.classCounts). So the first count
// pays for one search, as the folder would, and those that come meanwhile
// wait for it, then find them resolved. It waits for no fold, only for the
// commit, resolve or count holding histPending.gate, if one does. Below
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
