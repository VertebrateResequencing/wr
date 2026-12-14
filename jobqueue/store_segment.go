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

// This file holds the log store's sealed history segments (spec "Folder and
// history", Phase 2, and D2): immutable NNNNNNNN.hist files of blocks of at
// most checkpointBlockBytes (64KiB) uncompressed (s2, or zstd in segments
// written before 2026-12-03; each block names its codec), each holding
// completed-job and rglookup records, then a plain frame of each rep group's
// rglookups and of the facets of each histFacetBlocks blocks' records (see
// store_facets.go), then a footer frame of the segment's block offsets, the
// folded position it covers, its highest complete seq, those frames' offsets
// and sorted sections equivalent to the bbolt store's history buckets for the
// jobs in it, then a fixed-size trailer: the footer's offset, a CRC of it and
// the magic WRHIST01. A segment is written as NNNNNNNN.hist.tmp, each commit of
// the folder's ending its block and adding a fold frame, a plain frame of the
// footer changes the commit makes, before it syncs, so that recovery keeps the
// .tmp to its last fold frame (see store_seal.go); it is sealed (footer,
// trailer, fsync, rename), so a whole .hist file is never torn: damage anywhere
// in one is corruption. Readers of a sealed segment go by its footer's block
// offsets, passing over its fold frames. The footer builder a writer notes its
// records in, and the helpers sorting items by their logKey, are in
// store_segment_builder.go.

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unsafe"

	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/ugorji/go/codec"
)

const (
	// histFileExt is the extension of a sealed history segment's name,
	// NNNNNNNN.hist.
	histFileExt = ".hist"

	// histTrailerLen is the length of a segment's trailer: the footer's
	// offset, its CRC and the magic.
	histTrailerLen = 8 + 4 + 8

	// histFooterVersion is the first byte of every footer this wr writes; a
	// reader refuses a higher one.
	histFooterVersion byte = 5

	// histRecJob and histRecLookup are the first byte of a segment's
	// completed-job and rglookup records, and histRecFold of a fold frame's
	// (see histFoldDelta).
	histRecJob    byte = 1
	histRecLookup byte = 2
	histRecFold   byte = 3

	// histRecHeader is the length of a segment record's type, seq and key.
	histRecHeader = 1 + 8 + logKeyLen

	// histMinRefBytes, histMinGroupBytes and histMinSampleBytes are the
	// fewest bytes a footer's key or end time entry (a key and three varints),
	// group entry (a name's length and a count or varint) and sample (kind,
	// req group length, value) take, so that a count the footer cannot hold
	// is refused before anything is allocated for it.
	histMinRefBytes    = logKeyLen + 3
	histMinGroupBytes  = 2
	histMinSampleBytes = 3
)

var (
	// histTrailerMagic ends every sealed segment.
	histTrailerMagic = []byte("WRHIST01") //nolint:gochecknoglobals // a constant

	// histCRCTable is the CRC-32C table of a segment trailer's CRC.
	histCRCTable = crc32.MakeTable(crc32.Castagnoli) //nolint:gochecknoglobals // a constant table

	// errHistFooterMalformed is the error of parsing bytes that are not a
	// footer a segment writer writes.
	errHistFooterMalformed = errors.New("malformed history segment footer")
)

// histBlockCodec is the codec of the record blocks a history segment's writer
// writes: s2 (its default encoder), which decompresses blocks of path-like
// Cmds of 1.4KB to 20KB 2 to 3.7 times as fast as zstd, for segments 13 to 36%
// larger. A query of every job of a rep group decompresses each block holding
// one of its records whole (spec D3), so zstd made that query's first, cold,
// read up to twice as slow as bbolt's (item 15 of
// .docs/bugfixes/261130-phase2-pregate-dd7315c3.md). s2's better and best
// encoders made segments 3 to 12% smaller for no faster query, encoding about
// 1.8 and 23 times as slowly. Each block names its codec, so the zstd blocks
// of segments, and of an open segment's commits, written before 2026-12-03
// read as before. A var so tests can write such a segment.
var histBlockCodec = wal.CodecS2 //nolint:gochecknoglobals // varied by tests

// histSampleKind is which learned requirement a sample is of, as Phase 1's
// history.bolt's jobRAM, jobDisk and jobSecs buckets.
type histSampleKind uint8

const (
	histSampleRAM histSampleKind = iota
	histSampleDisk
	histSampleSecs

	// histSampleKinds is how many kinds there are.
	histSampleKinds
)

// histFoldJob is a completed-job record a segment holds, as its footer notes
// it: its key and seq, its block and index there, and of its job the rep
// group, end time (as Unix seconds and UnixNano), the dep groups it depends
// on, and its facets (see store_facets.go): its start time as a
// facets time, its class, whether its times are exact as facets times, the
// zones of its times and its usage. Its endNano is a facets time too.
type histFoldJob struct {
	key                logKey
	seq                uint64
	block, idx         uint32
	repGroup           string
	endSec, endNano    int64
	deps               []string
	startNano          int64
	class              histClass
	exact              bool
	startZone, endZone int16
	usage              histUsage

	// startT and endT are its job's exact start and end times, which a
	// commit's derivation reads (see histFoldDelta.derive); no fold frame
	// holds them, as recovery derives nothing.
	startT, endT histTime
}

