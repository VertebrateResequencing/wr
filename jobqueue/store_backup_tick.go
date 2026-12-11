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

// This file holds the log store's incremental backups (spec E4): ticks that
// copy to the backup only what is new since the last, never shipping a byte
// twice: each sealed history segment once, the newest checkpoint once, and wal
// bytes as parts. A backup names the store that ships to it by the store's
// identity.

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
)

const (
	// backupPartOffDigits is how many hex digits the start offset in a wal
	// part's name, NNNNNNNN.wal.OOOOOOOOOOOOOOOO, has.
	backupPartOffDigits = 16

	// backupFailedLogMsg is logged at error, at most once per
	// backupFailedLogEvery, while incremental backup ticks fail.
	backupFailedLogMsg   = "incremental backup failed"
	backupFailedLogEvery = time.Minute

	// backupCheckpointKeptLogMsg is logged at warn by a tick that keeps the
	// backup's checkpoint because the newest local one's histFrom is past the
	// history it shipped.
	backupCheckpointKeptLogMsg = "incremental backup kept its checkpoint: the newest one's histFrom is past " +
		"the history it holds"

	// backupStartedAgainLogMsg is logged at warn by a store's first tick when
	// its local wal files do not continue the backup's, so the backup is made
	// again as a first one (see startBackupAgain).
	backupStartedAgainLogMsg = "incremental backup started again as a first backup: the store no longer has " +
		"the wal files that would continue it"

	// backupOtherStoreLogMsg is logged at warn by a store's first tick when
	// the backup holds another store's identity, so it deletes the backup's
	// files and makes it again as a first backup (see wipeOtherStoresBackup).
	backupOtherStoreLogMsg = "incremental backup started again as a first backup: it was made from another " +
		"store, or from this one before it was restored from a self-contained backup, so its files were deleted"

	// backupForeignKeptLogMsg is logged at warn, with the names, by a tick
	// that deletes another store's backup (see wipeOtherStoresBackup) but
	// leaves files, subdirectories or other entries, such as symbolic links,
	// in it that no store writes.
	backupForeignKeptLogMsg = "incremental backup left files and directories no store writes in the backup it " +
		"started again"

	// backupForeignTmpKeptLogMsg is logged at warn, with the names, by a tick
	// that reads the backup afresh and finds .tmp files in it that no store
	// writes, or subdirectories or other entries that are not regular files,
	// such as symbolic links, which it leaves, deleting only a store's
	// leftover .tmp files.
	backupForeignTmpKeptLogMsg = "incremental backup left .tmp files and directories no store writes in the backup"

	// backupGoneLogMsg is logged at warn by a tick that finds the backup no
	// longer holds an identity after the store's first tick read it, as when
	// it was moved or deleted, so it makes it again as a first backup (see
	// startAgainIfIdentityGone).
	backupGoneLogMsg = "incremental backup started again as a first backup: the backup no longer holds " +
		"this store's identity, as when it is moved or deleted"

	// backupClaimedLogMsg is logged at warn by a tick that finds the backup's
	// identity is no longer this store's after its first tick read it, so
	// another store is shipping to it too: by the first such tick, and again
	// by the first after a tick found the identity this store's again.
	backupClaimedLogMsg = "incremental backup refused: another store is shipping to this backup; give each " +
		"manager its own backup location"

	// backupCheckDownloadName is the name in a store's directory that a first
	// tick downloads the backup's VERSION or IDENTITY to, to check it; recovery
	// deletes it, as a .tmp file, if a crash leaves it. The development wipe
	// downloads an S3 backup's under it too, in a temporary directory.
	backupCheckDownloadName = "backup-check" + storeTmpExt

	// backupStageName is the name of the directory in a store's directory
	// that a tick makes to download a backup's files into, and removes, with
	// all in it, once done (see inBackupStage), so that the part files an
	// object store stages a download in beside its destination are in it;
	// recovery removes it, with all in it, if a crash leaves it.
	backupStageName = "backup-stage" + storeTmpExt

	// recoveryCutsFile names the file in a store directory in which recovery
	// notes, durably and before it cuts a wal file, the end it leaves it at, so
	// that the first incremental backup tick after, in this run or a later one,
	// makes the backup's copy of the file match (see matchRecoveryCuts). That
	// tick deletes it.
	recoveryCutsFile = "backup-cuts"

	// mergedSegmentsFile names the file in a store directory in which `wr
	// manager compact` of a store with a backup location notes, durably and
	// before it deletes them, the numbers of the sealed segments each merge
	// replaced, each with the number of the segment it merged it into (see
	// mergeSegments), a line of "n m" in 8-digit hex, so that a backup tick
	// deletes the backup's copies of those, and only those, once it has
	// shipped the segments they were merged into (see replacedSegments).
	// Ticks drop the numbers they no longer need from it, and delete it once
	// it notes none.
	mergedSegmentsFile = "backup-merged"

	// backupSegmentsKeptLogMsg is logged at warn, with their numbers, by a
	// tick that finds the backup holds sealed segments the store no longer
	// has that no merge is proven to have replaced (see replacedSegments): it
	// keeps them, as the backup's may be their only copy.
	backupSegmentsKeptLogMsg = "incremental backup kept sealed segments the store no longer has, as no merge " +
		"is proven to have replaced them; the backup may hold their only copy"

	// backupMarkFile names the file in a backup, never in a store directory,
	// that a tick which changed the backup puts last, holding a new random
	// mark, so that a later tick can tell the backup is the one it left, not
	// an older copy of it put back under the same identity (see
	// checkBackupMarked).
	backupMarkFile = "backup-mark"

	// backupMarkTmpName is the name a directory backup's put of
	// backupMarkFile writes through (see dirTarget.put).
	backupMarkTmpName = backupMarkFile + storeTmpExt

	// backupMarkChars is how many characters a mark has before its newline:
	// as many as crypto/rand.Text gives.
	backupMarkChars = 26

	// backupNotMarkedLogMsg is logged at warn by a tick that finds the backup
	// holds this store's identity but not the mark the store's last tick put
	// in it, as when an older copy of the backup was put back, so it reads
	// what the backup holds afresh, as a first tick does (see
	// checkBackupMarked).
	backupNotMarkedLogMsg = "incremental backup read again as a first tick reads it: it is not the backup this " +
		"store's last tick left, as when an older copy of it was put back"
)

// logBackupEvery, if above 0, replaces minimumTimeBetweenBackups (in
// nanoseconds) as the least time from the end of one incremental backup tick
// to the start of the next. A test seam, 0 outside tests.
var logBackupEvery atomic.Int64 //nolint:gochecknoglobals // a test seam

// logBackupTickHook, a test seam nil outside tests, is called by the ticker each
// time its timer fires, before it makes that tick.
var logBackupTickHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam

// errMergedNotAfter is the error for a line of mergedSegmentsFile whose
// segment merged into is not numbered after the one it replaced, as a merge's
// always is (see mergeSegments).
var errMergedNotAfter = errors.New("the second number is not after the first")

// errBackupAhead is a tick's error for a backup holding a checkpoint, history
// segment or wal file this store has not reached, so not made from this
// store's files.
var errBackupAhead = errors.New("the backup holds a checkpoint, history segment or wal file this store has not " +
	"reached, so it was not made from this store; it has been left untouched: move it aside to let backups resume")

// errBackupForeignFile is a tick's error for a backup holding a VERSION that
// names no store format, an IDENTITY that holds no store's identity, or a file
// under the name of one a store writes only in its own directory: files of
// another program's under names a store uses, which the tick neither deletes
// nor overwrites (see checkBackupFiles).
var errBackupForeignFile = errors.New("the backup holds a file no store writes there under a name a store " +
	"uses; it has been left untouched, so move it aside")

// errBackupStageTaken is a tick's error for a store directory holding, under
// the name of the backup stage a tick makes there (see inBackupStage),
// something that is not a directory: no store writes that, so the tick
// neither deletes nor uses it.
var errBackupStageTaken = errors.New("the store directory holds a file no store writes under the name of " +
	"the directory a backup tick downloads into; it has been left untouched, so move it aside")

// errBackupClaimed is a tick's error for a backup whose identity changed
// since the store's first tick read it, so another store is shipping to it.
var errBackupClaimed = errors.New("the backup no longer holds this store's identity, so another store is " +
	"shipping to it; this store ships nothing to it while it holds another's: give each manager its own " +
	"backup location")

// minimumTimeBetweenBackups is the least time between two backups.
const minimumTimeBetweenBackups = 30 * time.Second

// readRecoveryCuts returns the cuts recoveryCutsFile in dir notes, by wal file
// number; none if it is not there. A malformed file is named under name, dir
// as configured.
func readRecoveryCuts(dir, name string) (map[uint32]int64, error) {
	cuts := make(map[uint32]int64)
	path := filepath.Join(dir, recoveryCutsFile)

	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cuts, nil
	}

	if err != nil {
		return nil, err
	}

	for line := range strings.Lines(string(data)) {
		var (
			n   uint32
			end int64
		)

		if _, err = fmt.Sscanf(line, "%x %d\n", &n, &end); err != nil {
			return nil, fmt.Errorf("%s holds %q, not a wal file number and offset: %w; the backup may no "+
				"longer match this store, so move the backup aside (if it has one), then delete %s to let it "+
				"open", pathUnder(name, recoveryCutsFile), line, err, pathUnder(name, recoveryCutsFile))
		}

		cuts[n] = end
	}

	return cuts, nil
}

// isLocalStoreFile reports whether entry, a backup's file, is under the name of
// a file, not a .tmp, a store writes only in its own directory (see
// isStoreLocalName): backup-cuts, backup-merged or SOURCE.
func isLocalStoreFile(entry backupEntry) bool {
	return isStoreLocalName(entry.name) && !strings.HasSuffix(entry.name, storeTmpExt)
}

// backupPart is a part of a wal file in a backup: its name, the offset in the
// wal file it starts at, and its size. A whole wal file, as a copy of a store
// directory holds, is a part at offset 0.
type backupPart struct {
	name      string
	off, size int64
}

// end returns the offset in the wal file just after p.
func (p backupPart) end() int64 {
	return p.off + p.size
}

// removeDurably deletes the files of the backup named names, then makes the
// deletes durable.
func (b *incBackup) removeDurably(names ...string) error {
	if err := b.removeAll(names); err != nil {
		return err
	}

	return b.target.sync()
}

