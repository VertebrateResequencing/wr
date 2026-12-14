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

// This file is what history keeps of each rep group's completed jobs so that
// a limited status query of a rep group counts them, and finds the
// oldest-started of each of its groups, without visiting each (the 2g.3 gate
// failure of 2026-12-11): a key belongs to a rep group while an rglookup of it
// under the rep group stands (no modify has dropped it since), and is counted
// there by the class (see histClass) of its newest completion. Before this,
// each such query walked every key of its rep group, and found each key's
// newest completion by searching every segment newer than the one holding the
// key, so its cost grew with its rep group's history times the number of
// segments.
//
// Each commit to a segment (see histSegmentWriter.commit) derives, from the
// rglookups, modifies and completions it adds and the history before them,
// what they change: for each rep group and class, how many more or fewer of
// its keys there are (count deltas), and an attribution of each key's newest
// completion to each rep group the key newly counts in, holding the
// completion's start and end times, seq and class. Its fold frame holds them,
// so recovery reads them rather than deriving them again, and a sealed
// segment's footer holds their sum and its attributions, a frame for each rep
// group, sorted oldest-started first. The store sums every segment's count
// deltas in memory, so a query counts a rep group in time independent of its
// history, correcting the sum only for the keys whose answer differs from
// what history has folded (see historyRead.classCounts). It finds the
// oldest-started of a group by merging, oldest-started first, the attributions
// of the segments whose earliest attribution of the group's classes could
// come first, checking each it takes against the newest completion of its key,
// which an attribution of a later completion outranks (see
// historyRead.selectOldest).
//
// To know which rep groups a key is in when one of its records is committed,
// each sealed segment's footer also holds its rglookups by key (lookupKeys),
// which the store holds in memory, as it does each segment's key index. Each
// commit also notes what history then holds folded of each key it touches,
// which keeps what the store holds of its live keys with a history entry up
// to date (see store_history_live.go). How all of this is encoded in fold
// frames and footers is in store_history_counts_encoding.go.

import (
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unsafe"
)

// unfound returns those of pending, in its place, that found says are not
// found.
func unfound(pending []int, found []bool) []int {
	return slices.DeleteFunc(pending, func(i int) bool { return found[i] })
}

// facets returns the archivedJobFacets of a completion of cl started at start
// and ended at end.
func (cl histClass) facets(start, end histTime) archivedJobFacets {
	return archivedJobFacets{StartTime: start.time(), EndTime: end.time(), State: cl.state, Exitcode: cl.exitcode,
		FailReason: cl.failReason, Lost: cl.lost}
}

// histAttrList is a rep group's attributions, sorted oldest-started first.
type histAttrList struct {
	name  string
	attrs []histAttr
}

// attrList returns the attributions of repGroup in sealed segment seg, whose
// directory entry is d, through x's footer cache.
func (x *histIndex) attrList(seg *histSegment, repGroup string, d *histAttrDir) ([]histAttr, error) {
	key := histSectionKey{n: seg.n, section: histSectionAttrs, name: d.name}

	footer, err := x.footers.get(key, func() (*histFooter, int64, error) {
		rec, err := readHistSection(x.dir, seg.n, d.off)
		if err != nil {
			return nil, 0, err
		}

		attrs, err := parseHistAttrs(rec)
		if err != nil {
			return nil, 0, fmt.Errorf("%w: history segment %08x: the attributions of rep group %q: %w", errStoreCorrupt,
				seg.n, repGroup, err)
		}

		only := &histFooter{attrLists: []histAttrList{{name: d.name, attrs: attrs}}}

		return only, only.memSize(len(d.name)), nil
	})
	if err != nil {
		return nil, err
	}

	return footer.attrLists[0].attrs, nil
}

// standingAttrs returns the builder's attributions of repGroup that stand
// (see attrStands), sorted oldest-started first.
func (b *histFooterBuilder) standingAttrs(repGroup string) []histAttr {
	built := b.attrs[repGroup]
	if built == nil {
		return nil
	}

	var attrs []histAttr

	for i := range *built {
		a := &(*built)[i]
		if b.attrStands(a) {
			attrs = append(attrs, histAttr{key: a.key, seq: a.seq, start: a.start, end: a.end, class: b.classes[a.class]})
		}
	}

	sortHistAttrs(attrs)

	return attrs
}

