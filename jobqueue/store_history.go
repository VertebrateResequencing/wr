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

// This file is what the log store holds in memory of its sealed history
// segments, and through histOpen of the folder's open one (spec D2): the key
// index, a packed sorted slice of 32-byte entries
// per segment rather than a Go map of keys; rep group and reverse dep group to
// the segments holding them; each segment's end-time range; each
// rep group's latest end time; the keys a modify dropped the rglookups and
// reverse dep group postings of; the learned-requirement samples; and the
// footer sections queries read, read again on demand through an LRU of at most
// histFooterCacheBytes, as decompressed record blocks are through one of
// histBlockCacheBytes. The store loads it from the sealed segments when it
// opens, and answers history queries from it (spec D3). An index is never
// changed once the store publishes it: a segment sealed later is added to a
// copy, which the store publishes in its place (see logStore.addSegment), so a
// query reads the one it took throughout, with no lock.

import (
	"bytes"
	"cmp"
	"container/list"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/ugorji/go/codec"
)

// Test seams, nil outside tests, atomic as the stores a test is not looking
// at read them too.
var (
	// logViewHistoryHook is called by each history query once it has copied
	// what it reads of the overlay, before it takes the segment index.
	logViewHistoryHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam

	// logHistCountHook is called by each count of a rep group's archived jobs
	// (see historyRead.classCounts) once it has read history's sums, before it
	// searches the segments for the keys it corrects them for.
	logHistCountHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam

	// logHistResolveHook is called by each resolve of the pending keys (see
	// logStore.resolvePending) once it has taken the keys, before it searches
	// the segments for them, and logHistResolveReadHook once it has searched
	// them, before it installs what it found.
	logHistResolveHook     atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam
	logHistResolveReadHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam

	// logHistOpenBatchHook is called by each search of the open segment for
	// the rep groups of keys after each batch of them (see
	// histOpen.lookupRGsOf), with the segment's lock released, and
	// logHistCountBatchHook by each count after each batch of the keys it
	// gathers (see logStore.countView), and once it has gathered them all,
	// with the store's lock, and its histPending's, released.
	logHistOpenBatchHook  atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam
	logHistCountBatchHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam

	// logHistCommitHook is called by each commit to the store's open segment
	// once it has changed the segment, before it changes the store's
	// histPending (see histOpen.applyFold), and logHistCommitBatchHook once
	// it has changed the histPending for each batch of the keys it touched
	// (see histPending.endCommit), holding the gate, with the histPending's
	// lock released.
	logHistCommitHook      atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam
	logHistCommitBatchHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam

	// logHistSelectHook is called by each selection of a rep group's
	// oldest-started archived jobs before each step of its merge of
	// attributions (see histSelection.step), holding no lock.
	logHistSelectHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam

	// logHistWatchHook is called by each count of a rep group's archived jobs
	// once it has started its watch of commits (see logStore.watchCounts),
	// holding no lock, before it views the store's pending keys.
	logHistWatchHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam

	// logHistApplyHook is called by each commit to the store's open segment
	// once it has changed the segment, holding the store's histPending's gate
	// and applyMu, before it changes the histPending (see
	// histPending.applyCommit).
	logHistApplyHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam

	// logHistSearchHook is called by each count of a rep group's archived
	// jobs before it searches the segments for the keys the store had yet to
	// resolve, and logHistSearchedHook once it has, before it resolves them
	// (see histPending.installSearched), holding no lock.
	logHistSearchHook   atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam
	logHistSearchedHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam

	// logHistSumsHook is called by each count of a rep group's archived jobs
	// once it has taken the segments' sums of the rep group, before it starts
	// its watch, holding the store's histPending's applyMu shared (see
	// logStore.watchCounts).
	logHistSumsHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam

	// logSamplesPublishedHook is called by addSegment once it has published
	// the new segment index, and by each fold once it has published the open
	// segment's samples, before either makes stale the learned requirements
	// the samples change.
	logSamplesPublishedHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam

	// logReqStatReadHook is called by each load of learned requirements, for
	// each kind it reads, between its reads of the open segment's samples and
	// of the segment index.
	logReqStatReadHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam
)

// errHistSegmentNotIndexed is the error of a read of a sealed history segment
// that the segment index it read through does not hold.
var errHistSegmentNotIndexed = errors.New("history segment is not in the segment index")

// histFooterCacheBytes is the most memory the footers the history index caches
// may take (see histFooter.memSize). A var so tests can shrink it.
var histFooterCacheBytes int64 = 64 << 20 //nolint:gochecknoglobals // tuning knob, varied by tests

// histBlockCacheBytes is the most memory the decompressed record blocks the
// history index caches may take. A var so tests can shrink it.
var histBlockCacheBytes int64 = 64 << 20 //nolint:gochecknoglobals // tuning knob, varied by tests

// archivedFlatScale is the per mille spendArchivedBytesByRepGroup scales a
// history entry's flat length by (see archivedFlatPrice), so that its byte
// budget trips at about the number of entries today's Binc records trip it
// at (spec D3, test 4).
const archivedFlatScale = 1564

// histReadAhead is the most record blocks eachRecordOf reads at once, ahead of
// the one whose records it is giving. As it gives them in order, a slow block
// holds up those after it: more than GOMAXPROCS (8 where it was measured) keeps
// every CPU decompressing. A var so tests can vary it.
var histReadAhead = 32 //nolint:gochecknoglobals // tuning knob, varied by tests

// histReadBufs holds the buffers blockRecords reads blocks into.
var histReadBufs = sync.Pool{New: func() any { return new(wal.FrameBuffers) }} //nolint:gochecknoglobals // a pool

// histSection is a footer section queries read.
type histSection uint8

const (
	// histSectionRepGroups is the rep group postings section.
	histSectionRepGroups histSection = iota

	// histSectionEndTimes is the end time section.
	histSectionEndTimes

	// histSectionRevDeps is the reverse dep group postings section.
	histSectionRevDeps

	// histSectionFacets is a facets frame (see store_facets.go).
	histSectionFacets

	// histSectionAttrs is a rep group's attributions frame (see
	// store_history_counts.go).
	histSectionAttrs
)

