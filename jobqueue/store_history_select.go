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

// This file answers a limited status query of a rep group's archived jobs, and
// counts them for a status summary, from history's count deltas and
// attributions (see store_history_counts.go), in time independent of the rep
// group's history: it counts each class from the sum of the segments' count
// deltas, corrected for the few keys whose answer differs from what history
// has folded, and finds the oldest-started of each group it must return by
// merging, oldest-started first, the attributions of the segments that could
// hold them.

import (
	"container/heap"
	"errors"
	"slices"
)

// histCountTries is how many times viewHistoryCounting takes a count a commit
// to history overtook before it takes it holding foldMu.
const histCountTries = 3

// errHistCountMoved is the error of a count a commit to history overtook (see
// historyRead.classCounts).
var errHistCountMoved = errors.New("history changed during a count of a rep group")

// histAttrCursor walks one source of a selection's attributions: a sealed
// segment's, read once its bound, the earliest of the classes needed, comes
// up, or the open segment's, or the current facets of the keys whose answer
// differs from history's.
type histAttrCursor struct {
	seg     *histSegment
	dir     *histAttrDir
	bound   histAttr
	attrs   []histAttr
	i       int
	loaded  bool
	open    bool
	current bool
}

// head returns what the cursor orders by: its bound until loaded, then its
// next attribution.
func (c *histAttrCursor) head() *histAttr {
	if !c.loaded {
		return &c.bound
	}

	return &c.attrs[c.i]
}

// histAttrHeap is a heap of histAttrCursors, by their heads.
type histAttrHeap struct {
	cursors []*histAttrCursor
}

func (h *histAttrHeap) Len() int { return len(h.cursors) }

func (h *histAttrHeap) Less(i, j int) bool {
	return compareHistAttrs(h.cursors[i].head(), h.cursors[j].head()) < 0
}

func (h *histAttrHeap) Swap(i, j int) { h.cursors[i], h.cursors[j] = h.cursors[j], h.cursors[i] }

// Push is never called: run adds cursors before heap.Init.
func (h *histAttrHeap) Push(any) {}

func (h *histAttrHeap) Pop() any {
	last := h.cursors[len(h.cursors)-1]
	h.cursors = h.cursors[:len(h.cursors)-1]

	return last
}

// addLoaded adds c, whose attributions are all there are, unless it has none.
func (h *histAttrHeap) addLoaded(c *histAttrCursor) {
	if len(c.attrs) > 0 {
		c.loaded = true
		h.cursors = append(h.cursors, c)
	}
}

// histSelection is selectOldest's merge of attributions: each class's group,
// how many more each group needs, the facets of the keys whose answer differs
// from history's folded (see classCounts), which it takes in place of their
// attributions, the keys it has taken, and those it returns.
type histSelection struct {
	r        *historyRead
	groups   map[histClass]string
	need     map[string]int
	current  map[logKey]archivedJobFacets
	taken    map[logKey]bool
	selected []archivedJobCandidate
}

// run merges, oldest-started first, the attributions of r's rep group in each
// of r's sealed segments whose earliest attribution of a class it needs could
// come first, reading a segment's attributions only once its turn comes, with
// those of its open segment and the facets of the keys whose answer differs
// from history's, taking each that stands until each group has as many as it
// needs.
//
// An attribution stands if its key is none of those, is not live now, its
// completion is its key's newest, and no modify has dropped its key's
// rglookups since it was made. Checking the second searches the segments newer than the one holding
// that completion, so one that does not stand costs that search: the
// attributions of a rep group's jobs run again, older than their reruns',
// are each passed over so.
func (s *histSelection) run() ([]archivedJobCandidate, error) {
	h := &histAttrHeap{cursors: s.sealedCursors()}

	if o := s.r.segs.open; o != nil {
		h.addLoaded(&histAttrCursor{attrs: o.standingAttrs(s.r.repGroup), open: true})
	}

	h.addLoaded(&histAttrCursor{attrs: s.currentAttrs(), current: true})
	heap.Init(h)

	for h.Len() > 0 && len(s.need) > 0 {
		if err := s.step(h); err != nil {
			return nil, err
		}
	}

	return s.selected, nil
}