// sortHistAttrs sorts attrs oldest-started first (see compareHistAttrs).
func sortHistAttrs(attrs []histAttr) {
	slices.SortFunc(attrs, func(a, b histAttr) int { return compareHistAttrs(&a, &b) })
}

// histRGAttr is an attribution a commit makes, to repGroup. ev is the highest
// seq of the commit's records of its key: a modify of the key of a higher seq
// in the same segment drops it (see histBuiltAttr).
type histRGAttr struct {
	repGroup string
	histAttr
	ev uint64
}

// deriveKey is derive of key k, of which d holds t, whose newest completion
// before d is before (nil for none) and rep groups before d are rgs.
func (d *histFoldDelta) deriveKey(k logKey, t *histTouch, before *histEntryFacts, rgs []string,
	counts map[histRGClass]int64,
) {
	after, dropped := lookedUpAfter(rgs, t.lookups)
	now, fresh := t.newest(before)

	countIn(counts, rgs, before, -1)
	countIn(counts, after, now, 1)

	d.rgMask |= histRGMask(rgs) | histRGMask(after)

	if now == nil {
		d.folded = append(d.folded, histKeyFolded{key: k, histFolded: histFolded{rgs: after}})

		return
	}

	d.folded = append(d.folded, histKeyFolded{key: k, histFolded: histFolded{rgs: after, class: now.class, has: true}})

	if fresh || dropped {
		rgs = nil
	}

	for _, rg := range after {
		if !slices.Contains(rgs, rg) {
			d.attrs = append(d.attrs, histRGAttr{repGroup: rg, histAttr: histAttr{key: k, seq: now.seq,
				start: now.start, end: now.end, class: now.class}, ev: t.last})
		}
	}
}

// lookedUpAfter returns the rep groups a key looked up under rgs is looked up
// under once lookups, its rglookups and modifies in log order, apply, and
// whether a modify among them dropped its rglookups.
func lookedUpAfter(rgs []string, lookups []historyLookup) ([]string, bool) {
	after := slices.Clone(rgs)
	dropped := false

	for _, l := range lookups {
		switch {
		case l.dropped:
			after, dropped = after[:0], true
		case !slices.Contains(after, l.repGroup):
			after = append(after, l.repGroup)
		}
	}

	return after, dropped
}

// countIn adds delta to counts of each of rgs by the class of facts, unless
// facts is nil.
func countIn(counts map[histRGClass]int64, rgs []string, facts *histEntryFacts, delta int64) {
	if facts == nil {
		return
	}

	for _, rg := range rgs {
		counts[histRGClass{repGroup: rg, class: facts.class}] += delta
	}
}

// countsMemSize returns about how many bytes of memory f's count deltas,
// rglookups by key and attributions hold.
func (f *histFooter) countsMemSize() int {
	size := len(f.lookupKeys)*int(unsafe.Sizeof(histLookupKey{})) +
		len(f.counts)*int(unsafe.Sizeof(histCountDelta{})) + len(f.attrDir)*int(unsafe.Sizeof(histAttrDir{}))

	for _, d := range f.attrDir {
		size += len(d.bounds) * int(unsafe.Sizeof(histAttrBound{}))
	}

	for _, l := range f.attrLists {
		size += len(l.attrs) * int(unsafe.Sizeof(histAttr{}))
	}

	return size
}

// standingAttrs returns o's attributions of repGroup that stand (see
// histFooterBuilder.attrStands), sorted oldest-started first.
func (o *histOpen) standingAttrs(repGroup string) []histAttr {
	o.mu.RLock()
	defer o.mu.RUnlock()

	return o.foot.standingAttrs(repGroup)
}

// histRGClass names a rep group's count of a class.
type histRGClass struct {
	repGroup string
	class    histClass
}