// forgetContents notes that the backup holds nothing: no VERSION, checkpoint,
// history, wal part or mark, so that it needs every byte of each local wal
// file, and gets VERSION only once it holds a checkpoint whose walFrom is at
// or past first, the store's first local wal file, as it can hold no file
// before that (see shipVersion). It keeps reshipAll, so that a backup started
// again whose tick failed before its history step ran still gets every
// sealed segment again when a later tick reads it afresh. The caller holds
// tickMu.
func (b *incBackup) forgetContents(first uint32) {
	b.ckpts, b.parts, b.hists = nil, make(map[uint32][]backupPart), make(map[uint32]bool)
	b.versionPending, b.versionFrom, b.histShipped, b.segShipped = true, first, false, false
	b.mark = ""

	b.mu.Lock()
	defer b.mu.Unlock()

	b.shippedCkpt = 0
	clear(b.done)
}

// replacedSegments returns the numbers, ascending, of the sealed segments the
// backup holds that segs, the store's, ascending by number, lacks below its
// newest: replaced, those proven replaced, and unproven, the others; and into,
// the segments the replaced were merged into, which hold their records. A
// segment is proven replaced if mergedSegmentsFile notes the segment a merge
// merged it into (see mergeSegments) and segs holds that one: that segment,
// not a neighbour by number, which a merge killed part way through its
// deletes leaves, holds its records (see provenMerge). An unproven one was
// lost some other way, as by a delete or a copy missing it, so the backup's
// may be its only copy.
func (b *incBackup) replacedSegments(segs []*histSegment) (replaced, unproven []uint32, into map[uint32]bool) {
	into = make(map[uint32]bool)

	if len(segs) == 0 {
		return nil, nil, into
	}

	newest := segs[len(segs)-1].n

	for n := range b.hists {
		if n >= newest || holdsSegment(segs, n) {
			continue
		}

		if m, ok := b.provenMerge(segs, n); ok {
			replaced = append(replaced, n)
			into[m] = true
		} else {
			unproven = append(unproven, n)
		}
	}

	slices.Sort(replaced)
	slices.Sort(unproven)

	return replaced, unproven, into
}

// holdsSegment reports whether segs, ascending by number, holds segment n.
func holdsSegment(segs []*histSegment, n uint32) bool {
	_, found := slices.BinarySearchFunc(segs, n, func(seg *histSegment, n uint32) int { return cmp.Compare(seg.n, n) })

	return found
}

// provenMerge returns the segment mergedSegmentsFile notes a merge merged
// segment n into, if segs, the store's, ascending by number, holds it, which
// proves it holds n's records: a note is written only once the merged segment
// is in place, and after that the segment of its number is either it,
// unchanged, or a later merge's, which holds all it held. As a deliberate
// extra guard, not needed for that proof, it also refuses one noted as merged
// into another, which only a later merge onto a leftover input leaves, so the
// backup keeps n then.
func (b *incBackup) provenMerge(segs []*histSegment, n uint32) (uint32, bool) {
	m, ok := b.merged[n]
	if !ok || !holdsSegment(segs, m) {
		return 0, false
	}

	_, remerged := b.merged[m]

	return m, !remerged
}

// removeReplaced deletes from the backup, durably, the segments replaced, as
// replacedSegments gives, once the caller has shipped, in the same tick, the
// segments they were merged into: a put is durable once it returns, so a
// crash at any point leaves a backup holding each record, maybe twice, which
// a restore reads as the store reads a merge a crash cut short (see
// mergeSegments).
func (b *incBackup) removeReplaced(replaced []uint32) error {
	if len(replaced) == 0 {
		return nil
	}

	for _, n := range replaced {
		if err := b.remove(filepath.Base(histSegmentPath("", n))); err != nil {
			return err
		}

		delete(b.hists, n)
	}

	return b.target.sync()
}

// put is target.put, after forgetting the backup's mark, which no longer
// says what the backup holds once anything in it may have changed.
func (b *incBackup) put(name string, write func(w io.Writer) error) error {
	b.mark = ""

	return b.target.put(name, write)
}

// remove is target.remove, after forgetting the backup's mark, as put does.
func (b *incBackup) remove(name string) error {
	b.mark = ""

	return b.target.remove(name)
}

// isMarkTmp reports whether name is backup-mark.tmp in a backup whose put
// writes through it (see backupTarget.putsThroughTmp), so whose crash can
// leave one: a store's leftover there, which a tick deletes once the
// backup's other files make it a store's. On S3 no store writes one.
func (b *incBackup) isMarkTmp(name string) bool {
	return name == backupMarkTmpName && b.target.putsThroughTmp()
}

// needsSegment reports whether the history step must ship sealed segment n:
// the backup lacks it, or into, as replacedSegments gives, names it as a
// segment a merge merged others into, or the backup was started again (see
// reshipAll).
func (b *incBackup) needsSegment(n uint32, into map[uint32]bool) bool {
	return !b.hists[n] || into[n] || b.reshipAll
}

// foreignStoreFile returns the name of the first file of entries, a backup's,
// that no store writes there under a name a store uses: a VERSION, then an
// IDENTITY, whose content in files (see backupStoreFiles) is not a store's
// (see isStoreFileContent), then one a store writes only in its own directory
// (see isLocalStoreFile); "" if there is none.
func foreignStoreFile(entries []backupEntry, files map[string][]byte) string {
	for _, name := range []string{storeVersionFile, storeIdentityFile} {
		if data, ok := files[name]; ok && !isStoreFileContent(name, data) {
			return name
		}
	}

	if i := slices.IndexFunc(entries, isLocalStoreFile); i >= 0 {
		return entries[i].name
	}

	return ""
}

// noteMergedSegments notes in mergedSegmentsFile in dir, durably, that a merge
// merged replaced, sealed segments, into segment into, and that each segment
// an earlier merge merged into one of replaced is now merged into into, which
// holds its records; name is dir as configured.
func noteMergedSegments(dir, name string, replaced []uint32, into uint32) error {
	merged, err := readMergedSegments(dir, name)
	if err != nil {
		return err
	}

	for n, m := range merged {
		if slices.Contains(replaced, m) {
			merged[n] = into
		}
	}

	for _, n := range replaced {
		merged[n] = into
	}

	return writeMergedSegments(dir, merged)
}

