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

// This file is the folder's open history segment (spec "Folder and history",
// Phase 2): each fold that reads history writes it into the open segment,
// NNNNNNNN.hist.tmp, and commits it, ending its block with a fold frame of
// the footer changes it makes and syncing the file, so that the folded
// position F moves to it durably, as Phase 1's commit into history.bolt
// moved it. Queries then read the fold's records from the open segment,
// through what histOpen holds of its footer so far, and the fold drops them
// from the overlay, as Phase 1's fold did. Recovery keeps the .tmp up to its
// last whole fold frame (see loadHistOpen). The segment is sealed (footer,
// fsync, rename) at histSegmentBytes of records or histSegmentAge, then
// published to the store's segment index in place of the open one.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/ugorji/go/codec"
)

const (
	// histSegmentBytes is the uncompressed bytes of records at which the
	// folder seals its open segment.
	histSegmentBytes = 256 << 20

	// histSegmentAge is the age, since its first record, at which the folder
	// seals its open segment.
	histSegmentAge = time.Hour

	// histMinFoldJobBytes, histMinFoldLookupBytes and histMinFoldRemovedBytes
	// are the fewest bytes a fold frame's completed-job, rglookup or modify,
	// and removed deps entries take, so that a count a frame cannot hold is
	// refused before anything is allocated for it.
	histMinFoldJobBytes     = logKeyLen + 17
	histMinFoldLookupBytes  = 1 + logKeyLen + 1
	histMinFoldRemovedBytes = logKeyLen + 2

	// histFoldExact and histFoldLost are the bits of a fold frame's
	// completed-job entry's flags (see histFoldJob.append): its times are
	// exact as UnixNano, and its job is Lost.
	histFoldExact = 1 << 0
	histFoldLost  = 1 << 1
)

// Test seams, 0 or nil outside tests, atomic as the folders of stores a test
// is not looking at read them too.
var (
	// logHistSegmentBytes, if above 0, replaces histSegmentBytes.
	logHistSegmentBytes atomic.Int64 //nolint:gochecknoglobals // a test seam

	// logHistSegmentAge, if above 0, replaces histSegmentAge, in nanoseconds.
	logHistSegmentAge atomic.Int64 //nolint:gochecknoglobals // a test seam

	// logSealedHook is called by each seal once its segment is durable, before
	// it publishes it or changes anything in memory.
	logSealedHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam

	// logSealPublishedHook is called by each seal once it has published the
	// sealed segment, before it clears the open segment's samples.
	logSealPublishedHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam
)

// errHistOpenEnd ends readHistOpen's scan at a plain frame that is not a whole
// fold frame, as a seal's footer, cut short by a crash before its rename, is.
var errHistOpenEnd = errors.New("end of the open segment's fold frames")

// historyOpenFile opens the file of the history segment seg: its .tmp while
// it is open, or, once it has sealed, its .hist, which holds its records at
// the same offsets.
func historyOpenFile(dir string, seg *histSegment) (*os.File, error) {
	path := histSegmentPath(dir, seg.n)
	if seg.open == nil {
		return os.Open(path)
	}

	f, err := os.Open(path + storeTmpExt)
	if errors.Is(err, fs.ErrNotExist) {
		return os.Open(path)
	}

	return f, err
}

// histFoldDelta is what one commit of the open segment adds to its footer, in
// the order it applies them: rglookup and modify records in log order, the
// completed-job records, removed deps postings, learned-requirement samples,
// and the count deltas and attributions the commit derives from them (see
// derive). Its strings may alias the records they came from (see
// newHistFoldJob and parseHistFoldFrame) until the builder it is applied to
// clones those it keeps (see applyTo). A fold frame holds it, with the folded
// position, the time the segment's first record was added and the
// uncompressed bytes of its records so far: [histRecFold][uvarint
// file][uvarint offset][varint started][uvarint raw], then each section's
// count and entries.
type histFoldDelta struct {
	lookups  []historyLookup
	complete []histFoldJob
	removed  []historyRemovedDeps
	samples  []histSample
	counts   []histCountDelta
	attrs    []histRGAttr

	// folded is what history holds folded, before and once d is committed,
	// of each key d touches (see histPending.endCommit), which no fold frame
	// holds, as recovery derives nothing.
	folded []histKeyFolded
}

// empty reports whether d adds nothing.
func (d *histFoldDelta) empty() bool {
	return len(d.lookups)+len(d.complete)+len(d.removed)+len(d.samples) == 0
}

