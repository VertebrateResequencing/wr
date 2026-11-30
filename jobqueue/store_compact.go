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

// This file is `wr manager compact` (spec E6): offline, holding the store lock,
// it converts a bbolt file to a store (E1), then recovers the store, folds its
// log and seals the open history segment, makes a checkpoint, which deletes the
// wal files and checkpoints before its cut, and merges each contiguous run of
// small sealed segments into one.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/ugorji/go/codec"
)

// compactPoint is a point in a merge of segments at which logCompactHook is
// called.
type compactPoint uint8

const (
	// compactAtRename is just before a merge renames its segment into place;
	// an error from the hook there stands for the rename's.
	compactAtRename compactPoint = iota

	// compactAtMerged is once a merge has renamed its segment into place,
	// before it deletes the segments it merged; an error from the hook there
	// stands for a crash.
	compactAtMerged
)

// logCompactHook, if set, is called at each compactPoint of a merge, which
// fails with the error it returns. It is prod-inert.
var logCompactHook atomic.Pointer[func(at compactPoint) error] //nolint:gochecknoglobals // a test seam

// callCompactHook returns what logCompactHook returns at at, or nil if it is
// not set.
func callCompactHook(at compactPoint) error {
	if hook := logCompactHook.Load(); hook != nil {
		return (*hook)(at)
	}

	return nil
}

// histSegmentRaw is a sealed segment's number and the uncompressed bytes of
// its records.
type histSegmentRaw struct {
	n   uint32
	raw int64
}

// readSegmentRaw returns the histSegmentRaw of sealed segment n in dir: the
// raw bytes its last fold frame notes, which follows its last block, as every
// sealed segment's last commit is.
func readSegmentRaw(dir string, n uint32) (histSegmentRaw, error) {
	f, err := os.Open(histSegmentPath(dir, n))
	if err != nil {
		return histSegmentRaw{}, err
	}

	raw, err := sealedRaw(f)
	if err = errors.Join(err, f.Close()); err != nil {
		return histSegmentRaw{}, fmt.Errorf("history segment %08x: %w", n, err)
	}

	return histSegmentRaw{n: n, raw: raw}, nil
}

// mergeSmallSegments merges each run compactRuns gives of the sealed segments
// in dir into one segment (see mergeSegments), so that the segments a folder
// sealed by age, or a store of little history, become as few as segments it
// fills.
func mergeSmallSegments(dir string) error {
	numbers, err := histSegmentNumbers(dir)
	if err != nil {
		return err
	}

	segs := make([]histSegmentRaw, len(numbers))

	for i, n := range numbers {
		if segs[i], err = readSegmentRaw(dir, n); err != nil {
			return err
		}
	}

	for _, run := range compactRuns(segs, histSegmentLimit()) {
		if err = mergeSegments(dir, run); err != nil {
			return err
		}
	}

	return nil
}

// mergeSegments merges run, the numbers of a contiguous run of sealed segments
// in dir, into one numbered the run's last (spec E6): it writes it as
// NNNNNNNN.hist.tmp, fsyncs it and renames it over the run's last, durably,
// then deletes the others, durably. A crash before the rename leaves the
// .tmp, which the next open deletes (see loadHistOpen); one after it leaves
// segments the merged one repeats, which a key lookup (the newest segment
// wins) and the queries, which give each key once, read as they read the run.
// On an error before the rename the .tmp is removed and the run is unchanged.
func mergeSegments(dir string, run []uint32) error {
	if err := placeMerged(dir, run); err != nil {
		return err
	}

	if err := callCompactHook(compactAtMerged); err != nil {
		return err
	}

	for _, n := range run[:len(run)-1] {
		if err := os.Remove(histSegmentPath(dir, n)); err != nil {
			return err
		}
	}

	return syncDir(dir)
}

// placeMerged writes the merge of run, sealed segments in dir, and renames it
// over the run's last, durably, removing its .tmp if it fails before the
// rename.
func placeMerged(dir string, run []uint32) error {
	m, err := newHistMerge(dir, run)
	if err != nil {
		return err
	}

	last := run[len(run)-1]
	path := histSegmentPath(dir, last)

	if err = m.write(last); err == nil {
		err = callCompactHook(compactAtRename)
	}

	if err == nil {
		err = os.Rename(path+storeTmpExt, path)
	}

	if err != nil {
		return errors.Join(err, removeIfExists(path+storeTmpExt))
	}

	return syncDir(dir)
}