// readMergedSegments returns, by number, the sealed segment mergedSegmentsFile
// in dir notes a merge merged each segment it notes into; none if it is not
// there. A line of one number, as compaction wrote before it noted the
// segment merged into, proves nothing, so is left out: the backup keeps that
// segment (see replacedSegments). A malformed file is named under name, dir
// as configured.
func readMergedSegments(dir, name string) (map[uint32]uint32, error) {
	merged := make(map[uint32]uint32)

	data, err := os.ReadFile(filepath.Join(dir, mergedSegmentsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return merged, nil
	}

	if err != nil {
		return nil, err
	}

	for line := range strings.Lines(string(data)) {
		n, m, proven, errp := parseMergedLine(line)
		if errp != nil {
			return nil, fmt.Errorf("%s holds %q, not a history segment number: %w; delete it to let backups "+
				"and compaction go on, after which the backup keeps the segments a compaction merged",
				pathUnder(name, mergedSegmentsFile), line, errp)
		}

		if proven {
			merged[n] = m
		}
	}

	return merged, nil
}

// parseMergedLine returns the numbers line, of mergedSegmentsFile, holds: n, a
// segment a merge replaced, and, if proven, m, the segment it merged n into,
// numbered after n. A line of n alone is not proven.
func parseMergedLine(line string) (n, m uint32, proven bool, err error) {
	_, err = fmt.Sscanf(line, "%x %x\n", &n, &m)
	if err == nil && m <= n {
		return 0, 0, false, errMergedNotAfter
	}

	if err == nil {
		return n, m, true, nil
	}

	if _, errOne := fmt.Sscanf(line, "%x\n", &n); errOne == nil {
		return n, 0, false, nil
	}

	return 0, 0, false, err
}

// writeMergedSegments makes mergedSegmentsFile in dir note merged, a line of
// each segment and the one it was merged into, durably, deleting it, durably,
// if merged is empty.
func writeMergedSegments(dir string, merged map[uint32]uint32) error {
	path := filepath.Join(dir, mergedSegmentsFile)

	if len(merged) == 0 {
		if err := removeIfExists(path); err != nil {
			return err
		}

		return syncDir(dir)
	}

	var content []byte

	for _, n := range slices.Sorted(maps.Keys(merged)) {
		content = fmt.Appendf(content, "%0*x %0*x\n", wal.SegmentDigits, n, wal.SegmentDigits, merged[n])
	}

	return writeFileDurably(path, content)
}

// splitOtherStoresFiles returns the names of entries, the files of another
// store's backup, but VERSION and IDENTITY: rest, those a store writes in a
// backup (see isStoreFileName and isStoreTmpName, but not isStoreLocalName, and
// the backup-mark.tmp markTmp says is a store's), by their whole names, with a
// backup-mark whose content in files (see backupStoreFiles) is a mark a tick
// puts, and kept, the others, which the backup's location held besides the
// backup.
func splitOtherStoresFiles(entries []backupEntry, files map[string][]byte, markTmp func(name string) bool) (rest,
	kept []string) {
	rest = make([]string, 0, len(entries))

	for _, entry := range entries {
		switch {
		case entry.name == storeVersionFile || entry.name == storeIdentityFile:
		case isStoreWritten(entry.name) && !isStoreLocalName(entry.name), markTmp(entry.name),
			entry.name == backupMarkFile && isBackupMark(files[entry.name]):
			rest = append(rest, entry.name)
		default:
			kept = append(kept, entry.name)
		}
	}

	return rest, kept
}

// warnSegmentsKept logs backupSegmentsKeptLogMsg at warn, naming unproven, the
// segments the backup keeps though the store lacks them (see
// replacedSegments), unless the last warning named the same ones.
func (s *logStore) warnSegmentsKept(unproven []uint32) {
	b := s.inc
	if len(unproven) == 0 || slices.Equal(unproven, b.keptWarned) {
		return
	}

	b.keptWarned = unproven

	names := make([]string, len(unproven))
	for i, n := range unproven {
		names[i] = filepath.Base(histSegmentPath("", n))
	}

	clog.Warn(s.ctx, backupSegmentsKeptLogMsg, "backup", b.target.describe(), "segments", names)
}

// forgetMergedSegments drops from mergedSegmentsFile, durably, the numbers the
// backup no longer needs: of segments neither the store nor the backup holds.
// One the store still holds, as a crash between a merge's rename and its
// deletes leaves, is kept.
func (s *logStore) forgetMergedSegments(segs []*histSegment) error {
	b := s.inc

	before := len(b.merged)

	maps.DeleteFunc(b.merged, func(n, _ uint32) bool { return !b.hists[n] && !holdsSegment(segs, n) })

	if len(b.merged) == before {
		return nil
	}

	return writeMergedSegments(s.dir, b.merged)
}

// backupRead is what a tick read the backup holds: its files, the names of
// the leftover .tmp files of a store's among them, and of the other .tmp
// files, which no store writes (see noteEntries), what else it holds (see
// backupNonFiles), the content of its VERSION,
// IDENTITY and backup-mark (see checkBackupFiles), and the identity its
// IDENTITY holds, "" if it holds none.
type backupRead struct {
	entries     []backupEntry
	tmps        []string
	foreignTmps []string
	nonFiles    backupNonFiles
	files       map[string][]byte
	identity    string
}

// readBackupAfresh forgets what the tick noted the backup holds (see
// forgetBackupContents), then lists the backup's files (see backupEntries),
// notes what they are (see noteEntries) and reads its VERSION, IDENTITY and
// backup-mark, refusing a backup holding files of another program's (see
// checkBackupFiles), returning what it read. It reads afresh too the segments
// mergedSegmentsFile notes a merge replaced, and what it merged them into.
func (s *logStore) readBackupAfresh() (backupRead, error) {
	if err := s.forgetBackupContents(); err != nil {
		return backupRead{}, err
	}

	var err error
	if s.inc.merged, err = readMergedSegments(s.dir, s.name); err != nil {
		return backupRead{}, err
	}

	entries, non, err := s.backupEntries()
	if err != nil {
		return backupRead{}, err
	}

	read := backupRead{entries: entries, nonFiles: non}
	read.tmps, read.foreignTmps = s.inc.noteEntries(entries)

	if read.files, err = s.checkBackupFiles(entries, non); err != nil {
		return read, err
	}

	read.identity, _ = parseStoreIdentity(read.files[storeIdentityFile])

	return read, nil
}

// forgetBackupContents is forgetContents from the store's first local wal
// file.
func (s *logStore) forgetBackupContents() error {
	files, err := walFileNumbers(s.dir)
	if err != nil {
		return err
	}

	var first uint32
	if len(files) > 0 {
		first = files[0]
	}

	s.inc.forgetContents(first)

	return nil
}

// prepareBackup reads what the backup holds before the store's first tick, and
// again before one that finds it holds no identity (see
// startAgainIfIdentityGone). A one-file bbolt backup is first moved aside (see
// backupTarget.moveAside), as E1 keeps a converted bbolt file. A backup
// location holding files of another program's is refused, changing nothing
// (see checkBackupFiles). A backup that
// holds what this store has not reached is errBackupAhead, decided before
// anything in it is changed. A backup holding another store's identity is
// deleted, to be made again as a first backup, and one holding none gets this
// store's (see claimBackup). Then leftover .tmp files are deleted, and so are
// parts that follow a gap or hold bytes past where recovery cut their wal
// file, so that each wal file's parts are a prefix of its local file. A backup
// the store's local wal files do not continue, as after a run without backups
// deleted the files it needs, is made again as a first backup (see
// startBackupAgain). A backup with no VERSION gets it last of all (see
// shipVersion).
func (s *logStore) prepareBackup() error {
	b := s.inc

	read, err := s.readBackupAfresh()
	if err != nil {
		return err
	}

	s.warnForeignKept(read.foreignTmps, read.nonFiles)

	if err = s.checkBackupNotAhead(); err != nil {
		return err
	}

	tmps, err := s.claimBackup(read)
	if err != nil {
		return err
	}

	if err = b.removeAll(tmps); err != nil {
		return err
	}

	if err = b.keepAllTiling(); err != nil {
		return err
	}

	return s.matchLocalFiles()
}

// shipPart ships the bytes of wal file n from what the backup holds of it to
// end, if there are any, as a new part. A file of which the backup holds no
// part and whose end is 0, one a failed open spent (spec B2), gets an empty
// part, so that a restore makes the empty file recovery skips as spent, not a
// store missing that file number.
func (s *logStore) shipPart(n uint32, end int64) error {
	b := s.inc

	from := b.shipped(n)
	if end < from || (end == from && len(b.parts[n]) > 0) {
		return nil
	}

	name := backupPartName(n, from)

	if err := b.put(name, copyFileTo(wal.SegmentPath(s.dir, n), from, end-from)); err != nil {
		return err
	}

	b.parts[n] = append(b.parts[n], backupPart{name: name, off: from, size: end - from})
	b.shippedWAL = true

	return nil
}

// backupPartName returns the name of the part of wal file n starting at off.
func backupPartName(n uint32, off int64) string {
	return fmt.Sprintf("%0*x%s.%0*x", wal.SegmentDigits, n, wal.SegmentExt, backupPartOffDigits, off)
}

// copyFileTo returns a func that writes size bytes of the local file at path
// from off (all from off if size is -1) to w.
func copyFileTo(path string, off, size int64) func(w io.Writer) error {
	return func(w io.Writer) error {
		f, err := os.Open(path)
		if err != nil {
			return err
		}

		n := size
		if n < 0 {
			n, err = sizeAfter(f, off)
		}

		if err == nil {
			_, err = io.CopyN(w, io.NewSectionReader(f, off, n), n)
		}

		return errors.Join(err, f.Close())
	}
}

// sizeAfter returns how many bytes of f follow off.
func sizeAfter(f *os.File, off int64) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}

	return info.Size() - off, nil
}

// cutsAll reports whether recovery cut wal file n before every one of parts,
// the backup's parts of it, starts.
func (s *logStore) cutsAll(n uint32, parts []backupPart) bool {
	cut, ok := s.recoveryCuts[n]

	return ok && !slices.ContainsFunc(parts, func(p backupPart) bool { return p.off < cut })
}

// replaceTornParts replaces the backup's parts of wal file n, which recovery
// cut to nothing, with the local file's durable header: it deletes every part
// after the first, in descending offset order, then puts the header under the
// first part's name, replacing it in one rename. So a crash at any point
// leaves the backup a prefix of one of the two files, never none of n, which a
// backup checkpoint's walFrom may be, and a restore needs, as file numbers
// never skip one. n is either a file removed as torn that the writer reuses,
// or a spent one (spec B2) truncated to empty, whose durable end is 0, so whose
// header put is empty, as the part shipPart ships of a spent file is. Only the
// header is put: the backup's history may have folded into the old n, and a
// restore with it would take the reused n's records below its folded position
// as folded, losing their completions. So the tick ships the rest of n, as a
// new part, only after its history step has run.
func (s *logStore) replaceTornParts(files []uint32, n uint32) error {
	b := s.inc
	parts := b.parts[n]

	end, err := s.durableEndOf(files, n)
	if err != nil {
		return err
	}

	// Defensive, unreachable today: the writer reuses n and makes its header
	// durable before Durable names it, a later header bounds a spent n, and
	// cutToMatch skips n below the first local file, so end is known. Without
	// this check an unknown end (-1) would ship the whole local file,
	// non-durable bytes included, as copyFileTo reads a negative size as "to
	// the end".
	if end < 0 {
		return b.removePartsFrom(n, 0)
	}

	left, err := b.removeParts(parts[1:])
	b.parts[n] = append(parts[:1], left...)

	if err != nil {
		return err
	}

	end = min(end, int64(wal.FrameHeader+wal.HeaderLen))
	first := backupPart{name: parts[0].name, size: end}

	if err = b.put(first.name, copyFileTo(wal.SegmentPath(s.dir, n), 0, end)); err != nil {
		return err
	}

	b.parts[n] = []backupPart{first}

	return nil
}

// incBackup makes a log store's incremental backups (spec E4) to target:
// periodic ones, in production deployment or with forceBackups, or only those
// a test forces.
type incBackup struct {
	target   backupTarget
	periodic bool
	stop     chan struct{}
	exited   chan struct{}

	// tickMu makes ticks one at a time, and guards what the rest say the
	// backup holds: whether a tick has read that (prepared), whether the last
	// tick found another store's identity in it (claimed), whether it holds a
	// store's identity (hasIdentity), whether this store has shipped wal bytes
	// to it (shippedWAL), whether it lacks VERSION (versionPending) and the
	// least walFrom of a checkpoint it must hold before it gets it
	// (versionFrom), its checkpoints, whether a tick's history step has run
	// since the backup was started (histShipped), the sealed history segments
	// it holds (hists) and, once a tick has shipped every sealed segment
	// (segShipped),
	// the folded position the last covers (segFolded), whether the history
	// step must ship every sealed segment again, as one the backup holds may
	// be another history's of the same number (reshipAll, see
	// startBackupAgain), and the parts of each
	// wal file, which tile it from 0. sealedEnds caches the durable end of each
	// sealed local wal file. A store reads what the backup holds before it
	// ships anything, so shippedWAL is false then, and again if a later tick
	// finds the backup holds no identity (see startAgainIfIdentityGone), when
	// shippedWAL keeps the check of what it holds right.
	tickMu         sync.Mutex
	prepared       bool
	claimed        bool
	hasIdentity    bool
	shippedWAL     bool
	versionPending bool
	versionFrom    uint32
	ckpts          []uint32
	histShipped    bool
	hists          map[uint32]bool
	reshipAll      bool
	segShipped     bool
	segFolded      historyPos
	parts          map[uint32][]backupPart
	sealedEnds     map[uint32]int64

	// merged, read at each readBackupAfresh, holds, by number, the segment
	// mergedSegmentsFile notes a merge merged each sealed segment it notes
	// into, and keptWarned the numbers warnSegmentsKept last logged. tickMu
	// guards both.
	merged     map[uint32]uint32
	keptWarned []uint32

	// foreignWarned, which tickMu guards, holds the names warnForeignKept
	// last logged: the foreign .tmp files, "/", the subdirectories, "/",
	// then the other entries (see backupNonFiles).
	foreignWarned []string

	// mark, which tickMu guards, is what the backup's backupMarkFile holds
	// as the store's last tick put it: "" from a tick's first change to the
	// backup until it puts a new one, and from a read of the backup afresh
	// (see forgetContents) until a tick puts one, as no mark then says the
	// backup holds what the tick noted.
	mark string

	// mu, under which nothing else is taken, guards gating, whether the store
	// keeps what the backup may need, held and heldNext, the local checkpoints
	// a tick holds (see holdCheckpoints), shippedCkpt, the newest checkpoint
	// the backup holds, and done, the local wal files the backup needs no more
	// bytes of.
	mu          sync.Mutex
	gating      bool
	held        uint32
	heldNext    uint32
	shippedCkpt uint32
	done        map[uint32]bool

	// logMu guards errTime, when noteFailure last logged.
	logMu   sync.Mutex
	errTime time.Time
}