// applyTo makes d's changes to b.
func (d *histFoldDelta) applyTo(b *histFooterBuilder) {
	for _, l := range d.lookups {
		if l.dropped {
			b.drop(l.key, l.seq)
		} else {
			b.lookup(l.repGroup, l.key)
		}
	}

	for i := range d.complete {
		b.complete(&d.complete[i])
	}

	for _, r := range d.removed {
		b.noteRevDeps(r.key, r.seq, r.depDeps)
	}

	for _, s := range d.samples {
		if _, held := b.samples[s]; !held {
			s.reqGroup = strings.Clone(s.reqGroup)
			b.samples[s] = struct{}{}
		}
	}

	d.applyCountsTo(b)
}

// encode returns d's fold frame record, of a commit covering the log as far
// as folded, in a segment started at started whose records take raw bytes
// uncompressed.
func (d *histFoldDelta) encode(folded historyPos, started time.Time, raw int64) []byte {
	dst := []byte{histRecFold}
	dst = binary.AppendUvarint(dst, uint64(folded.file))
	dst = binary.AppendUvarint(dst, folded.off)
	dst = binary.AppendVarint(dst, started.UnixNano())
	dst = binary.AppendUvarint(dst, uint64(raw)) //nolint:gosec // not negative

	return d.appendCountsAndAttrs(d.appendRemovedAndSamples(d.appendLookupsAndJobs(dst)))
}

// appendLookupsAndJobs appends d's rglookup and modify, and completed-job,
// sections to dst.
func (d *histFoldDelta) appendLookupsAndJobs(dst []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(d.lookups)))

	for _, l := range d.lookups {
		dst = append(dst, flatFlags(l.dropped))
		dst = append(dst, l.key[:]...)
		dst = binary.AppendUvarint(dst, l.seq)
		dst = appendFlatStrings(dst, l.repGroup)
	}

	dst = binary.AppendUvarint(dst, uint64(len(d.complete)))

	for i := range d.complete {
		dst = d.complete[i].append(dst)
	}

	return dst
}

// appendRemovedAndSamples appends d's removed deps and samples sections to
// dst.
func (d *histFoldDelta) appendRemovedAndSamples(dst []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(d.removed)))

	for _, r := range d.removed {
		dst = append(dst, r.key[:]...)
		dst = binary.AppendUvarint(dst, r.seq)
		dst = appendFlatStringSlice(dst, r.depDeps)
	}

	dst = binary.AppendUvarint(dst, uint64(len(d.samples)))

	for _, s := range d.samples {
		dst = append(dst, byte(s.kind))
		dst = appendFlatStrings(dst, s.reqGroup)
		dst = binary.AppendVarint(dst, int64(s.value))
	}

	return dst
}

// parse reads a fold frame's sections into d.
func (d *histFoldDelta) parse(r *flatReader) {
	d.lookups = make([]historyLookup, histCount(r, histMinFoldLookupBytes))
	for i := range d.lookups {
		d.lookups[i] = historyLookup{dropped: r.u8() != 0, key: histKey(r), seq: r.uvarint(), repGroup: r.str()}
	}

	d.complete = make([]histFoldJob, histCount(r, histMinFoldJobBytes))
	for i := range d.complete {
		d.complete[i] = parseHistFoldJob(r)
	}

	d.removed = make([]historyRemovedDeps, histCount(r, histMinFoldRemovedBytes))
	for i := range d.removed {
		d.removed[i] = historyRemovedDeps{key: histKey(r), seq: r.uvarint(), depDeps: r.stringSlice(nil)}
	}

	d.samples = parseHistSamples(r)
	d.parseCountsAndAttrs(r)
}

// parseHistFoldJob reads a fold frame's completed-job entry.
func parseHistFoldJob(r *flatReader) histFoldJob {
	j := histFoldJob{key: histKey(r), seq: r.uvarint()}
	j.block = r.u32() // checked against the blocks (see blocksExist)
	j.idx = r.u32()
	j.repGroup = r.str()
	j.endSec, j.endNano = r.varint(), r.varint()
	j.deps = r.stringSlice(nil)
	j.startNano = r.varint()

	flags := r.u8()
	j.exact, j.class.lost = flags&histFoldExact != 0, flags&histFoldLost != 0
	j.class.state = JobState(r.str())
	j.class.exitcode = int(r.varint())
	j.class.failReason = r.str()
	j.startZone, j.endZone = histZone(r), histZone(r)
	j.usage = histUsage{ram: r.varint(), disk: r.varint(), cpu: r.varint()}

	return j
}

// histOpenMark is where a commit leaves the open segment: the folded position
// it covers, the uncompressed bytes of its records and the end of its file.
type histOpenMark struct {
	folded   historyPos
	raw, end int64
}

// histFoldFrame is a parsed fold frame: the delta and the commit's mark.
type histFoldFrame struct {
	delta   histFoldDelta
	mark    histOpenMark
	started time.Time
}