// newHistFoldJob returns c's histFoldJob, at index idx of the block numbered
// block. Its strings are c's job's, so alias the record it was decoded from
// until the builder clones those it keeps.
func newHistFoldJob(c *historyFolded, block, idx uint32) histFoldJob {
	start, end, exact := histFacetTimes(c.job.StartTime, c.job.EndTime)
	startZone, endZone := histZones(c.job.StartTime, c.job.EndTime)

	return histFoldJob{key: c.key, seq: c.seq, block: block, idx: idx, repGroup: c.job.RepGroup,
		endSec: c.job.EndTime.Unix(), endNano: end, deps: c.job.Dependencies.DepGroups(), startNano: start,
		class: histClassOf(c.job), exact: exact, startZone: startZone, endZone: endZone, usage: histUsageOf(c.job),
		startT: histTimeOf(c.job.StartTime), endT: histTimeOf(c.job.EndTime)}
}

// parseHistPostingDir reads the rep group postings offsets section: each rep
// group's name, as a posting without keys, and its postings frame's offset.
func parseHistPostingDir(r *flatReader) ([]histPosting, []uint64) {
	postings := make([]histPosting, histCount(r, histMinGroupBytes))
	offs := make([]uint64, len(postings))

	for i := range postings {
		postings[i].name = r.str()
		offs[i] = r.uvarint()
	}

	return postings, offs
}

// appendPostingDir appends f's rep group postings offsets section to dst:
// each rep group's name and the offset of its postings frame.
func (f *histFooter) appendPostingDir(dst []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(f.repGroups)))

	for i, p := range f.repGroups {
		dst = binary.AppendUvarint(appendFlatStrings(dst, p.name), f.repGroupOffs[i])
	}

	return dst
}

// appendHistOffsets appends to dst the count of offs and the offsets.
func appendHistOffsets(dst []byte, offs []uint64) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(offs)))

	for _, off := range offs {
		dst = binary.AppendUvarint(dst, off)
	}

	return dst
}

// addRemovedDeps notes a removed live job's reverse dep group postings, of a
// removed deps record of seq: k under each of depDeps, as the bbolt store
// kept the postings of a job it removed (see histFooterBuilder.drop for a
// later modify's dropping of them).
func (w *histSegmentWriter) addRemovedDeps(k logKey, seq uint64, depDeps []string) {
	w.pend.removed = append(w.pend.removed, historyRemovedDeps{key: k, seq: seq, depDeps: depDeps})
}

// commit makes what was added since the last commit durable, as covering the
// log up to to: it derives the count deltas and attributions they make (see
// histFoldDelta.derive), ends the block being built, writes a fold frame of
// the footer changes they make, syncs the file, and only then applies them to
// w.open. On error w.open is unchanged, and reset must be called before
// anything more is added.
func (w *histSegmentWriter) commit(to historyPos) error {
	if err := w.pend.derive(w.prior.withOpen(w.dir, w.open), w.open.live); err != nil {
		return err
	}

	if err := w.cw.flush(); err != nil {
		return err
	}

	if err := w.cw.frame(w.pend.encode(to, w.started, w.raw)); err != nil {
		return err
	}

	if err := w.cw.w.Flush(); err != nil {
		return err
	}

	if err := w.f.Sync(); err != nil {
		return err
	}

	w.open.apply(w.cw.offsets[len(w.open.blocks):], &w.pend, histOpenMark{folded: to, raw: w.raw,
		end: int64(w.cw.off)}) //nolint:gosec // an offset
	w.pend = histFoldDelta{}

	return nil
}

// reset discards what was added since the last commit, cutting the file back
// to where that commit left it, so that adding can go on from there after a
// failed commit or seal.
func (w *histSegmentWriter) reset() error {
	_ = w.f.Close() // it may have failed or be closed already; the file is reopened

	f, err := openStoreFile(histSegmentPath(w.dir, w.n)+storeTmpExt, os.O_WRONLY, errStoreNameTaken)
	if err != nil {
		return err
	}

	end := w.open.end
	if err = f.Truncate(end); err == nil {
		_, err = f.Seek(end, io.SeekStart)
	}

	if err != nil {
		return errors.Join(err, f.Close())
	}

	w.f, w.cw = f, newHistSegmentCW(f, w.n, end, slices.Clone(w.open.blocks))
	w.raw, w.pend = w.open.raw, histFoldDelta{}

	return nil
}

// newHistSegmentCW returns the block writer of segment n's file f, appending
// at end, after blocks at offsets.
func newHistSegmentCW(f *os.File, n uint32, end int64, offsets []uint64) *checkpointWriter {
	paced := &backupCopyWriter{f: f, syncEvery: backupCopySyncBytes, keepCached: true, written: end,
		syncedOffset: end}

	off := uint64(end) //nolint:gosec // an offset

	return &checkpointWriter{w: bufio.NewWriter(paced), codec: histBlockCodec, refFile: n, off: off, offsets: offsets}
}