// derive sets d's count deltas and attributions: what d's rglookups, modifies
// and completions change of each rep group's keys' classes, against x, the
// index of the history before them, whose open segment, if any, is the one d
// is committed to. A key's rep groups before d are those x's standing
// rglookups of it are under, and after d those once d's rglookups and
// modifies of it apply, in log order; its class before d is that of its
// newest completion in x, and after d that of its completion of the highest
// seq in d, if that is higher. Each key is taken out of the counts of its
// rep groups before and put in those of its rep groups after, by its class
// then, and attributed to each rep group it newly counts in: every rep group
// after, if d completes it again or a modify in d dropped its rglookups, as
// either outranks its earlier attributions. It notes in d.folded what
// history holds folded of each key once d is committed; of a key with no
// completion, before d or in it, it searches no rep groups, as history counts
// it in none, so notes only those of d's rglookups. It notes in d.rgMask the
// rep groups of each key before and after d, so that a count of any other
// rep group need not be taken again for d (see histLiveCounts). Those of a
// key it searches no rep groups of need not be noted: no count counts the
// key by them, and a count reads them only to count a completion of the key
// its overlay copy holds, which, folded after d, is newer than d's records,
// so that the copy holds what d's modifies of the key drop too (see
// historyRead.looksUp), as the store applies records in log order.
func (d *histFoldDelta) derive(x *histIndex) error {
	d.counts, d.attrs, d.folded, d.rgMask = nil, nil, nil, 0

	touched := d.touched()
	if len(touched) == 0 {
		return nil
	}

	keys := slices.SortedFunc(maps.Keys(touched), compareLogKeys)
	refs, found := x.newestRefs(keys)
	rgs := x.lookupRGsOf(keys, wantedRGs(keys, found, touched))
	facets := newHistFacetReader(x)
	counts := make(map[histRGClass]int64)

	for i, k := range keys {
		before, err := factsAt(facets, refs[i], found[i])
		if err != nil {
			return err
		}

		d.deriveKey(k, touched[k], before, rgs[i], counts)
	}

	d.counts = sortedCountDeltas(counts)

	return nil
}

// wantedRGs returns, for each of keys, of which found says whether each has a
// completion before a commit and touched what the commit holds of each,
// whether its rep groups are wanted: a key with no completion before the
// commit or in it is in no count, before or after, and as a key's rglookups
// usually come long before its completion, most of a fold's are of such keys.
func wantedRGs(keys []logKey, found []bool, touched map[logKey]*histTouch) []bool {
	want := make([]bool, len(keys))
	for i, k := range keys {
		want[i] = found[i] || touched[k].best != nil
	}

	return want
}

// factsAt returns the facts of the completion ref names, read with facets, if
// found, else nil.
func factsAt(facets *histFacetReader, ref histRef, found bool) (*histEntryFacts, error) {
	if !found {
		return nil, nil //nolint:nilnil // no completion is not an error
	}

	f, err := facets.facets(ref)
	if err != nil {
		return nil, err
	}

	return &histEntryFacts{seq: ref.entry.seq, start: histTimeOf(f.StartTime), end: histTimeOf(f.EndTime),
		class: histClassOfFacets(&f)}, nil
}

// histClassOfFacets returns the class of a completion of facets f.
func histClassOfFacets(f *archivedJobFacets) histClass {
	return histClass{state: f.State, exitcode: f.Exitcode, failReason: f.FailReason, lost: f.Lost}
}

// sortedCountDeltas returns counts but their zeros as count deltas, sorted.
func sortedCountDeltas(counts map[histRGClass]int64) []histCountDelta {
	var deltas []histCountDelta

	for rc, delta := range counts {
		if delta != 0 {
			deltas = append(deltas, histCountDelta{repGroup: rc.repGroup, class: rc.class, delta: delta})
		}
	}

	slices.SortFunc(deltas, compareHistCountDeltas)

	return deltas
}

// histEntryFacts is what a commit's derivation reads of a key's newest
// completion: its seq, start and end times and class.
type histEntryFacts struct {
	seq        uint64
	start, end histTime
	class      histClass
}

// histTouch is what a commit holds of one key: its rglookups and modifies, in
// log order, its completion of the highest seq, and the highest seq of any of
// them.
type histTouch struct {
	lookups []historyLookup
	best    *histFoldJob
	last    uint64
}

// newest returns the facts of the newest completion of t's key once t
// applies, its completion of the highest seq if higher than before's, and
// whether it is that.
func (t *histTouch) newest(before *histEntryFacts) (*histEntryFacts, bool) {
	if c := t.best; c != nil && (before == nil || c.seq > before.seq) {
		return &histEntryFacts{seq: c.seq, start: c.startT, end: c.endT, class: c.class}, true
	}

	return before, false
}