// only returns a footer holding only f's section, with nothing aliasing the
// bytes f was parsed from, and about how many bytes of memory it holds.
func (f *histFooter) only(section histSection) (*histFooter, int64) {
	only := &histFooter{}
	names := 0

	switch section {
	case histSectionEndTimes:
		only.endTimes = f.endTimes
	case histSectionRevDeps:
		only.revDeps, names = clonedHistPostings(f.revDeps)
	case histSectionRepGroups, histSectionFacets, histSectionAttrs:
		// each is in frames of its own (see histFooter)
	}

	return only, only.memSize(names)
}

// clonedHistPostings returns postings with their names cloned, so that they
// alias nothing, and the bytes of those names.
func clonedHistPostings(postings []histPosting) ([]histPosting, int) {
	cloned := make([]histPosting, len(postings))
	names := 0

	for i, p := range postings {
		cloned[i] = histPosting{name: strings.Clone(p.name), keys: p.keys}
		names += len(p.name)
	}

	return cloned, names
}

// histSegment is what the history index holds of one sealed segment: its
// number, block offsets, the offset of its footer, its key index, sorted by
// key, its highest complete seq, the range of its completions' end times, as
// UnixNano, and the offsets of its rep group postings frames, by rep group,
// and of its facets frames (see histFooter). The folder's open segment is one
// too, whose open holds what its others would (see histOpen).
type histSegment struct {
	n              uint32
	blocks         []uint64
	footerOff      uint64
	keys           []histKeyEntry
	maxSeq         uint64
	endMin, endMax int64
	postings       map[string]uint64
	facetOffs      []uint64
	open           *histOpen

	// postingNames are the rep groups of its postings, sorted, which its
	// rglookups by key, lookupKeys, index, and attrs the directory entry of
	// each rep group's attributions frame (see store_history_counts.go).
	postingNames []string
	lookupKeys   []histLookupKey
	attrs        map[string]*histAttrDir

	// counts are its count deltas, and repeated whether a merged segment
	// the index holds repeats it, a compaction having stopped before
	// deleting it, so that neither its count deltas nor its attributions
	// count (see histIndex.addCountSections).
	counts   []histCountDelta
	repeated bool
}

// newHistSegment returns what the history index holds of sealed segment n,
// whose footer at off is footer, but the offsets of its rep group postings
// frames, which add notes.
func newHistSegment(n uint32, off uint64, footer *histFooter) *histSegment {
	seg := &histSegment{n: n, blocks: footer.blocks, footerOff: off, keys: footer.keys, maxSeq: footer.maxSeq,
		postings: make(map[string]uint64, len(footer.repGroups)), facetOffs: footer.facetOffs,
		postingNames: make([]string, len(footer.repGroups)), lookupKeys: footer.lookupKeys,
		attrs: make(map[string]*histAttrDir, len(footer.attrDir))}

	if len(footer.endTimes) > 0 {
		seg.endMin, seg.endMax = footer.endTimes[0].end, footer.endTimes[len(footer.endTimes)-1].end
	}

	return seg
}

// blockOff returns the offset of seg's block i.
func (seg *histSegment) blockOff(i uint32) uint64 {
	if seg.open != nil {
		return seg.open.blockOff(i)
	}

	return seg.blocks[i]
}

// entry returns k's entry in seg's key index, if it has one.
func (seg *histSegment) entry(k logKey) (histKeyEntry, bool) {
	i, found := slices.BinarySearchFunc(seg.keys, k, func(e histKeyEntry, k logKey) int {
		return bytes.Compare(e.key[:], k[:])
	})
	if !found {
		return histKeyEntry{}, false
	}

	return seg.keys[i], true
}

// histSamples are a req group's learned-requirement samples of each kind,
// each sorted and distinct, as the bbolt store's buckets held them.
type histSamples [histSampleKinds][]int

// histRef is where a key's history entry is: its segment and its key index
// entry there.
type histRef struct {
	seg   *histSegment
	entry histKeyEntry
}

// segRefs returns segRef of each of keys that has one, skipping keys r skips
// (see historyRead.skips) with the entry it names if notLive.
func (r *historyRead) segRefs(keys []logKey, notLive bool) []histRef {
	var refs []histRef

	for _, k := range keys {
		if ref, ok := r.segRef(k); ok && (!notLive || !r.segSkips(k, ref)) {
			refs = append(refs, ref)
		}
	}

	return refs
}

// segJob returns the job of the history entry ref names, counting it in
// s.archivedDecodes.
func (r *historyRead) segJob(ref histRef) (*Job, error) {
	r.s.archivedDecodes.Add(1)

	job, _, err := r.segs.jobAt(ref, r.s.ch)

	return job, err
}

// segRecent returns the archived jobs of r's segments that ended at or after
// cutoff, but those r skips (see historyRead.skips) with their entry, those
// r's overlay copy has an entry of, and those whose entry a later segment
// outranks, reading the entries it checked.
func (r *historyRead) segRecent(cutoff time.Time) ([]historyRecent, error) {
	ends := make(map[logKey]int64)

	var refs []histRef

	err := r.segs.endedSince(cutoff, func(ref histRef, end int64) {
		k := ref.entry.key

		if cur, ok := r.segRef(k); ok && sameHistRecord(cur, ref) && !r.segSkips(k, cur) {
			refs = append(refs, cur)
			ends[k] = end
		}
	})
	if err != nil {
		return nil, err
	}

	jobs := make(map[logKey]*Job, len(refs))
	if err = r.segJobs(refs, jobs); err != nil {
		return nil, err
	}

	recent := make([]historyRecent, 0, len(jobs))
	for k, job := range jobs {
		recent = append(recent, historyRecent{order: endTimeIndexKey(endTimeToBytes(ends[k]), []byte(k.String())),
			job: job})
	}

	return recent, nil
}