// writeSections writes a frame of each of footer's rep group postings, and of
// each of its facets frames that holds any record's facets, noting their
// offsets in footer.
func (w *histSegmentWriter) writeSections(footer *histFooter) error {
	footer.repGroupOffs = make([]uint64, len(footer.repGroups))

	for i, p := range footer.repGroups {
		footer.repGroupOffs[i] = w.cw.off

		if err := w.cw.frame(appendHistKeyList([]byte{histRecPosting}, p.keys)); err != nil {
			return err
		}
	}

	if err := w.writeAttrs(footer); err != nil {
		return err
	}

	footer.facetOffs = make([]uint64, len(footer.facets))

	for i := range footer.facets {
		if len(footer.facets[i].entries) == 0 {
			continue
		}

		footer.facetOffs[i] = w.cw.off

		if err := w.cw.frame(footer.facets[i].encode()); err != nil {
			return err
		}
	}

	return nil
}

// writeAttrs writes a frame of each of footer's attribution lists, noting its
// offset in footer's attributions directory, which has an entry of each, in
// the same order.
func (w *histSegmentWriter) writeAttrs(footer *histFooter) error {
	for i := range footer.attrLists {
		footer.attrDir[i].off = w.cw.off

		if err := w.cw.frame(encodeHistAttrs(footer.attrLists[i].attrs)); err != nil {
			return err
		}
	}

	return nil
}

// noteFooter calls fn with the footer w's commits have made so far, under its
// lock, for a change no record or fold frame carries: a conversion's rep groups
// and end times that no completed job it converts holds (see storeBuild). Such
// a change is lost unless w is sealed before the store is opened, as recovery
// rebuilds an open segment's footer from its fold frames.
func (w *histSegmentWriter) noteFooter(fn func(b *histFooterBuilder)) {
	w.open.mu.Lock()
	defer w.open.mu.Unlock()

	fn(&w.open.foot)
}

// addConvertedCompletion is addCompletion of a conversion's completed job,
// noting no reverse dep group postings of its Dependencies: the bbolt store
// kept a job's postings in reverseDepgroupToKey alone, deleting them on a
// modify while jobscomplete kept the old Dependencies, so a conversion adds
// that bucket's postings instead (see storeBuild.convertReverseDeps).
func (w *histSegmentWriter) addConvertedCompletion(c *historyFolded) error {
	if err := w.addCompletion(c); err != nil {
		return err
	}

	w.pend.complete[len(w.pend.complete)-1].deps = nil

	return nil
}

// addRecord adds rec, a whole record, to w's blocks, returning the number of
// the block it is in and its index there.
func (w *histSegmentWriter) addRecord(rec []byte) (uint32, uint32, error) {
	ref, err := w.cw.add(rec)
	if err != nil {
		return 0, 0, err
	}

	w.raw += int64(len(rec))

	return uint32(len(w.cw.offsets)), ref.Idx, nil //nolint:gosec // block counts fit
}

// append appends j, as the completed-job record addCompletion writes, to dst.
func (j *histJobRecord) append(dst []byte) []byte {
	dst = appendHistRecHeader(dst, histRecJob, j.seq, j.key)
	dst = binary.AppendUvarint(dst, uint64(len(j.spec)))
	dst = append(dst, j.spec...)

	return append(dst, j.state...)
}

// histSegmentNumbers returns the numbers of the sealed segments in dir,
// ascending.
func histSegmentNumbers(dir string) ([]uint32, error) {
	entries, err := readStoreDir(dir)
	if err != nil {
		return nil, err
	}

	var numbers []uint32

	for _, entry := range entries {
		if n, ok := histSegmentNumber(entry.Name()); ok {
			numbers = append(numbers, n)
		}
	}

	slices.Sort(numbers)

	return numbers, nil
}

// parseHistSamples reads the samples section, marking r bad for a sample of a
// kind there is not.
func parseHistSamples(r *flatReader) []histSample {
	samples := make([]histSample, histCount(r, histMinSampleBytes))

	for i := range samples {
		kind := histSampleKind(r.u8())
		if kind >= histSampleKinds {
			r.bad = true
		}

		samples[i] = histSample{kind: kind, reqGroup: r.str(), value: int(r.varint())}
	}

	return samples
}

// histCount reads a section's count, marking r bad for one the footer cannot
// hold at minBytes an item.
func histCount(r *flatReader, minBytes uint64) int {
	n := r.uvarint()
	if n > r.left()/minBytes {
		r.bad = true

		return 0
	}

	return int(n) //nolint:gosec // at most the footer's length
}

// histKeyEntry is a key's entry in a segment's key index: the seq of its
// complete record and the Ref of its completed-job record, as the index of its
// block among the segment's blocks and its index in that block. It is 32 bytes,
// so a million keys take 32MB (spec D2, test 5). The key is the 16 bytes of the
// job's 32-hex-digit md5 key, so it is exact: no two jobs share an entry.
type histKeyEntry struct {
	key   logKey
	seq   uint64
	block uint32
	idx   uint32
}

// parseHistKeys reads the key section.
func parseHistKeys(r *flatReader) []histKeyEntry {
	keys := make([]histKeyEntry, histCount(r, histMinRefBytes))

	for i := range keys {
		keys[i] = histKeyEntry{key: histKey(r), seq: r.uvarint(), block: r.u32(), idx: r.u32()}
	}

	return keys
}

// histKey reads a key.
func histKey(r *flatReader) logKey {
	var k logKey

	copy(k[:], r.span(logKeyLen))

	return k
}

// histEndTime is a completion's end time, as UnixNano, and its key and record.
type histEndTime struct {
	end   int64
	key   logKey
	block uint32
	idx   uint32
}

