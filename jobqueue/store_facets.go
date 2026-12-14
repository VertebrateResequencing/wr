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
// record itself only if it returns it, and the usage a detailed status
// summary adds of it, so that the summary reads no record. A sealed segment
// holds them in one plain frame for each histFacetBlocks of its blocks, before
// its footer, which holds their offsets; the open segment holds them in its
// footer builder, from its fold frames. Each record's facets are its State,
// Exitcode, FailReason and Lost, as an index into a table of the distinct
// ones, a class, its StartTime and EndTime as UnixNano and the zones a flat
// time keeps them in, and its PeakRAM, PeakDisk and CPUtime.

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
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
	// index, class, start, end, their zones, and its usage) take.
	histMinClassBytes = 4
	histMinFacetBytes = 10

	// histZeroNano is the facets start time of the zero time, whose UnixNano
	// is undefined, as a job that never started has. No other start time is
	// held as it (see histFacetTimes). An end time is held as its UnixNano
	// alone, as the end time index orders by it.
	histZeroNano = math.MinInt64
)

// errHistFacetsMalformed is the error of parsing bytes that are not a facets
// frame a segment writer writes.
var errHistFacetsMalformed = errors.New("malformed history segment facets frame")

// histClassesInterned holds each histClass internedHistClass has given, by
// value, so that an overlay entry holds its class as a pointer every entry
// of the class shares (see logHistory). Classes are few, and the same for
// every store.
var histClassesInterned = struct { //nolint:gochecknoglobals // see above
	sync.RWMutex

	byValue map[histClass]*histClass
}{byValue: make(map[histClass]*histClass)}

// histFacetTimes returns start and end as facets times, their UnixNano, but
// histZeroNano for a zero start, and whether both are exact: those before
// 1678 or after 2262, but a zero start, are not, whose records a query reads.
func histFacetTimes(start, end time.Time) (int64, int64, bool) {
	exact := func(t time.Time, n int64) bool { return time.Unix(0, n).Equal(t) }

	e := end.UnixNano()
	if start.IsZero() {
		return histZeroNano, e, exact(end, e)
	}

	s := start.UnixNano()

	return s, e, s != histZeroNano && exact(start, s) && exact(end, e)
}

// histZones returns the zones a flat record keeps start and end in.
func histZones(start, end time.Time) (int16, int16) {
	return int16(flatZoneMinutes(start)), int16(flatZoneMinutes(end)) //nolint:gosec // 14-bit (see bincZoneMinutes)
}

// histUsage is what a detailed status summary adds of a completed job beyond
// its facets' class and times (see completeJobUsage): its PeakRAM, PeakDisk
// and CPUtime.
type histUsage struct {
	ram, disk, cpu int64
}

// histUsageOf returns job's histUsage.
func histUsageOf(job *Job) histUsage {
	return histUsage{ram: int64(job.PeakRAM), disk: job.PeakDisk, cpu: int64(job.CPUtime)}
}

// histClass is what a limited status query groups a completed job by.
type histClass struct {
	state      JobState
	exitcode   int
	failReason string
	lost       bool
}

// runStateClass returns the histClass of a job of run state rs.
func runStateClass(rs *jobRunState) histClass {
	return histClass{state: rs.State, exitcode: rs.Exitcode, failReason: rs.FailReason, lost: rs.Lost}
}

// internedHistClass returns the one *histClass of cl's value, its strings its
// own.
func internedHistClass(cl histClass) *histClass {
	histClassesInterned.RLock()
	held, ok := histClassesInterned.byValue[cl]
	histClassesInterned.RUnlock()

	if ok {
		return held
	}

	histClassesInterned.Lock()
	defer histClassesInterned.Unlock()

	if held, ok = histClassesInterned.byValue[cl]; !ok {
		owned := cl.owned()
		held = &owned
		histClassesInterned.byValue[owned] = held
	}

	return held
}

// histClassOf returns job's histClass.
func histClassOf(job *Job) histClass {
	return histClass{state: job.State, exitcode: job.Exitcode, failReason: job.FailReason, lost: job.Lost}
}

// owned returns cl with strings of its own, so that holding it keeps no
// record, frame or footer it was read from in memory.
func (cl histClass) owned() histClass {
	cl.state, cl.failReason = ownedJobState(cl.state), strings.Clone(cl.failReason)

	return cl
}