// parseHistFoldFrame returns the fold frame rec, or false if rec is not a whole
// one. Its strings alias rec, until the builder it is applied to clones those
// it keeps.
func parseHistFoldFrame(rec []byte) (histFoldFrame, bool) {
	if len(rec) == 0 || rec[0] != histRecFold {
		return histFoldFrame{}, false
	}

	r := flatReader{b: rec, off: 1}

	var f histFoldFrame

	f.mark.folded = historyPos{file: r.u32(), off: r.uvarint()}
	f.started = time.Unix(0, r.varint())
	f.mark.raw = r.size()

	f.delta.parse(&r)

	return f, r.end() == nil
}

// blocksExist reports whether each of f's completed-job entries names one of
// the n blocks before it.
func (f *histFoldFrame) blocksExist(n int) bool {
	return !slices.ContainsFunc(f.delta.complete, func(j histFoldJob) bool { return int(j.block) >= n })
}

// histOpen is what the store holds in memory of the folder's open segment, its
// footer so far as of its last commit, which queries read as they read a
// sealed segment's (see histIndex): the folder changes it only under mu, once
// a commit has made what it adds durable, adding only what the file then
// holds, so a query sees each record once its block is written. Once the
// segment seals it is never changed, and a query still holding it reads its
// records from the sealed file, which holds them at the same offsets.
type histOpen struct {
	seg *histSegment
	dir string

	mu     sync.RWMutex
	blocks []uint64
	foot   histFooterBuilder
	histOpenMark

	// commits counts the commits applied to o, each counted, under mu, before
	// it changes o, so a reader that sees it unchanged since an earlier
	// lookup of o knows o's key index is as that lookup read it.
	commits atomic.Uint64

	// attrReads counts the attributions selections have read of o's runs
	// (see histSelection.run), as observability alone.
	attrReads atomic.Int64

	// live is the store's histPending, which each commit applied to o
	// changes too (see histPending.endCommit), nil for an open segment no
	// store queries, or until recovery has applied its commits.
	live *histPending
}

// newHistOpen returns the histOpen of open segment n in dir, with no commit.
func newHistOpen(dir string, n uint32) *histOpen {
	o := &histOpen{dir: dir, foot: newHistFooterBuilder()}
	o.seg = &histSegment{n: n, open: o}

	return o
}

// readHistOpen reads the open segment n of dir at path into a histOpen, as of
// its last whole fold frame, returning when its first record was added.
func readHistOpen(dir string, n uint32, path string) (*histOpen, time.Time, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, time.Time{}, err
	}

	o := newHistOpen(dir, n)
	started, err := o.readFolds(f)

	return o, started, errors.Join(err, f.Close())
}

// apply adds blocks, the offsets of the blocks a commit wrote, and the commit's
// changes, d, to o, and moves o to the commit's mark, under o's lock; then, if
// a freeze is due, freezes o's keys and rglookups (see histFooterBuilder),
// merging them outside the lock, which only the folder, the one caller,
// changes o under, and installing the merge under it.
func (o *histOpen) apply(blocks []uint64, d *histFoldDelta, mark histOpenMark) {
	o.applyFold(blocks, d, mark)
	o.compactAttrs()

	if o.foot.freezeDue() {
		o.freeze()
	}
}

// compactAttrs compacts o's attribution runs (see histAttrRuns), merging
// them outside o's lock, which only the folder, the one caller, changes o
// under, and installing the merge under it.
func (o *histOpen) compactAttrs() {
	compacted := o.foot.compactedAttrs()

	o.mu.Lock()
	o.foot.installAttrs(compacted)
	o.mu.Unlock()
}

// applyFold is apply without the freeze, holding the gate of o's
// histPending, if it has one, so that commits and resolves are one at a time,
// and its applyMu only while it changes o, so that a count's start waits for
// no more (see histPending); it changes the histPending once it has let go of
// o's lock, so that adds, which wait for that lock, never wait for the
// histPending's change.
func (o *histOpen) applyFold(blocks []uint64, d *histFoldDelta, mark histOpenMark) {
	change := func() {
		o.mu.Lock()
		o.commits.Add(1)
		o.blocks = append(o.blocks, blocks...)
		d.applyTo(&o.foot)
		o.histOpenMark = mark
		o.mu.Unlock()
	}

	if o.live == nil {
		change()

		return
	}

	o.live.gate.Lock()
	defer o.live.gate.Unlock()

	rec := o.live.applyCommit(change, d.folded)

	callHook(&logHistCommitHook)
	o.live.endCommit(rec)
}

// freeze freezes o's keys and rglookups (see apply).
func (o *histOpen) freeze() {
	frozen := o.foot.frozen()

	o.mu.Lock()
	o.foot.install(frozen)
	o.mu.Unlock()
}

// mark returns o's histOpenMark, where its last commit left it.
func (o *histOpen) mark() histOpenMark {
	o.mu.RLock()
	defer o.mu.RUnlock()

	return o.histOpenMark
}