// newIncBackup returns the incremental backups of the store cfg describes:
// nil if it has no dbBkFile, or an S3 one in development deployment without
// forceBackups, which never makes or restores from backups there.
func newIncBackup(cfg storeConfig) (*incBackup, error) {
	periodic := cfg.deployment == internal.Production || cfg.forceBackups

	if cfg.dbBkFile == "" || (internal.InS3(cfg.dbBkFile) && !periodic) {
		return nil, nil //nolint:nilnil // no backups is not an error
	}

	target, err := backupTargetAt(cfg.dbBkFile, cfg.deployment)
	if err != nil {
		return nil, err
	}

	if s3, ok := target.(s3Target); ok {
		s3.stage = cfg.dbFile
		target = s3
	}

	return &incBackup{
		target:     target,
		periodic:   periodic,
		gating:     periodic,
		hists:      make(map[uint32]bool),
		parts:      make(map[uint32][]backupPart),
		sealedEnds: make(map[uint32]int64),
		done:       make(map[uint32]bool),
	}, nil
}

// removeAll deletes the files of the backup named names.
func (b *incBackup) removeAll(names []string) error {
	for _, name := range names {
		if err := b.remove(name); err != nil {
			return err
		}
	}

	return nil
}

// mayDelete reports whether the store may delete wal file n: always, unless
// the backup may still need bytes of it. A nil b makes no backups.
func (b *incBackup) mayDelete(n uint32) bool {
	if b == nil {
		return true
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	return !b.gating || b.done[n]
}

// holds reports whether a tick holds checkpoint n, which the store must keep.
func (b *incBackup) holds(n uint32) bool {
	if b == nil {
		return false
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	return n != 0 && (b.held == n || b.heldNext == n)
}

// noteShippedCheckpoint notes that the backup holds checkpoint n.
func (b *incBackup) noteShippedCheckpoint(n uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.shippedCkpt = max(b.shippedCkpt, n)
}

// holdsCheckpointFrom reports whether the backup holds checkpoint n or a newer
// one, so needs the store to keep n no more.
func (b *incBackup) holdsCheckpointFrom(n uint32) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.shippedCkpt >= n
}

// setHeld makes n and next the checkpoints a tick holds, 0 for none.
func (b *incBackup) setHeld(n, next uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.held, b.heldNext = n, next
}

// markDone notes that the backup needs no more bytes of wal file n.
func (b *incBackup) markDone(n uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.done[n] = true
}

// startGating makes the store keep what the backup may need from now on.
func (b *incBackup) startGating() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.gating = true
}

// noteFailure logs err, if not nil, at error, at most once per
// backupFailedLogEvery.
func (b *incBackup) noteFailure(ctx context.Context, err error) {
	if err == nil {
		return
	}

	b.logMu.Lock()
	defer b.logMu.Unlock()

	if !b.errTime.IsZero() && time.Since(b.errTime) < backupFailedLogEvery {
		return
	}

	b.errTime = time.Now()

	clog.Error(ctx, backupFailedLogMsg, "err", err)
}

// shipped returns how many bytes of wal file n from 0 the backup holds.
func (b *incBackup) shipped(n uint32) int64 {
	parts := b.parts[n]
	if len(parts) == 0 {
		return 0
	}

	return parts[len(parts)-1].end()
}

// newestCheckpoint returns the walFrom of the newest checkpoint in the backup,
// 0 if it has none.
func (b *incBackup) newestCheckpoint() uint32 {
	if len(b.ckpts) == 0 {
		return 0
	}

	return slices.Max(b.ckpts)
}

// neededFrom returns the first wal file the backup needs: its checkpoint's
// walFrom, as its checkpoint's backlog holds what its history has yet to fold
// of the wal before it (a tick ships a checkpoint only if its backlog starts at
// or before the shipped history's folded position), or 0, all of them, if it
// has no checkpoint or history yet.
func (b *incBackup) neededFrom() uint32 {
	if !b.histShipped || len(b.ckpts) == 0 {
		return 0
	}

	return b.newestCheckpoint()
}

// removeParts deletes parts, in descending offset order so that what is left
// of a wal file always tiles it from 0, returning those that are left.
func (b *incBackup) removeParts(parts []backupPart) ([]backupPart, error) {
	for i := len(parts) - 1; i >= 0; i-- {
		if err := b.remove(parts[i].name); err != nil {
			return parts[:i+1], err
		}
	}

	return nil, nil
}

// forgetBelow forgets what b noted of the local wal files below n. The caller
// holds tickMu.
func (b *incBackup) forgetBelow(n uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()

	maps.DeleteFunc(b.done, func(file uint32, _ bool) bool { return file < n })
	maps.DeleteFunc(b.sealedEnds, func(file uint32, _ int64) bool { return file < n })
}

// noteEntries notes the backup's checkpoints, the parts of each wal file and
// whether it lacks VERSION or an identity, changing nothing. It returns the
// names of the leftover .tmp files of a store's it holds (see isStoreTmpName,
// by their whole names, and backup-mark.tmp, which only a directory backup's
// put leaves (see isMarkTmp)), and, apart, those of the .tmp files no store
// writes in a backup, those a store writes only in its own directory (see
// isStoreLocalName) among them, which the backup's location held besides the
// backup.
func (b *incBackup) noteEntries(entries []backupEntry) (tmps, foreign []string) {
	b.versionPending, b.hasIdentity = true, false

	for _, entry := range entries {
		switch {
		case isStoreTmpName(entry.name) && !isStoreLocalName(entry.name), b.isMarkTmp(entry.name):
			tmps = append(tmps, entry.name)
		case strings.HasSuffix(entry.name, storeTmpExt):
			foreign = append(foreign, entry.name)
		case entry.name == storeVersionFile:
			b.versionPending = false
		case entry.name == storeIdentityFile:
			b.hasIdentity = true
		default:
			b.noteEntry(entry)
		}
	}

	return tmps, foreign
}

// keepAllTiling is keepTiling of every wal file's parts.
func (b *incBackup) keepAllTiling() error {
	for n, parts := range b.parts {
		if err := b.keepTiling(n, sortedParts(parts)); err != nil {
			return err
		}
	}

	return nil
}

// sortedParts returns parts sorted by offset, a whole wal file before a part
// at the same offset.
func sortedParts(parts []backupPart) []backupPart {
	slices.SortFunc(parts, func(a, b backupPart) int {
		if c := cmp.Compare(a.off, b.off); c != 0 {
			return c
		}

		return cmp.Compare(len(a.name), len(b.name))
	})

	return parts
}

// noteEntry notes entry, at the backup's top level, if it is a checkpoint or
// a wal part.
func (b *incBackup) noteEntry(entry backupEntry) {
	if strings.Contains(entry.name, "/") {
		return
	}

	if n, ok := checkpointNumber(entry.name); ok {
		b.ckpts = append(b.ckpts, n)
		b.noteShippedCheckpoint(n)
	}

	if n, off, ok := parseBackupPart(entry.name); ok {
		b.parts[n] = append(b.parts[n], backupPart{name: entry.name, off: off, size: entry.size})
	}

	if n, ok := histSegmentNumber(entry.name); ok {
		b.hists[n] = true
	}
}

// parseBackupPart returns the wal file number and start offset of the part
// named name, NNNNNNNN.wal.OOOOOOOOOOOOOOOO, or of the whole wal file
// NNNNNNNN.wal, at offset 0, and whether name is either (see
// wal.IsNameDigits).
func parseBackupPart(name string) (uint32, int64, bool) {
	hex, rest, found := strings.Cut(name, wal.SegmentExt)
	if !found {
		return 0, 0, false
	}

	n, ok := wal.ParseNameNumber(hex)
	if !ok {
		return 0, 0, false
	}

	off, ok := parsePartOffset(rest)

	return n, off, ok
}

// shippedFolded returns F_b, the folded position of the history the backup
// holds: the last sealed segment's once a tick has shipped every sealed
// segment there is, else the log's start.
func (b *incBackup) shippedFolded() historyPos {
	if b.segShipped {
		return b.segFolded
	}

	return historyPos{}
}

// keepTiling makes parts, wal file n's in the backup sorted by offset, the
// ones that tile it from 0, deleting the rest.
func (b *incBackup) keepTiling(n uint32, parts []backupPart) error {
	var end int64

	tiled := 0

	for _, p := range parts {
		if p.off != end {
			break
		}

		end = p.end()
		tiled++
	}

	left, err := b.removeParts(parts[tiled:])
	b.parts[n] = append(parts[:tiled], left...)

	if len(b.parts[n]) == 0 {
		delete(b.parts, n)
	}

	return err
}

// removePartsFrom deletes the parts of wal file n in the backup that start at
// or after end.
func (b *incBackup) removePartsFrom(n uint32, end int64) error {
	parts := b.parts[n]
	keep := 0

	for keep < len(parts) && parts[keep].off < end {
		keep++
	}

	left, err := b.removeParts(parts[keep:])
	b.parts[n] = append(parts[:keep], left...)

	return err
}

// wholeFrom reports whether the backup holds a checkpoint whose walFrom is at
// or past first, and that walFrom wal file, which restore needs, and no part of
// a wal file before first.
func (b *incBackup) wholeFrom(first uint32) bool {
	if len(b.ckpts) == 0 {
		return false
	}

	newest := b.newestCheckpoint()

	return newest >= first && len(b.parts[newest]) > 0 && !b.holdsPartsBefore(first)
}

