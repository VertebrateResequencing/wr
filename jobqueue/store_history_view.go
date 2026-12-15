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

// This file is a count's view of the store's pending keys (see
// historyRead.classCounts): the keys whose answer the count corrects for, each
// read, with what history holds folded of it, in one hold of the store's lock
// and histPending's, and the sums of the segments' count deltas of the count's
// rep group as history holds them once the count has read them all, so that
// each key answers, and the sums hold it, as at one moment. Commits and the
// reducer go on while the count reads, a batch of keys per hold: the count's
// watch hears of what they change (see histWatch), and the count reads again
// each key they touched before it settles.
//
// History of the problem: the 2g.3 fix's sixth review (2026-12-15) found a
// count that read what history held of its keys, and the sums, at different
// moments: it searched the open segment for a key it had yet to resolve while
// a commit was half applied, so the search held the commit and the sums did
// not; and it took, for a key a commit touched once the count had read its
// overlay entry, what history held after the commit, though the commit folded
// a completion newer than that entry, so the key counted in neither. It also
// kept a log of every commit a count's watch spanned, its selection and decode
// too, until the next commit after it ended.

import (
	"maps"
	"slices"
)

// histCountView is what a count of a rep group takes of the store's pending
// keys (see historyRead.classCounts): adj's counts of the rep group and the
// sums of the segments' count deltas of it as history held them when the
// count settled (see histGather.settle), and the keys whose answer the count
// corrects for: those in byRG under it, its unfolded rglookups and the
// unresolved keys (see logStore.countView), each by the index in keys of what
// the count read of it, or -1 if it was not pending when the count read it
// (cset). A key in adj then is not in cset, so whatever it does later, a
// count either takes it out by adj or corrects for it, never both. w is the
// count's watch while it watches.
type histCountView struct {
	adj  map[histClass]int64
	sums map[histClass]int64
	cset map[logKey]int32
	p    *histPending
	w    *histWatch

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

// unresolvedKeys returns, sorted, the keys v's count read unresolved, which
// its watch, settled, holds, and the index in v.keys of each.
func (v *histCountView) unresolvedKeys() ([]logKey, []int) {
	keys, idx := make([]logKey, 0, len(v.w.unresolved)), make([]int, 0, len(v.w.unresolved))

	for k := range v.w.unresolved {
		keys, idx = append(keys, k), append(idx, int(v.cset[k]))
	}

	sortByLogKeyWith(keys, idx)

	return keys, idx
}

// endWatch stops v's count's watch, if it has not.
func (v *histCountView) endWatch() {
	if v.w != nil {
		v.p.unwatch(v.w)
		v.w = nil
	}
}

// rewound returns, of each of the count's keys the store had yet to resolve
// when it settled, what history held folded of it then, if a commit has
// touched it since: what it held before the first such commit. The commit in
// hand when the count settled, which its sums do not hold, comes first.
func (v *histCountView) rewound() map[logKey]histFolded {
	w := v.w
	rewound := make(map[logKey]histFolded)

	for i := range w.unset {
		t := &w.unset[i]
		if _, ok := w.unresolved[t.key]; !ok {
			continue
		}

		if _, ok := rewound[t.key]; !ok {
			rewound[t.key] = t.before
		}
	}

	v.p.watchMu.Lock()
	defer v.p.watchMu.Unlock()

	for k, f := range w.rewound {
		if _, ok := rewound[k]; !ok {
			rewound[k] = f
		}
	}

	return rewound
}

// viewCounting is viewHistoryCounting's view: a historyRead of repGroup whose
// counting holds the histCountView of repGroup, with what the count needs of
// each of its keys (see countView), and that copies no overlay entry of any
// other key (see overlayOfSelected). The count's watch ends once its counts
// are done (see historyRead.searchUnresolved), or once fn returns.
func (s *logStore) viewCounting(repGroup string, fn func(r *historyRead) error) error {
	if s.isClosed() {
		return errDBClosed
	}

	v := &histCountView{p: s.state.pending}
	r := &historyRead{s: s, repGroup: repGroup, counting: v}

	v.w = s.watchCounts(repGroup, v)
	defer v.endWatch()

	callHook(&logHistWatchHook)

	var gens []uint64

	defer func() {
		for _, gen := range gens {
			s.releaseRefs(gen)
		}
	}()

	s.countView(r, &gens)

	callHook(&logViewHistoryHook)

	r.takeSegs()

	return s.closedOr(fn(r))
}

// watchCounts starts a count of repGroup, whose view is v: it starts its
// watch (see histWatch) and sets v's sums to the sums of the segments' count
// deltas of repGroup now, holding the store's histPending's applyMu shared, so
// that the sums hold each commit recorded before the watch (see
// histPending). It takes out of the sums, holding no lock, what the commit in
// hand, if one is, has yet to apply to the histPending, which the watch hears
// of as the histPending takes it, so that the sums and the watch agree with
// what the histPending holds. It waits for no more than the change of the
// open segment of the commit in hand, and holds off the next commit only
// while it takes the sums, which cost about repGroup's classes.
func (s *logStore) watchCounts(repGroup string, v *histCountView) *histWatch {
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

	w, unset := p.watch(repGroup, v)

	for i := range unset {
		unset[i].contribute(sums, repGroup, -1)
		unset[i].before.contribute(sums, repGroup, 1)
	}

	v.sums = sums

	return w
}

// watch starts a watch by a count of repGroup whose view is v, returning it
// and what the commit in hand, if one is, has yet to apply to p, which the
// watch hears of as p takes it. The caller holds applyMu shared, so that no
// commit records meanwhile; holding mu shared, no batch applies meanwhile.
func (p *histPending) watch(repGroup string, v *histCountView) (*histWatch, []histKeyFolded) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	w := &histWatch{repGroup: repGroup, view: v, delta: make(map[histClass]int64), retake: make(map[logKey]struct{})}

	var unset []histKeyFolded
	if last := p.last; last != nil {
		unset = last.folded[last.set:]
	}

	p.watchMu.Lock()
	p.watches[w] = struct{}{}
	p.watching.Add(1)
	p.watchMu.Unlock()

	return w, unset
}