// spendSegments charges budget for the history entry each of refs names, in
// the order they are in r's segments, at archivedFlatPrice, until it trips.
func (r *historyRead) spendSegments(refs []histRef, budget *archivedBytesBudget) error {
	return r.segs.eachRecord(refs, func(rec histJobRecord) error {
		return budget.spendLen(archivedFlatPrice(len(rec.spec), len(rec.state)))
	})
}

// archivedFlatPrice returns how many bytes spendArchivedBytesByRepGroup charges
// for a history entry of a flat spec of length spec and a flat run state of
// length state: the uncompressed length of its spec and complete records, as
// the log holds them, times archivedFlatScale per mille.
func archivedFlatPrice(spec, state int) int {
	return (2*(logRecordHeader+logKeyLen) + spec + state) * archivedFlatScale / 1000 //nolint:mnd // per mille
}

// sameHistRecord reports whether a and b name the same record.
func sameHistRecord(a, b histRef) bool {
	return a.seg == b.seg && a.entry.block == b.entry.block && a.entry.idx == b.entry.idx
}

// segRefsElseJobs returns segRef of each of keys that has one, for its caller
// to read together, each segment block once, and calls fn with the key and job
// (see job) of each of the others that has an entry: one in r's overlay copy,
// which outranks any in r's segments.
func (r *historyRead) segRefsElseJobs(keys []logKey, fn func(k logKey, job *Job)) ([]histRef, error) {
	var refs []histRef

	for _, k := range keys {
		if ref, ok := r.segRef(k); ok {
			refs = append(refs, ref)

			continue
		}

		job, err := r.job(k)
		if err != nil {
			return nil, err
		}

		if job != nil {
			fn(k, job)
		}
	}

	return refs, nil
}

// revDepPosting returns the keys of the reverse dep group postings under
// depGroup in x's segment n, sorted.
func (x *histIndex) revDepPosting(n uint32, depGroup string) ([]logKey, error) {
	footer, err := x.section(n, histSectionRevDeps)
	if err != nil {
		return nil, err
	}

	i, found := slices.BinarySearchFunc(footer.revDeps, depGroup, func(p histPosting, name string) int {
		return strings.Compare(p.name, name)
	})
	if !found {
		// Unreachable through reverseDeps, which asks only of the segments
		// x.revDeps lists for depGroup, built from those segments' footers;
		// without this check footer.revDeps[i] would be another group's
		// keys.
		return nil, nil
	}

	return footer.revDeps[i].keys, nil
}

// validRevDepPostings calls fn with each key of the reverse dep group
// postings under depGroup of each of x's segments numbered, that no modify has
// dropped since.
func (x *histIndex) validRevDepPostings(numbered []uint32, depGroup string, fn func(k logKey)) error {
	for _, n := range numbered {
		keys, err := x.revDepPosting(n, depGroup)
		if err != nil {
			return err
		}

		for _, k := range keys {
			if !x.droppedSince(k, n) {
				fn(k)
			}
		}
	}

	return nil
}

// jobs returns the history entry's job of each of keys that has one, by key,
// reading each segment block once (see histIndex.eachRecord) and each overlay
// frame once (see overlayRecord), counting each it decodes in
// s.archivedDecodes.
func (r *historyRead) jobs(keys []logKey) (map[logKey]*Job, error) {
	jobs := make(map[logKey]*Job, len(keys))

	refs, err := r.segRefsElseJobs(keys, func(k logKey, job *Job) { jobs[k] = job })
	if err != nil {
		return nil, err
	}

	return jobs, r.segJobs(refs, jobs)
}

// segRef returns where k's history entry is in r's segments, the open one
// too, if r finds it there and k is not in r's overlay copy, which is newer.
func (r *historyRead) segRef(k logKey) (histRef, bool) {
	if _, ok := r.overlay[k]; ok {
		return histRef{}, false
	}

	return r.segs.lookup(k)
}

// segJobs adds to jobs the job of the history entry each of refs names, by
// key, reading each segment block once, counting each in s.archivedDecodes.
func (r *historyRead) segJobs(refs []histRef, jobs map[logKey]*Job) error {
	return r.segs.eachRecord(refs, func(rec histJobRecord) error {
		r.s.archivedDecodes.Add(1)

		job, err := jobOfFlat(slices.Clone(rec.spec), slices.Clone(rec.state), r.s.ch)
		jobs[rec.key] = job

		return err
	})
}

// histSectionKey names one segment's footer section: of a rep group postings
// frame, the rep group's, and of a facets frame, which.
type histSectionKey struct {
	n       uint32
	section histSection
	name    string
	cluster uint32
}

// histCached is an entry of a histLRU: a value, its key and its memory size.
type histCached[K comparable, V any] struct {
	key   K
	value V
	size  int64
}

// cached returns key's value, marking it most recently used, and whether the
// cache holds it.
func (c *histLRU[K, V]) cached(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	e := c.byN[key]
	if e == nil {
		var zero V

		return zero, false
	}

	c.order.MoveToFront(e)

	return e.Value.(*histCached[K, V]).value, true //nolint:forcetypeassert,errcheck // only these are put
}

// put caches key's value of size bytes, unless it is cached already or bigger
// than the cache, then drops the least recently used values until the cache
// is within its size.
func (c *histLRU[K, V]) put(key K, value V, size int64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.byN[key] != nil || size > c.max {
		return
	}

	c.byN[key] = c.order.PushFront(&histCached[K, V]{key: key, value: value, size: size})
	c.size += size

	for c.size > c.max {
		oldest := c.order.Remove(c.order.Back()).(*histCached[K, V]) //nolint:forcetypeassert,errcheck // only these are put
		delete(c.byN, oldest.key)
		c.size -= oldest.size
	}
}