// touched returns what d holds of each key it has a record of.
func (d *histFoldDelta) touched() map[logKey]*histTouch {
	touched := make(map[logKey]*histTouch)

	touch := func(k logKey, seq uint64) *histTouch {
		t := touched[k]
		if t == nil {
			t = &histTouch{}
			touched[k] = t
		}

		t.last = max(t.last, seq)

		return t
	}

	for _, l := range d.lookups {
		t := touch(l.key, l.seq)
		t.lookups = append(t.lookups, l)
	}

	for i := range d.complete {
		c := &d.complete[i]
		if t := touch(c.key, c.seq); t.best == nil || c.seq > t.best.seq {
			t.best = c
		}
	}

	return touched
}

// addCounts adds counts to x's sums of its segments' count deltas, replacing
// rather than changing each rep group's sums it changes, which an index x was
// copied from may share.
func (x *histIndex) addCounts(counts []histCountDelta) {
	for _, c := range counts {
		sums := maps.Clone(x.counts[c.repGroup])
		if sums == nil {
			sums = make(map[histClass]int64)
		}

		cl := c.class.owned()
		sums[cl] += c.delta

		if sums[cl] == 0 {
			delete(sums, cl)
		}

		x.counts[strings.Clone(c.repGroup)] = sums
	}
}

// countSections returns the footer's count deltas, sorted, and attribution
// lists, with the directory of their frames but for their offsets.
func (b *histFooterBuilder) countSections() ([]histCountDelta, []histAttrList, []histAttrDir) {
	var counts []histCountDelta

	for rg, byClass := range b.rgCounts {
		for cl, delta := range byClass {
			if delta != 0 {
				counts = append(counts, histCountDelta{repGroup: rg, class: b.classes[cl], delta: delta})
			}
		}
	}

	slices.SortFunc(counts, compareHistCountDeltas)

	var (
		lists []histAttrList
		dir   []histAttrDir
	)

	for _, rg := range slices.Sorted(maps.Keys(b.attrs)) {
		if attrs := b.standingAttrs(rg); len(attrs) > 0 {
			lists = append(lists, histAttrList{name: rg, attrs: attrs})
			dir = append(dir, histAttrDir{name: rg, bounds: histAttrBounds(attrs)})
		}
	}

	return counts, lists, dir
}

// lookupRGs calls fn with each rep group an rglookup of k in the builder that
// no modify has dropped since is under, once each.
func (b *histFooterBuilder) lookupRGs(k logKey, fn func(rg string)) {
	for rg, keys := range b.lookups {
		if _, ok := keys[k]; ok {
			fn(rg)
		}
	}

	if _, dropped := b.frozenDropped[k]; dropped {
		return
	}

	i, _ := slices.BinarySearchFunc(b.frozenInv, histLookupKey{key: k}, compareHistLookupKeys)

	for ; i < len(b.frozenInv) && b.frozenInv[i].key == k; i++ {
		rg := b.frozenInvNames[b.frozenInv[i].rg]
		if _, recent := b.lookups[rg][k]; !recent {
			fn(rg)
		}
	}
}

// histLookupKeysOf returns lookups, sorted rep group postings, by key, each
// naming its rep group by its index in the names it returns, which are
// lookups' rep groups sorted. They are sorted by key (see sortByLogKey), but
// a key's in no order: sortedLookupKeys orders those.
func histLookupKeysOf(lookups map[string][]logKey) ([]histLookupKey, []string) {
	names := slices.Sorted(maps.Keys(lookups))
	n := 0

	for _, keys := range lookups {
		n += len(keys)
	}

	keys := make([]histLookupKey, 0, n)

	for i, name := range names {
		for _, k := range lookups[name] {
			keys = append(keys, histLookupKey{key: k, rg: uint32(i)})
		}
	}

	sortByLogKey(keys, func(l histLookupKey) logKey { return l.key })

	return keys, names
}

// sortedLookupKeys returns keys, sorted by key, sorted by key then rep group,
// in place, sorting only each key's few.
func sortedLookupKeys(keys []histLookupKey) []histLookupKey {
	for i := 0; i < len(keys); {
		j := i + 1
		for j < len(keys) && keys[j].key == keys[i].key {
			j++
		}

		slices.SortFunc(keys[i:j], compareHistLookupKeys)
		i = j
	}

	return keys
}

