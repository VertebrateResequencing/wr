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

// This file holds the in-memory footer builder of a history segment
// (histFooterBuilder, spec D2), which queries also read of the folder's open
// segment: its key index, rep group postings, reverse dep group postings and
// rep group end times, noted as records are added and frozen into sorted
// slices as they grow, and the footer it builds of them; and the generic
// helpers that sort and merge items by their logKey. The sealed footer format
// and the segment writer are in store_segment.go.

import (
	"encoding/binary"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
)

const (
	// histFreezeMin and histFreezeRatio are when a builder freezes the keys
	// and rglookups noted since its last freeze (see histFooterBuilder): once
	// there are at least histFreezeMin of them and 1/histFreezeRatio as many
	// as it has frozen, so each is copied about histFreezeRatio+1 times by the
	// freezes of a segment, and the maps hold at most about a ninth of them.
	histFreezeMin   = 4096
	histFreezeRatio = 8

	// histRadixMin is the fewest keys sortByLogKey sorts by bucket, and
	// histRadixBuckets how many buckets it spreads them into: one per value
	// of a key's first two bytes.
	histRadixMin     = 1 << 14
	histRadixBuckets = 1 << 16

	// histInsertionMax is the most items sortByLogKey sorts a bucket of by
	// insertion.
	histInsertionMax = 32
)

// histFreezeMinOverride, if above 0, is used in place of histFreezeMin, so
// that a test's builders freeze after a few keys.
var histFreezeMinOverride atomic.Int64 //nolint:gochecknoglobals // a test seam

// histBuiltJob is what the footer indexes of a key's completed-job record of
// the highest seq: its seq, its block and index there, its end and start
// times, as facets times, and their zones, the index of its class in the
// builder's classes, or histClassUnknown if its times are not exact as facets
// times, and its usage (see store_facets.go).
type histBuiltJob struct {
	seq                uint64
	block, idx         uint32
	end, start         int64
	class              uint32
	startZone, endZone int16
	usage              histUsage
}

// facetEntry returns j's facets entry.
func (j *histBuiltJob) facetEntry() histFacetEntry {
	return histFacetEntry{block: j.block, idx: j.idx, class: j.class, startZone: j.startZone, endZone: j.endZone,
		start: j.start, end: j.end, usage: j.usage}
}

// histBuiltEntry is a key's histBuiltJob in a builder's frozen key index.
type histBuiltEntry struct {
	key logKey
	histBuiltJob
}

// compareBuiltEntryKey orders e against key k.
func compareBuiltEntryKey(e histBuiltEntry, k logKey) int {
	return compareLogKeys(e.key, k)
}

// histFrozen is a builder's key index and rglookups as frozen slices, and its
// rglookups by key, naming their rep groups by their index in invNames.
type histFrozen struct {
	jobs     []histBuiltEntry
	lookups  map[string][]logKey
	count    int
	inv      []histLookupKey
	invNames []string
}