// sealedCursors returns an unloaded cursor of the attributions of the rep
// group of each of r's sealed segments that has any of a class s needs.
func (s *histSelection) sealedCursors() []*histAttrCursor {
	var cursors []*histAttrCursor

	for _, n := range s.r.segs.attrSegs[s.r.repGroup] {
		seg, ok := s.r.segs.segment(n)
		if !ok || seg.repeated {
			continue
		}

		if c := s.sealedCursor(seg); c != nil {
			cursors = append(cursors, c)
		}
	}

	return cursors
}

// sealedCursor returns an unloaded cursor of seg's attributions of the rep
// group, at the earliest bound of a class s needs, or nil if it has none.
func (s *histSelection) sealedCursor(seg *histSegment) *histAttrCursor {
	d := seg.attrs[s.r.repGroup]
	if d == nil {
		return nil
	}

	var c *histAttrCursor

	for _, b := range d.bounds {
		if _, wanted := s.needs(b.class); !wanted {
			continue
		}

		bound := histAttr{start: b.start, end: b.end}
		if c == nil || compareHistAttrs(&bound, &c.bound) < 0 {
			c = &histAttrCursor{seg: seg, dir: d, bound: bound}
		}
	}

	return c
}

// needs returns the group of class cl, and whether s still needs some of it.
func (s *histSelection) needs(cl histClass) (string, bool) {
	group, ok := s.groups[cl]
	if !ok {
		return "", false
	}

	_, wanted := s.need[group]

	return group, wanted
}

// currentAttrs returns the facets of current as attributions, sorted
// oldest-started first.
func (s *histSelection) currentAttrs() []histAttr {
	attrs := make([]histAttr, 0, len(s.current))

	for k, f := range s.current {
		attrs = append(attrs, histAttr{key: k, start: histTimeOf(f.StartTime), end: histTimeOf(f.EndTime),
			class: histClassOfFacets(&f)})
	}

	sortHistAttrs(attrs)

	return attrs
}

// step reads the attributions of the heap's first cursor if it has not, or
// else takes its next attribution if it stands and its group needs it, then
// moves the cursor on.
func (s *histSelection) step(h *histAttrHeap) error {
	c := h.cursors[0]

	if err := s.loadOrOffer(c); err != nil {
		return err
	}

	if c.i < len(c.attrs) {
		heap.Fix(h, 0)
	} else {
		heap.Pop(h)
	}

	return nil
}

// loadOrOffer reads the attributions of c if it has not, or else offers its
// next and moves it on.
func (s *histSelection) loadOrOffer(c *histAttrCursor) error {
	if c.loaded {
		s.offer(c, &c.attrs[c.i])
		c.i++

		return nil
	}

	attrs, err := s.r.segs.attrList(c.seg, s.r.repGroup, c.dir)
	c.attrs, c.loaded = attrs, true

	return err
}

// offer takes a, the next attribution of cursor c, if its group still needs
// one and it stands (see run).
func (s *histSelection) offer(c *histAttrCursor, a *histAttr) {
	group, wanted := s.needs(a.class)
	if !wanted || s.taken[a.key] || (!c.current && !s.stands(c, a)) {
		return
	}

	s.taken[a.key] = true
	s.selected = append(s.selected, archivedJobCandidate{key: a.key, group: group, start: a.start.time(),
		end: a.end.time()})

	if s.need[group]--; s.need[group] == 0 {
		delete(s.need, group)
	}
}

// stands reports whether a, an attribution of cursor c's segment, stands (see
// run).
func (s *histSelection) stands(c *histAttrCursor, a *histAttr) bool {
	if s.r.isDeltaKey(a.key) || (!c.open && s.r.segs.droppedSince(a.key, c.seg.n)) || s.r.liveNow(a.key) {
		return false
	}

	ref, ok := s.r.segs.lookup(a.key)

	return ok && ref.entry.seq == a.seq
}