// histWatch is a count's watch of the store's pending keys while it reads them
// (see logStore.watchCounts), which the commits and the reducer that come
// meanwhile tell what they change, holding histPending.watchMu, so that the
// count corrects for them rather than being taken again, and histPending
// keeps no record of them for it:
//
//   - until the count settles (see histGather.settle), each batch of a commit
//     adds to delta, as histPending takes it, what it changes of the sums of
//     the segments' count deltas of repGroup, and puts in retake each of the
//     count's keys it touched; the reducer and histPending put in retake each
//     key that enters the maps that hold the count's keys, and each of the
//     count's keys that a resolve puts in adj (a move; see movedIn). The count
//     reads each again, so that each of its keys answers with what history
//     holds folded of it once the count settles, as the sums do, holds each
//     key the maps hold then, and holds none that adj holds.
//   - once it has settled, each commit notes in rewound, of each of the
//     count's keys the store had yet to resolve when the count read them
//     (unresolved), what history held folded of it before the first commit
//     since that touched it, so that the count's search of the segments for
//     them, which may find those commits, answers as history held them when it
//     settled (see historyRead.searchUnresolved).
//
// So what a watch holds is bounded by the keys the count reads or that enter
// its maps, not by how many commits come while it reads: retake and rewound
// hold a key once, however many commits touch it.
type histWatch struct {
	repGroup string
	view     *histCountView
	settled  bool

	delta      map[histClass]int64
	retake     map[logKey]struct{}
	unresolved map[logKey]struct{}
	rewound    map[logKey]histFolded

	// unset is what the commit in hand when the count settled, if one was,
	// had yet to apply to histPending then, which the sums do not hold, and
	// precedes whatever rewound notes.
	unset []histKeyFolded
}

// committed adds to w's delta what touched, a batch of a commit histPending
// has just taken, changes of the sums of w's rep group, and puts in retake
// each of w's count's keys it touched. The caller holds histPending's mu and
// watchMu, so that the count, which writes its keys holding mu shared, is not
// reading.
func (w *histWatch) committed(touched []histKeyFolded) {
	for i := range touched {
		t := &touched[i]
		t.contribute(w.delta, w.repGroup, 1)
		t.before.contribute(w.delta, w.repGroup, -1)

		if _, ok := w.view.cset[t.key]; ok {
			w.retake[t.key] = struct{}{}
		}
	}
}

// rewind notes in w's rewound what history held folded before touched, a
// commit's record, of each of w's unresolved keys it touched that rewound
// does not hold.
func (w *histWatch) rewind(touched []histKeyFolded) {
	for i := range touched {
		t := &touched[i]
		if _, ok := w.unresolved[t.key]; !ok {
			continue
		}

		if _, ok := w.rewound[t.key]; !ok {
			w.rewound[t.key] = t.before
		}
	}
}

