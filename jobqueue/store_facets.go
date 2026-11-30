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

// This file is the facets of a history segment's completed-job records (spec
// D2, D3): of each record its key index entry names, the archivedJobFacets a
// limited status query groups and orders it by, so that the query reads the
// record itself only if it returns it. A sealed segment holds them in one
// plain frame for each histFacetBlocks of its blocks, before its footer, which
// holds their offsets; the open segment holds them in its footer builder, from
// its fold frames. Each record's facets are its State, Exitcode, FailReason
// and Lost, as an index into a table of the distinct ones, a class, and its
// StartTime and EndTime as UnixNano.

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unsafe"
)

const (
	// histFacetBlocks is how many of a segment's blocks' records one facets
	// frame holds: about 800 records, so a query reading the facets of a few
	// records of a rep group reads tens of kilobytes, not the segment's
	// whole, while a segment of 4,000 blocks needs only 250 offsets.
	histFacetBlocks = 16

	// histClassUnknown is the class of a record whose StartTime or EndTime
	// UnixNano cannot hold, whose facets a query reads from the record.
	histClassUnknown = math.MaxUint32

	// histRecFacets is the first byte of a facets frame, and histRecPosting
	// of a rep group postings frame, so that neither is read as a fold frame.
	histRecPosting byte = 4
	histRecFacets  byte = 5

	// histMinClassBytes and histMinFacetBytes are the fewest bytes a facets
	// frame's class (state, exitcode, fail reason and lost) and entry (block,
	// index, class, start and end) take.
	histMinClassBytes = 4
	histMinFacetBytes = 5
)

// errHistFacetsMalformed is the error of parsing bytes that are not a facets
// frame a segment writer writes.
var errHistFacetsMalformed = errors.New("malformed history segment facets frame")

// histFacetTimes returns start and end as UnixNano, and whether both are times
// UnixNano holds exactly: those before 1678 or after 2262, the zero time
// among them, are not, whose records a query reads.
func histFacetTimes(start, end time.Time) (int64, int64, bool) {
	exact := func(t time.Time) bool { return time.Unix(0, t.UnixNano()).Equal(t) }

	return start.UnixNano(), end.UnixNano(), exact(start) && exact(end)
}

// histClass is what a limited status query groups a completed job by.
type histClass struct {
	state      JobState
	exitcode   int
	failReason string
	lost       bool
}

// histClassOf returns job's histClass.
func histClassOf(job *Job) histClass {
	return histClass{state: job.State, exitcode: job.Exitcode, failReason: job.FailReason, lost: job.Lost}
}

// class returns the index of cl in b's classes, adding it, its strings cloned,
// if b does not hold it.
func (b *histFooterBuilder) class(cl histClass) uint32 {
	if i, ok := b.classIdx[cl]; ok {
		return i
	}

	cl.state, cl.failReason = JobState(strings.Clone(string(cl.state))), strings.Clone(cl.failReason)
	i := uint32(len(b.classes)) //nolint:gosec // at most one a record
	b.classes = append(b.classes, cl)
	b.classIdx[cl] = i

	return i
}

// localClass returns the index in c's classes of classes[global], adding it if
// c does not hold it, noting which in local.
func localClass(local map[uint32]uint32, c *histFacetCluster, classes []histClass, global uint32) uint32 {
	if i, ok := local[global]; ok {
		return i
	}

	i := uint32(len(c.classes)) //nolint:gosec // at most one an entry
	c.classes = append(c.classes, classes[global])
	local[global] = i

	return i
}

// histFacetEntry is the facets of the completed-job record at index idx of a
// segment's block numbered block.
type histFacetEntry struct {
	block, idx, class uint32
	start, end        int64
}

// compareFacetEntries orders entries by block, then index.
func compareFacetEntries(a, b histFacetEntry) int {
	return cmp.Or(cmp.Compare(a.block, b.block), cmp.Compare(a.idx, b.idx))
}

// facetClusters returns the facets frames of jobs, a frozen key index of a
// segment of nblocks blocks, one for each histFacetBlocks of its blocks, empty
// if none of jobs' records is in them.
func (b *histFooterBuilder) facetClusters(jobs []histBuiltEntry, nblocks int) []histFacetCluster {
	for _, e := range jobs {
		nblocks = max(nblocks, int(e.block)+1)
	}

	clusters := make([]histFacetCluster, (nblocks+histFacetBlocks-1)/histFacetBlocks)
	local := make([]map[uint32]uint32, len(clusters))

	for _, e := range jobs {
		i := e.block / histFacetBlocks
		class := uint32(histClassUnknown)

		if e.class != histClassUnknown {
			if local[i] == nil {
				local[i] = make(map[uint32]uint32)
			}

			class = localClass(local[i], &clusters[i], b.classes, e.class)
		}

		clusters[i].entries = append(clusters[i].entries, histFacetEntry{block: e.block, idx: e.idx, class: class,
			start: e.start, end: e.end})
	}

	for i := range clusters {
		slices.SortFunc(clusters[i].entries, compareFacetEntries)
	}

	return clusters
}