// selectOldest counts, in counted, by the group query puts it in, each
// archived job of r's rep group that is not live and that query keeps (see
// classCounts), and returns, oldest-started first, the oldest-started of
// each group that query's limit lets it use: no more than the group holds.
// A query's group must depend on a job's class alone, as it is called once
// for each class, with facets holding no times. r must be a counting view
// (see viewHistoryCounting).
//
// Its counts are of one state of the store (see classCounts), but the
// attributions it then merges are read as the segments and the store are
// as each is read: a commit meanwhile can make an attribution stand that the
// counts left out, or stop one standing, so a group can return another of
// its oldest-started than the counts' state held, never more than counted.
func (r *historyRead) selectOldest(query completeJobsQuery, counted map[string]int) ([]archivedJobCandidate, error) {
	counts, current, err := r.classCounts(newHistFacetReader(r.segs), true)
	if err != nil {
		return nil, err
	}

	groups := countGroups(query, counts, counted)
	need := make(map[string]int)

	for group, n := range counted {
		if limit := min(query.limit(group), n); limit > 0 {
			need[group] = limit
		}
	}

	if len(need) == 0 {
		return nil, nil
	}

	sel := &histSelection{r: r, groups: groups, need: need, current: current, taken: make(map[logKey]bool)}

	return sel.run()
}

// countGroups adds to counted the counts of each class query keeps, by the
// group it puts the class in, returning each such class's group.
func countGroups(query completeJobsQuery, counts map[histClass]int64, counted map[string]int) map[histClass]string {
	groups := make(map[histClass]string)

	for cl, n := range counts {
		if n == 0 {
			continue
		}

		f := cl.facets(histTime{}, histTime{})
		if group, keep := query.group(&f); keep {
			groups[cl] = group
			counted[group] += int(n)
		}
	}

	return groups
}

// classOrZero returns cl with classes, else the zero class.
func classOrZero(cl histClass, classes bool) histClass {
	if !classes {
		return histClass{}
	}

	return cl
}

// totalled returns the total of counts, in the zero class.
func totalled(counts map[histClass]int64) map[histClass]int64 {
	var total int64
	for _, n := range counts {
		total += n
	}

	return map[histClass]int64{{}: total}
}

// deltaKeys returns the keys whose answer for r's rep group can differ from
// what r's segments have folded, other than for being live: those r's
// overlay copy holds an entry of, and those looked up under r's rep group or
// dropped by a modify that history has yet to fold.
func (r *historyRead) deltaKeys() map[logKey]struct{} {
	keys := make(map[logKey]struct{}, len(r.overlay)+len(r.lookups)+len(r.unlooked))

	for k := range r.overlay {
		keys[k] = struct{}{}
	}

	for k := range r.lookups {
		keys[k] = struct{}{}
	}

	for k := range r.unlooked {
		keys[k] = struct{}{}
	}

	return keys
}

// isDeltaKey reports whether k is one of r's deltaKeys.
func (r *historyRead) isDeltaKey(k logKey) bool {
	_, overlaid := r.overlay[k]
	_, looked := r.lookups[k]
	_, unlooked := r.unlooked[k]

	return overlaid || looked || unlooked
}