// parseHistEndTimes reads the end time section.
func parseHistEndTimes(r *flatReader) []histEndTime {
	ends := make([]histEndTime, histCount(r, histMinRefBytes))

	for i := range ends {
		ends[i] = histEndTime{end: r.varint(), key: histKey(r), block: r.u32(), idx: r.u32()}
	}

	return ends
}

// compareHistEndTimes orders end times by time, then key.
func compareHistEndTimes(a, b histEndTime) int {
	return cmp.Or(cmp.Compare(a.end, b.end), compareLogKeys(a.key, b.key))
}

// compareLogKeys orders keys by their bytes.
func compareLogKeys(a, b logKey) int {
	// as bytes.Compare, by each half as a big-endian number, which sorting an
	// open segment's keys at each freeze does in about half the time
	return cmp.Or(cmp.Compare(binary.BigEndian.Uint64(a[:8]), binary.BigEndian.Uint64(b[:8])),
		cmp.Compare(binary.BigEndian.Uint64(a[8:]), binary.BigEndian.Uint64(b[8:])))
}

// histPosting is a group's name and, sorted, the keys of the segment under it.
type histPosting struct {
	name string
	keys []logKey
}

// parseHistPostings reads a postings section.
func parseHistPostings(r *flatReader) []histPosting {
	postings := make([]histPosting, histCount(r, histMinGroupBytes))

	for i := range postings {
		postings[i].name = r.str()
		postings[i].keys = parseHistKeyList(r)
	}

	return postings
}

// parseHistKeyList reads a count of keys and the keys.
func parseHistKeyList(r *flatReader) []logKey {
	keys := make([]logKey, histCount(r, logKeyLen))

	for i := range keys {
		keys[i] = histKey(r)
	}

	return keys
}

// histGroupEnd is a rep group's latest end time among the segment's
// completions, as a unix time in seconds, as Phase 1's history.bolt's
// repgroupEndTime.
type histGroupEnd struct {
	name string
	end  int64
}

// parseHistGroupEnds reads the rep group end time section.
func parseHistGroupEnds(r *flatReader) []histGroupEnd {
	ends := make([]histGroupEnd, histCount(r, histMinGroupBytes))

	for i := range ends {
		ends[i] = histGroupEnd{name: r.str(), end: r.varint()}
	}

	return ends
}

// histSample is a learned-requirement sample: a kind's value for a req group.
type histSample struct {
	kind     histSampleKind
	reqGroup string
	value    int
}

// compareHistSamples orders samples by kind, req group, then value.
func compareHistSamples(a, b histSample) int {
	return cmp.Or(cmp.Compare(a.kind, b.kind), strings.Compare(a.reqGroup, b.reqGroup), cmp.Compare(a.value, b.value))
}

// histFooter is a segment's footer. Each section is sorted, by key, by end time
// then key, or by name; samples by kind, req group and value. Strings parsed
// from a footer alias the bytes it was parsed from.
//
// Its rep group postings and facets are not in the footer's frame but in
// frames of their own before it, one for each rep group and one for each
// histFacetBlocks blocks, so that a limited query of a rep group reads its
// postings and the facets of its records, not every rep group's postings and
// every record's facets: the footer's frame holds each rep group's name and
// the offset of its postings frame (repGroupOffs), and the offset of each
// facets frame (facetOffs, 0 for none). A footer a builder made holds the
// postings' keys and the facets until they are written, which notes their
// offsets for encode; a parsed one holds neither.
type histFooter struct {
	blocks       []uint64
	folded       historyPos
	maxSeq       uint64
	keys         []histKeyEntry
	endTimes     []histEndTime
	repGroups    []histPosting // rglookups, as Phase 1's history.bolt's repgroupToKey
	repGroupOffs []uint64
	revDeps      []histPosting // completions' Dependencies.DepGroups()
	repGroupEnds []histGroupEnd
	samples      []histSample
	drops        []logKey // keys a modify dropped the rglookups and reverse dep group postings of
	facets       []histFacetCluster
	facetOffs    []uint64

	// lookupKeys are the rglookups of repGroups by key, counts the segment's
	// count deltas and attrDir the directory of its attributions frames, one
	// a rep group, which a footer a builder made holds in attrLists until
	// they are written (see store_history_counts.go). A cached attributions
	// frame is a footer holding only its attrLists. mergedFrom is, of a
	// segment a merge wrote, the number of the first segment it merged, 0
	// for one a merge did not.
	lookupKeys []histLookupKey
	counts     []histCountDelta
	attrDir    []histAttrDir
	attrLists  []histAttrList
	mergedFrom uint32
}

// parseHistFooter returns the footer b encodes, its strings aliasing b. It
// refuses as errHistFooterMalformed bytes that are not a whole footer, a
// section out of order, or a Ref of a block the segment does not have, and
// wraps errStoreVersionTooNew for a footer of a newer wr.
func parseHistFooter(b []byte) (*histFooter, error) {
	r := flatReader{b: b}

	if err := histFooterVersionOf(&r); err != nil {
		return nil, err
	}

	f := &histFooter{blocks: make([]uint64, histCount(&r, 1))}
	for i := range f.blocks {
		f.blocks[i] = r.uvarint()
	}

	f.folded = historyPos{file: r.u32(), off: r.uvarint()}
	f.maxSeq = r.uvarint()
	f.keys = parseHistKeys(&r)
	f.endTimes = parseHistEndTimes(&r)
	f.repGroups, f.repGroupOffs = parseHistPostingDir(&r)
	f.revDeps = parseHistPostings(&r)
	f.repGroupEnds = parseHistGroupEnds(&r)
	f.samples = parseHistSamples(&r)
	f.drops = parseHistKeyList(&r)
	f.facetOffs = parseHistOffsets(&r)
	f.parseCountSections(&r)

	if r.end() != nil || !f.wellFormed() {
		return nil, errHistFooterMalformed
	}

	return f, nil
}