// histLRU is a least recently used cache of values by key, holding values of
// at most max bytes in all, as their reader sizes them. A value bigger than
// that is not cached. It caches what is never changed once written, so it
// is never invalidated: a footer section of a segment by the segment's number,
// which a running store never reuses (a merge reuses one, but only with the
// store closed, and an open store makes its caches anew), and a decompressed
// record block by its segment's number and offset: a block a commit of the
// open segment wrote stays at its offset when the segment seals, and a failed
// commit's blocks, which the segment's writer cuts off and writes over, are in
// no index a query reads.
type histLRU[K comparable, V any] struct {
	mu    sync.Mutex
	max   int64
	size  int64
	order *list.List // of *histCached[K, V], most recently used first
	byN   map[K]*list.Element

	// reads counts the values read on a miss: inert observability, as
	// logStore.archivedDecodes.
	reads atomic.Int64
}

// newHistLRU returns an empty histLRU of at most limit bytes.
func newHistLRU[K comparable, V any](limit int64) *histLRU[K, V] {
	return &histLRU[K, V]{max: limit, order: list.New(), byN: make(map[K]*list.Element)}
}

// histFooterCache is a histLRU of parsed footer sections by segment number and
// section, and of a rep group's postings by rep group and of a facets frame by
// which, holding at most histFooterCacheBytes of them (see histFooter.only).
// It holds sections rather than whole footers as a whole footer of a
// production-sized segment, 200,000 completions, took about 46MB, so that the
// cache would hold one, and a query of a rep group in several segments would
// read every one of their footers each time; queries read only a rep group's
// postings, the facets of its records, end times and reverse dep group
// postings, the key index already holds the key section, and a footer's other
// sections are read only when the store opens. A rep group's postings and
// facets frames are cached apart from the rest of their segment's, as every
// rep group's postings in a segment of 2 million completions' history outgrew
// the cache (spec D2).
type histFooterCache = histLRU[histSectionKey, *histFooter]

// histBlockKey names a record block of a history segment: the segment's
// number and the block's offset.
type histBlockKey struct {
	n   uint32
	off uint64
}

// histBlockCache is a histLRU of decompressed record blocks, as
// wal.ReadRecords gives them, holding at most histBlockCacheBytes of them,
// so that a query reading a rep group's records again, as the status web page
// does, or as a query priced first by spendArchivedBytesByRepGroup does, does
// not decompress every block again (spec D3).
type histBlockCache = histLRU[histBlockKey, []byte]

// histIndex is the in-memory index of a store's sealed history segments, and
// of the folder's open one, if any. Once published it is never changed (see
// withSegment), but for its open segment's histOpen, which the folder adds to
// under its own lock until the segment seals; its footer and block caches and
// block read and key search counts are shared by every index of the store.
type histIndex struct {
	dir  string
	segs []*histSegment // ascending by number
	open *histOpen      // numbered after every one of segs

	// repGroups and revDeps are each rep group and reverse dep group (from
	// the footers' rep group and reverse dep group sections) to the numbers
	// of the segments holding it, ascending.
	repGroups map[string][]uint32
	revDeps   map[string][]uint32

	// groupEnds is each rep group's latest completion end time, as a unix
	// time in seconds, as was the bbolt store's repgroupEndTime.
	groupEnds map[string]int64

	// counts is the sum of the sealed segments' count deltas, by rep group
	// and class, and attrSegs each rep group to the numbers of the sealed
	// segments holding attributions of it, ascending (see
	// store_history_counts.go).
	counts   map[string]map[histClass]int64
	attrSegs map[string][]uint32

	// dropped is each key a modify dropped the rglookups and reverse dep
	// group postings of to the number of the last segment it did so in: such
	// a posting of the key in an earlier segment is dropped.
	dropped map[logKey]uint32

	samples map[string]*histSamples

	// maxSeq is the highest complete seq in any sealed segment, and folded
	// the folded position the last sealed segment covers, which is the folded
	// position durable across a crash while there is no open segment (spec
	// "Folder and history"); open holds its own.
	maxSeq uint64
	folded historyPos

	footers *histFooterCache
	blocks  *histBlockCache

	// blockReads counts the record blocks read, from blocks or from disk;
	// keySearches the searches of a segment for a key, and keyWalks the
	// entries of a segment walked, that newestRefs and lookupRGsOf make, an
	// entry being a key, an rglookup or, of the open segment, a rep group of
	// a key's rglookups: inert observability, as footers.reads.
	blockReads  *atomic.Int64
	keySearches *atomic.Int64
	keyWalks    *atomic.Int64
}

// loadHistIndex returns the index of the sealed segments in dir, reading each
// one's footer once. A segment whose trailer or footer is damaged is
// errStoreCorrupt.
func loadHistIndex(dir string) (*histIndex, error) {
	numbers, err := histSegmentNumbers(dir)
	if err != nil {
		return nil, err
	}

	x := newHistIndex(dir)

	for _, n := range numbers {
		footer, off, _, errr := readHistFooter(dir, n)
		if errr != nil {
			return nil, errr
		}

		x.add(n, off, footer)
	}

	return x, nil
}

// newHistIndex returns the index of no segments of dir.
func newHistIndex(dir string) *histIndex {
	return &histIndex{
		dir:         dir,
		repGroups:   make(map[string][]uint32),
		revDeps:     make(map[string][]uint32),
		groupEnds:   make(map[string]int64),
		counts:      make(map[string]map[histClass]int64),
		attrSegs:    make(map[string][]uint32),
		dropped:     make(map[logKey]uint32),
		samples:     make(map[string]*histSamples),
		footers:     newHistLRU[histSectionKey, *histFooter](histFooterCacheBytes),
		blocks:      newHistLRU[histBlockKey, []byte](histBlockCacheBytes),
		blockReads:  new(atomic.Int64),
		keySearches: new(atomic.Int64),
		keyWalks:    new(atomic.Int64),
	}
}