// histFooterBuilder gathers a segment's footer as its records are added. Its
// rep group postings are its rglookups, but those a drop after them dropped, as
// Phase 1's history.bolt's repgroupToKey held rglookups alone: a job can be
// looked up under one rep group and complete under another, in another segment.
// Its rep group end times are of every record not of a seq at or below one
// before it of its key, as a key can complete under one rep group, be moved to
// another and complete again; Phase 1's history.bolt's rep group end times grew
// the same way with every completion it folded. It notes no dep group postings
// or dep groups seen, as no query reads them: dependency resolution reads the
// reverse dep group postings, and whether a dep group was ever seen is the
// store's depgroup records (spec D2, amended 2026-11-30). Its reverse dep group
// postings are of every completion, but those of a lower seq than a drop of
// their key in the segment, as Phase 1's history.bolt kept a key's postings
// across its completions and a modify dropped them all: so a completion before
// a modify of its key in the segment puts none, and one after it still does, as
// Phase 1's fold did.
//
// It is also what queries read of the folder's open segment (see histOpen),
// which can hold an hour of completions and rglookups, so it keeps its key
// index and rep group postings compact: the keys and rglookups noted since
// the last freeze are in maps, and freeze merges them, once they are an
// eighth as many as the rest, into sorted slices (frozenJobs, frozenLookups),
// as a sealed segment's footer holds them. A drop after a freeze hides the
// frozen rglookups of its key (frozenDropped) until the next freeze removes
// them. It clones each string it keeps, as one it is given can alias a record.
type histFooterBuilder struct {
	jobs          map[logKey]histBuiltJob
	frozenJobs    []histBuiltEntry
	lookups       map[string]map[logKey]struct{}
	frozenLookups map[string][]logKey
	frozenDropped map[logKey]struct{}
	drops         map[logKey]uint64
	revDeps       map[string]map[logKey]uint64
	samples       map[histSample]struct{}
	groupEnds     map[string]int64
	maxSeq        uint64

	// classes are the distinct classes of the completions noted, which
	// classIdx indexes, and lastClass the index of the last one class gave,
	// which most completions share, so that it seldom hashes one.
	classes   []histClass
	classIdx  map[histClass]uint32
	lastClass uint32

	// recentLookups and frozenLookupCount count the keys of lookups and
	// frozenLookups.
	recentLookups, frozenLookupCount int

	// recentRGs is lookups by key, so that a key's rep groups, and a drop of
	// its rglookups, cost about its own rglookups, however many rep groups
	// lookups holds (see lookupRGs). lookupNames holds each rep group of
	// lookups as a slice of it alone, whose string is the one lookups holds it
	// by, which a key of one rglookup, as most are, shares as its recentRGs.
	recentRGs   map[logKey][]string
	lookupNames map[string][]string

	// frozenInv is frozenLookups by key, each naming its rep group by its
	// index in frozenInvNames, so that a commit's derivation finds a key's rep
	// groups (see lookupRGs).
	frozenInv      []histLookupKey
	frozenInvNames []string

	// rgCounts are the segment's count deltas, by rep group and the index of
	// their class in classes, and attrs its attributions, by rep group (see
	// store_history_counts.go), and attrsAdded the rep groups attributions
	// were added to since the last compactAttrs.
	rgCounts   map[string]map[uint32]int64
	attrs      map[string]*histAttrRuns
	attrsAdded []string

	// mergedFrom is, of a merge's builder, the number of the first segment it
	// merges (see histFooter).
	mergedFrom uint32
}

func newHistFooterBuilder() histFooterBuilder {
	return histFooterBuilder{
		jobs:          make(map[logKey]histBuiltJob),
		lookups:       make(map[string]map[logKey]struct{}),
		recentRGs:     make(map[logKey][]string),
		lookupNames:   make(map[string][]string),
		frozenLookups: make(map[string][]logKey),
		frozenDropped: make(map[logKey]struct{}),
		drops:         make(map[logKey]uint64),
		revDeps:       make(map[string]map[logKey]uint64),
		samples:       make(map[histSample]struct{}),
		groupEnds:     make(map[string]int64),
		classIdx:      make(map[histClass]uint32),
		rgCounts:      make(map[string]map[uint32]int64),
		attrs:         make(map[string]*histAttrRuns),
	}
}

// revDepValid reports whether a reverse dep group posting of k of seq stands:
// no drop of k in the segment is above seq.
func (b *histFooterBuilder) revDepValid(k logKey, seq uint64) bool {
	dropped, ok := b.drops[k]

	return !ok || dropped <= seq
}

// job returns k's entry in the builder's key index, if it has one.
func (b *histFooterBuilder) job(k logKey) (histBuiltJob, bool) {
	if j, ok := b.jobs[k]; ok {
		return j, true
	}

	i, found := slices.BinarySearchFunc(b.frozenJobs, k, compareBuiltEntryKey)
	if !found {
		return histBuiltJob{}, false
	}

	return b.frozenJobs[i].histBuiltJob, true
}

// eachJob calls fn with each key of the builder's key index and its entry,
// those frozen first.
func (b *histFooterBuilder) eachJob(fn func(k logKey, j histBuiltJob)) {
	for _, e := range b.frozenJobs {
		if _, recent := b.jobs[e.key]; !recent {
			fn(e.key, e.histBuiltJob)
		}
	}

	for k, j := range b.jobs {
		fn(k, j)
	}
}

// lookedUp calls fn with the key of each rglookup under repGroup no drop since
// dropped, once each.
func (b *histFooterBuilder) lookedUp(repGroup string, fn func(k logKey)) {
	recent := b.lookups[repGroup]

	for _, k := range b.frozenLookups[repGroup] {
		_, dropped := b.frozenDropped[k]
		if _, again := recent[k]; !dropped && !again {
			fn(k)
		}
	}

	for k := range recent {
		fn(k)
	}
}

