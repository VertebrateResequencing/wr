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
	"cmp"
	"container/heap"
	"maps"
	"slices"
)

const (
	// histCountResolveMin is the fewest pending keys the folder has yet to
	// resolve for which a count resolves them itself (see
	// logStore.resolvePendingForCount), rather than search the segments for
	// each of them as every count until the folder's next chunk would.
	histCountResolveMin = 1024
)

// histCurrent is the entry a count puts in for a key whose answer differs
// from what history has folded (see correctCounts), as an attribution, its
// class interned (see internedHistClass), or nil without classes, so that a
// count of a rep group with a backlog of a million keys holds as little as it
// can of each.
type histCurrent struct {
	key        logKey
	start, end histTime
	class      *histClass
}

// currentOf returns, as an attribution of c's key, the start and end times
// and class of the entry the key answers with, and false if it has none: of
// its overlay entry, as the entry holds them, so that it decodes no job,
// unless history holds a newer completion of it, which archivedJob would skip
// it for, else of its folded completion. Without classes it holds no times or
// class.
func currentOf(c *histCountKey, classes bool) (histCurrent, bool) {
	switch h := c.h; {
	case c.overtaken(), h == nil && !c.has:
		return histCurrent{}, false
	case !classes:
		return histCurrent{key: c.key}, true
	case h != nil:
		return histCurrent{key: c.key, start: h.start, end: histTimeOf(h.endTime), class: h.class}, true
	default:
		return histCurrent{key: c.key, start: c.start, end: c.end, class: c.class}, true
	}
}

// overtaken reports whether history holds a completion of c's key newer than
// its overlay entry, which archivedJob would skip the entry for.
func (c *histCountKey) overtaken() bool {
	return c.h != nil && c.has && c.seq > c.h.seq
}

// histCurrents is a heap of histCurrents, oldest-started first (see
// compareCurrents), so that a selection that needs few of them takes them in
// order without sorting all.
type histCurrents []histCurrent

func (h histCurrents) Len() int { return len(h) }

func (h histCurrents) Less(i, j int) bool { return compareCurrents(&h[i], &h[j]) < 0 }

func (h histCurrents) Swap(i, j int) { h[i], h[j] = h[j], h[i] }

// Push is never called: a selection makes its heap of currents whole.
func (h *histCurrents) Push(any) {}

func (h *histCurrents) Pop() any {
	last := (*h)[len(*h)-1]
	*h = (*h)[:len(*h)-1]

	return last
}

// classOf returns c's class, or the zero class if it has none.
func (c *histCurrent) classOf() histClass {
	if c.class == nil {
		return histClass{}
	}

	return *c.class
}

// attr returns c as a histAttr.
func (c *histCurrent) attr() histAttr {
	return histAttr{key: c.key, start: c.start, end: c.end, class: c.classOf()}
}

// compareCurrents orders a and b as compareHistAttrs does.
func compareCurrents(a, b *histCurrent) int {
	return cmp.Or(compareHistTimes(a.start, b.start), compareHistTimes(a.end, b.end), compareLogKeys(a.key, b.key))
}

// histAttrCursor walks one source of a selection's attributions: a sealed
// segment's, read once its bound, the earliest of the classes needed, comes
// up; one of the open segment's runs (see histAttrRuns); or the current
// facets of the keys whose answer differs from history's, as a heap (see
// histCurrents).
type histAttrCursor struct {
	seg     *histSegment
	dir     *histAttrDir
	bound   histAttr
	attrs   []histAttr
	i       int
	loaded  bool
	current bool

	// open is the open segment of a cursor of one of its runs, built, whose
	// class indexes are of classes, and whose next attribution is cur, as it
	// is of a cursor of currents.
	open     *histOpen
	built    []histBuiltAttr
	classes  []histClass
	currents histCurrents
	cur      histAttr
}

// head returns what the cursor orders by: its bound until loaded, then its
// next attribution.
func (c *histAttrCursor) head() *histAttr {
	switch {
	case !c.loaded:
		return &c.bound
	case c.open != nil || c.current:
		return &c.cur
	default:
		return &c.attrs[c.i]
	}
}