// classCounts returns how many of the archived jobs of r's rep group that
// are not live are of each class, as walking its keys (eachRepGroupKey) and
// reading each one's entry (archivedJob) would count them at r's copy: the
// sum of r's segments' count deltas of the rep group, less what history has
// folded of the live keys with a history entry r's count view holds
// resolved (see histLiveCounts), corrected for each of deltaKeys and the
// keys it holds unresolved, whose folded answer it takes out and, for a
// delta key not live, whose current one it puts in. So it searches the
// segments for those keys alone: about a fold's worth, as the folder folds
// every second, and resolves those unresolved each time.
//
// With classes, it also returns the facets of each of deltaKeys that it puts
// in, which a selection takes in place of their attributions; without, it
// counts every job in the zero class, so that a total reads no overlay
// entry's record. It returns errHistCountMoved if a commit to history came
// since r's copy, as its counts would then mix two states of history.
func (r *historyRead) classCounts(facets *histFacetReader, classes bool) (map[histClass]int64,
	map[logKey]archivedJobFacets, error,
) {
	counts := r.foldedCounts()

	callHook(&logHistCountHook)

	current, err := r.correctCounts(facets, classes, counts)
	if err != nil {
		return nil, nil, err
	}

	if r.s.state.liveCounts.ver.Load() != r.counting.ver {
		return nil, nil, errHistCountMoved
	}

	if !classes {
		counts = totalled(counts)
	}

	return counts, current, nil
}

// histCountKey is a key classCounts corrects for: where r's segments hold its
// newest completion (ref), if they hold one (found), and whether its
// rglookups there under r's rep group stand (lookedUp).
type histCountKey struct {
	key      logKey
	ref      histRef
	found    bool
	lookedUp bool
}

// correctCounts corrects counts for each of countKeys (see correctCount),
// searching r's segments once for all of them, and returns the facets of
// those it puts in.
func (r *historyRead) correctCounts(facets *histFacetReader, classes bool,
	counts map[histClass]int64,
) (map[logKey]archivedJobFacets, error) {
	keys := r.countKeys()
	refs, found := r.segs.newestRefs(keys)
	rgs := r.segs.lookupRGsOf(keys, r.wantRGs(keys, found))
	current := make(map[logKey]archivedJobFacets)

	for i, k := range keys {
		c := histCountKey{key: k, ref: refs[i], found: found[i], lookedUp: slices.Contains(rgs[i], r.repGroup)}
		if err := r.correctCount(&c, facets, classes, counts, current); err != nil {
			return nil, err
		}
	}

	return current, nil
}

// foldedCounts returns, by class, the sum of r's segments' count deltas of
// r's rep group, less what history has folded of the live keys with a
// history entry r's count view holds resolved.
func (r *historyRead) foldedCounts() map[histClass]int64 {
	counts := make(map[histClass]int64)

	for cl, n := range r.segs.counts[r.repGroup] {
		counts[cl] += n
	}

	if o := r.segs.open; o != nil {
		o.addCounts(r.repGroup, counts)
	}

	for cl, n := range r.counting.adj {
		counts[cl] -= n
	}

	return counts
}

// countKeys returns, sorted, the keys classCounts corrects for: deltaKeys and
// the live keys with a history entry r's count view holds unresolved.
func (r *historyRead) countKeys() []logKey {
	keys := r.deltaKeys()
	for _, k := range r.counting.unresolved {
		keys[k] = struct{}{}
	}

	return keysOfSet(keys)
}

// wantRGs returns, for each of keys, of which found says whether r's
// segments hold a completion of each, whether classCounts needs its rep
// groups: those of a key with a completion, which history counts it in, and
// of one r's overlay copy holds an entry of, which it counts in.
func (r *historyRead) wantRGs(keys []logKey, found []bool) []bool {
	want := make([]bool, len(keys))

	for i, k := range keys {
		_, overlaid := r.overlay[k]
		want[i] = found[i] || overlaid
	}

	return want
}

// correctCount corrects counts for c: it puts back what history has folded of
// c's key if r's count view holds it resolved, as foldedCounts took that
// out; takes out the class of its newest folded completion if r's segments
// count it in r's rep group; and, if it is one of deltaKeys and was not live
// at r's copy, puts in that of the entry r answers with for it, if r answers
// with one, noting the entry's facets in current. Without classes, it reads
// no class, counting in the zero class.
func (r *historyRead) correctCount(c *histCountKey, facets *histFacetReader, classes bool,
	counts map[histClass]int64, current map[logKey]archivedJobFacets,
) error {
	r.putBackResolved(c.key, classes, counts)

	if err := r.uncountFolded(c, facets, classes, counts); err != nil {
		return err
	}

	if !r.isDeltaKey(c.key) || r.counting.live[c.key] || !r.looksUp(c.key, c.lookedUp) {
		return nil
	}

	return r.countCurrent(c, facets, classes, counts, current)
}