// newHistMerge reads the footers of run, the numbers of sealed segments in
// dir.
func newHistMerge(dir string, run []uint32) (*histMerge, error) {
	m := &histMerge{dir: dir, x: newHistIndex(dir), lastDrop: make(map[logKey]int)}

	for i, n := range run {
		footer, off, _, err := readHistFooter(dir, n)
		if err != nil {
			return nil, err
		}

		m.x.add(n, off, footer)
		m.footers = append(m.footers, footer)

		for _, k := range footer.drops {
			m.lastDrop[k] = i
		}
	}

	return m, nil
}

// removeIfExists removes path, if there is anything there.
func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	return nil
}

// compactRuns returns the runs of segs, ascending by number, to merge: each a
// contiguous run of 2 or more segments smaller than limit raw bytes, whose
// raw bytes total at most limit, so that a merged segment is no bigger than
// one the folder fills. A segment of limit bytes or more ends a run, as a
// merge takes only a contiguous run of segment numbers (spec E6).
func compactRuns(segs []histSegmentRaw, limit int64) [][]uint32 {
	var (
		runs  [][]uint32
		run   []uint32
		total int64
	)

	for _, seg := range segs {
		small := seg.raw < limit
		if !small || total+seg.raw > limit {
			runs, run, total = withRun(runs, run), nil, 0
		}

		if small {
			run = append(run, seg.n)
			total += seg.raw
		}
	}

	return withRun(runs, run)
}

// withRun returns runs with run added, if it holds more than one segment.
func withRun(runs [][]uint32, run []uint32) [][]uint32 {
	if len(run) > 1 {
		return append(runs, run)
	}

	return runs
}

// histMerge is a merge of a contiguous run of sealed segments: their index,
// for reading their records, and each one's footer.
type histMerge struct {
	dir     string
	x       *histIndex
	footers []*histFooter

	// lastDrop is the index in the run of the last segment dropping each key
	// a segment of the run drops.
	lastDrop map[logKey]int
}

// postingValid reports whether a posting of k in the run's segment i stands:
// no later segment of the run drops k. One in segment i dropped only those
// before it, which segment i does not hold.
func (m *histMerge) postingValid(k logKey, i int) bool {
	d, ok := m.lastDrop[k]

	return !ok || d <= i
}

// write writes the merged segment, numbered n, as NNNNNNNN.hist.tmp in m's
// directory, holding, of each key, the record of the newest segment of the
// run holding one, as a key lookup finds it, the rglookups and reverse dep
// group postings of the run that no later segment of it drops, and every
// drop, rep group end time, dep group seen and sample of the run, and
// covering the log as far as the run's last segment. Records are copied as
// they are, not decoded. Its one fold frame notes its raw bytes, as every
// sealed segment's last does (see readSegmentRaw).
func (m *histMerge) write(n uint32) error {
	w, err := createHistSegment(m.dir, n, new(codec.BincHandle))
	if err != nil {
		return err
	}

	folded := m.footers[len(m.footers)-1].folded

	err = m.fill(w)
	if err == nil {
		err = w.commit(folded)
	}

	if err == nil {
		err = w.writeTail(folded)
	}

	return errors.Join(err, w.f.Close())
}

// fill adds to w the records and footer of the merge.
func (m *histMerge) fill(w *histSegmentWriter) error {
	b := &w.open.foot

	for i := range m.footers {
		if err := m.noteGroups(b, i); err != nil {
			return err
		}
	}

	winners := m.winners()

	for i, seg := range m.x.segs {
		if err := m.copyRecords(w, seg, i, winners[i]); err != nil {
			return err
		}
	}

	return nil
}