// logKeyHalves is a key as its two halves, big-endian, which order keys as
// compareLogKeys does.
type logKeyHalves struct{ hi, lo uint64 }

// halvesOf returns k's logKeyHalves.
func halvesOf(k *logKey) logKeyHalves {
	return logKeyHalves{hi: binary.BigEndian.Uint64(k[:8]), lo: binary.BigEndian.Uint64(k[8:])}
}

// below reports whether k is below h.
func (h logKeyHalves) below(k *logKey) bool {
	if hi := binary.BigEndian.Uint64(k[:8]); hi != h.hi {
		return hi < h.hi
	}

	return binary.BigEndian.Uint64(k[8:]) < h.lo
}

// gallop returns the index of the first of n items at or after index from
// whose key, as keyAt gives it, is not below h, all those before from being
// below it. It probes in doubling steps from there, so that a run of
// ascending keys searched for in turn costs about the log of the gaps between
// them, not of n. It is for a commit's derivation, which searches every segment for each
// key it touches (see histFoldDelta.derive).
func (h logKeyHalves) gallop(n, from int, keyAt func(i int) *logKey) int {
	hi, step := from, 1

	for hi < n && h.below(keyAt(hi)) {
		from = hi + 1
		hi += step
		step *= 2
	}

	hi = min(hi, n)

	for from < hi {
		mid := int(uint(from+hi) >> 1)

		if h.below(keyAt(mid)) {
			from = mid + 1
		} else {
			hi = mid
		}
	}

	return from
}

// newestRefs returns where the history entry of each of keys, which are
// sorted, is in x's segments, from the newest holding it, the open one first,
// and whether it has one, counting each search of a segment for a key in
// x.keySearches. It walks whichever is shorter of a sealed segment's keys and
// those still to find (see refsOf and segRefsOf), so that a search for many
// more keys than a segment holds, as of the overlay's keys after a reopen with
// a backlog, costs about that segment's keys, not the keys searched for.
func (x *histIndex) newestRefs(keys []logKey) ([]histRef, []bool) {
	refs, found := make([]histRef, len(keys)), make([]bool, len(keys))
	pending := x.openRefs(keys, refs, found)

	if x.open != nil {
		x.keySearches.Add(int64(len(keys)))
	}

	left, stale := len(pending), false

	for _, seg := range slices.Backward(x.segs) {
		x.keySearches.Add(int64(left))

		if len(seg.keys) < left {
			n := seg.segRefsOf(keys, pending, refs, found)
			left -= n
			stale = stale || n > 0

			continue
		}

		if stale {
			pending, stale = unfound(pending, found), false
		}

		pending = seg.refsOf(keys, pending, refs, found)
		left = len(pending)
	}

	return refs, found
}

// segRefsOf is refsOf walking seg's keys instead, searching pending, of which
// those found are ignored, for each, and returns how many it found, leaving
// pending as it was.
func (seg *histSegment) segRefsOf(keys []logKey, pending []int, refs []histRef, found []bool) int {
	at, n := 0, 0
	keyAt := func(j int) *logKey { return &keys[pending[j]] }

	for _, e := range seg.keys {
		at = halvesOf(&e.key).gallop(len(pending), at, keyAt)
		if at == len(pending) {
			break
		}

		if i := pending[at]; !found[i] && keys[i] == e.key {
			refs[i], found[i] = histRef{seg: seg, entry: e}, true
			n++
		}
	}

	return n
}

// openRefs sets refs and found of each of keys x's open segment holds an
// entry of, returning the indexes of the others.
func (x *histIndex) openRefs(keys []logKey, refs []histRef, found []bool) []int {
	pending := make([]int, 0, len(keys))

	for i, k := range keys {
		if x.open == nil {
			pending = append(pending, i)

			continue
		}

		if entry, ok := x.open.entry(k); ok {
			refs[i], found[i] = histRef{seg: x.open.seg, entry: entry}, true
		} else {
			pending = append(pending, i)
		}
	}

	return pending
}