// lookedUpUnder reports whether an rglookup of k under repGroup stands.
func (b *histFooterBuilder) lookedUpUnder(k logKey, repGroup string) bool {
	if _, ok := b.lookups[repGroup][k]; ok {
		return true
	}

	if _, dropped := b.frozenDropped[k]; dropped {
		return false
	}

	_, found := slices.BinarySearchFunc(b.frozenLookups[repGroup], k, compareLogKeys)

	return found
}

// repGroupNames returns the rep group of every rglookup noted, once each,
// whether or not a drop since dropped it.
func (b *histFooterBuilder) repGroupNames() []string {
	names := slices.Collect(maps.Keys(b.lookups))

	for rg := range b.frozenLookups {
		if _, recent := b.lookups[rg]; !recent {
			names = append(names, rg)
		}
	}

	return names
}

// freezeDue reports whether the builder's maps hold an eighth as many keys and
// rglookups as its frozen slices, and at least histFreezeMin.
func (b *histFooterBuilder) freezeDue() bool {
	recent := len(b.jobs) + b.recentLookups

	least := histFreezeMin
	if n := histFreezeMinOverride.Load(); n > 0 {
		least = int(n)
	}

	return recent >= max(least, (len(b.frozenJobs)+b.frozenLookupCount)/histFreezeRatio)
}

// frozen returns the builder's key index and rglookups merged into sorted
// slices, leaving the builder as it is. It sorts only those in its maps, and
// merges them with its frozen slices, which are sorted already.
func (b *histFooterBuilder) frozen() histFrozen {
	recent := make([]histBuiltEntry, 0, len(b.jobs))
	for k, j := range b.jobs {
		recent = append(recent, histBuiltEntry{key: k, histBuiltJob: j})
	}

	sortByLogKey(recent, func(e histBuiltEntry) logKey { return e.key })

	f := histFrozen{jobs: mergeSortedBy(b.frozenJobs, recent, func(e histBuiltEntry) logKey { return e.key }),
		lookups: make(map[string][]logKey, len(b.frozenLookups)+len(b.lookups))}

	for _, rg := range b.repGroupNames() {
		frozen := slices.DeleteFunc(slices.Clone(b.frozenLookups[rg]), func(k logKey) bool {
			_, dropped := b.frozenDropped[k]

			return dropped
		})
		recentKeys := slices.Collect(maps.Keys(b.lookups[rg]))
		sortByLogKey(recentKeys, func(k logKey) logKey { return k })
		keys := mergeSortedBy(frozen, recentKeys, func(k logKey) logKey { return k })

		f.lookups[rg] = keys
		f.count += len(keys)
	}

	f.inv, f.invNames = b.mergedInv(f.lookups)

	return f
}

// sortByLogKey sorts s by key, which must give each item a key of its own. A
// big s is first spread into buckets by its keys' first two bytes, a counting
// sort that takes linear time, as keys are md5 sums, spread evenly over the
// buckets, and only each bucket's few are then sorted (see
// insertionSortByLogKey): sorting an hour of an open segment's keys by
// comparison alone made each freeze, and the first fold after a reopen, take
// about twice as long.
func sortByLogKey[T any](s []T, key func(T) logKey) {
	if len(s) < histRadixMin {
		slices.SortFunc(s, func(a, b T) int { return compareLogKeys(key(a), key(b)) })

		return
	}

	starts := radixBucketStarts(s, key)
	spread := make([]T, len(s))
	next := slices.Clone(starts[:histRadixBuckets])

	for _, item := range s {
		k := key(item)
		b := binary.BigEndian.Uint16(k[:])
		spread[next[b]] = item
		next[b]++
	}

	for b := range histRadixBuckets {
		insertionSortByLogKey(spread[starts[b]:starts[b+1]], key)
	}

	copy(s, spread)
}