// readHistFooter returns the footer of sealed segment n in dir, with the
// offset it starts at and the capacity of the buffer it was parsed from, which
// its strings keep alive: reading a big frame grows that buffer past the
// frame's length. A segment whose trailer or footer is not
// whole and valid is errStoreCorrupt; a footer of a newer wr wraps
// errStoreVersionTooNew; an error reading the file is returned as it is.
func readHistFooter(dir string, n uint32) (*histFooter, uint64, int, error) {
	f, err := os.Open(histSegmentPath(dir, n))
	if err != nil {
		return nil, 0, 0, err
	}

	footer, off, length, err := readHistFooterOf(f)
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, 0, 0, fmt.Errorf("history segment %08x: %w", n, err)
	}

	return footer, off, length, nil
}

// readHistFooterOf is readHistFooter of the open segment f.
func readHistFooterOf(f *os.File) (*histFooter, uint64, int, error) {
	off, err := histFooterOffset(f)
	if err != nil {
		return nil, 0, 0, err
	}

	raw, err := wal.ReadAt(f, wal.Ref{Off: off})
	if errors.Is(err, wal.ErrBadRef) {
		return nil, 0, 0, fmt.Errorf("%w: its footer is damaged: %w", errStoreCorrupt, err)
	}

	if err != nil {
		return nil, 0, 0, err
	}

	if err = histFooterFills(f, off, raw); err != nil {
		return nil, 0, 0, err
	}

	footer, err := parseHistFooter(raw)
	if errors.Is(err, errHistFooterMalformed) {
		return nil, 0, 0, fmt.Errorf("%w: %w", errStoreCorrupt, err)
	}

	return footer, off, cap(raw), err
}

// encode returns f's encoding. Counts are uvarints; keys their 16 bytes;
// strings length-prefixed.
func (f *histFooter) encode() []byte {
	dst := []byte{histFooterVersion}
	dst = binary.AppendUvarint(dst, uint64(len(f.blocks)))

	for _, off := range f.blocks {
		dst = binary.AppendUvarint(dst, off)
	}

	dst = binary.AppendUvarint(dst, uint64(f.folded.file))
	dst = binary.AppendUvarint(dst, f.folded.off)
	dst = binary.AppendUvarint(dst, f.maxSeq)
	dst = f.appendRefs(dst)

	return f.appendGroups(dst)
}

// appendRefs appends f's key and end time sections to dst.
func (f *histFooter) appendRefs(dst []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(f.keys)))

	for _, e := range f.keys {
		dst = append(dst, e.key[:]...)
		dst = binary.AppendUvarint(dst, e.seq)
		dst = binary.AppendUvarint(dst, uint64(e.block))
		dst = binary.AppendUvarint(dst, uint64(e.idx))
	}

	dst = binary.AppendUvarint(dst, uint64(len(f.endTimes)))

	for _, e := range f.endTimes {
		dst = binary.AppendVarint(dst, e.end)
		dst = append(dst, e.key[:]...)
		dst = binary.AppendUvarint(dst, uint64(e.block))
		dst = binary.AppendUvarint(dst, uint64(e.idx))
	}

	return dst
}

// appendGroups appends f's rep group postings offsets, reverse dep group
// postings, rep group end time, samples, drops and facets offsets sections to
// dst. A rep group or facets frame f has no offset of is at offset 0.
func (f *histFooter) appendGroups(dst []byte) []byte {
	dst = appendHistPostings(f.appendPostingDir(dst), f.revDeps)
	dst = binary.AppendUvarint(dst, uint64(len(f.repGroupEnds)))

	for _, g := range f.repGroupEnds {
		dst = appendFlatStrings(dst, g.name)
		dst = binary.AppendVarint(dst, g.end)
	}

	dst = binary.AppendUvarint(dst, uint64(len(f.samples)))

	for _, s := range f.samples {
		dst = append(dst, byte(s.kind))
		dst = appendFlatStrings(dst, s.reqGroup)
		dst = binary.AppendVarint(dst, int64(s.value))
	}

	dst = appendHistOffsets(appendHistKeyList(dst, f.drops), f.facetOffs)

	dst = appendHistAttrDir(appendHistCountDeltas(appendHistLookupKeys(dst, f.lookupKeys), f.counts), f.attrDir)

	return binary.AppendUvarint(dst, uint64(f.mergedFrom))
}

// appendHistPostings appends postings to dst: their count, then each one's
// name and keys.
func appendHistPostings(dst []byte, postings []histPosting) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(postings)))

	for _, p := range postings {
		dst = appendHistKeyList(appendFlatStrings(dst, p.name), p.keys)
	}

	return dst
}

// appendHistKeyList appends to dst the count of keys and the keys.
func appendHistKeyList(dst []byte, keys []logKey) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(keys)))

	for _, k := range keys {
		dst = append(dst, k[:]...)
	}

	return dst
}