// drain takes up to n keys out of w's retake, returning them.
func (w *histWatch) drain(n int) []logKey {
	keys := make([]logKey, 0, min(n, len(w.retake)))

	for k := range w.retake {
		if len(keys) == n {
			break
		}

		keys = append(keys, k)
		delete(w.retake, k)
	}

	return keys
}

// settle adds w's delta to v's sums and makes w settled (see histWatch),
// noting unresolved, the count's keys it read unresolved, and what last, the
// commit in hand, if it is, has yet to apply to histPending. The caller holds
// histPending's mu, shared, and watchMu.
func (w *histWatch) settle(v *histCountView, unresolved map[logKey]struct{}, last *histCommitted) {
	for cl, n := range w.delta {
		v.sums[cl] += n
	}

	w.settled, w.delta, w.retake = true, nil, nil
	w.unresolved, w.rewound = unresolved, make(map[logKey]histFolded)

	if last != nil {
		w.unset = last.folded[last.set:]
	}
}

// installSearched resolves each of keys that p still holds unresolved, as
// folded, what a count, whose watch is w, found history held folded of it
// once its watch settled, if searched says the count searched the segments
// for it, unless a commit has touched it since (w.rewound), holding mu a batch
// at a time. History changes only by commits, and each tells w of the keys it
// touches as it changes the open segment, holding mu (see applyCommit), so a
// key none has touched holds folded what the search found, as a resolve would
// find it (see logStore.resolvePending): a commit that comes later replaces it
// with what it makes history hold, as for any resolved key. So the counts
// after it, and the folder's next resolve, need not search for it again; a
// count would otherwise search the segments for each key the store has yet to
// resolve, until the folder's next chunk resolves them.
func (p *histPending) installSearched(w *histWatch, keys []logKey, folded []histFolded, searched []bool) {
	batch := histBatch()

	for start := 0; start < len(keys); start += batch {
		end := min(start+batch, len(keys))

		p.mu.Lock()
		p.installUntouched(w, keys[start:end], folded[start:end], searched[start:end])
		p.mu.Unlock()
	}
}

// installUntouched is installSearched of a batch of keys. The caller holds
// mu, so that no commit tells w of a key meanwhile.
func (p *histPending) installUntouched(w *histWatch, keys []logKey, folded []histFolded, searched []bool) {
	touched := make([]bool, len(keys))

	p.watchMu.Lock()
	for j, k := range keys {
		_, touched[j] = w.rewound[k]
	}
	p.watchMu.Unlock()

	for j, k := range keys {
		if _, ok := p.unresolved[k]; ok && searched[j] && !touched[j] {
			e := p.keys[k]
			p.set(k, &e, &folded[j])
		}
	}
}

// unwatch stops w, if it watches, letting go of what it holds.
func (p *histPending) unwatch(w *histWatch) {
	p.watchMu.Lock()
	defer p.watchMu.Unlock()

	if _, ok := p.watches[w]; !ok {
		return
	}

	delete(p.watches, w)
	p.watching.Add(-1)
}

