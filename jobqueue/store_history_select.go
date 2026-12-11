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
)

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
// An attribution stands if its key is none of those, its completion is its
// key's newest, and no modify has dropped its key's rglookups since it was
// made. Checking the second searches the segments newer than the one holding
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
	if s.r.isDeltaKey(a.key) || (!c.open && s.r.segs.droppedSince(a.key, c.seg.n)) {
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
// for each class, with facets holding no times.
func (r *historyRead) selectOldest(query completeJobsQuery, counted map[string]int) ([]archivedJobCandidate, error) {
	facets := newHistFacetReader(r.segs)

	counts, current, err := r.stableCounts(facets, true)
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

// deltaKeys returns the keys whose answer for r's rep group can differ from
// what r's segments have folded: those r's overlay copy holds an entry of,
// those looked up under r's rep group or dropped by a modify that history has
// yet to fold, and those live with a history entry, whose entries queries
// skip.
func (r *historyRead) deltaKeys() map[logKey]struct{} {
	keys := make(map[logKey]struct{}, len(r.overlay)+len(r.lookups)+len(r.unlooked)+len(r.liveHist))

	for k := range r.overlay {
		keys[k] = struct{}{}
	}

	for k := range r.lookups {
		keys[k] = struct{}{}
	}

	for k := range r.unlooked {
		keys[k] = struct{}{}
	}

	for k := range r.liveHist {
		keys[k] = struct{}{}
	}

	return keys
}

// classCounts returns how many of the archived jobs of r's rep group that
// are not live are of each class, as walking its keys (eachRepGroupKey) and
// reading each one's entry (archivedJob) would count them: the sum of r's
// segments' count deltas of the rep group, corrected by each of deltaKeys,
// whose folded answer it takes out and whose current one it puts in. With
// classes, it also returns the facets of each of deltaKeys that it puts in,
// which a selection takes in place of their attributions; without, it counts
// every job in the zero class, so that a total reads no overlay entry's
// record.
func (r *historyRead) classCounts(facets *histFacetReader, classes bool) (map[histClass]int64,
	map[logKey]archivedJobFacets, error,
) {
	counts := make(map[histClass]int64)

	for cl, n := range r.segs.counts[r.repGroup] {
		counts[cl] += n
	}

	if o := r.segs.open; o != nil {
		o.addCounts(r.repGroup, counts)
	}

	current := make(map[logKey]archivedJobFacets)

	for k := range r.deltaKeys() {
		if err := r.correctCount(k, facets, classes, counts, current); err != nil {
			return nil, nil, err
		}
	}

	if !classes {
		var total int64
		for _, n := range counts {
			total += n
		}

		counts = map[histClass]int64{{}: total}
	}

	return counts, current, nil
}

// correctCount corrects counts for k, one of deltaKeys: it takes out the class
// of k's newest folded completion if r's segments count it in r's rep group,
// and puts in that of the entry r answers with for k, if r answers with one,
// noting the entry's facets in current. Without classes, it reads neither
// class, counting in the zero class.
func (r *historyRead) correctCount(k logKey, facets *histFacetReader, classes bool, counts map[histClass]int64,
	current map[logKey]archivedJobFacets,
) error {
	folded := r.segs.foldedLookedUpUnder(k, r.repGroup)

	if err := r.uncountFolded(k, folded, facets, classes, counts); err != nil || !r.looksUp(k, folded) {
		return err
	}

	f, ok, err := r.currentFacets(k, facets, classes)
	if err != nil || !ok {
		return err
	}

	var cl histClass

	if classes {
		cl = histClassOfFacets(&f)
		current[k] = f
	}

	counts[cl]++

	return nil
}

// uncountFolded takes k out of counts by the class of its newest folded
// completion, if folded, that r's segments count it in r's rep group.
func (r *historyRead) uncountFolded(k logKey, folded bool, facets *histFacetReader, classes bool,
	counts map[histClass]int64,
) error {
	if !folded {
		return nil
	}

	ref, ok := r.segs.lookup(k)
	if !ok {
		return nil
	}

	cl, err := r.classAt(ref, facets, classes)
	counts[cl]--

	return err
}

// looksUp reports whether k is a key eachRepGroupKey gives of r's rep group:
// looked up under it in the overlay, or, if folded, in r's segments and not
// dropped by a modify history has yet to fold.
func (r *historyRead) looksUp(k logKey, folded bool) bool {
	if _, looked := r.lookups[k]; looked {
		return true
	}

	_, unlooked := r.unlooked[k]

	return folded && !unlooked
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

// currentFacets returns the facets of the entry r answers with for k, as
// archivedJob would read it, and false if r skips k (see skips) or it has
// none: of its overlay copy's entry, decoding its job, else of its entry in
// r's segments. Without classes it decodes and reads nothing.
func (r *historyRead) currentFacets(k logKey, facets *histFacetReader, classes bool) (archivedJobFacets, bool,
	error,
) {
	if h, ok := r.overlay[k]; ok {
		return r.overlayFacets(k, h, classes)
	}

	ref, ok := r.segRef(k)
	if !ok || r.segSkips(k, ref) {
		return archivedJobFacets{}, false, nil
	}

	if !classes {
		return archivedJobFacets{}, true, nil
	}

	f, err := facets.facets(ref)

	return f, err == nil, err
}

// overlayFacets is currentFacets of k, whose entry in r's overlay copy is h.
func (r *historyRead) overlayFacets(k logKey, h *logHistory, classes bool) (archivedJobFacets, bool, error) {
	if r.overlaySkips(k, h) {
		return archivedJobFacets{}, false, nil
	}

	if !classes {
		return archivedJobFacets{}, true, nil
	}

	job, err := r.job(k)
	if err != nil || job == nil {
		return archivedJobFacets{}, false, err
	}

	return facetsOf(job), true, nil
}

// openCommitsNow returns how many commits r's open segment has had, 0 if it has
// none: a read of it, which takes its lock for each thing it reads, read one
// state of it if this is the same after as before.
func (r *historyRead) openCommitsNow() uint64 {
	if r.segs.open == nil {
		return 0
	}

	return r.segs.open.commits.Load()
}

// stableCounts is classCounts, taken again until no commit to r's open
// segment came while it was taken, so that its count deltas and the folded
// answers it corrects them for are of one state of it.
func (r *historyRead) stableCounts(facets *histFacetReader, classes bool) (map[histClass]int64,
	map[logKey]archivedJobFacets, error,
) {
	for {
		before := r.openCommitsNow()

		counts, current, err := r.classCounts(facets, classes)
		if err != nil || r.openCommitsNow() == before {
			return counts, current, err
		}
	}
}

// isDeltaKey reports whether k is one of r's deltaKeys.
func (r *historyRead) isDeltaKey(k logKey) bool {
	_, overlaid := r.overlay[k]
	_, looked := r.lookups[k]
	_, unlooked := r.unlooked[k]
	_, live := r.liveHist[k]

	return overlaid || looked || unlooked || live
}