// withSegment returns a copy of x with sealed segment n of x's directory added
// after every segment x holds, leaving x as it was, so that a query reading x
// meanwhile needs no lock, and each of the segment's learned-requirement
// samples that x did not hold. It copies x's maps, but not the key indexes of
// its segments, which no index changes.
func (x *histIndex) withSegment(n uint32) (*histIndex, []histSample, error) {
	footer, off, _, err := readHistFooter(x.dir, n)
	if err != nil {
		return nil, nil, err
	}

	c := *x
	c.segs = slices.Clip(x.segs)

	if x.open != nil && x.open.seg.n == n {
		c.open = nil
	}

	c.repGroups, c.revDeps = clippedHistGroups(x.repGroups), clippedHistGroups(x.revDeps)
	c.counts, c.attrSegs = maps.Clone(x.counts), clippedHistGroups(x.attrSegs)
	c.groupEnds, c.dropped = maps.Clone(x.groupEnds), maps.Clone(x.dropped)
	c.samples = maps.Clone(x.samples)

	var added []histSample

	for _, s := range footer.samples {
		if _, held := slices.BinarySearch(x.sampleValues(s.reqGroup, s.kind), s.value); !held {
			added = append(added, histSample{kind: s.kind, reqGroup: strings.Clone(s.reqGroup), value: s.value})
		}

		c.ownSamples(x, s.reqGroup)
	}

	c.add(n, off, footer)

	return &c, added, nil
}

// clippedHistGroups returns a copy of groups whose slices a later append
// copies, leaving groups' as they are.
func clippedHistGroups(groups map[string][]uint32) map[string][]uint32 {
	c := make(map[string][]uint32, len(groups))
	for name, ns := range groups {
		c[name] = slices.Clip(ns)
	}

	return c
}

// ownSamples gives x, a copy of from, a copy of reqGroup's samples, if it
// shares them with from, whose slices a later insert copies, so that adding to
// x's leaves from's as they are. It clones reqGroup, which may alias a footer's
// bytes, as a map assignment stores its key even when the map already has it.
func (x *histIndex) ownSamples(from *histIndex, reqGroup string) {
	samples := x.samples[reqGroup]
	if samples == nil || samples != from.samples[reqGroup] {
		return
	}

	owned := *samples
	for kind := range owned {
		owned[kind] = slices.Clip(owned[kind])
	}

	x.samples[strings.Clone(reqGroup)] = &owned
}

// add adds segment n, whose footer at off is footer, to x, after every segment
// it holds, changing x in place, so only on an index not yet published. x keeps
// footer's key index, but nothing of footer that aliases the bytes it was
// parsed from.
func (x *histIndex) add(n uint32, off uint64, footer *histFooter) {
	seg := newHistSegment(n, off, footer)
	x.segs = append(x.segs, seg)

	for i, p := range footer.repGroups {
		name := addHistGroupSegment(x.repGroups, p.name, n)
		seg.postings[name] = footer.repGroupOffs[i]
		seg.postingNames[i] = name
	}

	x.addCountSections(seg, n, footer)
	addHistGroupSegments(x.revDeps, footer.revDeps, n)

	for _, g := range footer.repGroupEnds {
		if end, ok := x.groupEnds[g.name]; !ok || g.end > end {
			x.groupEnds[strings.Clone(g.name)] = g.end
		}
	}

	for _, k := range footer.drops {
		x.dropped[k] = n
	}

	for _, s := range footer.samples {
		x.addSample(s)
	}

	x.maxSeq = max(x.maxSeq, footer.maxSeq)
	x.folded = footer.folded
}

// addHistGroupSegment is addHistGroupSegments of one group, name, returning
// the name the map holds, which the caller may keep.
func addHistGroupSegment(groups map[string][]uint32, name string, n uint32) string {
	name = strings.Clone(name)
	groups[name] = append(groups[name], n)

	return name
}

// addHistGroupSegments notes that segment n holds each of postings' groups. It
// clones each name, as a map assignment stores its key even when the map
// already has it, and postings' names alias their footer's bytes, which the
// index must not keep.
func addHistGroupSegments(groups map[string][]uint32, postings []histPosting, n uint32) {
	for _, p := range postings {
		addHistGroupSegment(groups, p.name, n)
	}
}

// addSample adds s to the samples of its req group, once.
func (x *histIndex) addSample(s histSample) {
	samples := x.samples[s.reqGroup]
	if samples == nil {
		samples = new(histSamples)
		x.samples[strings.Clone(s.reqGroup)] = samples
	}

	values := samples[s.kind]
	if i, found := slices.BinarySearch(values, s.value); !found {
		samples[s.kind] = slices.Insert(values, i, s.value)
	}
}

// sampleValues returns reqGroup's samples of kind, sorted and distinct. The
// caller must not change them.
func (x *histIndex) sampleValues(reqGroup string, kind histSampleKind) []int {
	if samples := x.samples[reqGroup]; samples != nil {
		return samples[kind]
	}

	return nil
}

// lookup returns where k's history entry is, from the newest segment holding
// k, the open one first: segments are folded in log order, and a fold records
// a complete record only above the seq of its key's last, so a newer
// segment's record of a key outranks an older one's.
func (x *histIndex) lookup(k logKey) (histRef, bool) {
	if x.open != nil {
		if entry, found := x.open.entry(k); found {
			return histRef{seg: x.open.seg, entry: entry}, true
		}
	}

	for _, seg := range slices.Backward(x.segs) {
		if entry, found := seg.entry(k); found {
			return histRef{seg: seg, entry: entry}, true
		}
	}

	return histRef{}, false
}

// holdsSince reports whether a segment of x, sealed or open, holds a complete
// record of k of seq or higher. It searches only the key indexes of sealed
// segments whose highest seq is that high, so a recent seq, as replay mostly
// asks about, searches few.
func (x *histIndex) holdsSince(k logKey, seq uint64) bool {
	if x.open != nil && x.open.holdsSince(k, seq) {
		return true
	}

	for _, seg := range slices.Backward(x.segs) {
		if seg.maxSeq < seq {
			continue
		}

		if entry, found := seg.entry(k); found && entry.seq >= seq {
			return true
		}
	}

	return false
}