// mergeSortedBy returns the merge of old and recent, each sorted by key and
// with no key twice, recent's taking the place of old's of the same key.
func mergeSortedBy[T any](old, recent []T, key func(T) logKey) []T {
	merged := make([]T, 0, len(old)+len(recent))

	for len(old) > 0 && len(recent) > 0 {
		switch c := compareLogKeys(key(old[0]), key(recent[0])); {
		case c < 0:
			merged, old = append(merged, old[0]), old[1:]
		case c > 0:
			merged, recent = append(merged, recent[0]), recent[1:]
		default:
			merged, old, recent = append(merged, recent[0]), old[1:], recent[1:]
		}
	}

	return append(append(merged, old...), recent...)
}

// mergedInv returns the builder's rglookups by key once frozen as lookups,
// naming each rep group by its index in the names it returns, lookups' rep
// groups sorted: frozenInv, but those of keys a drop since dropped, merged
// with recentRGs, so that a freeze costs about the rglookups noted since the
// last, not a sort of all of them. They are sorted by key, but a key's are in
// no order: sortedLookupKeys orders those.
func (b *histFooterBuilder) mergedInv(lookups map[string][]logKey) ([]histLookupKey, []string) {
	names := slices.Sorted(maps.Keys(lookups))
	idx := make(map[string]uint32, len(names))

	for i, name := range names {
		idx[name] = uint32(i)
	}

	remap := make([]uint32, len(b.frozenInvNames))
	for i, name := range b.frozenInvNames {
		remap[i] = idx[name]
	}

	recent := b.recentInv(idx)
	inv := make([]histLookupKey, 0, len(b.frozenInv)+len(recent))
	old := b.frozenInv

	for len(old) > 0 || len(recent) > 0 {
		k := histNextLookupKey(old, recent)
		from := len(inv)

		inv, old = b.appendFrozenInv(inv, old, k, remap)
		inv, recent = appendRecentInv(inv, recent, k, from)
	}

	return inv, names
}

// histNextLookupKey returns the lower of the first keys of a and b, sorted by
// key, of which at least one has any.
func histNextLookupKey(a, b []histLookupKey) logKey {
	switch {
	case len(a) == 0:
		return b[0].key
	case len(b) == 0 || compareLogKeys(a[0].key, b[0].key) <= 0:
		return a[0].key
	default:
		return b[0].key
	}
}

// appendRecentInv appends to inv recent's rglookups of k, its first, but those
// inv holds from index from, and returns inv and the rest of recent.
func appendRecentInv(inv, recent []histLookupKey, k logKey, from int) ([]histLookupKey, []histLookupKey) {
	for ; len(recent) > 0 && recent[0].key == k; recent = recent[1:] {
		if !slices.Contains(inv[from:], recent[0]) {
			inv = append(inv, recent[0])
		}
	}

	return inv, recent
}

// recentInv returns recentRGs as rglookups by key, sorted by key, naming each
// rep group by idx.
func (b *histFooterBuilder) recentInv(idx map[string]uint32) []histLookupKey {
	recent := make([]histLookupKey, 0, b.recentLookups)

	for k, rgs := range b.recentRGs {
		for _, rg := range rgs {
			recent = append(recent, histLookupKey{key: k, rg: idx[rg]})
		}
	}

	sortByLogKey(recent, func(l histLookupKey) logKey { return l.key })

	return recent
}

// appendFrozenInv appends to inv old's rglookups of k, its first, naming
// their rep groups by remap, unless a drop since the last freeze dropped
// them, and returns inv and the rest of old.
func (b *histFooterBuilder) appendFrozenInv(inv, old []histLookupKey, k logKey, remap []uint32) ([]histLookupKey,
	[]histLookupKey,
) {
	_, dropped := b.frozenDropped[k]

	for ; len(old) > 0 && old[0].key == k; old = old[1:] {
		if !dropped {
			inv = append(inv, histLookupKey{key: k, rg: remap[old[0].rg]})
		}
	}

	return inv, old
}

// install makes f, frozen from the builder, its frozen slices, emptying its
// maps of keys and rglookups.
func (b *histFooterBuilder) install(f histFrozen) {
	b.frozenJobs, b.frozenLookups, b.frozenLookupCount = f.jobs, f.lookups, f.count
	b.frozenInv, b.frozenInvNames = f.inv, f.invNames
	b.jobs, b.lookups, b.recentLookups = make(map[logKey]histBuiltJob), make(map[string]map[logKey]struct{}), 0
	b.recentRGs, b.lookupNames = make(map[logKey][]string), make(map[string][]string)
	b.frozenDropped = make(map[logKey]struct{})
}