// histFacetCluster is a facets frame: the facets of the records of
// histFacetBlocks consecutive blocks that a key index entry names, sorted by
// block and index, with the classes they index.
type histFacetCluster struct {
	classes []histClass
	entries []histFacetEntry
}

// parseHistFacetCluster returns the facets frame rec, its strings its own, or
// errHistFacetsMalformed if rec is not one whose entries are sorted and index
// its classes.
func parseHistFacetCluster(rec []byte) (*histFacetCluster, error) {
	if len(rec) == 0 || rec[0] != histRecFacets {
		return nil, errHistFacetsMalformed
	}

	r := flatReader{b: rec, off: 1}
	c := &histFacetCluster{classes: make([]histClass, histCount(&r, histMinClassBytes))}

	for i := range c.classes {
		cl := &c.classes[i]
		cl.state = JobState(strings.Clone(r.str()))
		cl.exitcode = int(r.varint())
		cl.failReason = strings.Clone(r.str())
		cl.lost = r.u8() != 0
	}

	c.entries = make([]histFacetEntry, histCount(&r, histMinFacetBytes))

	for i := range c.entries {
		e := &c.entries[i]
		e.block, e.idx = uint32(r.uvarint()), uint32(r.uvarint()) //nolint:gosec // a block's records are few
		e.class = uint32(r.uvarint())                             //nolint:gosec // checked by wellFormed
		e.start, e.end = r.varint(), r.varint()
	}

	if r.end() != nil || !c.wellFormed() {
		return nil, errHistFacetsMalformed
	}

	return c, nil
}

// readHistFacetCluster reads the facets frame at off in sealed segment n of
// dir.
func readHistFacetCluster(dir string, n uint32, off uint64) (*histFacetCluster, error) {
	rec, err := readHistSection(dir, n, off)
	if err != nil {
		return nil, err
	}

	c, err := parseHistFacetCluster(rec)
	if err != nil {
		return nil, fmt.Errorf("%w: history segment %08x: its facets at %d: %w", errStoreCorrupt, n, off, err)
	}

	return c, nil
}

// encode returns c's facets frame record: [histRecFacets][class count][each
// class's state, varint exitcode, fail reason, lost byte][entry count][each
// entry's block, index and class, and its varint start and end].
func (c *histFacetCluster) encode() []byte {
	dst := []byte{histRecFacets}
	dst = binary.AppendUvarint(dst, uint64(len(c.classes)))

	for _, cl := range c.classes {
		dst = appendFlatStrings(dst, string(cl.state))
		dst = binary.AppendVarint(dst, int64(cl.exitcode))
		dst = appendFlatStrings(dst, cl.failReason)
		dst = append(dst, flatFlags(cl.lost))
	}

	dst = binary.AppendUvarint(dst, uint64(len(c.entries)))

	for _, e := range c.entries {
		dst = binary.AppendUvarint(dst, uint64(e.block))
		dst = binary.AppendUvarint(dst, uint64(e.idx))
		dst = binary.AppendUvarint(dst, uint64(e.class))
		dst = binary.AppendVarint(dst, e.start)
		dst = binary.AppendVarint(dst, e.end)
	}

	return dst
}

// wellFormed reports whether c's entries are in strictly ascending order and
// each names one of its classes or histClassUnknown.
func (c *histFacetCluster) wellFormed() bool {
	badClass := func(e histFacetEntry) bool { return e.class != histClassUnknown && int(e.class) >= len(c.classes) }

	return strictlySorted(c.entries, compareFacetEntries) && !slices.ContainsFunc(c.entries, badClass)
}

// memSize returns about how many bytes of memory c holds.
func (c *histFacetCluster) memSize() int {
	size := len(c.entries)*int(unsafe.Sizeof(histFacetEntry{})) + len(c.classes)*int(unsafe.Sizeof(histClass{}))

	for _, cl := range c.classes {
		size += len(cl.state) + len(cl.failReason)
	}

	return size
}

// facets returns the facets of the record at index idx of block, and whether c
// has them.
func (c *histFacetCluster) facets(block, idx uint32) (archivedJobFacets, bool) {
	e, found := c.entry(block, idx)
	if !found || e.class == histClassUnknown {
		return archivedJobFacets{}, false
	}

	return histFacets(c.classes[e.class], e.start, e.end), true
}