// histGather is a gathering, by a count of rep group r's archived jobs that
// w watches, of its keys (see logStore.countView), which holds the store's
// lock, and its histPending's, for histBatch keys at a time.
type histGather struct {
	s    *logStore
	r    *historyRead
	w    *histWatch
	held int
	gens *[]uint64

	// unresolved is the count's keys whose read found them unresolved.
	unresolved map[logKey]struct{}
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
// logStore.countView), letting go of the locks and taking them again after
// each batch and once it has taken them all. It ranges over the maps
// themselves, which may change between batches: a key that enters one
// meanwhile may or may not be taken, and the watch hears of each that needs
// to be (see histPending.movedIn); histPending never takes a key out of one
// of them and puts it back unless the watch hears of it (see
// histPending.set), as the range may skip it. The caller holds the locks.
func (g *histGather) gather() {
	st, p, rg := &g.s.state, g.s.state.pending, g.r.repGroup
	v := g.r.counting

	n := len(p.byRG[rg]) + len(st.repGroupKeys[rg]) + len(p.unresolved)
	v.cset, v.keys = make(map[logKey]int32, n), make([]histCountKey, 0, n)
	g.unresolved = make(map[logKey]struct{})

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

	if g.held++; g.held >= histBatch() {
		g.relock()
	}
}

// read reads what the count needs now of k, which one of the maps that hold
// its keys holds, replacing what it read of it before. The caller holds the
// locks.
func (g *histGather) read(k logKey) {
	v := g.r.counting
	i, held := v.cset[k]

	c, pending := g.s.countingKey(g.r, g.s.state.pending, k)
	if !pending {
		g.drop(k)
		v.cset[k] = -1

		return
	}

	if held && i >= 0 {
		v.keys[i] = c
	} else {
		v.cset[k] = int32(len(v.keys)) //nolint:gosec // far fewer keys than that
		v.keys = append(v.keys, c)
	}

	if c.resolved {
		delete(g.unresolved, k)
	} else {
		g.unresolved[k] = struct{}{}
	}

	g.s.countKeyReads.Add(1)
}

// drop takes k out of the count's keys, marking what it read of it gone. The
// caller holds the locks.
func (g *histGather) drop(k logKey) {
	v := g.r.counting

	if i, ok := v.cset[k]; ok && i >= 0 {
		v.keys[i].gone = true
	}

	delete(v.cset, k)
	delete(g.unresolved, k)
}

// relock lets go of the locks and takes them again.
func (g *histGather) relock() {
	g.held = 0

	g.unlock()
	callHook(&logHistCountBatchHook)
	g.lock()
}

// settle takes again each key the count's watch heard of (see histWatch), a
// batch at a time, until none is left, the last in the same hold as it takes
// adj and the watch's delta, which it adds to the view's sums, and tells the
// watch it has settled, noting the count's unresolved keys in it, so that the
// view's keys, its sums and adj are of that moment. No commit or move comes
// during a hold, as each needs the store's lock or the histPending's, which
// the hold holds shared. The caller holds the locks.
func (g *histGather) settle() {
	p, v := g.s.state.pending, g.r.counting

	batch := histBatch()

	for {
		p.watchMu.Lock()
		keys := g.w.drain(batch)
		p.watchMu.Unlock()

		for _, k := range keys {
			g.retake(k)
		}

		if len(keys) < batch {
			break
		}

		g.relock()
	}

	v.adj = maps.Clone(p.adj[g.r.repGroup])

	p.watchMu.Lock()
	g.w.settle(v, g.unresolved, p.last)
	p.watchMu.Unlock()
}

// retake reads k again if one of the maps that hold the count's keys holds
// it now, else takes it out of them. The caller holds the locks.
func (g *histGather) retake(k logKey) {
	if g.inKeys(k) {
		g.read(k)

		return
	}

	g.drop(k)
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

// countView sets r's count view (see histCountView), whose watch has begun
// (see watchCounts), noting each hold of Refs it takes in gens. It gathers the
// count's keys from the maps that hold them (byRG under the rep group, its
// unfolded rglookups, the unresolved keys), reading what the count needs of
// each as it takes it (see countingKey), holding the store's lock, and its
// histPending's, a batch of keys at a time, so that no job's path, nor the
// folder, waits for all of them; then settles (see histGather.settle).
func (s *logStore) countView(r *historyRead, gens *[]uint64) {
	v := r.counting
	g := &histGather{s: s, r: r, w: v.w, gens: gens}

	g.lock()
	g.gather()
	g.settle()
	g.unlock()
}

// movedIn notes a move of k (see histWatch) for each watch that has yet to
// settle and is of a count of one of rgs, the rep groups whose count's keys k
// has entered: histPending calls it as k enters byRG under rep groups, by a
// resolve or a commit (set) or a change of why it is pending (renote), holding
// mu, so that no count is reading its keys meanwhile. A watch begun
// meanwhile, whose count gathers its keys only after, does not need it.
//
// A key enters adj by a commit, which tells the watch of each of the count's
// keys it touched (see histWatch.committed); by a renote, from byRG under the
// rep groups the renote notes; or by a resolve of a key live with a history
// entry and no record history has yet to fold (set), which notes it for each
// count that read it unresolved (see resolvedToAdj). So no key is in adj and
// in a count's keys once it settles, and none is taken out of the count
// twice. No other move needs a note. A key that leaves a count's keys other
// than for adj: what the count read of it is still of one moment, its state
// and what history then held folded of it, and the sums hold the latter
// unless a commit since touched the key. A key that enters them otherwise
// (unresolved, or the store's unfolded rglookups of the count's rep group)
// once the count has taken them: the count answers for it as history holds
// it folded, as the sums do, which, until a resolve or commit changes that
// (which notes it if it then enters byRG under the count's rep group or adj),
// is its answer from before it entered them, its state then being history's
// or one the count's rep group did not see.
func (p *histPending) movedIn(k logKey, rgs ...string) {
	if p.watching.Load() == 0 {
		return
	}

	p.watchMu.Lock()
	defer p.watchMu.Unlock()

	for w := range p.watches {
		if !w.settled && slices.Contains(rgs, w.repGroup) {
			w.retake[k] = struct{}{}
		}
	}
}

// resolvedToAdj notes a move of k (see histWatch), which a resolve has just
// put in adj, for each watch that has yet to settle whose count read it, then
// unresolved: such a count would otherwise both take adj, which holds k's
// folded completion, out of its sums, and, once it searched the segments for
// k, take that completion out again for k itself. Read again, k is in none of
// the maps that hold the count's keys, so the count drops it. The caller
// holds mu, so that no count is reading its keys meanwhile.
func (p *histPending) resolvedToAdj(k logKey) {
	if p.watching.Load() == 0 {
		return
	}

	p.watchMu.Lock()
	defer p.watchMu.Unlock()

	for w := range p.watches {
		if _, ok := w.view.cset[k]; ok && !w.settled {
			w.retake[k] = struct{}{}
		}
	}
}

// applyCommit records the commit's record of touched, what it makes history
// hold folded of each key it touched, as p's last, and tells each settled
// watch what it touched (see histWatch), then calls apply, the commit's change
// of the open segment, all holding applyMu (see histPending), so that a
// count's sums hold the change if and only if the record is p's last or
// before when its watch begins. It tells the watches first, so that a search
// of the open segment that finds the change comes after they hold it (see
// historyRead.searchUnresolved). It returns the record, for endCommit. The
// caller holds the gate.
func (p *histPending) applyCommit(apply func(), touched []histKeyFolded) *histCommitted {
	p.applyMu.Lock()
	defer p.applyMu.Unlock()

	rec := &histCommitted{folded: touched}

	p.mu.Lock()
	p.last = rec
	p.tellSettled(touched)
	p.mu.Unlock()

	apply()

	callHook(&logHistApplyHook)

	return rec
}

// tellSettled tells each settled watch what touched, a commit's record,
// touched. The caller holds mu.
func (p *histPending) tellSettled(touched []histKeyFolded) {
	if p.watching.Load() == 0 {
		return
	}

	p.watchMu.Lock()
	defer p.watchMu.Unlock()

	for w := range p.watches {
		if w.settled {
			w.rewind(touched)
		}
	}
}

// endCommit makes what p holds of each pending key a commit touched what
// history now holds folded of it, as its record, rec, says, resolving it if
// it was not, a batch of keys at a time, noting in rec, in the same batches,
// how many it has (set), and telling each watch that has yet to settle what
// each batch changed (see histWatch). The caller holds the gate, and has
// applied the commit to the open segment and recorded rec (see applyCommit).
func (p *histPending) endCommit(rec *histCommitted) {
	batch := histBatch()

	for start := 0; start < len(rec.folded); start += batch {
		end := min(start+batch, len(rec.folded))

		p.mu.Lock()
		p.setTouched(rec.folded[start:end])
		rec.set = end
		p.tellGathering(rec.folded[start:end])
		p.mu.Unlock()

		callHook(&logHistCommitBatchHook)
	}
}

// tellGathering tells each watch that has yet to settle what touched, a
// batch of a commit p has just taken, changed. The caller holds mu.
func (p *histPending) tellGathering(touched []histKeyFolded) {
	if p.watching.Load() == 0 {
		return
	}

	p.watchMu.Lock()
	defer p.watchMu.Unlock()

	for w := range p.watches {
		if !w.settled {
			w.committed(touched)
		}
	}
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

// viewHistoryCounting is viewHistory for a count of repGroup's archived jobs
// (see classCounts), whose historyRead takes, in place of a copy of the
// overlay, what the count needs of the store's pending keys (see
// viewCounting), having first resolved those the folder has yet to, if there
// are many (see resolvePendingForCount), which waits for the commit or
// resolve in hand, if one is, then holds off the folder's next commit while it
// searches the segments for them. A count costs about repGroup's own pending
// keys, which, while the folder folds a backlog of repGroup's jobs, is about
// that backlog, plus a search of the segments for those still unresolved. It
// is never taken again and waits for no fold: it waits only for the change of
// the open segment of the commit in hand, if one is, as it starts (see
// watchCounts), and reads again the keys that the commits that come while it
// reads touch (see histWatch).
func (s *logStore) viewHistoryCounting(repGroup string, fn func(r *historyRead) error) error {
	if err := s.resolvePendingForCount(); err != nil {
		return err
	}

	return s.viewCounting(repGroup, fn)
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