// class returns the index of cl in b's classes, adding it, its strings its
// own, if b does not hold it.
func (b *histFooterBuilder) class(cl histClass) uint32 {
	if i := b.lastClass; int(i) < len(b.classes) && b.classes[i] == cl {
		return i
	}

	if i, ok := b.classIdx[cl]; ok {
		b.lastClass = i

		return i
	}

	cl = cl.owned()
	i := uint32(len(b.classes)) //nolint:gosec // at most one a record
	b.classes = append(b.classes, cl)
	b.classIdx[cl] = i
	b.lastClass = i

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

// facetEntry returns the facets entry of k's record in o, and its class, if
// o's key index entry of k is entry and has a class, else false.
func (o *histOpen) facetEntry(k logKey, entry histKeyEntry) (histFacetEntry, histClass, bool) {
	o.mu.RLock()
	defer o.mu.RUnlock()

	j, ok := o.foot.job(k)
	if !ok || j.block != entry.block || j.idx != entry.idx || j.class == histClassUnknown {
		return histFacetEntry{}, histClass{}, false
	}

	return j.facetEntry(), o.foot.classes[j.class], true
}

// histFacetEntry is the facets of the completed-job record at index idx of a
// segment's block numbered block.
type histFacetEntry struct {
	block, idx, class  uint32
	startZone, endZone int16
	start, end         int64
	usage              histUsage
}

// parseHistFacetEntry reads a facets frame's entry.
func parseHistFacetEntry(r *flatReader) histFacetEntry {
	var e histFacetEntry

	e.block, e.idx, e.class = r.u32(), r.u32(), r.u32()
	e.start, e.end = r.varint(), r.varint()
	e.startZone, e.endZone = histZone(r), histZone(r)
	e.usage = histUsage{ram: r.varint(), disk: r.varint(), cpu: r.varint()}

	return e
}

// facets returns e's archivedJobFacets, of class cl.
func (e *histFacetEntry) facets(cl histClass) archivedJobFacets {
	return archivedJobFacets{StartTime: histFacetStart(e.start, e.startZone), EndTime: histFacetEnd(e.end, e.endZone),
		State: cl.state, Exitcode: cl.exitcode, FailReason: cl.failReason, Lost: cl.lost}
}

// histFacetStart returns the time a flat record holds of facets start time
// nano in zone (see flatZoneMinutes).
func histFacetStart(nano int64, zone int16) time.Time {
	if nano == histZeroNano {
		return inFlatZone(time.Time{}, int64(zone))
	}

	return histFacetEnd(nano, zone)
}

// histFacetEnd returns the time a flat record holds of facets end time nano
// in zone.
func histFacetEnd(nano int64, zone int16) time.Time {
	return inFlatZone(time.Unix(0, nano), int64(zone))
}

// completeUsage returns the completeJobUsage of e, of class cl.
func (e *histFacetEntry) completeUsage(cl histClass) completeJobUsage {
	return completeJobUsage{PeakRAM: int(e.usage.ram), PeakDisk: e.usage.disk,
		StartTime: histFacetStart(e.start, e.startZone), EndTime: histFacetEnd(e.end, e.endZone),
		CPUtime: time.Duration(e.usage.cpu), State: cl.state}
}

// compareFacetEntries orders entries by block, then index.
func compareFacetEntries(a, b histFacetEntry) int {
	return cmp.Or(cmp.Compare(a.block, b.block), cmp.Compare(a.idx, b.idx))
}

// classified returns c's entry of the record at index idx of block and its
// class, and whether c has them: false for an entry of no class.
func (c *histFacetCluster) classified(block, idx uint32) (histFacetEntry, histClass, bool) {
	e, found := c.entry(block, idx)
	if !found || e.class == histClassUnknown {
		return histFacetEntry{}, histClass{}, false
	}

	return e, c.classes[e.class], true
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

		fe := e.facetEntry()
		fe.class = class
		clusters[i].entries = append(clusters[i].entries, fe)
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
		c.entries[i] = parseHistFacetEntry(&r)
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
// entry's block, index and class, and its varint start, end, start zone, end
// zone, PeakRAM, PeakDisk and CPUtime].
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

		for _, n := range [...]int64{e.start, e.end, int64(e.startZone), int64(e.endZone), e.usage.ram,
			e.usage.disk, e.usage.cpu} {
			dst = binary.AppendVarint(dst, n)
		}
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
	e, cl, found := c.classified(block, idx)
	if !found {
		return archivedJobFacets{}, false
	}

	return e.facets(cl), true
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
	if e, cl, ok, err := f.indexed(ref); ok || err != nil {
		return e.facets(cl), err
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

// usage returns the completeJobUsage of the record ref names from its
// segment's facets, and whether they hold it.
func (f *histFacetReader) usage(ref histRef) (completeJobUsage, bool, error) {
	e, cl, ok, err := f.indexed(ref)
	if !ok || err != nil {
		return completeJobUsage{}, false, err
	}

	return e.completeUsage(cl), true, nil
}

// indexed returns the facets entry of the record ref names in its segment's
// facets, and its class, and whether they hold them.
func (f *histFacetReader) indexed(ref histRef) (histFacetEntry, histClass, bool, error) {
	seg := ref.seg
	if seg.open != nil {
		e, cl, ok := seg.open.facetEntry(ref.entry.key, ref.entry)

		return e, cl, ok, nil
	}

	cluster := ref.entry.block / histFacetBlocks
	if int(cluster) >= len(seg.facetOffs) || seg.facetOffs[cluster] == 0 {
		return histFacetEntry{}, histClass{}, false, nil
	}

	key := histSectionKey{n: seg.n, section: histSectionFacets, cluster: cluster}

	c, ok := f.clusters[key]
	if !ok {
		footer, err := f.x.footers.get(key, func() (*histFooter, int64, error) {
			return f.x.readFacetCluster(seg, cluster)
		})
		if err != nil {
			return histFacetEntry{}, histClass{}, false, err
		}

		c = &footer.facets[0]
		f.clusters[key] = c
	}

	e, cl, found := c.classified(ref.entry.block, ref.entry.idx)

	return e, cl, found, nil
}

// histZone reads a varint zone, as a flat time keeps one (see
// flatZoneMinutes), marking r bad if it is not one.
func histZone(r *flatReader) int16 {
	minutes := r.varint()
	if bincZoneMinutes(int(minutes*secondsPerMinute)) != minutes {
		r.bad = true

		return 0
	}

	return int16(minutes) //nolint:gosec // 14-bit, checked above
}

// jobClass returns the index of j's class in b's classes, adding it, or
// histClassUnknown if j's times are not exact as facets times.
func (b *histFooterBuilder) jobClass(j *histFoldJob) uint32 {
	if !j.exact {
		return histClassUnknown
	}

	return b.class(j.class)
}