// histFacets returns the archivedJobFacets of a record of class cl that started
// and ended at start and end, as UnixNano.
func histFacets(cl histClass, start, end int64) archivedJobFacets {
	return archivedJobFacets{StartTime: time.Unix(0, start).UTC(), EndTime: time.Unix(0, end).UTC(), State: cl.state,
		Exitcode: cl.exitcode, FailReason: cl.failReason, Lost: cl.lost}
}

// entry returns c's entry of the record at index idx of block, and whether c,
// which may be nil, has one.
func (c *histFacetCluster) entry(block, idx uint32) (histFacetEntry, bool) {
	if c == nil {
		return histFacetEntry{}, false
	}

	i, found := slices.BinarySearchFunc(c.entries, histFacetEntry{block: block, idx: idx}, compareFacetEntries)
	if !found {
		return histFacetEntry{}, false
	}

	return c.entries[i], true
}

// readFacetCluster reads facets frame cluster of sealed segment seg, as a
// footer holding only it, and its memory size.
func (x *histIndex) readFacetCluster(seg *histSegment, cluster uint32) (*histFooter, int64, error) {
	c, err := readHistFacetCluster(x.dir, seg.n, seg.facetOffs[cluster])
	if err != nil {
		return nil, 0, err
	}

	return &histFooter{facets: []histFacetCluster{*c}}, int64(c.memSize()), nil
}

// histFacetReader reads the facets of history entries in one query's segment
// index, reading each facets frame at most once for the query, through the
// index's footer cache.
type histFacetReader struct {
	x        *histIndex
	clusters map[histSectionKey]*histFacetCluster
}

// newHistFacetReader returns a histFacetReader of x.
func newHistFacetReader(x *histIndex) *histFacetReader {
	return &histFacetReader{x: x, clusters: make(map[histSectionKey]*histFacetCluster)}
}

// facets returns the facets of the record ref names: from its segment's facets
// if they hold them, else read from the record, a block read.
func (f *histFacetReader) facets(ref histRef) (archivedJobFacets, error) {
	if facets, ok, err := f.indexed(ref); ok || err != nil {
		return facets, err
	}

	rec, err := f.x.record(ref)
	if err != nil {
		return archivedJobFacets{}, err
	}

	parsed, err := parseHistJobRecordOf(rec, ref)
	if err != nil {
		return archivedJobFacets{}, err
	}

	var rs logRunState
	if err = decodeFlatRunState(parsed.state, &rs); err != nil {
		return archivedJobFacets{}, err
	}

	return archivedJobFacets{StartTime: rs.StartTime, EndTime: rs.EndTime, State: ownedJobState(rs.State),
		Exitcode: rs.Exitcode, FailReason: strings.Clone(rs.FailReason), Lost: rs.Lost}, nil
}

// indexed returns the facets of the record ref names from its segment's
// facets, and whether they hold them.
func (f *histFacetReader) indexed(ref histRef) (archivedJobFacets, bool, error) {
	seg := ref.seg
	if seg.open != nil {
		facets, ok := seg.open.facets(ref.entry.key, ref.entry)

		return facets, ok, nil
	}

	cluster := ref.entry.block / histFacetBlocks
	if int(cluster) >= len(seg.facetOffs) || seg.facetOffs[cluster] == 0 {
		return archivedJobFacets{}, false, nil
	}

	key := histSectionKey{n: seg.n, section: histSectionFacets, cluster: cluster}

	c, ok := f.clusters[key]
	if !ok {
		footer, err := f.x.footers.get(key, func() (*histFooter, int64, error) {
			return f.x.readFacetCluster(seg, cluster)
		})
		if err != nil {
			return archivedJobFacets{}, false, err
		}

		c = &footer.facets[0]
		f.clusters[key] = c
	}

	facets, found := c.facets(ref.entry.block, ref.entry.idx)

	return facets, found, nil
}

// jobClass returns the index of j's class in b's classes, adding it, or
// histClassUnknown if j's times are not exact as UnixNano.
func (b *histFooterBuilder) jobClass(j *histFoldJob) uint32 {
	if !j.exact {
		return histClassUnknown
	}

	return b.class(j.class)
}

// facets returns the facets of k's record in o, if o's key index entry of k is
// entry, else false.
func (o *histOpen) facets(k logKey, entry histKeyEntry) (archivedJobFacets, bool) {
	o.mu.RLock()
	defer o.mu.RUnlock()

	j, ok := o.foot.job(k)
	if !ok || j.block != entry.block || j.idx != entry.idx || j.class == histClassUnknown {
		return archivedJobFacets{}, false
	}

	return histFacets(o.foot.classes[j.class], j.start, j.end), true
}