// repGroupEnds returns the footer's rep group end time section.
func (b *histFooterBuilder) repGroupEnds() []histGroupEnd {
	if len(b.groupEnds) == 0 {
		return nil
	}

	ends := make([]histGroupEnd, 0, len(b.groupEnds))

	for _, name := range slices.Sorted(maps.Keys(b.groupEnds)) {
		ends = append(ends, histGroupEnd{name: name, end: b.groupEnds[name]})
	}

	return ends
}

// noteRepGroup notes repGroup as a rep group ever added, with an empty posting
// if it has no rglookup in the segment, as Phase 1's history.bolt's repgroups
// held every rep group ever added, whether or not a modify since dropped its
// rglookups.
func (b *histFooterBuilder) noteRepGroup(repGroup string) {
	if _, ok := b.lookups[repGroup]; ok {
		return
	}

	if _, ok := b.frozenLookups[repGroup]; !ok {
		b.lookupsOf(repGroup)
	}
}

// noteGroupEnd notes end, a unix time in seconds, as a completion end time of
// repGroup, unless it noted a later one.
func (b *histFooterBuilder) noteGroupEnd(repGroup string, end int64) {
	if prev, ok := b.groupEnds[repGroup]; !ok || end > prev {
		b.groupEnds[strings.Clone(repGroup)] = end
	}
}

// revDepPostings returns the footer's reverse dep group postings: each dep
// group a completion depends on, of a seq no drop of its key in the segment
// is above.
func (b *histFooterBuilder) revDepPostings() []histPosting {
	postings := make(map[string]map[logKey]struct{})

	for dg, keys := range b.revDeps {
		for k, seq := range keys {
			if b.revDepValid(k, seq) {
				addHistPosting(postings, dg, k)
			}
		}
	}

	return sortedHistPostings(postings)
}

// addHistPosting adds k to name's posting in postings.
func addHistPosting(postings map[string]map[logKey]struct{}, name string, k logKey) {
	if postings[name] == nil {
		postings[name] = make(map[logKey]struct{})
	}

	postings[name][k] = struct{}{}
}

// sortedHistPostings returns postings as a footer section.
func sortedHistPostings(postings map[string]map[logKey]struct{}) []histPosting {
	sorted := make([]histPosting, 0, len(postings))

	for _, name := range slices.Sorted(maps.Keys(postings)) {
		sorted = append(sorted, histPosting{name: name,
			keys: slices.SortedFunc(maps.Keys(postings[name]), compareLogKeys)})
	}

	return sorted
}

// noteRevDeps notes each of depDeps, dep groups k depends on by a record of
// seq, unless it noted that dep group of k with a higher seq already.
func (b *histFooterBuilder) noteRevDeps(k logKey, seq uint64, depDeps []string) {
	for _, dg := range depDeps {
		keys := b.revDeps[dg]
		if keys == nil {
			keys = make(map[logKey]uint64)
			b.revDeps[strings.Clone(dg)] = keys
		}

		keys[k] = max(keys[k], seq)
	}
}

// complete notes j's record: the dep groups its job depends on, with its seq,
// its rep group end time, and, unless the segment holds a record of its key of
// the same or a higher seq, its key's entry. Each is noted whatever order a
// key's records come in, as a fold writes its completions grouped by rep group
// (see logStore.appendCompletions), so a key's newer record, under a rep group
// sorting first, may come before its older: the older's rep group end time
// stands, as it did when Phase 1's history.bolt folded the two in log order.
// A record history held already, which Phase 1's putComplete skipped as
// folded, never reaches the segment.
func (b *histFooterBuilder) complete(j *histFoldJob) {
	b.maxSeq = max(b.maxSeq, j.seq)
	b.noteRevDeps(j.key, j.seq, j.deps)
	b.noteGroupEnd(j.repGroup, j.endSec)

	if prev, ok := b.job(j.key); ok && prev.seq >= j.seq {
		return
	}

	b.jobs[j.key] = histBuiltJob{seq: j.seq, block: j.block, idx: j.idx, end: j.endNano, start: j.startNano,
		class: b.jobClass(j), startZone: j.startZone, endZone: j.endZone, usage: j.usage}
}