// needsNoneBefore reports whether the backup needs no wal file before first:
// its newest checkpoint's walFrom is at or past first, or it holds neither a
// checkpoint nor a part of a wal file before first.
func (b *incBackup) needsNoneBefore(first uint32) bool {
	if len(b.ckpts) > 0 {
		return b.newestCheckpoint() >= first
	}

	return !b.holdsPartsBefore(first)
}

// holdsPartsBefore reports whether the backup holds a part of a wal file
// before first.
func (b *incBackup) holdsPartsBefore(first uint32) bool {
	for n := range b.parts {
		if n < first {
			return true
		}
	}

	return false
}

// endsAt reports whether the backup holds wal file n, ending at end.
func (b *incBackup) endsAt(n uint32, end int64) bool {
	return len(b.parts[n]) > 0 && b.shipped(n) == end
}

// holdsSpent reports whether the backup holds each wal file from to
// before to as an empty part, as it holds a spent one (see shipPart).
func (b *incBackup) holdsSpent(from, to uint32) bool {
	for n := from; n < to; n++ {
		if !b.endsAt(n, 0) {
			return false
		}
	}

	return true
}

// parsePartOffset returns the start offset that rest, what follows
// NNNNNNNN.wal in a part's name, gives: 0 for nothing, as a whole wal file has,
// else the offset in ".OOOOOOOOOOOOOOOO", and whether it is either.
func parsePartOffset(rest string) (int64, bool) {
	if rest == "" {
		return 0, true
	}

	offHex, ok := strings.CutPrefix(rest, ".")
	if !ok || !wal.IsNameDigits(offHex, backupPartOffDigits) {
		return 0, false
	}

	off, err := strconv.ParseInt(offHex, 16, 64)

	return off, err == nil
}

// backupTickInterval returns the least time from the end of one tick to the
// start of the next, which waits as long as the last tick took if that is
// longer (see runBackupTicker).
func backupTickInterval() time.Duration {
	if every := logBackupEvery.Load(); every > 0 {
		return time.Duration(every)
	}

	return minimumTimeBetweenBackups
}

// warnForeignKept logs at warn, if there are any, foreign, the names of the
// backup's files that end in .tmp but are not a store's (see noteEntries),
// and non, the names of its subdirectories and its other entries that are not
// regular files, which the tick leaves, unless the last warning named the
// same ones: a tick that failed after changing the backup makes the next read
// it afresh (see checkBackupMarked), so ticks that keep failing would
// otherwise warn of the same files every tick.
func (s *logStore) warnForeignKept(foreign []string, non backupNonFiles) {
	b := s.inc
	kept := slices.Concat(foreign, []string{"/"}, non.dirs, []string{"/"}, non.others)

	if len(foreign) == 0 && non.empty() || slices.Equal(kept, b.foreignWarned) {
		return
	}

	b.foreignWarned = kept

	clog.Warn(s.ctx, backupForeignTmpKeptLogMsg, "backup", b.target.describe(), "files", foreign, "dirs", non.dirs,
		"others", non.others)
}

// wipeOtherStoresBackup deletes the files of a backup, read, made from
// another store's files: VERSION first, durably, so that restore refuses the
// backup, saying to move it aside, until a tick has made it again as a first
// backup, then the rest but its identity, which claimBackup replaces last, so
// that a crash leaves the backup naming the other store until nothing of it is
// left. Only files a store writes in a backup are deleted (see
// splitOtherStoresFiles); any others, which the backup's location held
// besides the backup, are left and logged at warn, with the names of its
// subdirectories and its other entries that are not regular files (see
// backupNonFiles), which it leaves too. It notes that the backup holds
// nothing.
func (s *logStore) wipeOtherStoresBackup(read backupRead) error {
	b := s.inc

	clog.Warn(s.ctx, backupOtherStoreLogMsg, "backup", b.target.describe())

	if err := b.removeDurably(storeVersionFile); err != nil {
		return err
	}

	rest, kept := splitOtherStoresFiles(read.entries, read.files, b.isMarkTmp)
	if len(kept) > 0 || !read.nonFiles.empty() {
		clog.Warn(s.ctx, backupForeignKeptLogMsg, "backup", b.target.describe(), "files", kept,
			"dirs", read.nonFiles.dirs, "others", read.nonFiles.others)
	}

	if err := b.removeDurably(rest...); err != nil {
		return err
	}

	return s.forgetBackupContents()
}

// matchLocalFiles makes the backup match the store's local wal files: it
// starts the backup again as a first backup if they do not continue it (see
// startAgainIfNotContinued), then makes its parts match recovery's cuts, then
// forgets those.
func (s *logStore) matchLocalFiles() error {
	if err := s.startAgainIfNotContinued(); err != nil {
		return err
	}

	if err := s.matchRecoveryCuts(); err != nil {
		return err
	}

	return s.forgetRecoveryCuts()
}

// backupEntries returns the files of the backup and what else it holds (see
// backupTarget.list), after moving a one-file bbolt backup
// aside (see backupTarget.moveAside), downloading it into the store's backup
// stage (see inBackupStage); none if it has none.
func (s *logStore) backupEntries() ([]backupEntry, backupNonFiles, error) {
	b := s.inc

	form, err := b.target.form()
	if err != nil {
		return nil, backupNonFiles{}, err
	}

	switch form {
	case backupFile:
		return nil, backupNonFiles{}, s.inBackupStage(b.target.moveAside)
	case backupStore:
		return b.target.list()
	default:
		return nil, backupNonFiles{}, nil
	}
}

// startBackupTicker starts the goroutine making periodic incremental backup
// ticks, which close stops.
func (s *logStore) startBackupTicker() {
	if s.inc == nil || !s.inc.periodic {
		return
	}

	s.inc.stop = make(chan struct{})
	s.inc.exited = make(chan struct{})

	go s.runBackupTicker()
}

// runBackupTicker makes a tick every backupTickInterval, or as often as ticks
// take if that is longer, until close stops it.
func (s *logStore) runBackupTicker() {
	defer internal.LogPanic(s.ctx, "jobqueue log store backup ticker", false)
	defer close(s.inc.exited)

	wait := backupTickInterval()

	for {
		timer := time.NewTimer(wait)

		select {
		case <-s.inc.stop:
			timer.Stop()

			return
		case <-timer.C:
		}

		callHook(&logBackupTickHook)

		wait = max(backupTickInterval(), s.periodicBackupTick())
	}
}

// periodicBackupTick makes a tick, logging its failure (see noteFailure), and
// returns how long it took.
func (s *logStore) periodicBackupTick() time.Duration {
	start := time.Now()

	s.inc.noteFailure(s.ctx, s.backupTick())

	return time.Since(start)
}

// finishBackups, for close once the writer has made its last commit, stops
// the ticker, waiting for a tick in progress, then makes a final tick, logging
// its failure at error whenever a periodic one last logged.
func (s *logStore) finishBackups() {
	if s.inc == nil || !s.inc.periodic {
		return
	}

	close(s.inc.stop)
	<-s.inc.exited

	if err := s.backupTick(); err != nil {
		clog.Error(s.ctx, backupFailedLogMsg, "err", err)
	}
}

// backupTick makes one incremental backup tick (spec E4). The first of a store
// reads what the backup holds (see prepareBackup). A backup lacking VERSION
// first has the open history segment sealed, so that it can take the newest
// checkpoint now (see sealForVersion). Then it holds the newest local
// checkpoint C, and the one the backup can take next (see holdCheckpoints),
// ships the sealed history segments it lacks, then the durable wal bytes not
// yet shipped as parts, then C, if new, or else the other, deleting the
// backup's other checkpoints, then deletes the parts of the wal files the
// backup no longer needs, then ships VERSION if the backup lacks it and is
// whole (see shipVersion), then a new mark if it changed the backup (see
// markBackup). Last it deletes the local files the store kept for the backup
// that it now has.
//
// The wal bytes go before C so that a crash between never leaves a backup whose
// newest checkpoint's walFrom file is missing.
func (s *logStore) backupTick() (err error) {
	defer func() { err = s.underName(err) }()

	b := s.inc

	b.tickMu.Lock()
	defer b.tickMu.Unlock()

	b.startGating()

	if err = s.prepareBackupOnce(); err != nil {
		return err
	}

	ckpt, next, err := s.holdCheckpoints()
	if err == nil {
		err = s.shipBackup(ckpt, next)
	}

	b.setHeld(0, 0)

	if err != nil {
		return err
	}

	return s.deleteShipped()
}

// prepareBackupOnce reads what the backup holds, at a store's first tick (see
// prepareBackup), or at a later one checks the backup still holds the store's
// identity and its last tick's mark (see checkBackupStillOurs), reading it
// again if it holds no identity or another mark, then seals the open history
// segment if the backup lacks VERSION (see sealForVersion).
func (s *logStore) prepareBackupOnce() error {
	b := s.inc

	if b.prepared {
		if err := s.checkBackupStillOurs(); err != nil {
			return err
		}
	}

	if !b.prepared {
		if err := s.prepareBackup(); err != nil {
			return err
		}

		b.prepared = true
	}

	return s.sealForVersion()
}

// checkBackupStillOurs returns errBackupClaimed if the backup's identity is no
// longer this store's, as when a second manager was mistakenly given this
// store's backup location: its first tick deleted the backup's files and
// shipped its own identity, and the two stores' files would otherwise
// interleave. It logs at warn at the first tick to find that, and again at the
// first to find it after one found the identity this store's again. It deletes
// nothing, so the two stores never delete each other's backup tick after tick;
// the other store's backup is left to it. A backup holding no identity is made
// again (see startAgainIfIdentityGone), and one holding this store's identity
// but not its last tick's mark is read afresh (see checkBackupMarked). It
// costs one read of the small identity file a tick, and one of the smaller
// mark.
func (s *logStore) checkBackupStillOurs() error {
	b := s.inc

	id, err := s.readBackupIdentity()
	if err != nil {
		return s.startAgainIfIdentityGone(err)
	}

	if id == s.identity {
		b.claimed = false

		return s.checkBackupMarked()
	}

	if !b.claimed {
		clog.Warn(s.ctx, backupClaimedLogMsg, "backup", b.target.describe(), "identity", s.identity,
			"backup_identity", id)
	}

	b.claimed = true

	return fmt.Errorf("%w: %s", errBackupClaimed, b.target.describe())
}