// wellFormed reports whether every section of f is in order, with no name or
// key twice, and every Ref names one of its blocks: lookups binary search
// them, and read the block a Ref names.
func (f *histFooter) wellFormed() bool {
	return f.refsInBlocks() && f.sorted() && f.countsWellFormed()
}

// refsInBlocks reports whether every Ref of f names one of its blocks.
func (f *histFooter) refsInBlocks() bool {
	nblocks := uint32(len(f.blocks)) //nolint:gosec // at most the footer's length

	return !slices.ContainsFunc(f.keys, func(e histKeyEntry) bool { return e.block >= nblocks }) &&
		!slices.ContainsFunc(f.endTimes, func(e histEndTime) bool { return e.block >= nblocks })
}

// sorted reports whether every section of f is in strictly ascending order.
func (f *histFooter) sorted() bool {
	return strictlySorted(f.blocks, cmp.Compare) &&
		strictlySorted(f.keys, func(a, b histKeyEntry) int { return compareLogKeys(a.key, b.key) }) &&
		strictlySorted(f.endTimes, compareHistEndTimes) && f.groupsSorted()
}

// strictlySorted reports whether s is in strictly ascending order by compare.
func strictlySorted[T any](s []T, compare func(a, b T) int) bool {
	for i := range len(s) - 1 {
		if compare(s[i], s[i+1]) >= 0 {
			return false
		}
	}

	return true
}

// groupsSorted reports whether f's postings, rep group end times, samples and
// drops are each in strictly ascending order.
func (f *histFooter) groupsSorted() bool {
	return postingsSorted(f.repGroups) && postingsSorted(f.revDeps) &&
		strictlySorted(f.repGroupEnds, func(a, b histGroupEnd) int { return strings.Compare(a.name, b.name) }) &&
		strictlySorted(f.samples, compareHistSamples) && strictlySorted(f.drops, compareLogKeys)
}

// postingsSorted reports whether postings and each one's keys are in strictly
// ascending order.
func postingsSorted(postings []histPosting) bool {
	byName := func(a, b histPosting) int { return strings.Compare(a.name, b.name) }

	return strictlySorted(postings, byName) && !slices.ContainsFunc(postings, func(p histPosting) bool {
		return !strictlySorted(p.keys, compareLogKeys)
	})
}

// memSize returns about how many bytes of memory f holds: raw, the capacity of
// the buffer it was parsed from, which its strings alias, and its sections.
func (f *histFooter) memSize(raw int) int64 {
	size := raw + (len(f.blocks)+len(f.repGroupOffs)+len(f.facetOffs))*int(unsafe.Sizeof(uint64(0))) +
		len(f.keys)*int(unsafe.Sizeof(histKeyEntry{})) +
		len(f.endTimes)*int(unsafe.Sizeof(histEndTime{})) +
		len(f.repGroupEnds)*int(unsafe.Sizeof(histGroupEnd{})) +
		len(f.samples)*int(unsafe.Sizeof(histSample{})) + len(f.drops)*logKeyLen

	for _, postings := range [][]histPosting{f.repGroups, f.revDeps} {
		size += len(postings) * int(unsafe.Sizeof(histPosting{}))

		for _, p := range postings {
			size += len(p.keys) * logKeyLen
		}
	}

	for i := range f.facets {
		size += int(unsafe.Sizeof(histFacetCluster{})) + f.facets[i].memSize()
	}

	size += f.countsMemSize()

	return int64(size)
}

// histSegmentWriter writes one history segment, NNNNNNNN.hist.tmp, until seal
// makes it NNNNNNNN.hist. Its records go into histBlockCodec blocks of at most
// checkpointBlockBytes (64KiB) uncompressed, as a checkpoint's do (a record
// bigger than that alone in its block), written through a backupCopyWriter
// that paces their writeback, as a checkpoint's is paced. What is added is
// pending until commit makes it durable, ending its block and writing a fold
// frame of the footer changes it makes (see histFoldDelta), so that recovery
// keeps the segment up to its last commit (see loadHistOpen); only then is it
// in open, the segment's footer so far, which queries read.
type histSegmentWriter struct {
	dir  string
	n    uint32
	ch   codec.Handle
	f    *os.File
	cw   *checkpointWriter
	open *histOpen
	pend histFoldDelta
	rec  []byte
	spec []byte

	// prior is the index of the sealed segments before this one, nil for
	// none, against which each commit derives what it changes of each rep
	// group's counts (see histFoldDelta.derive).
	prior *histIndex

	// raw is the uncompressed bytes of the records added, which the folder
	// seals the segment at (see histSegmentBytes), and started when it was
	// created, which it seals the segment by too (see histSegmentAge).
	raw     int64
	started time.Time

	// renamed is set once seal has renamed the file to NNNNNNNN.hist, after
	// which nothing more may be added.
	renamed bool
}