// next moves the cursor, loaded, past its next attribution, and reports
// whether it has another.
func (c *histAttrCursor) next() bool {
	switch {
	case c.open != nil:
		if c.i++; c.i < len(c.built) {
			c.cur = c.built[c.i].attr(c.classes)
			c.open.attrReads.Add(1)

			return true
		}

		return false
	case c.current:
		heap.Pop(&c.currents)

		if len(c.currents) == 0 {
			return false
		}

		c.cur = c.currents[0].attr()

		return true
	default:
		c.i++

		return c.i < len(c.attrs)
	}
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

// histSelection is selectOldest's merge of attributions: each class's group,
// how many more each group needs, the facets of the keys whose answer differs
// from history's folded (see classCounts), which it takes in place of their
// attributions, the keys it has taken, and those it returns.
type histSelection struct {
	r        *historyRead
	groups   map[histClass]string
	need     map[string]int
	current  []histCurrent
	taken    map[logKey]bool
	selected []archivedJobCandidate
}

// run merges, oldest-started first, the attributions of r's rep group in each
// of r's sealed segments whose earliest attribution of a class it needs could
// come first, reading a segment's attributions only once its turn comes, with
// the runs of those of its open segment (see histAttrRuns) and the current
// facets of the keys whose answer differs from history's, taking each that
// stands until each group has as many as it needs. So it reads, of the open
// segment, about as many attributions as it takes, however many the segment
// holds, and holds its lock only to take its runs and to check one that comes
// up.
//
// An attribution stands if its key is none of those, is not live now, its
// completion is its key's newest, and no modify has dropped its key's
// rglookups since it was made. Checking the second searches the segments
// newer than the one holding that completion, so one that does not stand
// costs that search: the attributions of a rep group's jobs run again, older
// than their reruns', are each passed over so.
func (s *histSelection) run() ([]archivedJobCandidate, error) {
	h := &histAttrHeap{cursors: s.sealedCursors()}

	if o := s.r.segs.open; o != nil {
		runs, classes := o.attrRuns(s.r.repGroup)
		o.attrReads.Add(int64(len(runs)))

		for _, run := range runs {
			h.cursors = append(h.cursors, &histAttrCursor{open: o, built: run, classes: classes, loaded: true,
				cur: run[0].attr(classes)})
		}
	}

	if len(s.current) > 0 {
		currents := histCurrents(s.current)
		heap.Init(&currents)
		h.cursors = append(h.cursors, &histAttrCursor{currents: currents, loaded: true, current: true,
			cur: currents[0].attr()})
	}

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

// step reads the attributions of the heap's first cursor if it has not, or
// else takes its next attribution if it stands and its group needs it, then
// moves the cursor on.
func (s *histSelection) step(h *histAttrHeap) error {
	callHook(&logHistSelectHook)

	c := h.cursors[0]

	more, err := s.loadOrOffer(c)
	if err != nil {
		return err
	}

	if more {
		heap.Fix(h, 0)
	} else {
		heap.Pop(h)
	}

	return nil
}

// loadOrOffer reads the attributions of c if it has not, or else offers its
// next and moves it on, reporting whether it has another.
func (s *histSelection) loadOrOffer(c *histAttrCursor) (bool, error) {
	if c.loaded {
		s.offer(c, c.head())

		return c.next(), nil
	}

	attrs, err := s.r.segs.attrList(c.seg, s.r.repGroup, c.dir)
	c.attrs, c.loaded = attrs, true

	return len(attrs) > 0, err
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
// run): of the open segment, as its builder says (see attrStands) too.
func (s *histSelection) stands(c *histAttrCursor, a *histAttr) bool {
	if s.r.isDeltaKey(a.key) || s.r.liveNow(a.key) || !s.standsInSegment(c, a) {
		return false
	}

	ref, ok := s.r.segs.lookup(a.key)

	return ok && ref.entry.seq == a.seq
}

// standsInSegment reports whether a, an attribution of cursor c's segment,
// stands as far as its segment and those after go: no modify of its key in
// them dropped it, and, of the open segment, no later completion of its key
// there outranks it (see histFooterBuilder.attrStands).
func (s *histSelection) standsInSegment(c *histAttrCursor, a *histAttr) bool {
	if c.open != nil {
		return c.open.attrStands(&c.built[c.i])
	}

	return !s.r.segs.droppedSince(a.key, c.seg.n)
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

// histKeyIdx is a key and an index that moves with it as keys sort.
type histKeyIdx struct {
	key logKey
	idx int
}

// sortByLogKeyWith sorts keys, which hold no key twice, moving each of idx
// with the key at its index.
func sortByLogKeyWith(keys []logKey, idx []int) {
	pairs := make([]histKeyIdx, len(keys))
	for i := range keys {
		pairs[i] = histKeyIdx{key: keys[i], idx: idx[i]}
	}

	sortByLogKey(pairs, func(p histKeyIdx) logKey { return p.key })

	for i, p := range pairs {
		keys[i], idx[i] = p.key, p.idx
	}
}

// delta reports whether c's key is one of r's delta keys (see isDeltaKey).
func (c *histCountKey) delta() bool {
	return c.h != nil || c.looked || c.unlooked
}

// countsCurrent reports whether a count puts in the entry c's key answers
// with: if it is a delta key, not live, and looked up under the count's rep
// group, by an unfolded rglookup or by a folded one (lookedUp) that no
// unfolded modify has dropped.
func (c *histCountKey) countsCurrent() bool {
	return c.delta() && !c.live && (c.looked || (c.lookedUp && !c.unlooked))
}

// totalled returns the total of counts, in the zero class.
func totalled(counts map[histClass]int64) map[histClass]int64 {
	var total int64
	for _, n := range counts {
		total += n
	}

	return map[histClass]int64{{}: total}
}

// takenOut reports whether a count takes out the class of c's key's folded
// completion: history counts it in the count's rep group, and it is live or
// a delta key, as one that is neither answers as history holds it.
func (c *histCountKey) takenOut() bool {
	return c.has && c.lookedUp && (c.live || c.delta())
}

// setFolded sets what c holds of what history holds folded of its key to f,
// of a count of repGroup.
func (c *histCountKey) setFolded(f *histFolded, repGroup string) {
	c.lookedUp, c.has, c.seq, c.start, c.end, c.class = slices.Contains(f.rgs, repGroup), f.has, 0, histTime{},
		histTime{}, nil

	if f.has {
		c.seq, c.start, c.end = f.seq, f.start, f.end
		c.class = internedHistClass(f.class)
	}
}

// classIf returns the class of c's folded completion, or, without classes,
// the zero class.
func (c *histCountKey) classIf(classes bool) histClass {
	if !classes || c.class == nil {
		return histClass{}
	}

	return *c.class
}

// isDeltaKey reports whether k is a key whose answer for r's rep group can
// differ from what r's segments have folded, other than for being live: one
// r's overlay copy holds an entry of, or looked up under r's rep group or
// dropped by a modify that history has yet to fold.
func (r *historyRead) isDeltaKey(k logKey) bool {
	if r.counting != nil {
		return r.counting.isDelta(k)
	}

	_, overlaid := r.overlay[k]
	_, looked := r.lookups[k]
	_, unlooked := r.unlooked[k]

	return overlaid || looked || unlooked
}

// histCountKey is what a count needs of a key it corrects for (see
// classCounts), as of the moment it read it (see logStore.countingKey): its
// overlay entry (h), whether it was live, looked up under the count's rep
// group by an unfolded rglookup (looked), or dropped by an unfolded modify
// (unlooked), and what history holds folded of it, if the store's histPending
// had resolved it, else once the count has searched the segments for it:
// whether history looks it up under the count's rep group (lookedUp), and its
// newest completion, if it has one: its seq, times and class, interned (see
// internedHistClass). It holds no more, as a count of a rep group with a
// backlog of a million keys holds one for each.
type histCountKey struct {
	key        logKey
	h          *logHistory
	seq        uint64
	start, end histTime
	class      *histClass

	has, lookedUp, resolved, live, looked, unlooked bool

	// gone is whether the key left the count's keys after the count read
	// it, before its view settled (see histGather.drop).
	gone bool
}

// classCounts returns how many of the archived jobs of r's rep group that
// are not live are of each class, as walking its keys (eachRepGroupKey) and
// reading each one's entry (archivedJob) would count them: the sum of r's
// segments' count deltas of the rep group, less what history has folded of
// the pending keys r's count view takes out in one go (adj; see
// histPending), corrected for each of the keys its count view holds: it takes
// out the class of its folded completion if history counts it in the rep
// group, and puts in that of the entry it answers with, if it has one and is
// not live. So it reads the segments for none of them but those the store had
// yet to resolve, which it searches the segments for once, together.
//
// It never mixes two states of one key: the view read each key's state and
// what history held folded of it in one hold of the store's lock and
// histPending's, and read again each key a commit touched before the view
// settled, and each that entered adj under the rep group, whether the view
// had read it yet or would read it from a map made again since the view
// began ranging over it (see histWatch), so the sums, which hold history as
// it was when the view settled, hold each key as the count read it, and adj
// holds none of them; and of a key the store had yet to resolve, it takes
// what history held when the view settled, not what a commit since changed
// (see searchUnresolved). The keys the view does not hold answer as history
// held them when it settled, as the sums less adj do. So each key answers as
// at one moment, but not each at the same one: a count during one write of
// many keys, such as a delete of several jobs, may answer for some of them as
// before the write and for others as after it, a value between the two. Its
// count's watch ends once it is done.
//
// With classes, it also returns, as attributions, each delta key's entry that
// it puts in, which a selection takes in place of its attributions in the
// segments; without, it counts every job in the zero class, so that a total
// reads no overlay entry's record.
func (r *historyRead) classCounts(facets *histFacetReader, classes bool) (map[histClass]int64, []histCurrent,
	error,
) {
	counts := r.foldedCounts()

	callHook(&logHistCountHook)

	if err := r.searchUnresolved(facets); err != nil {
		return nil, nil, err
	}

	current := r.correctCounts(classes, counts)

	if !classes {
		counts = totalled(counts)
	}

	return counts, current, nil
}

// correctCounts corrects counts for each of the keys r's count view holds
// (see correctCount), returning, with classes, those it puts in as
// attributions, which a selection takes in place of their attributions in the
// segments.
func (r *historyRead) correctCounts(classes bool, counts map[histClass]int64) []histCurrent {
	var current []histCurrent
	if classes {
		current = make([]histCurrent, 0, len(r.counting.keys))
	}

	for i := range r.counting.keys {
		if c := &r.counting.keys[i]; !c.gone {
			r.correctCount(c, classes, counts, &current)
		}
	}

	return current
}

// searchUnresolved sets what history held folded, when r's count view
// settled, of each of its keys that the store had yet to resolve, searching
// r's segments once for all of them and reading the facets of their
// completions. A commit since may have changed the open segment the search
// reads, so of a key such a commit touched, it takes what history held before
// the first of them, as the view's watch noted (see histWatch), which it reads
// once the search is done. It then resolves in the store's histPending each
// key it searched for that no commit has touched (see installSearched), so
// that the counts after it need not search for it again, and ends the watch.
func (r *historyRead) searchUnresolved(facets *histFacetReader) error {
	v := r.counting
	if v.w == nil {
		return nil
	}

	defer v.endWatch()

	if len(v.w.unresolved) == 0 {
		return nil
	}

	return r.searchAndInstall(facets)
}

// searchedFolded returns what history holds folded of a key a search found
// under rgs, with its newest completion at ref, if found.
func searchedFolded(facets *histFacetReader, ref histRef, found bool, rgs []string) (histFolded, error) {
	f := histFolded{rgs: rgs, has: found}

	facts, err := factsAt(facets, ref, found)
	if facts != nil {
		f.histEntryFacts = *facts
	}

	return f, err
}

// searchAndInstall is searchUnresolved of a count view with unresolved keys,
// whose watch has yet to end.
func (r *historyRead) searchAndInstall(facets *histFacetReader) error {
	v := r.counting
	keys, idx := v.unresolvedKeys()

	callHook(&logHistSearchHook)

	refs, found := r.segs.newestRefs(keys)
	rgs := r.segs.lookupRGsOf(keys, nil)
	rewound := v.rewound()
	folded, searched := make([]histFolded, len(keys)), make([]bool, len(keys))

	for j, i := range idx {
		f, touched := rewound[keys[j]]
		if searched[j] = !touched; searched[j] {
			var err error

			if f, err = searchedFolded(facets, refs[j], found[j], rgs[j]); err != nil {
				return err
			}
		}

		folded[j] = f
		v.keys[i].setFolded(&f, r.repGroup)
	}

	callHook(&logHistSearchedHook)

	v.p.installSearched(v.w, keys, folded, searched)

	return nil
}

// foldedCounts returns, by class, the sum of the segments' count deltas of
// r's rep group as history held them when r's count view settled, less adj,
// what history then held folded of the pending keys the view takes out in one
// go.
func (r *historyRead) foldedCounts() map[histClass]int64 {
	counts := maps.Clone(r.counting.sums)

	for cl, n := range r.counting.adj {
		counts[cl] -= n
	}

	return counts
}

// correctCount corrects counts for c: it takes out the class of c's key's
// folded completion if history counts it in r's rep group, unless it is not
// a delta key and not live, as such a key answers as history holds it; then,
// if it counts the entry the key answers with (see countsCurrent), puts in
// that entry's class, noting its facets in current. Without classes, it
// reads no class, counting in the zero class.
func (r *historyRead) correctCount(c *histCountKey, classes bool, counts map[histClass]int64,
	current *[]histCurrent,
) {
	if c.takenOut() {
		counts[c.classIf(classes)]--
	}

	if !c.countsCurrent() {
		return
	}

	a, ok := currentOf(c, classes)
	if !ok {
		return
	}

	if classes {
		*current = append(*current, a)
	}

	counts[a.classOf()]++
}

// liveNow reports whether k is live now.
func (r *historyRead) liveNow(k logKey) bool {
	r.s.mu.RLock()
	defer r.s.mu.RUnlock()

	_, live := r.s.state.live[k]

	return live
}