// committed reports whether a commit has been made to o. Only the folder,
// which makes them, may call it.
func (o *histOpen) committed() bool {
	return o.end > 0
}

// entry returns k's key index entry in o.
func (o *histOpen) entry(k logKey) (histKeyEntry, bool) {
	o.mu.RLock()
	defer o.mu.RUnlock()

	j, ok := o.foot.job(k)

	return histKeyEntry{key: k, seq: j.seq, block: j.block, idx: j.idx}, ok
}

// holdsSince reports whether o holds a complete record of k of seq or higher.
func (o *histOpen) holdsSince(k logKey, seq uint64) bool {
	entry, found := o.entry(k)

	return found && entry.seq >= seq
}

// maxSeq returns the highest complete seq in o.
func (o *histOpen) maxSeq() uint64 {
	o.mu.RLock()
	defer o.mu.RUnlock()

	return o.foot.maxSeq
}

// blockOff returns the offset of o's block i.
func (o *histOpen) blockOff(i uint32) uint64 {
	o.mu.RLock()
	defer o.mu.RUnlock()

	return o.blocks[i]
}

// lookedUp returns the keys of o's rglookups under repGroup, which its modifies
// have not dropped.
func (o *histOpen) lookedUp(repGroup string) []logKey {
	o.mu.RLock()
	defer o.mu.RUnlock()

	var keys []logKey

	o.foot.lookedUp(repGroup, func(k logKey) { keys = append(keys, k) })

	return keys
}

// lookedUpUnder reports whether an rglookup of k under repGroup is in o and no
// modify in o dropped it.
func (o *histOpen) lookedUpUnder(k logKey, repGroup string) bool {
	o.mu.RLock()
	defer o.mu.RUnlock()

	return o.foot.lookedUpUnder(k, repGroup)
}

// reverseDeps returns the keys of o's reverse dep group postings under
// depGroup that no modify in o has dropped since.
func (o *histOpen) reverseDeps(depGroup string) []logKey {
	o.mu.RLock()
	defer o.mu.RUnlock()

	var keys []logKey

	for k, seq := range o.foot.revDeps[depGroup] {
		if o.foot.revDepValid(k, seq) {
			keys = append(keys, k)
		}
	}

	return keys
}

// dropped reports whether a modify in o dropped k's rglookups and reverse dep
// group postings.
func (o *histOpen) dropped(k logKey) bool {
	o.mu.RLock()
	defer o.mu.RUnlock()

	_, ok := o.foot.drops[k]

	return ok
}

// groupEnd returns repGroup's latest completion end time in o, as a unix time
// in seconds, if it has one.
func (o *histOpen) groupEnd(repGroup string) (int64, bool) {
	o.mu.RLock()
	defer o.mu.RUnlock()

	end, ok := o.foot.groupEnds[repGroup]

	return end, ok
}

// repGroups returns the rep group of each of o's rglookups, once each.
func (o *histOpen) repGroups() []string {
	o.mu.RLock()
	defer o.mu.RUnlock()

	return o.foot.repGroupNames()
}

// endedSince returns the end time entry of each of o's completed-job records
// whose end time since accepts. It reads every key o indexes, as the open
// segment holds at most histSegmentAge of completions.
func (o *histOpen) endedSince(since func(end int64) bool) []histEndTime {
	o.mu.RLock()
	defer o.mu.RUnlock()

	var ends []histEndTime

	o.foot.eachJob(func(k logKey, j histBuiltJob) {
		if since(j.end) {
			ends = append(ends, histEndTime{end: j.end, key: k, block: j.block, idx: j.idx})
		}
	})

	return ends
}

// keys returns every key o indexes.
func (o *histOpen) keys() []logKey {
	o.mu.RLock()
	defer o.mu.RUnlock()

	var keys []logKey

	o.foot.eachJob(func(k logKey, _ histBuiltJob) { keys = append(keys, k) })

	return keys
}

// readFolds adds to o each fold frame of f, an open segment's file, that
// follows only whole frames, with the blocks before it, and returns when the
// segment was started. It freezes nothing, leaving the freeze to the folder's
// first fold (see freezeOpen), so that the store opens sooner.
func (o *histOpen) readFolds(f *os.File) (time.Time, error) {
	var (
		blocks  []uint64
		started time.Time
	)

	_, err := wal.ScanFrames(f, func(off int64, isBlock bool, payload []byte) error {
		if isBlock {
			blocks = append(blocks, uint64(off)) //nolint:gosec // an offset

			return nil
		}

		frame, ok := parseHistFoldFrame(payload)
		if !ok || !frame.blocksExist(len(o.blocks)+len(blocks)) {
			return errHistOpenEnd
		}

		frame.mark.end = off + wal.FrameHeader + int64(len(payload))
		o.applyFold(blocks, &frame.delta, frame.mark)
		o.foot.compactAttrs()

		started, blocks = frame.started, nil

		return nil
	})
	if errors.Is(err, errHistOpenEnd) {
		err = nil
	}

	return started, err
}