// groupEnd returns repGroup's latest completion end time in x's segments,
// sealed or open, as a unix time in seconds, if it has one.
func (x *histIndex) groupEnd(repGroup string) (int64, bool) {
	end, ok := x.groupEnds[repGroup]

	if x.open != nil {
		if open, inOpen := x.open.groupEnd(repGroup); inOpen && (!ok || open > end) {
			end, ok = open, true
		}
	}

	return end, ok
}

// highestSeq returns the highest complete seq in x's segments, sealed or open.
func (x *histIndex) highestSeq() uint64 {
	if x.open != nil {
		return max(x.maxSeq, x.open.maxSeq())
	}

	return x.maxSeq
}

// job returns the job of k's history entry and its complete record's seq, or
// false if k has none, decoding specs with ch. A record that is not k's is
// errStoreCorrupt.
func (x *histIndex) job(k logKey, ch codec.Handle) (*Job, uint64, bool, error) {
	ref, ok := x.lookup(k)
	if !ok {
		return nil, 0, false, nil
	}

	job, seq, err := x.jobAt(ref, ch)

	return job, seq, err == nil, err
}

// jobAt returns the job of the history entry ref names and its complete
// record's seq, decoding its spec with ch.
func (x *histIndex) jobAt(ref histRef, ch codec.Handle) (*Job, uint64, error) {
	rec, err := x.record(ref)
	if err != nil {
		return nil, 0, err
	}

	parsed, err := parseHistJobRecordOf(rec, ref)
	if err != nil {
		return nil, 0, err
	}

	job, err := jobOfFlat(parsed.spec, parsed.state, ch)

	return job, parsed.seq, err
}

// parseHistJobRecordOf is parseHistJobRecord of rec, the record ref names,
// which is errStoreCorrupt if it is not ref's key's.
func parseHistJobRecordOf(rec []byte, ref histRef) (histJobRecord, error) {
	parsed, err := parseHistJobRecord(rec)
	if err == nil && parsed.key != ref.entry.key {
		err = fmt.Errorf("%w: the record of key %s in history segment %08x is of key %s", errStoreCorrupt,
			ref.entry.key, ref.seg.n, parsed.key)
	}

	return parsed, err
}

// record returns the record ref names, counting the block it reads.
func (x *histIndex) record(ref histRef) ([]byte, error) {
	f, err := historyOpenFile(x.dir, ref.seg)
	if err != nil {
		return nil, err
	}

	x.blockReads.Add(1)

	rec, err := wal.ReadAt(f, wal.Ref{Off: ref.seg.blockOff(ref.entry.block), Idx: ref.entry.idx})
	if errors.Is(err, wal.ErrBadRef) {
		err = fmt.Errorf("%w: history segment %08x: %w", errStoreCorrupt, ref.seg.n, err)
	}

	return rec, errors.Join(err, f.Close())
}

// section returns section of x's segment n's footer, as a footer holding only
// it, through x's footer cache.
func (x *histIndex) section(n uint32, section histSection) (*histFooter, error) {
	return x.footers.get(histSectionKey{n: n, section: section}, func() (*histFooter, int64, error) {
		footer, _, _, err := readHistFooter(x.dir, n)
		if err != nil {
			return nil, 0, err
		}

		only, size := footer.only(section)

		return only, size, nil
	})
}

// get returns key's value from the cache, or from read, which also returns its
// memory size, caching it, and dropping the least recently used values until
// the cache is back within its size. It does not hold the cache's lock while
// it reads.
func (c *histLRU[K, V]) get(key K, read func() (V, int64, error)) (V, error) {
	if value, ok := c.cached(key); ok {
		return value, nil
	}

	c.reads.Add(1)

	value, size, err := read()
	if err != nil {
		return value, err
	}

	c.put(key, value, size)

	return value, nil
}

// repGroupPosting returns the keys of the rglookups under repGroup in x's
// segment n, sorted, from its postings frame through x's footer cache.
func (x *histIndex) repGroupPosting(n uint32, repGroup string) ([]logKey, error) {
	seg, found := x.segment(n)
	if !found {
		return nil, fmt.Errorf("%w: %08x", errHistSegmentNotIndexed, n)
	}

	off, ok := seg.postings[repGroup]
	if !ok {
		// Unreachable through its callers, which ask only of the segments
		// x.repGroups lists for repGroup, built from those segments'
		// postings; without this check it would read a posting at offset 0,
		// where there is none.
		return nil, nil
	}

	// cloned, as the cache keeps its key, and repGroup can alias a record
	name := strings.Clone(repGroup)
	key := histSectionKey{n: n, section: histSectionRepGroups, name: name}

	footer, err := x.footers.get(key, func() (*histFooter, int64, error) {
		keys, err := readHistPosting(x.dir, n, off)
		if err != nil {
			return nil, 0, err
		}

		only := &histFooter{repGroups: []histPosting{{name: name, keys: keys}}}

		return only, only.memSize(len(repGroup)), nil
	})
	if err != nil {
		return nil, err
	}

	return footer.repGroups[0].keys, nil
}

// segment returns x's sealed segment n, and whether x holds it.
func (x *histIndex) segment(n uint32) (*histSegment, bool) {
	i, found := slices.BinarySearchFunc(x.segs, n, func(seg *histSegment, n uint32) int {
		return cmp.Compare(seg.n, n)
	})
	if !found {
		return nil, false
	}

	return x.segs[i], true
}

// reverseDeps calls fn with the key of each reverse dep group posting under
// depGroup in x's segments that no modify has dropped since, as bbolt's
// reverseDepgroupToKey would have held it: valid as an rglookup is (spec D2),
// whichever segment holds its key's record. A key with postings in more than
// one segment is given more than once.
func (x *histIndex) reverseDeps(depGroup string, fn func(k logKey)) error {
	if err := x.validRevDepPostings(x.revDeps[depGroup], depGroup, fn); err != nil {
		return err
	}

	if x.open != nil {
		for _, k := range x.open.reverseDeps(depGroup) {
			fn(k)
		}
	}

	return nil
}