// createHistSegment starts writing segment n in dir, encoding specs with ch.
// It syncs dir once the file is created, so that the commits the file makes
// durable survive a crash with it.
//
// A regular file at its .tmp's name, as a create whose syncDir failed leaves,
// is truncated and written over; anything else there is errStoreNameTaken,
// and left (see openStoreFile).
func createHistSegment(dir string, n uint32, ch codec.Handle) (*histSegmentWriter, error) {
	f, err := openStoreFile(histSegmentPath(dir, n)+storeTmpExt, os.O_WRONLY|os.O_CREATE|os.O_TRUNC,
		errStoreNameTaken)
	if err != nil {
		return nil, err
	}

	if err = syncDir(dir); err != nil {
		return nil, errors.Join(err, f.Close())
	}

	w := &histSegmentWriter{dir: dir, n: n, ch: ch, f: f, open: newHistOpen(dir, n), started: time.Now()}
	w.cw = newHistSegmentCW(f, n, 0, nil)

	return w, nil
}

// addCompletion adds c, a complete record with the job of its history entry,
// as a completed-job record: [type][seq][key][uvarint spec length][flat
// spec][flat run state]. Of a key added more than once, the footer indexes
// the record of the highest seq.
func (w *histSegmentWriter) addCompletion(c *historyFolded) error {
	spec, err := appendFlatSpec(w.spec[:0], c.job, w.ch)
	if err != nil {
		return err
	}

	w.spec = spec
	rs := newLogRunState(c.job)

	rec := appendHistRecHeader(w.rec[:0], histRecJob, c.seq, c.key)
	rec = binary.AppendUvarint(rec, uint64(len(spec)))
	rec = append(rec, spec...)
	w.rec = appendFlatRunState(rec, &rs)

	block, idx, err := w.addRecord(w.rec)
	if err != nil {
		return err
	}

	w.pend.complete = append(w.pend.complete, newHistFoldJob(c, block, idx))

	return nil
}

// appendHistRecHeader appends a segment record's type, seq and key to dst.
func appendHistRecHeader(dst []byte, typ byte, seq uint64, k logKey) []byte {
	dst = append(dst, typ)
	dst = binary.LittleEndian.AppendUint64(dst, seq)

	return append(dst, k[:]...)
}

// addLookup adds an rglookup of key under repGroup, a string of its own, of
// seq, as an rglookup record: [type][seq][key][rep group].
func (w *histSegmentWriter) addLookup(repGroup string, k logKey, seq uint64) error {
	w.rec = append(appendHistRecHeader(w.rec[:0], histRecLookup, seq, k), repGroup...)

	if _, err := w.cw.add(w.rec); err != nil {
		return err
	}

	w.raw += int64(len(w.rec))
	w.pend.lookups = append(w.pend.lookups, historyLookup{repGroup: repGroup, key: k, seq: seq})

	return nil
}

// addDrop notes a modify, of seq, dropping every rglookup and reverse dep
// group posting of k (see histFooterBuilder.drop).
func (w *histSegmentWriter) addDrop(k logKey, seq uint64) {
	w.pend.lookups = append(w.pend.lookups, historyLookup{key: k, seq: seq, dropped: true})
}

// addSamples adds learned-requirement samples to the footer.
func (w *histSegmentWriter) addSamples(samples ...histSample) {
	w.pend.samples = append(w.pend.samples, samples...)
}

// seal commits what was added since the last commit, if anything was or
// nothing ever was, then writes the footer, covering the log up to folded, and
// the trailer, makes the segment durable and renames it to NNNNNNNN.hist,
// durably. If it fails before the rename, reset must be called before anything
// more is added; once the file is renamed (w.renamed), only syncDir is left.
func (w *histSegmentWriter) seal(folded historyPos) error {
	if !w.pend.empty() || !w.open.committed() {
		if err := w.commit(folded); err != nil {
			return err
		}
	}

	err := w.writeTail(folded)
	if err = errors.Join(err, w.f.Close()); err != nil {
		return err
	}

	path := histSegmentPath(w.dir, w.n)
	if err = storeRename(path+storeTmpExt, path); err != nil {
		return err
	}

	w.renamed = true

	return syncDir(w.dir)
}

// histSegmentPath returns the path of sealed segment n in dir.
func histSegmentPath(dir string, n uint32) string {
	return filepath.Join(dir, fmt.Sprintf("%0*x%s", wal.SegmentDigits, n, histFileExt))
}

// writeTail writes the rep group postings and facets frames, the footer and
// trailer, and syncs the file.
func (w *histSegmentWriter) writeTail(folded historyPos) error {
	footer := w.open.foot.footer(w.cw.offsets, folded)
	if err := w.writeSections(footer); err != nil {
		return err
	}

	footerOff := w.cw.off

	if err := w.cw.frame(footer.encode()); err != nil {
		return err
	}

	if _, err := w.cw.w.Write(histTrailer(footerOff)); err != nil {
		return err
	}

	if err := w.cw.w.Flush(); err != nil {
		return err
	}

	return w.f.Sync()
}

// histTrailer returns a segment's trailer, for a footer at footerOff.
func histTrailer(footerOff uint64) []byte {
	b := binary.LittleEndian.AppendUint64(make([]byte, 0, histTrailerLen), footerOff)
	b = binary.LittleEndian.AppendUint32(b, crc32.Checksum(b, histCRCTable))

	return append(b, histTrailerMagic...)
}

// histJobRecord is a parsed completed-job record. spec and state alias the
// record.
type histJobRecord struct {
	seq         uint64
	key         logKey
	spec, state []byte
}