// loadHistOpen returns the writer of open segment n in dir, encoding specs
// with ch, from its file, NNNNNNNN.hist.tmp, cut back to its last whole fold
// frame, or nil, removing the file, if it has none, or if there is no such
// file. Something that is not a regular file at that name, such as a directory
// or a symbolic link, which the open has already refused (see
// refuseStoreNamesTaken) unless it was put there since, is errStoreNameTaken,
// naming it, and left: not read, removed or written through (see
// notRegular). Every other NNNNNNNN.hist.tmp in dir (non-zero, see
// isHistSegmentTmp) that is a regular file, which no open segment can be, is
// removed; any other .hist.tmp name is left. A frame of the file is read only
// if a whole fold frame follows it, and a block's CRC is checked but its
// records are not read: the fold frames hold what the footer needs.
func loadHistOpen(dir string, n uint32, ch codec.Handle) (*histSegmentWriter, error) {
	if err := removeOtherHistTmps(dir, n); err != nil {
		return nil, err
	}

	path := histSegmentPath(dir, n) + storeTmpExt

	err := notRegular(path, errStoreNameTaken)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil //nolint:nilnil // no open segment is not an error
	}

	if err != nil {
		return nil, err
	}

	o, started, err := readHistOpen(dir, n, path)
	if err != nil {
		return nil, err
	}

	if !o.committed() {
		return nil, os.Remove(path)
	}

	w := &histSegmentWriter{dir: dir, n: n, ch: ch, open: o, started: started, raw: o.raw}
	if w.f, err = openStoreFile(path, os.O_WRONLY, errStoreNameTaken); err != nil {
		return nil, err
	}

	return w, w.reset()
}

// removeOtherHistTmps removes every NNNNNNNN.hist.tmp in dir but open segment
// n's, if it is a regular file. Another name ending .hist.tmp is no segment's,
// and a directory or symbolic link no store writes, so it is left (see
// refuseStoreNamesTaken, which refuses the open over one).
func removeOtherHistTmps(dir string, n uint32) error {
	entries, err := readStoreDir(dir)
	if err != nil {
		return err
	}

	keep := fmt.Sprintf("%0*x%s%s", wal.SegmentDigits, n, histFileExt, storeTmpExt)

	var errs []error

	for _, entry := range entries {
		if name := entry.Name(); name != keep && isHistSegmentTmp(name) && entry.Type().IsRegular() {
			errs = append(errs, os.Remove(filepath.Join(dir, name)))
		}
	}

	return errors.Join(errs...)
}

// isHistSegmentTmp reports whether name is NNNNNNNN.hist.tmp, a history
// segment being written (see histSegmentNumber).
func isHistSegmentTmp(name string) bool {
	base, ok := strings.CutSuffix(name, storeTmpExt)
	if !ok {
		return false
	}

	_, ok = histSegmentNumber(base)

	return ok
}

// publishOpen publishes, in place of s's segment index, one that also holds
// open segment o.
func (s *logStore) publishOpen(o *histOpen) {
	s.segMu.Lock()
	defer s.segMu.Unlock()

	x := *s.segs()
	x.open = o
	s.segments.Store(&x)
}

// openSamples are the learned-requirement samples of the folder's open
// segment, by req group, each kind's values sorted and distinct. Once
// published it is never changed: the folder publishes a copy with the samples
// each fold adds.
type openSamples map[string]*histSamples

// values returns reqGroup's samples of kind. The caller must not change them.
func (o openSamples) values(reqGroup string, kind histSampleKind) []int {
	if samples := o[reqGroup]; samples != nil {
		return samples[kind]
	}

	return nil
}

// with returns a copy of o holding samples too, leaving o as it was, and
// those of samples o did not hold, once each, their req groups cloned, as a
// sample's can alias the record its job was decoded from, and the learned
// requirements cache keeps the req group of each it is told is stale.
func (o openSamples) with(samples []histSample) (openSamples, []histSample) {
	c := maps.Clone(o)
	if c == nil {
		c = make(openSamples)
	}

	var added []histSample

	for _, sample := range samples {
		values := c.values(sample.reqGroup, sample.kind)

		i, held := slices.BinarySearch(values, sample.value)
		if held {
			continue
		}

		owned := new(histSamples)
		if shared := c[sample.reqGroup]; shared != nil {
			*owned = *shared
		}

		owned[sample.kind] = slices.Insert(slices.Clip(values), i, sample.value)
		sample.reqGroup = strings.Clone(sample.reqGroup)
		c[sample.reqGroup] = owned
		added = append(added, sample)
	}

	return c, added
}