// droppedSince reports whether a modify in a segment after sealed segment n,
// sealed or open, dropped k's rglookups and reverse dep group postings. One in
// segment n itself dropped only those before it, which the segment does not
// hold.
func (x *histIndex) droppedSince(k logKey, n uint32) bool {
	if d, ok := x.dropped[k]; ok && d > n {
		return true
	}

	return x.open != nil && x.open.dropped(k)
}

// lookedUpUnder reports whether an rglookup under repGroup in x's segments,
// not since dropped by a modify, is of k.
func (x *histIndex) lookedUpUnder(k logKey, repGroup string) (bool, error) {
	for _, n := range x.repGroups[repGroup] {
		keys, err := x.repGroupPosting(n, repGroup)
		if err != nil {
			return false, err
		}

		if _, found := slices.BinarySearchFunc(keys, k, compareLogKeys); found && !x.droppedSince(k, n) {
			return true, nil
		}
	}

	return x.open != nil && x.open.lookedUpUnder(k, repGroup), nil
}

// endedSince calls fn with the ref of each history entry in x's segments, in
// segment order, the open one last, whose end time is at or after cutoff as
// the endTimeToKey index orders them (see endTimeSeekKey), and its end time,
// as UnixNano. Sealed segments ending before cutoff are skipped unread.
func (x *histIndex) endedSince(cutoff time.Time, fn func(ref histRef, end int64)) error {
	seek := endTimeSeekKey(cutoff)
	since := func(end int64) bool { return bytes.Compare(endTimeToBytes(end), seek) >= 0 }

	for _, seg := range x.segs {
		if len(seg.keys) == 0 || !since(seg.endMax) {
			continue
		}

		footer, err := x.section(seg.n, histSectionEndTimes)
		if err != nil {
			return err
		}

		ends := footer.endTimes
		for _, e := range ends[sort.Search(len(ends), func(i int) bool { return since(ends[i].end) }):] {
			entry := histKeyEntry{key: e.key, block: e.block, idx: e.idx}
			fn(histRef{seg: seg, entry: entry}, e.end)
		}
	}

	x.openEndedSince(since, fn)

	return nil
}

// openEndedSince is endedSince of x's open segment, if it has one, whose
// entries' end times since accepts.
func (x *histIndex) openEndedSince(since func(end int64) bool, fn func(ref histRef, end int64)) {
	if x.open == nil {
		return
	}

	for _, e := range x.open.endedSince(since) {
		fn(histRef{seg: x.open.seg, entry: histKeyEntry{key: e.key, block: e.block, idx: e.idx}}, e.end)
	}
}

// eachRecord calls fn with the completed-job record each of refs names, once
// for each record, decompressing each block once, in the order the records
// are in x's segments, not refs' order, until fn returns an error. rec aliases
// the block it is in, which fn must copy anything of to keep. It sorts refs.
func (x *histIndex) eachRecord(refs []histRef, fn func(rec histJobRecord) error) error {
	slices.SortFunc(refs, compareHistRefs)
	refs = slices.CompactFunc(refs, func(a, b histRef) bool { return compareHistRefs(a, b) == 0 })

	for len(refs) > 0 {
		n := histRun(refs, func(r histRef) bool { return r.seg == refs[0].seg })
		if err := x.eachRecordOf(refs[:n], fn); err != nil {
			return err
		}

		refs = refs[n:]
	}

	return nil
}

// compareHistRefs orders refs by segment, block and index in the block.
func compareHistRefs(a, b histRef) int {
	return cmp.Or(cmp.Compare(a.seg.n, b.seg.n), cmp.Compare(a.entry.block, b.entry.block),
		cmp.Compare(a.entry.idx, b.entry.idx))
}

// histRun returns how many of refs, from the first, same says are like it.
func histRun(refs []histRef, same func(r histRef) bool) int {
	n := 1
	for n < len(refs) && same(refs[n]) {
		n++
	}

	return n
}

// eachRecordOf is eachRecord of refs, sorted and all of one segment. Unless
// x's block cache holds every block they are in, it reads and decompresses up
// to histReadAhead of the blocks at once, ahead of the one whose records it is
// giving fn, as decompressing them is most of the time of a query decoding a
// rep group's every job (spec D3).
func (x *histIndex) eachRecordOf(refs []histRef, fn func(rec histJobRecord) error) error {
	seg := refs[0].seg

	f, err := historyOpenFile(x.dir, seg)
	if err != nil {
		return err
	}

	var blocks [][]histRef

	for len(refs) > 0 {
		n := histRun(refs, func(r histRef) bool { return r.entry.block == refs[0].entry.block })
		blocks = append(blocks, refs[:n])
		refs = refs[n:]
	}

	ahead := histReadAhead
	if x.allCached(blocks) {
		ahead = 1
	}

	err = eachInOrder(len(blocks), ahead, func(i int) ([]byte, error) {
		return x.blockRecords(f, blocks[i][0])
	}, func(i int, frames []byte) error {
		return x.eachBlockRecord(frames, blocks[i], fn)
	})

	return errors.Join(err, f.Close())
}

// allCached reports whether x's block cache holds the block of each of blocks,
// the refs of each block read, of one segment, when reading ahead would only
// add the cost of starting a goroutine per block.
func (x *histIndex) allCached(blocks [][]histRef) bool {
	for _, refs := range blocks {
		if _, ok := x.blocks.cached(histBlockKey{n: refs[0].seg.n, off: refs[0].seg.blockOff(refs[0].entry.block)}); !ok {
			return false
		}
	}

	return true
}