// refsOf sets refs and found of each of keys, sorted, that pending indexes and
// seg holds an entry of, returning the indexes of the others, in pending's
// place.
func (seg *histSegment) refsOf(keys []logKey, pending []int, refs []histRef, found []bool) []int {
	at, left := 0, pending[:0]
	keyAt := func(i int) *logKey { return &seg.keys[i].key }

	for _, i := range pending {
		at = halvesOf(&keys[i]).gallop(len(seg.keys), at, keyAt)
		if at < len(seg.keys) && seg.keys[at].key == keys[i] {
			refs[i], found[i] = histRef{seg: seg, entry: seg.keys[at]}, true
		} else {
			left = append(left, i)
		}
	}

	return left
}

// lookupRGsOf returns the rep groups each of keys, which are sorted, is
// looked up under in x's segments, sealed or open, by rglookups no modify has
// dropped since, but none for a key want says it does not want. Of each
// sealed segment it walks whichever is shorter of its rglookups by key and the
// keys wanted, as newestRefs does.
func (x *histIndex) lookupRGsOf(keys []logKey, want []bool) [][]string {
	rgs := make([][]string, len(keys))

	if x.open != nil {
		x.open.lookupRGsOf(keys, want, rgs)
	}

	wanted := 0

	for _, w := range want {
		if w {
			wanted++
		}
	}

	for _, seg := range x.segs {
		if len(seg.lookupKeys) < wanted {
			x.addSegRGs(seg, keys, want, rgs)
		} else {
			x.addKeysRGs(seg, keys, want, rgs)
		}
	}

	return rgs
}

// addKeysRGs is addSealedRGs of each of keys, sorted, that want says is
// wanted, adding to rgs at the same index.
func (x *histIndex) addKeysRGs(seg *histSegment, keys []logKey, want []bool, rgs [][]string) {
	at := 0

	for i := range keys {
		if want[i] {
			at = x.addSealedRGs(seg, keys[i], at, &rgs[i])
		}
	}
}

// addSegRGs is addSealedRGs of each of keys, sorted, that want says is wanted,
// walking seg's rglookups by key, searching keys for each, adding to rgs at
// the same index.
func (x *histIndex) addSegRGs(seg *histSegment, keys []logKey, want []bool, rgs [][]string) {
	at := 0
	keyAt := func(i int) *logKey { return &keys[i] }

	for j := range seg.lookupKeys {
		k := &seg.lookupKeys[j].key

		at = halvesOf(k).gallop(len(keys), at, keyAt)
		if at == len(keys) {
			return
		}

		if want[at] && keys[at] == *k {
			x.addSealedRG(seg, j, &rgs[at])
		}
	}
}

// lookupRGsOf adds to rgs the rep groups each of keys that want says it wants
// is looked up under in o by rglookups no modify has dropped since.
func (o *histOpen) lookupRGsOf(keys []logKey, want []bool, rgs [][]string) {
	o.mu.RLock()
	defer o.mu.RUnlock()

	for i, k := range keys {
		if want[i] {
			o.foot.lookupRGs(k, func(rg string) { rgs[i] = append(rgs[i], rg) })
		}
	}
}

// addSealedRGs adds to rgs, once each, the rep groups k is looked up under in
// sealed segment seg by rglookups no modify has dropped since, searching seg's
// rglookups by key from index at, before which every key is below k, and
// returns the index of k's first, or where it would be.
func (x *histIndex) addSealedRGs(seg *histSegment, k logKey, at int, rgs *[]string) int {
	at = halvesOf(&k).gallop(len(seg.lookupKeys), at, func(i int) *logKey { return &seg.lookupKeys[i].key })

	for j := at; j < len(seg.lookupKeys) && seg.lookupKeys[j].key == k; j++ {
		x.addSealedRG(seg, j, rgs)
	}

	return at
}

// addSealedRG adds to rgs the rep group of seg's rglookup by key j, unless rgs
// holds it or a modify a segment holds has dropped it since.
func (x *histIndex) addSealedRG(seg *histSegment, j int, rgs *[]string) {
	l := &seg.lookupKeys[j]
	if rg := seg.postingNames[l.rg]; !slices.Contains(*rgs, rg) && !x.droppedSince(l.key, seg.n) {
		*rgs = append(*rgs, rg)
	}
}