// openSamplesUpdate is the open segment's samples with a fold's, and the req
// groups whose learned requirements they make stale, for the fold to publish
// once it has committed (see publishOpenSamples).
type openSamplesUpdate struct {
	published openSamples
	stale     []string
}

// publishOpenSamples publishes u's samples, then makes stale the learned
// requirements of u's req groups: publishing first, as addSegment does, so
// that no load after the invalidation reads the samples without them.
func (s *logStore) publishOpenSamples(u *openSamplesUpdate) {
	if u == nil {
		return
	}

	s.openSamples.Store(&u.published)
	callHook(&logSamplesPublishedHook)

	for _, reqGroup := range u.stale {
		s.reqStats.invalidate(reqGroup)
	}
}

// publishLoadedOpenSamples publishes the learned-requirement samples of the
// open segment that the store loaded, which its fold frames hold, so that
// what it learns before the next seal includes them.
func (s *logStore) publishLoadedOpenSamples() {
	o := s.open.open

	o.mu.RLock()
	samples := slices.SortedFunc(maps.Keys(o.foot.samples), compareHistSamples)
	o.mu.RUnlock()

	published, _ := openSamples(nil).with(samples)
	s.openSamples.Store(&published)
}

// openSampled returns the published samples of the open segment.
func (s *logStore) openSampled() openSamples {
	if p := s.openSamples.Load(); p != nil {
		return *p
	}

	return nil
}

// sealOpen seals the open segment, covering the log to the folded position,
// publishes it (see addSegment) in place of the open one, then clears the
// open segment's samples, which the sealed segment's now hold. If the seal
// fails before its rename, it cuts the open segment back to its last commit,
// which the next seal seals; once renamed, the next fold or seal finishes it.
func (s *logStore) sealOpen() error {
	w := s.open

	switch {
	case !w.renamed:
		if err := w.seal(s.state.folded); err != nil {
			if !w.renamed {
				err = errors.Join(err, w.reset())
			}

			return s.underName(err)
		}
	default:
		if err := syncDir(s.dir); err != nil {
			return err
		}
	}

	callHook(&logSealedHook)

	if err := s.addSegment(w.n); err != nil {
		return err
	}

	s.open = nil

	callHook(&logSealPublishedHook)
	s.openSamples.Store(nil)

	return nil
}

// appendLookups adds lookups, rglookup and modify records in log order, to w.
func appendLookups(w *histSegmentWriter, lookups []historyLookup) error {
	for _, l := range lookups {
		if l.dropped {
			w.addDrop(l.key, l.seq)
		} else if err := w.addLookup(l.repGroup, l.key, l.seq); err != nil {
			return err
		}
	}

	return nil
}

// callFoldWrittenHook returns what logFoldWrittenHook returns, or nil if it is
// not set.
func callFoldWrittenHook() error {
	if hook := logFoldWrittenHook.Load(); hook != nil {
		return (*hook)()
	}

	return nil
}

// histSegmentLimit returns histSegmentBytes, or what logHistSegmentBytes
// makes it.
func histSegmentLimit() int64 {
	if n := logHistSegmentBytes.Load(); n > 0 {
		return n
	}

	return histSegmentBytes
}

// append appends j's fold frame entry to dst.
func (j *histFoldJob) append(dst []byte) []byte {
	dst = append(dst, j.key[:]...)
	dst = binary.AppendUvarint(dst, j.seq)
	dst = binary.AppendUvarint(dst, uint64(j.block))
	dst = binary.AppendUvarint(dst, uint64(j.idx))
	dst = appendFlatStrings(dst, j.repGroup)
	dst = binary.AppendVarint(dst, j.endSec)
	dst = binary.AppendVarint(dst, j.endNano)
	dst = appendFlatStringSlice(dst, j.deps)
	dst = binary.AppendVarint(dst, j.startNano)
	dst = append(dst, flatFlags(j.exact, j.class.lost))
	dst = appendFlatStrings(dst, string(j.class.state))
	dst = binary.AppendVarint(dst, int64(j.class.exitcode))
	dst = appendFlatStrings(dst, j.class.failReason)

	for _, n := range [...]int64{int64(j.startZone), int64(j.endZone), j.usage.ram, j.usage.disk, j.usage.cpu} {
		dst = binary.AppendVarint(dst, n)
	}

	return dst
}

// due reports whether w is to be sealed: it is full, or its first record is
// histSegmentAge old.
func (w *histSegmentWriter) due() bool {
	maxAge := histSegmentAge

	if n := logHistSegmentAge.Load(); n > 0 {
		maxAge = time.Duration(n)
	}

	return w.full() || time.Since(w.started) >= maxAge
}

