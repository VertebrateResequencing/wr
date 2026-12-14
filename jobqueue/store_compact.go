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
// wal files and checkpoints before its cut, unless the store has a backup
// location, and merges each contiguous run of small sealed segments into one.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"strings"
	"sync/atomic"

	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/ugorji/go/codec"
)

// errCompactSelfContained is CompactDBFileStats's error for a self-contained
// backup at dbFile, as a teardown or `wr manager backup -p` leaves it: there is
// no store to compact until a manager start restores one from it.
var errCompactSelfContained = errors.New("the db file is a self-contained backup")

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
// fills. Each merge calls noteReplaced, if not nil, as for a store with a
// backup location, with the segments it replaces and the one it merges them
// into (see mergeSegments).
func mergeSmallSegments(dir string, noteReplaced func(replaced []uint32, into uint32) error) error {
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
		if err = mergeSegments(dir, run, noteReplaced); err != nil {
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
// If noteReplaced is not nil, it is called with the others, and the run's
// last, which the merged segment is numbered, before they are deleted, to
// note them durably (see mergedSegmentsFile), so that a backup tick deletes
// the backup's copies of them only once it has shipped the merged segment,
// and never those of a segment the store lost any other way.
func mergeSegments(dir string, run []uint32, noteReplaced func(replaced []uint32, into uint32) error) error {
	if err := placeMerged(dir, run); err != nil {
		return err
	}

	if noteReplaced != nil {
		if err := noteReplaced(run[:len(run)-1], run[len(run)-1]); err != nil {
			return err
		}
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
// rename, unless that was because something no store writes is at the .tmp's
// name (errStoreNameTaken), which is left.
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
		err = storeRename(path+storeTmpExt, path)
	}

	if errors.Is(err, errStoreNameTaken) {
		return err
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
// drop, rep group end time and sample of the run, and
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
	b.mergedFrom = m.x.segs[0].n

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
// is then empty, and its drops, rep group end times, samples and highest
// seq. A drop, whose seq the footer does not hold, drops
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

	return m.noteAttrs(b, i)
}

// noteAttrs notes in b the attributions of the run's segment i whose key no
// later segment of the run drops, as standing whatever drops b notes, as
// those it should not stand by are not noted; the footer leaves out those of
// a completion a later one of its key outranks (see attrStands).
func (m *histMerge) noteAttrs(b *histFooterBuilder, i int) error {
	seg := m.x.segs[i]

	for _, d := range m.footers[i].attrDir {
		attrs, err := m.x.attrList(seg, d.name, seg.attrs[d.name])
		if err != nil {
			return err
		}

		var run []histBuiltAttr

		for _, a := range attrs {
			if m.postingValid(a.key, i) {
				run = append(run, b.builtAttr(&histRGAttr{repGroup: d.name, histAttr: a, ev: math.MaxUint64}))
			}
		}

		b.addAttrRun(d.name, run)
	}

	b.compactAttrs()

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

// noteSections notes in b footer's drops, rep group end times, samples,
// highest seq and count deltas, whose sum over the run is what the run
// changes of each rep group's counts, as the merge leaves every query's
// answer as it was.
func (m *histMerge) noteSections(b *histFooterBuilder, footer *histFooter) {
	for _, c := range footer.counts {
		b.addCount(c.repGroup, c.class, c.delta)
	}

	for _, k := range footer.drops {
		b.drops[k] = 0
	}

	for _, g := range footer.repGroupEnds {
		b.noteGroupEnd(g.name, g.end)
	}

	for _, s := range footer.samples {
		s.reqGroup = strings.Clone(s.reqGroup)
		b.samples[s] = struct{}{}
	}

	b.maxSeq = max(b.maxSeq, footer.maxSeq)
}

// copyRecords copies to w the record of each of entries, key index entries of
// seg, the run's segment i, noting in w's footer each one's key index entry
// and facets, as seg's footer has them.
func (m *histMerge) copyRecords(w *histSegmentWriter, seg *histSegment, i int, entries []histKeyEntry) error {
	if len(entries) == 0 {
		return nil
	}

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

		return copyRecord(w, rec, parsed, fe, cl)
	})
}

// copyRecord adds rec, parsed as parsed, to w, noting its key index entry in
// w's footer with fe's times, their zones and its usage, and cl, its class
// (nil for none).
func copyRecord(w *histSegmentWriter, rec []byte, parsed histJobRecord, fe histFacetEntry, cl *histClass) error {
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
// back is beside it. Nor does it restore a self-contained backup at dbFile, as
// a teardown or `wr manager backup -p` leaves it: it refuses one, before
// taking the lock or changing anything, with an error wrapping
// errCompactSelfContained, advising a manager start first. dbBkFile is the
// manager's backup location, "" for none: with one, compaction deletes no wal
// file or checkpoint, so that the next start's backup ticks continue the
// incremental backup (spec E4) rather than make it again, and delete them once
// they have shipped what it lacks.
func CompactDBFileStats(dbFile, dbBkFile string) (stats CompactStats, err error) {
	dbFile, dbBkFile = cleanStorePath(dbFile), cleanStorePath(dbBkFile)

	// a missing dbFile is reported as stat's error, and a self-contained
	// backup refused, before taking the lock, so that it names dbFile and
	// leaves no dbFile + ".lock" behind.
	if err = refuseSelfContained(dbFile); err != nil {
		return stats, err
	}

	ctx := context.Background()

	lock, err := lockStore(ctx, dbFile)
	if err != nil {
		return stats, err
	}

	stats, err = compactLocked(ctx, dbFile, dbBkFile)

	return stats, errors.Join(err, lock.release())
}

// compactLocked is CompactDBFileStats once it holds the lock. Its errors name
// paths in the store under dbFile as given (see namedUnder).
func compactLocked(ctx context.Context, dbFile, dbBkFile string) (stats CompactStats, err error) {
	cfg := storeConfig{dbFile: dbFile, configuredDBFile: dbFile, dbBkFile: dbBkFile}

	if cfg.dbFile, err = resolveDBFile(dbFile); err != nil {
		return stats, err
	}

	defer func() { err = namedUnder(err, cfg.dbFile, dbFile) }()

	if err = undoRestoreLeftovers(ctx, cfg.dbFile, dbFile, false); err != nil {
		return stats, err
	}

	if stats.BeforeSize, err = storeBytes(cfg.dbFile); err != nil {
		return stats, err
	}

	if _, err = convertOnOpen(ctx, cfg); err != nil {
		return stats, err
	}

	if err = compactStoreDir(ctx, cfg); err != nil {
		return stats, err
	}

	stats.AfterSize, err = storeBytes(cfg.dbFile)

	return stats, err
}

// refuseSelfContained returns os.Stat's error for dbFile, or one wrapping
// errCompactSelfContained, naming dbFile, if it is a regular file holding a
// tar, as a self-contained backup is. A read error is returned as hasTarMagic
// words it.
func refuseSelfContained(dbFile string) error {
	info, err := os.Stat(dbFile)
	if err != nil || !info.Mode().IsRegular() {
		return err
	}

	isTar, err := hasTarMagic(dbFile, dbFile)
	if err != nil {
		return err
	}

	if isTar {
		return fmt.Errorf("%w (%s), which the manager restores from when it next starts; start the manager "+
			"once, then compact", errCompactSelfContained, dbFile)
	}

	return nil
}

// storeBytes returns the size of the database at path: a bbolt file's own
// size, or, if path is a store's directory, storeFilesBytes of it; or 0 with
// the error if it could not size them all.
func storeBytes(path string) (int64, error) {
	info, err := os.Stat(path)

	switch {
	case err != nil:
		return 0, err
	case !info.IsDir():
		return info.Size(), nil
	}

	return storeFilesBytes(path)
}

// storeFilesBytes returns the total size of the regular files in the store
// directory dir, not in its subdirectories, named as files a store writes
// (see isStoreWritten). Nothing else in it is the store's, and a
// subdirectory, such as a mount point's lost+found, may be one it cannot
// read.
func storeFilesBytes(dir string) (int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}

	var total int64

	for _, entry := range entries {
		if !entry.Type().IsRegular() || !isStoreWritten(entry.Name()) {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			return 0, err
		}

		total += info.Size()
	}

	return total, nil
}

// compactStoreDir compacts the store directory at cfg.dbFile, whose lock the
// caller holds: it recovers the store, folds its log to its end, seals the
// open history segment and makes a checkpoint, which deletes the wal files
// and checkpoints before its cut, leaving one empty wal file, then merges
// each contiguous run of small sealed segments (see mergeSmallSegments). One
// that is not a store directory is errNotStoreDir, naming cfg.configuredDBFile.
// Its caller, compactLocked, names its other errors' paths as configured.
//
// A store with a backup location (cfg.dbBkFile) keeps every wal file and
// checkpoint (keepRedundantFiles), as an export does: its incremental backup
// may still need bytes of them, and a store whose first local wal file no
// longer continues the backup's would make it again as a first backup (see
// startBackupAgain), shipping every sealed segment again. The next start's
// ticks ship what is new and delete them (see deleteShipped), and replace the
// backup's copies of the segments a merge replaced, which it notes in
// mergedSegmentsFile (see shipSegments), a backup started again included.
func compactStoreDir(ctx context.Context, cfg storeConfig) error {
	if err := checkStoreDir(cfg.dbFile, cfg.configuredDBFile); err != nil {
		return err
	}

	redundant := deleteRedundantFiles
	if cfg.dbBkFile != "" {
		redundant = keepRedundantFiles
	}

	s, err := recoverLogStore(ctx, cfg.dbFile, cfg.configuredDBFile, nil, redundant)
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

	var noteReplaced func(replaced []uint32, into uint32) error
	if cfg.dbBkFile != "" {
		noteReplaced = func(replaced []uint32, into uint32) error {
			return noteMergedSegments(cfg.dbFile, cfg.configuredDBFile, replaced, into)
		}
	}

	return mergeSmallSegments(cfg.dbFile, noteReplaced)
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