// parseHistJobRecord returns the completed-job record rec, or
// errStoreCorrupt if it is not one.
func parseHistJobRecord(rec []byte) (histJobRecord, error) {
	if len(rec) < histRecHeader || rec[0] != histRecJob {
		return histJobRecord{}, fmt.Errorf("%w: not a completed-job record", errStoreCorrupt)
	}

	r := flatReader{b: rec, off: histRecHeader}
	spec := r.span(r.uvarint())

	if r.bad {
		return histJobRecord{}, fmt.Errorf("%w: a malformed completed-job record", errStoreCorrupt)
	}

	j := histJobRecord{seq: binary.LittleEndian.Uint64(rec[1:]), spec: spec, state: rec[r.off:]}
	copy(j.key[:], rec[9:histRecHeader])

	return j, nil
}

// histSegmentNumber returns the number of the sealed segment named name,
// NNNNNNNN.hist, and whether name is one (see wal.IsNameDigits).
func histSegmentNumber(name string) (uint32, bool) {
	hex, ok := strings.CutSuffix(name, histFileExt)
	if !ok {
		return 0, false
	}

	return wal.ParseNameNumber(hex)
}

// histFooterVersionOf reads a footer's version, returning errStoreVersionTooNew
// for a newer wr's and errHistFooterMalformed for any other but
// histFooterVersion (5), whose facets hold each record's usage and the zones
// of its times, which has no dep group postings or dep groups seen, and which
// holds its rglookups by key, count deltas and attributions (see
// store_history_counts.go). Versions 1-4 were of no released wr: 1 held each
// rep group's postings in the footer and no facets, 2 facets without usage or
// zones, so a detailed status summary would read their records, 3 those dep
// group sections, which no query read, and 4 no rglookups by key, count
// deltas or attributions, so a limited status query visited every key of its
// rep group.
func histFooterVersionOf(r *flatReader) error {
	v, err := r.version(histFooterVersion)
	if errors.Is(err, errStoreVersionTooNew) {
		return err
	}

	if err != nil || v != histFooterVersion {
		return errHistFooterMalformed
	}

	return nil
}

// parseHistOffsets reads a count of offsets and the offsets.
func parseHistOffsets(r *flatReader) []uint64 {
	offs := make([]uint64, histCount(r, 1))

	for i := range offs {
		offs[i] = r.uvarint()
	}

	return offs
}

// readHistPosting reads the rep group postings frame at off in sealed segment
// n of dir, returning its keys, sorted.
func readHistPosting(dir string, n uint32, off uint64) ([]logKey, error) {
	rec, err := readHistSection(dir, n, off)
	if err == nil {
		r := flatReader{b: rec, off: 1}
		keys := parseHistKeyList(&r)

		if rec[0] == histRecPosting && r.end() == nil && strictlySorted(keys, compareLogKeys) {
			return keys, nil
		}

		err = fmt.Errorf("%w: history segment %08x: its rep group postings at %d: %w", errStoreCorrupt, n, off,
			errHistFooterMalformed)
	}

	return nil, err
}

// readHistSection returns the record of the plain frame at off, before the
// footer, in sealed segment n of dir, or errStoreCorrupt if the segment's
// trailer is no longer whole and valid, or the frame is damaged, as reading
// the footer does.
func readHistSection(dir string, n uint32, off uint64) ([]byte, error) {
	f, err := os.Open(histSegmentPath(dir, n))
	if err != nil {
		return nil, err
	}

	footerOff, err := histFooterOffset(f)
	if err == nil && off >= footerOff {
		err = fmt.Errorf("%w: offset %d is not before its footer", wal.ErrBadRef, off)
	}

	var rec []byte

	if err == nil {
		rec, err = wal.ReadAt(f, wal.Ref{Off: off})
	}

	if errors.Is(err, wal.ErrBadRef) {
		err = fmt.Errorf("%w: %w", errStoreCorrupt, err)
	}

	if err = errors.Join(err, f.Close()); err != nil {
		return nil, fmt.Errorf("history segment %08x: %w", n, err)
	}

	return rec, nil
}

// histFooterOffset returns the footer offset segment f's trailer names, or
// errStoreCorrupt if f does not end in a valid trailer.
func histFooterOffset(f *os.File) (uint64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}

	if info.Size() < histTrailerLen {
		return 0, fmt.Errorf("%w: it is too short to hold a trailer", errStoreCorrupt)
	}

	var trailer [histTrailerLen]byte
	if _, err = wal.HookedReaderAt(f).ReadAt(trailer[:], info.Size()-histTrailerLen); err != nil {
		return 0, err
	}

	valid := bytes.Equal(trailer[12:], histTrailerMagic) &&
		binary.LittleEndian.Uint32(trailer[8:]) == crc32.Checksum(trailer[:8], histCRCTable)
	if !valid {
		return 0, fmt.Errorf("%w: its trailer is damaged", errStoreCorrupt)
	}

	return binary.LittleEndian.Uint64(trailer[:]), nil
}

// histFooterFills returns errStoreCorrupt unless raw, the footer frame's record
// at off in segment f, is a plain frame ending where f's trailer starts.
func histFooterFills(f *os.File, off uint64, raw []byte) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}

	if off+wal.FrameHeader+uint64(len(raw)) != uint64(info.Size()-histTrailerLen) { //nolint:gosec // not negative
		return fmt.Errorf("%w: its footer does not end at its trailer", errStoreCorrupt)
	}

	return nil
}