// startAgainIfIdentityGone, for a tick that failed with readErr to read the
// backup's identity, makes the tick read what the backup holds again (see
// prepareBackup), logging at warn, if the backup no longer holds an identity,
// as when it was moved or deleted mid-run: the tick then makes it again as a
// first backup, where shipping on would leave a backup holding only what the
// store shipped since, which does not restore, and failing every tick would
// keep every local wal file until a restart. Otherwise it returns readErr,
// joined with the failure to list the backup if there is one, so that a
// failure to read an identity that may be there fails the tick. It lists the
// backup only after a failed read, so a tick's check still costs one read. The
// listing is backupEntries', so a one-file bbolt backup now at the backup's
// location is moved aside first, as at a first tick, and the backup made again
// beside it. An IDENTITY that is not a regular file (errBackupNameTaken) is
// not gone but refused, so its readErr is returned as it is, unlisted.
func (s *logStore) startAgainIfIdentityGone(readErr error) error {
	b := s.inc

	if err := s.backupLacks(storeIdentityFile, readErr); err != nil {
		return err
	}

	clog.Warn(s.ctx, backupGoneLogMsg, "backup", b.target.describe(), "err", s.underName(readErr))

	b.prepared, b.claimed = false, false

	return nil
}

// backupLacks, for a tick that failed with readErr to read the backup's file
// name, returns nil if the backup's listing (see backupEntries) lacks name,
// else readErr, joined with the failure to list the backup if there is one,
// so that a failure to read a file that may be there fails the tick. A name
// that is not a regular file (errBackupNameTaken) is not lacking but refused,
// so its readErr is returned as it is, unlisted.
func (s *logStore) backupLacks(name string, readErr error) error {
	if errors.Is(readErr, errBackupNameTaken) {
		return readErr
	}

	entries, _, err := s.backupEntries()
	if err != nil {
		return errors.Join(readErr, err)
	}

	if slices.ContainsFunc(entries, func(e backupEntry) bool { return e.name == name }) {
		return readErr
	}

	return nil
}

// checkBackupMarked makes the tick read what the backup holds afresh, as a
// first tick does (see prepareBackup), unless the backup holds the mark the
// store's last tick put in it (see markBackup), so that a tick never ships on,
// deletes or drops parts from what it noted the backup holds when the backup
// holds something else under this store's identity: an older copy of it put
// back, as when an operator restores a snapshot of it, or a mount comes back
// over the backup a tick made again elsewhere, or what a tick changed before
// it failed, which no mark covers. Shipping on would leave the backup gaps
// that a restore takes for a torn tail, losing all after them. A backup
// holding another mark, or none, is logged at warn. A failure to read the
// mark lists the backup (see backupLacks): one lacking it is read afresh, and
// otherwise the tick fails with the read's error, changing nothing, as a read
// error is no evidence the backup changed.
func (s *logStore) checkBackupMarked() error {
	b := s.inc

	if b.mark == "" {
		b.prepared = false

		return nil
	}

	data, err := b.target.readStart(backupMarkFile, int64(len(b.mark)))

	switch {
	case err != nil:
		if err = s.backupLacks(backupMarkFile, err); err != nil {
			return err
		}
	case string(data) == b.mark:
		return nil
	}

	clog.Warn(s.ctx, backupNotMarkedLogMsg, "backup", b.target.describe())

	b.prepared = false

	return nil
}

// markBackup puts a new mark in the backup, if the tick changed it or read it
// afresh, so that the next tick can tell the backup is the one this tick left
// (see checkBackupMarked). It is the tick's last change to the backup, so a
// tick that fails before it, having changed the backup, leaves no mark noted,
// and the next tick reads the backup afresh.
func (s *logStore) markBackup() error {
	b := s.inc
	if b.mark != "" {
		return nil
	}

	mark := rand.Text() + "\n"

	err := b.target.put(backupMarkFile, func(w io.Writer) error {
		_, err := io.WriteString(w, mark)

		return err
	})
	if err != nil {
		return err
	}

	b.mark = mark

	return nil
}

// sealForVersion seals the folder's open history segment if the backup lacks
// VERSION, so is not restorable, and the store has a checkpoint but none the
// backup could take for VERSION (see versionCheckpointSealed): every
// checkpoint's histFrom is then at or below the sealed position, so the tick
// ships the newest, where it would otherwise wait for the open segment to
// seal by size or age, up to histSegmentAge. Once sealed, the store keeps
// that checkpoint for the backup (see keptForBackup), so ticks that fail
// after it seal no more segments. A store that is closing seals nothing, as
// its folder has stopped.
func (s *logStore) sealForVersion() error {
	s.mu.RLock()
	ckpt := s.ckptFrom
	s.mu.RUnlock()

	if !s.inc.versionPending || ckpt == 0 {
		return nil
	}

	if sealed, err := s.versionCheckpointSealed(ckpt); err != nil || sealed {
		return err
	}

	if err := s.sealNow(); !errors.Is(err, errDBClosed) {
		return err
	}

	return nil
}

// versionCheckpointSealed reports whether a local checkpoint up to ckpt, the
// newest, whose walFrom is at or past the backup's versionFrom, has its
// histFrom at or below the sealed position, so that a tick can ship it, and
// VERSION after it, with no seal.
func (s *logStore) versionCheckpointSealed(ckpt uint32) (bool, error) {
	s.ckptMu.Lock()
	defer s.ckptMu.Unlock()

	n, err := s.checkpointForBackup(s.ckptNums, ckpt+1)

	return n != 0 && n >= s.inc.versionFrom, err
}

// holdCheckpoints returns the walFrom of the newest local checkpoint, 0 if
// there is none, and that of the one the backup can ship next while the
// newest's histFrom is past the history it holds (see checkpointForBackup),
// which the store then keeps until the tick releases them.
func (s *logStore) holdCheckpoints() (uint32, uint32, error) {
	s.ckptMu.Lock()
	defer s.ckptMu.Unlock()

	next, err := s.checkpointForBackup(s.ckptNums, s.ckptFrom)
	if err != nil {
		return 0, 0, err
	}

	s.inc.setHeld(s.ckptFrom, next)

	return s.ckptFrom, next, nil
}

// shipBackup is backupTick's shipping, of checkpoint ckpt, or, if that cannot
// be shipped yet, next, ending with a new mark if it changed the backup (see
// markBackup).
func (s *logStore) shipBackup(ckpt, next uint32) error {
	if err := s.shipHistory(); err != nil {
		return err
	}

	if err := s.shipWAL(); err != nil {
		return err
	}

	if err := s.shipCheckpoint(ckpt, next); err != nil {
		return err
	}

	if err := s.dropUnneededParts(); err != nil {
		return err
	}

	if err := s.shipVersion(ckpt); err != nil {
		return err
	}

	return s.markBackup()
}

// shipVersion ships VERSION to a backup lacking it once the backup is whole:
// it holds a checkpoint whose walFrom is at or past versionFrom, that walFrom
// wal file, and no part of a wal file before versionFrom, or the store has none
// (ckpt, the one the tick holds, is 0), so the wal files it holds from the
// first on have every record. As restore (E2) refuses a backup with no
// VERSION, a store's first backup that a crash cuts short, or that no
// checkpoint could yet be shipped to, is never restored as a store missing
// what the checkpoint holds or a wal file it replays from.
func (s *logStore) shipVersion(ckpt uint32) error {
	b := s.inc
	if !b.versionPending || (ckpt != 0 && !b.wholeFrom(b.versionFrom)) {
		return nil
	}

	if err := b.put(storeVersionFile, copyFileTo(filepath.Join(s.dir, storeVersionFile), 0, -1)); err != nil {
		return err
	}

	b.versionPending, b.versionFrom = false, 0

	return nil
}

// claimBackup makes the backup, read, this store's. One holding another
// store's identity (see checkBackupFiles) was not
// made from this store's files, but by another store, or by this one before it
// was restored from a self-contained backup, which gives it a new identity
// (see storeIdentity): its wal files, checkpoint and segments may be another
// history's of the same numbers, so it is deleted and made again as a first
// backup (see wipeOtherStoresBackup). One holding no identity, as a new backup
// or one made before stores had identities, is taken as this store's. Either
// then gets this store's identity, durably, before anything is shipped to it,
// so a tick that a crash cuts short never leaves this store's files in a
// backup that names another. It returns the .tmp files left to delete.
func (s *logStore) claimBackup(read backupRead) ([]string, error) {
	b := s.inc
	tmps := read.tmps

	switch {
	case read.identity != "" && read.identity != s.identity:
		if err := s.wipeOtherStoresBackup(read); err != nil {
			return nil, err
		}

		tmps = nil
	case b.hasIdentity:
		return tmps, nil
	}

	if err := b.put(storeIdentityFile, copyFileTo(filepath.Join(s.dir, storeIdentityFile), 0, -1)); err != nil {
		return nil, err
	}

	b.hasIdentity = true

	return tmps, nil
}

// readBackupIdentity returns the identity the backup's storeIdentityFile holds,
// "" if it holds none, reading at most storeVersionQuoted+1 bytes of it (see
// backupTarget.readStart), so that a file of any size in its place costs a
// tick no more reading: one longer than storeVersionQuoted holds no store's
// identity. On S3 that is a GET open-ended from the object's start whose body
// is closed once they are read, which bounds what S3 sends to what is in
// flight by then, not to those bytes (see s3Target.headHasBoltMagic).
// A failure to read it is an error, never "", so that it never counts as
// another store's.
func (s *logStore) readBackupIdentity() (string, error) {
	data, err := s.inc.target.readStart(storeIdentityFile, storeVersionQuoted)
	if err != nil {
		return "", err
	}

	id, _ := parseStoreIdentity(data)

	return id, nil
}

// startAgainIfNotContinued makes the backup again as a first backup (see
// startBackupAgain) if the store's local wal files do not continue it (see
// backupContinued).
func (s *logStore) startAgainIfNotContinued() error {
	files, err := walFileNumbers(s.dir)
	if err != nil || len(files) == 0 {
		return err
	}

	continued, err := s.backupContinued(files[0])
	if err != nil || continued {
		return err
	}

	return s.startBackupAgain(files[0])
}