// full reports whether w holds histSegmentBytes of records.
func (w *histSegmentWriter) full() bool {
	return w.raw >= histSegmentLimit()
}

// openSegmentFor returns the open segment, first finishing the seal of one
// whose file a seal renamed, then starting one, after the last sealed segment,
// published to the segment index, if there is none.
func (s *logStore) openSegmentFor() (*histSegmentWriter, error) {
	if s.open != nil && s.open.renamed {
		if err := s.sealOpen(); err != nil {
			return nil, err
		}
	}

	if s.open != nil {
		return s.open, nil
	}

	var n uint32 = 1
	if segs := s.segs().segs; len(segs) > 0 {
		n = segs[len(segs)-1].n + 1
	}

	w, err := createHistSegment(s.dir, n, s.ch)
	if err != nil {
		return nil, s.underName(err)
	}

	w.prior = s.segs()
	w.open.live = s.state.pending
	s.open = w
	s.publishOpen(w.open)

	return w, nil
}

// appendCompletions adds each of complete not outranked by history (a
// segment, sealed or open, holding a record of the same key of as high a
// seq, as Phase 1's fold skipped one at or below its key's completeSeq)
// to w, returning the learned-requirement samples of those it adds. Each one
// it adds outranks every earlier one of its key, as each write of a key claims
// it until it has applied (spec "Write path"), so a key's complete records
// reach the log in seq order, and Phase 1's fold recorded the samples of
// each.
//
// It sorts complete by rep group, keeping log order within each, so that a
// rep group's records in the fold share blocks with few others': a query of
// its full details decompresses each block it reads whole, and in log order
// the records of rep groups completing together would be interleaved, every
// block of the fold holding some of each (as a conversion writes rep group by
// rep group, spec E1). Each fold ends its block, so this helps only a fold
// whose completions span more than one block; of a fold that fits in one, a
// query reads the whole block either way. The footer notes the same whatever
// the order: a key's record of the highest seq is the one it indexes, and
// every record's rep group end time stands (histFooterBuilder.complete).
func (s *logStore) appendCompletions(w *histSegmentWriter, complete []historyFolded) ([]histSample, error) {
	segs := s.segs()
	maxSeq := segs.highestSeq()

	slices.SortStableFunc(complete, func(a, b historyFolded) int {
		return strings.Compare(a.job.RepGroup, b.job.RepGroup)
	})

	var samples []histSample

	for i := range complete {
		c := &complete[i]

		if c.seq <= maxSeq && segs.holdsSince(c.key, c.seq) {
			continue
		}

		if err := w.addCompletion(c); err != nil {
			return nil, err
		}

		samples = append(samples, jobStatSamples(c.job)...)
	}

	return samples, nil
}

// dropFolded moves the folded position to f's, which the open segment now
// holds durably, then drops from the in-memory state what f folded, in
// batches, each under the store's lock, in an order that keeps every query's
// answer whole between them, as each batch drops only what the published
// open segment holds: the folded position first, so that a done func the
// folder overtook applies to the live plane only; then the keys a modify
// dropped the rglookups of, which the segment's drops now hide, before any
// rglookup they would hide once their own is dropped; then the overlay's
// completions, with their history key index entries, which the segment's key
// index now holds, and rglookups. Then it notes why each key it dropped from
// is still pending, if it is (see notePendingDropped), and shrinks the maps it
// dropped from (see logState.shrinkDropped). Last it notes f's position as the
// one from which no overlay entry is folded (logState.dropped).
func (s *logStore) dropFolded(f *historyFold) {
	s.raisePosition(&s.state.folded, f.to)
	callHook(&logFoldBatchHook)

	s.inFoldBatches(len(f.lookups), func(i int) {
		if l := f.lookups[i]; l.dropped {
			s.state.relook(l.key, l.seq)
		}
	})

	s.inFoldBatches(len(f.complete), func(i int) {
		c := &f.complete[i]
		s.state.unfold(c.key, c.seq)
		s.state.unfoldEnd(c.job.RepGroup, c.job.EndTime)
		s.state.unhistory(c.key, c.seq)
	})

	s.inFoldBatches(len(f.lookups), func(i int) {
		if l := f.lookups[i]; !l.dropped {
			s.state.unlookUp(l.repGroup, l.key, l.seq)
			s.state.unlookUpRG(l.repGroup)
		}
	})

	s.notePendingDropped(f)

	s.mu.Lock()
	s.state.shrinkDropped()
	s.mu.Unlock()

	s.raisePosition(&s.state.dropped, f.to)
}