// addCount adds delta to the builder's count deltas of repGroup and class.
func (b *histFooterBuilder) addCount(repGroup string, class histClass, delta int64) {
	cl := b.class(class)

	counts := b.rgCounts[repGroup]
	if counts == nil {
		counts = make(map[uint32]int64)
		b.rgCounts[strings.Clone(repGroup)] = counts
	}

	counts[cl] += delta
}

// histBuiltAttr is an attribution in a footer builder, its class an index in
// the builder's classes, and ev as histRGAttr's. A merge of sealed segments
// notes ev as the highest seq, as it drops those a later segment of the run
// drops itself.
type histBuiltAttr struct {
	key        logKey
	seq, ev    uint64
	start, end histTime
	class      uint32
}

// addAttr adds a to the builder's attributions.
func (b *histFooterBuilder) addAttr(a *histRGAttr) {
	built := histBuiltAttr{key: a.key, seq: a.seq, ev: a.ev, start: a.start, end: a.end, class: b.class(a.class)}

	// held by pointer, as a map assignment to a key the map holds stores the
	// key it is given, and a.repGroup can alias a record
	attrs := b.attrs[a.repGroup]
	if attrs == nil {
		attrs = new([]histBuiltAttr)
		b.attrs[strings.Clone(a.repGroup)] = attrs
	}

	*attrs = append(*attrs, built)
}

// attrStands reports whether builder attribution a stands: no modify of its
// key in the segment is above its ev, and the builder holds no later
// completion of its key.
func (b *histFooterBuilder) attrStands(a *histBuiltAttr) bool {
	if dropped, ok := b.drops[a.key]; ok && dropped > a.ev {
		return false
	}

	j, ok := b.job(a.key)

	return !ok || j.seq <= a.seq
}

// withOpen returns a copy of x, or of an index of no segments of dir if x is
// nil, whose open segment is o.
func (x *histIndex) withOpen(dir string, o *histOpen) *histIndex {
	if x == nil {
		x = newHistIndex(dir)
	}

	c := *x
	c.open = o

	return &c
}

// applyCountsTo adds d's count deltas and attributions to b.
func (d *histFoldDelta) applyCountsTo(b *histFooterBuilder) {
	for _, c := range d.counts {
		b.addCount(c.repGroup, c.class, c.delta)
	}

	for i := range d.attrs {
		b.addAttr(&d.attrs[i])
	}
}

// addCountSections adds to x what footer, of its segment seg, numbered n,
// holds of its count deltas and attributions. If a merge wrote seg, it takes
// out of x those of the segments seg merged that x still holds, which a
// compaction stopped before deleting them leaves (see mergeSegments): seg
// repeats what they hold.
func (x *histIndex) addCountSections(seg *histSegment, n uint32, footer *histFooter) {
	for _, d := range footer.attrDir {
		name := addHistGroupSegment(x.attrSegs, d.name, n)
		seg.attrs[name] = d.cloned(name)
	}

	seg.counts = clonedCountDeltas(footer.counts)
	x.addCounts(seg.counts)

	if footer.mergedFrom == 0 {
		return
	}

	for _, merged := range x.segs {
		if merged.n >= footer.mergedFrom && merged.n < n && !merged.repeated {
			x.addCounts(negatedCountDeltas(merged.counts))
			merged.repeated = true
		}
	}
}

// clonedCountDeltas returns counts with strings of their own.
func clonedCountDeltas(counts []histCountDelta) []histCountDelta {
	cloned := make([]histCountDelta, len(counts))

	for i, c := range counts {
		c.repGroup, c.class = strings.Clone(c.repGroup), c.class.owned()
		cloned[i] = c
	}

	return cloned
}

// negatedCountDeltas returns counts, each delta negated.
func negatedCountDeltas(counts []histCountDelta) []histCountDelta {
	negated := slices.Clone(counts)

	for i := range negated {
		negated[i].delta = -negated[i].delta
	}

	return negated
}

// addCounts adds o's count deltas of repGroup to counts, by class.
func (o *histOpen) addCounts(repGroup string, counts map[histClass]int64) {
	o.mu.RLock()
	defer o.mu.RUnlock()

	for cl, n := range o.foot.rgCounts[repGroup] {
		counts[o.foot.classes[cl]] += n
	}
}