// winners returns, by index in the run, the key index entries of each
// segment that no later segment of the run has an entry of the key of.
func (m *histMerge) winners() [][]histKeyEntry {
	winners := make([][]histKeyEntry, len(m.footers))
	seen := make(map[logKey]struct{})

	for i := len(m.footers) - 1; i >= 0; i-- {
		for _, e := range m.footers[i].keys {
			if _, later := seen[e.key]; !later {
				seen[e.key] = struct{}{}
				winners[i] = append(winners[i], e)
			}
		}
	}

	return winners
}

// noteGroups notes in b what the run's segment i adds to the merged footer
// beyond its records: its rglookups and reverse dep group postings that no
// later segment of the run drops, keeping every rep group though its posting
// is then empty, and its drops, rep group end times, dep groups seen,
// samples and highest seq. A drop, whose seq the footer does not hold, drops
// none of the merged reverse dep group postings, noted at the highest seq,
// as those it should drop are not merged.
func (m *histMerge) noteGroups(b *histFooterBuilder, i int) error {
	footer := m.footers[i]

	for j, p := range footer.repGroups {
		if err := m.noteLookups(b, i, p.name, footer.repGroupOffs[j]); err != nil {
			return err
		}
	}

	m.noteRevDeps(b, i)
	m.noteSections(b, footer)

	return nil
}

// noteLookups notes in b repGroup, and the rglookups of its postings frame at
// off in the run's segment i that no later segment of the run drops.
func (m *histMerge) noteLookups(b *histFooterBuilder, i int, repGroup string, off uint64) error {
	keys, err := readHistPosting(m.dir, m.x.segs[i].n, off)
	if err != nil {
		return err
	}

	b.noteRepGroup(repGroup)

	for _, k := range keys {
		if m.postingValid(k, i) {
			b.lookup(repGroup, k)
		}
	}

	return nil
}

// noteRevDeps notes in b the reverse dep group postings of the run's segment
// i that no later segment of the run drops.
func (m *histMerge) noteRevDeps(b *histFooterBuilder, i int) {
	for _, p := range m.footers[i].revDeps {
		for _, k := range p.keys {
			if m.postingValid(k, i) {
				b.noteRevDeps(k, math.MaxUint64, []string{p.name})
			}
		}
	}
}

// noteSections notes in b footer's drops, rep group end times, dep groups
// seen, samples and highest seq.
func (m *histMerge) noteSections(b *histFooterBuilder, footer *histFooter) {
	for _, k := range footer.drops {
		b.drops[k] = 0
	}

	for _, g := range footer.repGroupEnds {
		b.noteGroupEnd(g.name, g.end)
	}

	for _, dg := range footer.depGroupsSeen {
		b.depSeen[strings.Clone(dg)] = struct{}{}
	}

	for _, s := range footer.samples {
		s.reqGroup = strings.Clone(s.reqGroup)
		b.samples[s] = struct{}{}
	}

	b.maxSeq = max(b.maxSeq, footer.maxSeq)
}

// copyRecords copies to w the record of each of entries, key index entries of
// seg, the run's segment i, noting in w's footer each one's key index entry,
// facets and dep groups, as seg's footer has them.
func (m *histMerge) copyRecords(w *histSegmentWriter, seg *histSegment, i int, entries []histKeyEntry) error {
	if len(entries) == 0 {
		return nil
	}

	depGroups := keyGroups(m.footers[i].depGroups, entries)
	facets := make(map[uint32]*histFacetCluster)
	refs := make([]histRef, len(entries))

	for j, e := range entries {
		refs[j] = histRef{seg: seg, entry: e}
	}

	var rec []byte

	return m.x.eachRecord(refs, func(parsed histJobRecord) error {
		entry, _ := seg.entry(parsed.key)

		fe, cl, err := m.facetEntry(facets, i, entry)
		if err != nil {
			return err
		}

		rec = parsed.append(rec[:0])

		return copyRecord(w, rec, parsed, fe, cl, depGroups[parsed.key])
	})
}

// keyGroups returns the names of postings each of entries' keys is in, each
// cloned.
func keyGroups(postings []histPosting, entries []histKeyEntry) map[logKey][]string {
	wanted := make(map[logKey]struct{}, len(entries))
	for _, e := range entries {
		wanted[e.key] = struct{}{}
	}

	groups := make(map[logKey][]string)

	for _, p := range postings {
		name := strings.Clone(p.name)

		for _, k := range p.keys {
			if _, ok := wanted[k]; ok {
				groups[k] = append(groups[k], name)
			}
		}
	}

	return groups
}