// notePendingDropped notes why each key f folded is pending now that
// dropFolded has dropped what f folded of it (see logState.notePending), a
// batch at a time under the store's lock.
func (s *logStore) notePendingDropped(f *historyFold) {
	keys := make([]logKey, 0, len(f.lookups)+len(f.complete))

	for _, l := range f.lookups {
		keys = append(keys, l.key)
	}

	for i := range f.complete {
		keys = append(keys, f.complete[i].key)
	}

	s.inBatchesOf(len(keys), histPendingBatch, func(i int) { s.state.notePendingDropped(keys[i]) })
}

// openSamplesWith returns the update that publishes the open segment's
// samples with samples: the req groups it makes stale are those of samples
// that neither the open segment nor the sealed segments held.
// It is nil if samples add none.
func (s *logStore) openSamplesWith(samples []histSample) (*openSamplesUpdate, error) {
	if len(samples) == 0 {
		return nil, nil //nolint:nilnil // no samples to publish is not an error
	}

	published, added := s.openSampled().with(samples)
	if len(added) == 0 {
		return nil, nil //nolint:nilnil // as above
	}

	segs := s.segs()
	added = slices.DeleteFunc(added, func(sample histSample) bool {
		_, held := slices.BinarySearch(segs.sampleValues(sample.reqGroup, sample.kind), sample.value)

		return held
	})

	return &openSamplesUpdate{published: published, stale: sampleReqGroups(added)}, nil
}

// raisePosition moves *pos, a position in the store's state, to to, unless it
// is past it already, under the store's lock.
func (s *logStore) raisePosition(pos *historyPos, to historyPos) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if to.after(*pos) {
		*pos = to
	}
}

// foldIntoSegment writes f, a fold of the log from the folder's position, into
// the open segment, starting one if need be, commits it, publishes its
// learned-requirement samples (see publishOpenSamples), drops from memory what
// it folded (see dropFolded), moves the folder's position to f's, and seals
// the segment if it is due (see histSegmentWriter.due). A fold of no history
// moves the folder's position alone. A failure cuts the open segment back to
// its last commit, so the fold made again from the folded position writes it
// once.
func (s *logStore) foldIntoSegment(f *historyFold) error {
	if f.empty() {
		s.foldTo = f.to

		return s.sealIfDue()
	}

	began := time.Now()

	w, err := s.openSegmentFor()
	if err != nil {
		return err
	}

	update, err := s.appendFold(w, f)
	if err == nil {
		err = w.commit(f.to)
	}

	if err != nil {
		return s.underName(errors.Join(err, w.reset()))
	}

	s.publishOpenSamples(update)
	s.dropFolded(f)
	s.foldTo = f.to
	s.foldStats.observe(f.items(), began)

	return s.sealIfDue()
}

// appendFold adds f's records to the open segment w: its rglookup and modify
// records, in log order, its complete records with the learned-requirement
// samples of those the segment indexes (see appendCompletions), its removed
// deps records, and its exitstat records' samples, and returns the update
// publishing those samples once w commits them.
func (s *logStore) appendFold(w *histSegmentWriter, f *historyFold) (*openSamplesUpdate, error) {
	if err := appendLookups(w, f.lookups); err != nil {
		return nil, err
	}

	samples, err := s.appendCompletions(w, f.complete)
	if err != nil {
		return nil, err
	}

	for _, r := range f.removedDeps {
		w.addRemovedDeps(r.key, r.seq, r.depDeps)
	}

	for i := range f.samples {
		samples = append(samples, f.samples[i].failStatSamples()...)
	}

	w.addSamples(samples...)

	if err = callFoldWrittenHook(); err != nil {
		return nil, err
	}

	return s.openSamplesWith(samples)
}

// freezeOpen freezes the open segment's keys and rglookups if a freeze is due
// (see histOpen.apply), as after recovery, which leaves them unfrozen.
func (s *logStore) freezeOpen() {
	if s.open != nil && s.open.open.foot.freezeDue() {
		s.open.open.freeze()
	}
}

// sealIfDue seals the open segment if it is due (see histSegmentWriter.due).
func (s *logStore) sealIfDue() error {
	if s.open == nil || !s.open.due() {
		return nil
	}

	return s.sealOpen()
}

// sealNow seals the open segment, if there is one, whether or not it is due.
// sealForVersion calls it so a backup has a restorable checkpoint, and tests
// call it to flush history as the folder would after a while.
func (s *logStore) sealNow() error {
	s.foldMu.Lock()
	defer s.foldMu.Unlock()

	if s.foldClosed {
		return errDBClosed
	}

	if s.open == nil {
		return nil
	}

	return s.sealOpen()
}

// closeOpen closes the open segment's file, if there is one, leaving it to
// the next open, which keeps it to its last commit (see loadHistOpen).
func (s *logStore) closeOpen() error {
	w := s.open
	if w == nil {
		return nil
	}

	s.open = nil

	err := w.f.Close()
	if errors.Is(err, os.ErrClosed) {
		err = nil
	}

	return err
}