// backupContinued reports whether the store's local wal files, from first on,
// continue the backup's: it needs no wal file before first (see
// needsNoneBefore), or it holds the wal file first's header names ending just
// where that header says it ended, and each file between the two, which a
// failed open spent (spec B2), as its empty part. A run without backups can
// leave neither, by deleting files the backup still needs, or by cutting the
// last of them and deleting it once its checkpoint is past it.
func (s *logStore) backupContinued(first uint32) (bool, error) {
	b := s.inc

	if b.needsNoneBefore(first) {
		return true, nil
	}

	prevFile, prevEnd, whole, err := s.walHeader(first)
	if err != nil || !whole || prevFile >= first {
		return false, err
	}

	return b.endsAt(prevFile, prevEnd) && b.holdsSpent(prevFile+1, first), nil
}

// readBackupFile returns the content of the backup's file name, read through
// a download into the store's backup stage (see downloadBackupFile and
// inBackupStage).
func (s *logStore) readBackupFile(name string) ([]byte, error) {
	var data []byte

	err := s.inBackupStage(func(stage string) error {
		var err error

		data, err = downloadBackupFile(s.inc.target, name, stage)

		return err
	})

	return data, err
}

// inBackupStage calls fn with stage, a new, empty directory named
// backupStageName in the store's directory, then removes stage with all in
// it, so that what fn downloads into stage, and the part files an object store
// stages each download in beside its destination, are never left in the
// store's directory under names no store writes. A crash before stage is
// removed leaves it, which recovery removes (see removeTmpFiles), as does this
// if one is there all the same. Anything else at stage, such as a file or a
// symbolic link, no store makes, so it is errBackupStageTaken, naming it, and
// left as it is.
func (s *logStore) inBackupStage(fn func(stage string) error) error {
	stage := filepath.Join(s.dir, backupStageName)

	info, err := os.Lstat(stage)

	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case !info.IsDir():
		return &nameTakenError{taken: errBackupStageTaken, path: stage}
	default:
		if err = os.RemoveAll(stage); err != nil {
			return err
		}
	}

	if err = os.Mkdir(stage, logStoreDirPerm); err != nil {
		return err
	}

	return errors.Join(fn(stage), os.RemoveAll(stage))
}

// checkBackupFiles reads the content of the backup's VERSION, IDENTITY and
// backup-mark, those of entries, its files, it holds, once each (see
// backupStoreFiles). It returns errBackupForeignFile, naming the file and the
// backup, if either is not a store's: a VERSION that names no store format (see
// isStoreVersion), or an IDENTITY that holds no store's identity, is another
// program's file under a name the backup needs, which the tick must neither
// delete nor overwrite, nor ship a backup beside that a restore would refuse.
// So, then, is a file under the name of one a store writes only in its own
// directory (see foreignStoreFile), which no store writes in a backup, and
// which an older wr's restore would copy into the store, where a backup-cuts or
// backup-merged would be taken for the store's own note of what to change in
// the backup. Then it returns errNotABackup, naming the backup and a file, if
// the backup holds files no store writes, its subdirectories and its other
// entries that are not regular files, such as symbolic links, among them (see
// backupNonFiles), and none of a store's (see backupContentOf), as the
// development wipe refuses it (see refuseNotStoreBackup): a location of
// another program's files, which the tick must not make a backup in, nor
// delete a .tmp file of. Either way the tick fails, changing nothing, until
// those files are moved; a periodic tick's failure is logged at error (see
// noteFailure). Last, in a location its other files make a store's backup, a
// backup-mark that does not hold a mark a tick puts (see isBackupMark) is
// errBackupForeignFile too, as for VERSION: the tick would otherwise put its
// mark over another program's file, and backup-mark never makes a location a
// store's on its own (see judgeStoreName). Otherwise it returns the content of
// the files it read, so that the tick reads them no more (see claimBackup).
func (s *logStore) checkBackupFiles(entries []backupEntry, non backupNonFiles) (map[string][]byte, error) {
	files, err := backupStoreFiles(entries, true, s.readBackupFile)
	if err != nil {
		return nil, err
	}

	if name := foreignStoreFile(entries, files); name != "" {
		return nil, fmt.Errorf("%w: %s in %s", errBackupForeignFile, name, s.inc.target.describe())
	}

	content, foreign, err := backupContentOf(entries, non, files)

	switch {
	case err != nil:
		return nil, err
	case content == storeDirForeign:
		return nil, notStoreBackupError(s.inc.target, foreign)
	}

	if mark, ok := files[backupMarkFile]; ok && !isBackupMark(mark) {
		return nil, fmt.Errorf("%w: %s in %s", errBackupForeignFile, backupMarkFile, s.inc.target.describe())
	}

	return files, nil
}

// startBackupAgain makes the backup's next ticks make it again as a first
// backup from first, the store's first local wal file: it deletes VERSION,
// durably, before a tick ships anything to it, so that restore refuses the
// backup, saying to move it aside, until a tick's history step has run again,
// it has shipped the wal files from first on and a checkpoint whose walFrom is
// at or past first, and has deleted the backup's older checkpoints and its
// parts of the wal files before first (see shipVersion). The next tick ships
// every sealed segment again too, once, as a segment the backup holds can be
// another history's of the same number, as after a restore from an older point
// and a run without backups that sealed past it (see reshipAll), until a
// history step has run; hists still says what the backup holds, so that the
// step still deletes the backup's copies of segments a merge replaced, and
// keeps the notes proving that until it has (see replacedSegments). It suits
// any backup the store's local wal files no longer continue, whatever deleted
// them.
func (s *logStore) startBackupAgain(first uint32) error {
	b := s.inc

	clog.Warn(s.ctx, backupStartedAgainLogMsg, "backup", b.target.describe(), "first_wal_file",
		wal.SegmentPath("", first))

	if err := b.remove(storeVersionFile); err != nil {
		return err
	}

	if err := b.target.sync(); err != nil {
		return err
	}

	b.versionPending, b.versionFrom, b.histShipped, b.reshipAll = true, first, false, true

	return nil
}

// deleteShipped deletes the files the store kept for the backup that the
// backup now has and the newest checkpoint that could delete files (see
// delFrom) made redundant, then forgets what it noted of the wal files below
// them. One it failed to delete is noted again by the next tick, as a file the
// backup no longer needs.
func (s *logStore) deleteShipped() error {
	s.ckptMu.Lock()
	defer s.ckptMu.Unlock()

	if s.delFrom == 0 {
		return nil
	}

	err := s.deleteRedundant(s.delFrom)
	s.inc.forgetBelow(s.delFrom)

	return err
}

// matchRecoveryCuts makes the backup's copy of each wal file recovery cut end
// where recovery left the local file (spec E4), then makes the deletes that
// took durable, before the caller forgets the cuts. A cut of a file below the
// store's first local wal file is skipped: the store deleted the file once its
// checkpoint and history were past it, and the number is never written again.
// The backup's parts of it are then either ones it no longer needs once the
// tick's history step has run, as its checkpoint's walFrom is past the file, or
// ones the store's local wal files do not continue, so prepareBackup has
// already started it again as a first backup (see startBackupAgain), which
// deletes them before it gets VERSION.
func (s *logStore) matchRecoveryCuts() error {
	files, err := walFileNumbers(s.dir)
	if err != nil {
		return err
	}

	changed := false

	for _, n := range slices.Sorted(maps.Keys(s.recoveryCuts)) {
		if !s.cutToMatch(files, n) {
			continue
		}

		changed = true

		if err = s.matchRecoveryCut(files, n, s.recoveryCuts[n]); err != nil {
			return err
		}
	}

	if !changed {
		return nil
	}

	return s.inc.target.sync()
}

// cutToMatch reports whether the backup's copy of wal file n must change to
// match recovery's cut of it: it holds bytes past the cut, and n is not below
// files[0], the store's first local wal file.
func (s *logStore) cutToMatch(files []uint32, n uint32) bool {
	return s.inc.shipped(n) > s.recoveryCuts[n] && (len(files) == 0 || n >= files[0])
}

// matchRecoveryCut makes the backup's copy of wal file n end at end, where
// recovery cut it: for 0, a file removed as torn whose number the writer
// reuses, or a spent one truncated to empty, it replaces the parts with the
// local file's durable header (see replaceTornParts); otherwise it deletes the
// parts after end, and ships again the local bytes of a part that spans it,
// under its own name.
func (s *logStore) matchRecoveryCut(files []uint32, n uint32, end int64) error {
	if end == 0 {
		return s.replaceTornParts(files, n)
	}

	if err := s.inc.removePartsFrom(n, end); err != nil {
		return err
	}

	return s.reshipSpanning(n, end)
}

// durableEndOf returns the durable end of local wal file n, files[i] (see
// shipWAL), or -1 if it is not known: n is not a local file, or is past the
// durable log, or is sealed and no later file has a whole header yet.
func (s *logStore) durableEndOf(files []uint32, n uint32) (int64, error) {
	durFile, durEnd := s.w.Durable()

	i := slices.Index(files, n)

	switch {
	case i < 0 || n > durFile:
		return -1, nil
	case n == durFile:
		return durEnd, nil
	default:
		return s.sealedEnd(files, i)
	}
}