// copyRecord adds rec, parsed as parsed, to w, noting its key index entry in
// w's footer with fe's times, their zones and its usage, cl, its class (nil
// for none), and depGroups.
func copyRecord(w *histSegmentWriter, rec []byte, parsed histJobRecord, fe histFacetEntry, cl *histClass,
	depGroups []string,
) error {
	block, idx, err := w.addRecord(rec)
	if err != nil {
		return err
	}

	b := &w.open.foot

	class := uint32(histClassUnknown)
	if cl != nil {
		class = b.class(*cl)
	}

	b.jobs[parsed.key] = histBuiltJob{seq: parsed.seq, block: block, idx: idx, end: fe.end, start: fe.start,
		class: class, startZone: fe.startZone, endZone: fe.endZone, usage: fe.usage}

	if len(depGroups) > 0 {
		b.jobDeps[parsed.key] = depGroups
	}

	return nil
}

// facetEntry returns the facets entry of the record entry names in the run's
// segment i, and its class, nil if it has none, reading its facets frame into
// facets if it is not there. A record with no entry is errStoreCorrupt.
func (m *histMerge) facetEntry(facets map[uint32]*histFacetCluster, i int,
	entry histKeyEntry,
) (histFacetEntry, *histClass, error) {
	seg := m.x.segs[i]
	cluster := entry.block / histFacetBlocks

	c, ok := facets[cluster]
	if !ok && int(cluster) < len(seg.facetOffs) && seg.facetOffs[cluster] != 0 {
		var err error
		if c, err = readHistFacetCluster(m.dir, seg.n, seg.facetOffs[cluster]); err != nil {
			return histFacetEntry{}, nil, err
		}

		facets[cluster] = c
	}

	fe, found := c.entry(entry.block, entry.idx)
	if !found {
		return histFacetEntry{}, nil, fmt.Errorf("%w: history segment %08x has no facets of its record %d of "+
			"block %d", errStoreCorrupt, seg.n, entry.idx, entry.block)
	}

	if fe.class == histClassUnknown {
		return fe, nil, nil
	}

	return fe, &c.classes[fe.class], nil
}

// CompactStats reports what CompactDBFileStats did.
type CompactStats struct {
	// BeforeSize and AfterSize are the database's size in bytes before and
	// after compaction: a bbolt file's, or the total of a store directory's
	// files.
	BeforeSize int64
	AfterSize  int64
}

// CompactDBFileStats is the entry point for the offline `wr manager compact`
// subcommand (spec E6), which compacts an existing database. Holding the
// store lock (dbFile + ".lock", beside dbFile as configured), it handles what
// an interrupted restore left beside the existing dbFile, or where a symbolic
// link at dbFile leads (see undoRestoreLeftovers), converts a bbolt file
// there to a store directory as a manager start would (spec E1), reporting
// progress beside dbFile as configured, then compacts the store directory
// there (see compactStoreDir). Its stats' sizes are of dbFile before, a bbolt
// file or a store directory's files, and the store directory's files after;
// nothing is decoded, so no job is unreadable. If a manager holds the lock it
// fails with an error wrapping ErrDBLocked, after waiting
// managerDBOpenTimeout for it. Unlike a manager start, it puts nothing back
// at a missing dbFile: if nothing is at dbFile, it returns os.Stat's error
// and creates nothing, though a .corrupt or .sync a manager start would put
// back is beside it.
func CompactDBFileStats(dbFile string) (stats CompactStats, err error) {
	// a missing dbFile is reported as stat's error before taking the lock, so
	// it names dbFile and leaves no dbFile + ".lock" behind.
	if _, err = os.Stat(dbFile); err != nil {
		return stats, err
	}

	ctx := context.Background()

	// its errors are not worded as a manager start's (see lockStore), whose
	// advice to start wr again does not fit a compaction.
	lock, err := takeStoreLock(ctx, dbFile)
	if err != nil {
		return stats, err
	}

	stats, err = compactLocked(ctx, dbFile)

	return stats, errors.Join(err, lock.release())
}