// lookup notes an rglookup of k under repGroup.
func (b *histFooterBuilder) lookup(repGroup string, k logKey) {
	keys := b.lookupsOf(repGroup)

	if _, held := keys[k]; !held {
		keys[k] = struct{}{}
		b.recentLookups++
		b.noteRecentRG(k, b.lookupNames[repGroup])
	}
}

// noteRecentRG notes in recentRGs that k is looked up under the rep group
// lone holds alone. A key's lone rep group, as most are, is lone, whose room
// is for it alone, so that an append to it makes a slice of the key's own.
func (b *histFooterBuilder) noteRecentRG(k logKey, lone []string) {
	if rgs := b.recentRGs[k]; rgs == nil {
		b.recentRGs[k] = lone
	} else {
		b.recentRGs[k] = append(rgs, lone[0])
	}
}

// lookupsOf returns the keys of repGroup's rglookups noted since the last
// freeze, adding repGroup, its string its own, if it has none.
func (b *histFooterBuilder) lookupsOf(repGroup string) map[logKey]struct{} {
	keys := b.lookups[repGroup]
	if keys == nil {
		name := strings.Clone(repGroup)
		keys = make(map[logKey]struct{})
		b.lookups[name], b.lookupNames[name] = keys, []string{name}
	}

	return keys
}

// drop notes a modify, of seq, dropping every rglookup and reverse dep group
// posting of k: the rglookups noted before it go, as do the postings of
// completions of k of a lower seq, and its key is in the footer's drops, so
// that queries skip those of earlier segments. A rep group keeps its posting
// though it is left empty, as the bbolt store's repgroups bucket kept every rep
// group ever added.
func (b *histFooterBuilder) drop(k logKey, seq uint64) {
	for _, rg := range b.recentRGs[k] {
		delete(b.lookups[rg], k)

		b.recentLookups--
	}

	delete(b.recentRGs, k)

	b.frozenDropped[k] = struct{}{}
	b.drops[k] = max(b.drops[k], seq)
}

// footer returns the footer of what b has noted, with the segment's block
// offsets and the folded position it covers.
func (b *histFooterBuilder) footer(blocks []uint64, folded historyPos) *histFooter {
	frozen := b.frozen()
	f := &histFooter{blocks: blocks, folded: folded, maxSeq: b.maxSeq,
		revDeps: b.revDepPostings(),
		samples: slices.SortedFunc(maps.Keys(b.samples), compareHistSamples),
		drops:   slices.SortedFunc(maps.Keys(b.drops), compareLogKeys)}

	for _, name := range frozen.invNames {
		f.repGroups = append(f.repGroups, histPosting{name: name, keys: frozen.lookups[name]})
	}

	f.lookupKeys = sortedLookupKeys(frozen.inv)
	f.counts, f.attrLists, f.attrDir = b.countSections()
	f.mergedFrom = b.mergedFrom

	f.repGroupEnds = b.repGroupEnds()

	for _, e := range frozen.jobs {
		f.keys = append(f.keys, histKeyEntry{key: e.key, seq: e.seq, block: e.block, idx: e.idx})
		f.endTimes = append(f.endTimes, histEndTime{end: e.end, key: e.key, block: e.block, idx: e.idx})
	}

	slices.SortFunc(f.endTimes, compareHistEndTimes)
	f.facets = b.facetClusters(frozen.jobs, len(blocks))

	return f
}

// radixBucketStarts returns where each bucket of s's items by their keys' first
// two bytes starts once they are spread into them in order, and, last, len(s).
func radixBucketStarts[T any](s []T, key func(T) logKey) []int {
	starts := make([]int, histRadixBuckets+1)

	for _, item := range s {
		k := key(item)
		starts[int(binary.BigEndian.Uint16(k[:]))+1]++
	}

	for i := 1; i <= histRadixBuckets; i++ {
		starts[i] += starts[i-1]
	}

	return starts
}

// insertionSortByLogKey sorts s by key: by insertion if it is a few items, as
// a bucket of md5 keys is, else by comparison, as a bucket of keys that are
// not spread evenly can be big.
func insertionSortByLogKey[T any](s []T, key func(T) logKey) {
	if len(s) > histInsertionMax {
		slices.SortFunc(s, func(a, b T) int { return compareLogKeys(key(a), key(b)) })

		return
	}

	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && compareLogKeys(key(s[j-1]), key(s[j])) > 0; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}