// forgetRecoveryCuts deletes recoveryCutsFile, durably, once the backup
// matches each cut it notes, and forgets them.
func (s *logStore) forgetRecoveryCuts() error {
	if len(s.recoveryCuts) == 0 {
		return nil
	}

	if err := os.Remove(filepath.Join(s.dir, recoveryCutsFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	// the cuts are kept until the delete is durable: a retried tick needs
	// them to excuse the parts of a torn file the writer reuses, which it
	// would otherwise take as made by another store (see checkBackupNotAhead).
	if err := syncDir(s.dir); err != nil {
		return err
	}

	clear(s.recoveryCuts)

	return nil
}

// noteRecoveryCut notes that recovery is about to leave wal file n ending at
// end (0 for one it removes as torn), adding it, durably, to the cuts
// recoveryCutsFile holds, unless that already holds a cut of n at or before
// end.
func (s *logStore) noteRecoveryCut(n uint32, end int64) error {
	if old, ok := s.recoveryCuts[n]; ok && old <= end {
		return nil
	}

	s.recoveryCuts[n] = end

	var content []byte

	for _, file := range slices.Sorted(maps.Keys(s.recoveryCuts)) {
		content = fmt.Appendf(content, "%0*x %d\n", wal.SegmentDigits, file, s.recoveryCuts[file])
	}

	return writeFileDurably(filepath.Join(s.dir, recoveryCutsFile), content)
}

// reshipSpanning ships again, under its own name, the last part of wal file n
// in the backup if it ends past end, with the local bytes up to end.
func (s *logStore) reshipSpanning(n uint32, end int64) error {
	b := s.inc

	parts := b.parts[n]
	if len(parts) == 0 {
		delete(b.parts, n)

		return nil
	}

	last := &parts[len(parts)-1]
	if last.end() <= end {
		return nil
	}

	if err := b.put(last.name, copyFileTo(wal.SegmentPath(s.dir, n), last.off, end-last.off)); err != nil {
		return err
	}

	last.size = end - last.off

	return nil
}

// checkBackupNotAhead returns errBackupAhead if the backup holds a checkpoint
// after the store's newest, or parts of a wal file after the one it is
// writing, or, before this store has shipped wal bytes, from the one its
// writer started with on. A wal file whose every part starts at or after
// where recovery cut it does not count, as matchRecoveryCuts deletes them: a
// torn file's number the writer reuses is one the store has written.
func (s *logStore) checkBackupNotAhead() error {
	b := s.inc

	s.ckptMu.Lock()
	ckptFrom := s.ckptFrom
	s.ckptMu.Unlock()

	if newest := b.newestCheckpoint(); newest > ckptFrom {
		return fmt.Errorf("%w: %s holds checkpoint %08x, after this store's %08x", errBackupAhead,
			b.target.describe(), newest, ckptFrom)
	}

	if n, ahead := s.histAhead(); ahead {
		return fmt.Errorf("%w: %s holds history segment %08x, which this store has not sealed", errBackupAhead,
			b.target.describe(), n)
	}

	if n, ahead := s.walAhead(); ahead {
		return fmt.Errorf("%w: %s holds wal file %08x, which this store has not written", errBackupAhead,
			b.target.describe(), n)
	}

	return nil
}

// walAhead returns the number of a wal file the backup holds parts of after
// the one the store is writing, or, before this store has shipped wal bytes,
// from the one its writer started with on, if it holds one, not counting a
// file whose every part starts at or after where recovery cut it.
func (s *logStore) walAhead() (uint32, bool) {
	b := s.inc
	durFile, _ := s.w.Durable()

	for n, parts := range b.parts {
		if !s.cutsAll(n, parts) && (n > durFile || (!b.shippedWAL && n >= s.openNext)) {
			return n, true
		}
	}

	return 0, false
}

// histAhead returns the number of a sealed segment the backup holds after
// the last this store has sealed, if it holds one.
func (s *logStore) histAhead() (uint32, bool) {
	var newest uint32
	if segs := s.segs().segs; len(segs) > 0 {
		newest = segs[len(segs)-1].n
	}

	for n := range s.inc.hists {
		if n > newest {
			return n, true
		}
	}

	return 0, false
}

// shipHistory is a tick's history step (spec E4, step 2): it ships every
// sealed segment the backup lacks, once each, or every one if the backup was
// started again (see shipSegments), noting that the step has run, which ends
// that reship: a step that fails leaves reshipAll set, so the next tick's step
// ships every segment again.
func (s *logStore) shipHistory() error {
	if err := s.shipSegments(); err != nil {
		return err
	}

	s.inc.histShipped, s.inc.reshipAll = true, false

	return nil
}

// shipSegments ships each published sealed segment the backup lacks, in
// number order, noting the folded position the last covers as F_b: a segment
// is never changed once sealed, so the backup copies each once. A segment
// sealed after the segment index is taken is shipped by a later tick, after
// that tick's history step, so the invariant that the backup's checkpoint's
// histFrom is at or below F_b holds (spec E4, step 2). A segment that `wr
// manager compact` merged others into (see mergeSegments) is shipped again,
// though the backup holds one of its number, as it then holds the merge's last
// segment, and the backup's copies of the others are deleted only after that,
// so the backup always holds every record (see replacedSegments). Only the
// segments mergedSegmentsFile proves a merge replaced, naming the segment it
// merged them into, count: a segment the store lost any other way, or whose
// merge it does not prove, is kept in the backup, and logged. While reshipAll
// is set it ships every segment, whatever the backup holds of its number.
func (s *logStore) shipSegments() error {
	b := s.inc
	segs := s.segs()
	replaced, unproven, into := b.replacedSegments(segs.segs)
	s.warnSegmentsKept(unproven)

	for _, seg := range segs.segs {
		if !b.needsSegment(seg.n, into) {
			continue
		}

		path := histSegmentPath(s.dir, seg.n)
		if err := b.put(filepath.Base(path), copyFileTo(path, 0, -1)); err != nil {
			return err
		}

		b.hists[seg.n] = true
	}

	if len(segs.segs) > 0 {
		b.segShipped, b.segFolded = true, segs.folded
	}

	if err := b.removeReplaced(replaced); err != nil {
		return err
	}

	return s.forgetMergedSegments(segs.segs)
}

// shipWAL ships, for each local wal file the backup needs, the durable bytes
// it does not yet hold, as one new part, and notes each sealed file the
// backup then needs no more of, as it does a file below the ones it needs.
func (s *logStore) shipWAL() error {
	b := s.inc
	durFile, durEnd := s.w.Durable()
	s.noteWALFilesTo(durFile)
	files := s.walFiles()
	need := b.neededFrom()

	var err error

	for i, n := range files {
		switch {
		case n > durFile:
			return nil
		case n < need:
			b.markDone(n)
		case n == durFile:
			err = s.shipPart(n, durEnd)
		default:
			err = s.shipSealed(files, i)
		}

		if err != nil {
			return err
		}
	}

	return nil
}

// shipSealed ships what the backup lacks of sealed wal file files[i], up to
// its durable end, once that is known, noting that it then needs no more.
func (s *logStore) shipSealed(files []uint32, i int) error {
	end, err := s.sealedEnd(files, i)
	if err != nil || end < 0 {
		return err
	}

	if err = s.shipPart(files[i], end); err != nil {
		return err
	}

	s.inc.markDone(files[i])

	return nil
}

// sealedEnd returns the durable end of sealed wal file files[i] that the
// first later file with a whole header records (see walValidEnd), or -1 if
// none does yet.
func (s *logStore) sealedEnd(files []uint32, i int) (int64, error) {
	b := s.inc
	if end, ok := b.sealedEnds[files[i]]; ok {
		return end, nil
	}

	end, err := s.walValidEnd(files, i)
	if err != nil || end < 0 {
		return end, err
	}

	b.sealedEnds[files[i]] = end

	return end, nil
}

// shipCheckpoint ships checkpoint ckpt, held, if it is newer than the
// backup's and its histFrom is at or below the shipped history's folded
// position, else next, held too, if that is newer than the backup's and its
// histFrom is (see shipNewCheckpoint). Then it deletes every other checkpoint
// from the backup.
func (s *logStore) shipCheckpoint(ckpt, next uint32) error {
	b := s.inc

	for _, n := range []uint32{ckpt, next} {
		if n == 0 || n <= b.newestCheckpoint() {
			continue
		}

		shipped, err := s.shipNewCheckpoint(n)
		if err != nil {
			return err
		}

		if shipped {
			break
		}
	}

	return s.dropOtherCheckpoints()
}

// dropOtherCheckpoints deletes every checkpoint from the backup but its
// newest.
func (s *logStore) dropOtherCheckpoints() error {
	b := s.inc

	newest := b.newestCheckpoint()

	for _, n := range slices.Clone(b.ckpts) {
		if n == newest {
			continue
		}

		if err := b.remove(filepath.Base(checkpointPath("", n))); err != nil {
			return err
		}

		b.ckpts = slices.DeleteFunc(b.ckpts, func(c uint32) bool { return c == n })
	}

	return nil
}

// keepCheckpoint logs at warn that checkpoint ckpt, whose histFrom is past the
// shipped history's folded position, was not shipped, naming that position, or
// none if no history segment has been shipped, unless the open history
// segment holds what lies between, which a later seal ships: only a histFrom
// past the store's folded position, as damage that moved it back leaves, keeps
// a checkpoint back for good.
func (s *logStore) keepCheckpoint(ckpt uint32, histFrom historyPos) {
	s.mu.RLock()
	folded := s.state.folded
	s.mu.RUnlock()

	if !histFrom.after(folded) {
		return
	}

	attrs := []any{
		"checkpoint", filepath.Base(checkpointPath("", ckpt)),
		"hist_from_file", wal.SegmentPath("", histFrom.file), "hist_from_offset", histFrom.off,
	}

	if shipped := s.inc.shippedFolded(); shipped == (historyPos{}) {
		attrs = append(attrs, "folded_file", "none")
	} else {
		attrs = append(attrs, "folded_file", wal.SegmentPath("", shipped.file), "folded_offset", shipped.off)
	}

	clog.Warn(s.ctx, backupCheckpointKeptLogMsg, attrs...)
}

// shipNewCheckpoint ships checkpoint ckpt if its histFrom is at or below the
// shipped history's folded position, reporting whether it did, else keeps it
// back (see keepCheckpoint). Damage to it is errStoreCorrupt naming it (see
// checkpointCorrupt).
func (s *logStore) shipNewCheckpoint(ckpt uint32) (bool, error) {
	b := s.inc

	header, _, f, err := openCheckpoint(s.dir, ckpt)
	if err != nil {
		return false, checkpointCorrupt(pathUnder(s.name, checkpointPath("", ckpt)), err)
	}

	if err = f.Close(); err != nil {
		return false, err
	}

	if !b.histShipped || header.histFrom.after(b.shippedFolded()) {
		s.keepCheckpoint(ckpt, header.histFrom)

		return false, nil
	}

	path := checkpointPath(s.dir, ckpt)

	if err = b.put(filepath.Base(path), copyFileTo(path, 0, -1)); err != nil {
		return false, err
	}

	b.ckpts = append(b.ckpts, ckpt)
	b.noteShippedCheckpoint(ckpt)

	return true, nil
}

// dropUnneededParts deletes from the backup every part of each wal file below
// its checkpoint's walFrom (see neededFrom).
func (s *logStore) dropUnneededParts() error {
	b := s.inc
	need := b.neededFrom()

	for _, n := range slices.Sorted(maps.Keys(b.parts)) {
		if n >= need {
			break
		}

		left, err := b.removeParts(b.parts[n])
		if err != nil {
			b.parts[n] = left

			return err
		}

		delete(b.parts, n)
	}

	return nil
}