// compactLocked is CompactDBFileStats once it holds the lock.
func compactLocked(ctx context.Context, dbFile string) (CompactStats, error) {
	var stats CompactStats

	cfg := storeConfig{dbFile: dbFile, configuredDBFile: dbFile, kind: storeKindLog}

	var err error
	if cfg.dbFile, err = resolveDBFile(dbFile); err != nil {
		return stats, err
	}

	if err = undoRestoreLeftovers(ctx, cfg.dbFile); err != nil {
		return stats, err
	}

	if stats.BeforeSize, err = treeBytes(cfg.dbFile); err != nil {
		return stats, err
	}

	if _, err = convertOnOpen(ctx, cfg); err != nil {
		return stats, err
	}

	if err = compactStoreDir(ctx, cfg); err != nil {
		return stats, err
	}

	stats.AfterSize, err = treeBytes(cfg.dbFile)

	return stats, err
}

// treeBytes returns the total size of the files at or under path, or 0 with
// the error if it could not size them all.
func treeBytes(path string) (int64, error) {
	var total int64

	err := filepath.WalkDir(path, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}

		info, err := entry.Info()
		if err != nil {
			return err
		}

		total += info.Size()

		return nil
	})
	if err != nil {
		return 0, err
	}

	return total, nil
}

// compactStoreDir compacts the store directory at cfg.dbFile, whose lock the
// caller holds: it recovers the store, folds its log to its end, seals the
// open history segment and makes a checkpoint, which deletes the wal files
// and checkpoints before its cut, leaving one empty wal file, then merges
// each contiguous run of small sealed segments (see mergeSmallSegments). One
// that is not a store directory is errNotStoreDir, naming cfg.configuredDBFile.
func compactStoreDir(ctx context.Context, cfg storeConfig) error {
	if err := checkStoreDir(cfg.dbFile, cfg.configuredDBFile); err != nil {
		return err
	}

	s, err := recoverLogStore(ctx, cfg.dbFile, nil)
	if err != nil {
		return err
	}

	// only compactLog makes a checkpoint, so that none rotates the writer
	// after it.
	s.manualCheckpoints = true
	s.startBackground()

	if err = errors.Join(s.compactLog(), s.close(ctx)); err != nil {
		return err
	}

	return mergeSmallSegments(cfg.dbFile)
}

// sealedRaw returns the raw bytes the last fold frame of sealed segment f
// notes, reading only its frames from its last block to its footer.
func sealedRaw(f *os.File) (int64, error) {
	footer, footerOff, _, err := readHistFooterOf(f)
	if err != nil {
		return 0, err
	}

	var from uint64
	if len(footer.blocks) > 0 {
		from = footer.blocks[len(footer.blocks)-1]
	}

	return lastFoldRaw(io.NewSectionReader(f, int64(from), int64(footerOff-from))) //nolint:gosec // offsets
}

// lastFoldRaw returns the raw bytes the last fold frame of r notes, reading its
// frames until one that is neither a block nor a fold frame.
func lastFoldRaw(r io.Reader) (int64, error) {
	raw := int64(-1)

	_, err := wal.ScanFrames(r, func(_ int64, isBlock bool, payload []byte) error {
		if isBlock {
			return nil
		}

		frame, ok := parseHistFoldFrame(payload)
		if !ok {
			return errHistOpenEnd
		}

		raw = frame.mark.raw

		return nil
	})
	if errors.Is(err, errHistOpenEnd) {
		err = nil
	}

	if err == nil && raw < 0 {
		err = fmt.Errorf("%w: no fold frame after its last block", errStoreCorrupt)
	}

	return raw, err
}

// compactLog folds the log to its durable end, seals the open history segment
// and makes a checkpoint, whose backlog is then empty.
func (s *logStore) compactLog() error {
	if err := s.foldNow(); err != nil {
		return err
	}

	if err := s.sealNow(); err != nil {
		return err
	}

	return s.checkpoint()
}