// putBackResolved puts back in counts what history has folded of k, if r's
// count view holds it resolved, as foldedCounts took that out.
func (r *historyRead) putBackResolved(k logKey, classes bool, counts map[histClass]int64) {
	f, ok := r.counting.folded[k]
	if !ok {
		return
	}

	if cl, in := f.countsIn(r.repGroup); in {
		counts[classOrZero(cl, classes)]++
	}
}

// uncountFolded takes c's key out of counts by the class of its newest
// folded completion, if r's segments count it in r's rep group.
func (r *historyRead) uncountFolded(c *histCountKey, facets *histFacetReader, classes bool,
	counts map[histClass]int64,
) error {
	if !c.found || !c.lookedUp {
		return nil
	}

	cl, err := r.classAt(c.ref, facets, classes)
	counts[cl]--

	return err
}

// countCurrent puts in counts the class of the entry r answers with for c's
// key, if r answers with one, noting its facets in current.
func (r *historyRead) countCurrent(c *histCountKey, facets *histFacetReader, classes bool,
	counts map[histClass]int64, current map[logKey]archivedJobFacets,
) error {
	f, ok, err := r.currentFacets(c, facets, classes)
	if err != nil || !ok {
		return err
	}

	var cl histClass

	if classes {
		cl = histClassOfFacets(&f)
		current[c.key] = f
	}

	counts[cl]++

	return nil
}

// looksUp reports whether k is a key eachRepGroupKey gives of r's rep group:
// looked up under it in the overlay, or, if lookedUp, by rglookups in r's
// segments, and not dropped by a modify history has yet to fold.
func (r *historyRead) looksUp(k logKey, lookedUp bool) bool {
	if _, looked := r.lookups[k]; looked {
		return true
	}

	_, unlooked := r.unlooked[k]

	return lookedUp && !unlooked
}

// classAt returns the class of the history entry ref names, read from its
// facets (see histFacetReader), or the zero class without classes.
func (r *historyRead) classAt(ref histRef, facets *histFacetReader, classes bool) (histClass, error) {
	if !classes {
		return histClass{}, nil
	}

	f, err := facets.facets(ref)

	return histClassOfFacets(&f), err
}

// currentFacets returns the facets of the entry r answers with for c's key,
// as archivedJob would read it at r's copy, and false if it has none or r's
// segments hold a newer completion than its overlay copy's entry: of that
// entry, decoding its job, else of its newest entry in r's segments. Without
// classes it decodes and reads nothing.
func (r *historyRead) currentFacets(c *histCountKey, facets *histFacetReader, classes bool) (archivedJobFacets,
	bool, error,
) {
	if h, ok := r.overlay[c.key]; ok {
		return r.overlayFacets(c, h, classes)
	}

	if !c.found {
		return archivedJobFacets{}, false, nil
	}

	if !classes {
		return archivedJobFacets{}, true, nil
	}

	f, err := facets.facets(c.ref)

	return f, err == nil, err
}

// overlayFacets is currentFacets of c, whose key's entry in r's overlay copy
// is h.
func (r *historyRead) overlayFacets(c *histCountKey, h *logHistory, classes bool) (archivedJobFacets, bool, error) {
	if c.found && c.ref.entry.seq > h.seq {
		return archivedJobFacets{}, false, nil
	}

	if !classes {
		return archivedJobFacets{}, true, nil
	}

	job, err := r.job(c.key)
	if err != nil || job == nil {
		return archivedJobFacets{}, false, err
	}

	return facetsOf(job), true, nil
}

// liveNow reports whether k is live now.
func (r *historyRead) liveNow(k logKey) bool {
	r.s.mu.RLock()
	defer r.s.mu.RUnlock()

	_, live := r.s.state.live[k]

	return live
}