// blockRecords returns the records of the block ref names, in f, its
// segment's file, as wal.ReadRecords gives them, through x's block cache.
// They are shared with every other reader of the block: none may change them.
func (x *histIndex) blockRecords(f *os.File, ref histRef) ([]byte, error) {
	off := ref.seg.blockOff(ref.entry.block)

	frames, err := x.blocks.get(histBlockKey{n: ref.seg.n, off: off}, func() ([]byte, int64, error) {
		bufs := histReadBufs.Get().(*wal.FrameBuffers) //nolint:forcetypeassert,errcheck // only these are put

		frames, err := wal.ReadRecords(f, off, bufs)

		if bufs.Size() <= readBufsMax {
			histReadBufs.Put(bufs)
		}

		return frames, int64(cap(frames)), err
	})
	if errors.Is(err, wal.ErrBadRef) {
		err = fmt.Errorf("%w: history segment %08x: %w", errStoreCorrupt, ref.seg.n, err)
	}

	return frames, err
}

// eachBlockRecord calls fn with the record each of refs names, all of one
// block, whose records frames are, sorted by index.
func (x *histIndex) eachBlockRecord(frames []byte, refs []histRef, fn func(rec histJobRecord) error) error {
	x.blockReads.Add(1)

	next := 0

	err := wal.EachRecord(frames, wal.Ref{}, func(ref wal.Ref, rec []byte) error {
		if next == len(refs) || ref.Idx != refs[next].entry.idx {
			return nil
		}

		parsed, err := parseHistJobRecordOf(rec, refs[next])
		if err != nil {
			return err
		}

		next++

		return fn(parsed)
	})
	if err == nil && next < len(refs) {
		err = fmt.Errorf("%w: history segment %08x: %w: no record %d in its block", errStoreCorrupt,
			refs[0].seg.n, wal.ErrBadRef, refs[next].entry.idx)
	}

	return err
}

// segs returns s's published index of its history segments.
func (s *logStore) segs() *histIndex {
	return s.segments.Load()
}

// refUsage is the usage of the history entry ref names.
type refUsage struct {
	ref   histRef
	usage completeJobUsage
}

// segUsages reads the usage a detailed status summary adds of history entries
// in a read's segments: from their segments' facets, decoding no spec and
// reading no record block, but for an entry its facets hold no class of (see
// store_facets.go), whose usage it reads from its record, those of all of
// keys at once, each block once, when the first is asked for.
type segUsages struct {
	r      *historyRead
	keys   []logKey
	facets *histFacetReader
	read   map[logKey]refUsage
}

// usage returns the usage of the history entry ref names, of key k. An entry
// that changed after the first was asked for (a key live then, archived since,
// or moved by a fold) has its record read alone: reads do not hold s.mu.
func (u *segUsages) usage(k logKey, ref histRef) (completeJobUsage, error) {
	usage, ok, err := u.facets.usage(ref)
	if ok || err != nil {
		return usage, err
	}

	if u.read == nil {
		if err = u.readUnindexed(); err != nil {
			return completeJobUsage{}, err
		}
	}

	if got, found := u.read[k]; found && sameHistRecord(got.ref, ref) {
		return got.usage, nil
	}

	err = u.r.segs.eachRecord([]histRef{ref}, func(rec histJobRecord) error {
		usage, err = recordUsage(rec)

		return err
	})

	return usage, err
}

// recordUsage returns the usage of the completed-job record rec, decoding its
// run state alone.
func recordUsage(rec histJobRecord) (completeJobUsage, error) {
	var rs logRunState
	if err := decodeFlatRunState(rec.state, &rs); err != nil {
		return completeJobUsage{}, err
	}

	return completeJobUsage{PeakRAM: rs.PeakRAM, PeakDisk: rs.PeakDisk, StartTime: rs.StartTime,
		EndTime: rs.EndTime, CPUtime: rs.CPUtime, State: ownedJobState(rs.State)}, nil
}

// readUnindexed reads into u.read the usage of each of u's keys' entries in
// its read's segments, but those of live keys, whose segment's facets hold no
// class of, from their records, reading each block once and decoding no spec.
func (u *segUsages) readUnindexed() error {
	u.read = make(map[logKey]refUsage)

	var refs []histRef

	for _, ref := range u.r.segRefs(u.keys, true) {
		if _, _, ok, err := u.facets.indexed(ref); err != nil {
			return err
		} else if !ok {
			refs = append(refs, ref)
			u.read[ref.entry.key] = refUsage{ref: ref}
		}
	}

	return u.r.segs.eachRecord(refs, func(rec histJobRecord) error {
		usage, err := recordUsage(rec)

		got := u.read[rec.key]
		got.usage = usage
		u.read[rec.key] = got

		return err
	})
}

// newSegUsages returns the segUsages of r's entries of keys.
func (r *historyRead) newSegUsages(keys []logKey) *segUsages {
	return &segUsages{r: r, keys: keys, facets: newHistFacetReader(r.segs)}
}

// ownedJobState returns state, as a constant if it is a complete job's, else
// as a copy, so that it does not alias the buffer state was decoded from.
func ownedJobState(state JobState) JobState {
	if state == JobStateComplete {
		return JobStateComplete
	}

	return JobState(strings.Clone(string(state)))
}

// hasHistory reports whether k has a history entry in s's in-memory history
// key index or its segments. The caller holds s.mu.
func (s *logStore) hasHistory(k logKey) bool {
	return s.state.hasHistoryEntry(k)
}

// addSegment publishes, in place of s's index of its history segments, one
// that also holds sealed segment n, which must be after every sealed segment
// it holds, in place of the open one if that is segment n, and makes the
// learned requirements of each req group it gives a sample neither history nor
// the index held stale. Queries that took the old
// index go on reading it. One add is made at a time.
func (s *logStore) addSegment(n uint32) error {
	s.segMu.Lock()
	defer s.segMu.Unlock()

	x, added, err := s.segs().withSegment(n)
	if err != nil {
		return err
	}

	stale := sampleReqGroups(added)

	// Publish before invalidating: a load of a stale req group's learned
	// requirements between an invalidation and the publish would read the old
	// index and cache the result as current, which nothing would invalidate
	// again.
	s.segments.Store(x)
	callHook(&logSamplesPublishedHook)

	for _, reqGroup := range stale {
		s.reqStats.invalidate(reqGroup)
	}

	return nil
}
