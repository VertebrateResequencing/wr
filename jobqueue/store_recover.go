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

// This file recovers the log store when it opens (spec "Recovery"): it loads
// the index of its history segments and its newest checkpoint
// (store_checkpoint.go), then replays its wal files into memory from the
// checkpoint's walFrom.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/ugorji/go/codec"
)

const (
	// walTailTruncatedLogMsg is logged at warn for each wal file whose damaged
	// or abandoned tail recovery truncates.
	walTailTruncatedLogMsg = "recovery truncated a wal file's damaged tail"

	// walTornHeaderLogMsg is logged at warn when recovery removes a last wal
	// file whose header was never made durable.
	walTornHeaderLogMsg = "recovery removed a wal file with a torn header"

	// walFoldedRewoundLogMsg is logged at warn when recovery finds the log's
	// valid end before history's folded position, and moves it back.
	walFoldedRewoundLogMsg = "recovery moved history's folded position back to the log's damaged end"

	// walFromAbsentLogMsg is logged at warn when recovery finds no wal file
	// from the checkpoint's walFrom on, with history's folded position not
	// past that file's start, and an earlier recovery's note that it removed
	// the file as torn: it had moved the folded position back to the file's
	// start if it was past it, and the store closed before writing the file
	// again.
	walFromAbsentLogMsg = "recovery found the checkpoint's walFrom wal file absent, as an earlier recovery " +
		"noted removing it for a torn header"
)

var (
	// errStoreCorrupt is the error of opening a store whose log is damaged
	// before its durable end.
	errStoreCorrupt = errors.New("store is corrupt")

	// errReplayStop ends a wal file's scan at its valid end.
	errReplayStop = errors.New("end of valid wal")

	// errWALFromMissing is walFilesFrom's error, wrapping errStoreCorrupt, when
	// the checkpoint's walFrom wal file is not there.
	errWALFromMissing = fmt.Errorf("%w: the checkpoint's walFrom wal file is missing", errStoreCorrupt)
)

// logReplayer parses records into the ops that apply them, reusing a Job to
// decode spec records into.
type logReplayer struct {
	job Job
	rs  logRunState
}

// op returns the op applying rec, at ref. The op aliases nothing of rec.
func (r *logReplayer) op(rec []byte, ref wal.Ref, ch codec.Handle) (logOp, error) {
	parsed, err := parseLogRecord(rec)
	if err != nil {
		return logOp{}, err
	}

	op := logOp{typ: parsed.typ, seq: parsed.seq, key: parsed.key, newKey: parsed.newKey, ref: ref, stream: parsed.stream,
		hasStd: len(parsed.body) > 0, limit: parsed.limit, removed: parsed.removed, name: strings.Clone(parsed.name)}

	switch parsed.typ {
	case logRecSpec:
		err = r.specIndex(&op, parsed.body, ch)
	case logRecState, logRecComplete:
		err = r.runState(&op, parsed.body)
	case logRecEnv:
		op.blob = slices.Clone(parsed.body)
	case logRecRemovedDeps:
		op.index = logSpecIndex{depDeps: parsed.names}.cloned()
	default:
	}

	return op, err
}

// runState sets what op, a state or complete record's, keeps of its run state,
// from the record's body, as addState sets it.
func (r *logReplayer) runState(op *logOp, body []byte) error {
	if err := decodeFlatRunState(body, &r.rs); err != nil {
		return err
	}

	op.handedOut = runStateHandedOut(r.rs.State, r.rs.Attempts, r.rs.StartTime)
	op.endTime = r.rs.EndTime

	if op.typ == logRecComplete {
		op.start, op.class = histTimeOf(r.rs.StartTime), internedHistClass(runStateClass(&r.rs.jobRunState))
	}

	return nil
}

// specIndex sets op's index from a spec record's body.
func (r *logReplayer) specIndex(op *logOp, body []byte, ch codec.Handle) error {
	r.job = Job{}

	if err := decodeFlatSpec(body, &r.job, ch); err != nil {
		return err
	}

	op.index = newLogSpecIndex(&r.job).cloned()

	return nil
}

// walFileReplay applies the records of wal file n up to limit (if not -1) or
// its first damage.
type walFileReplay struct {
	s        *logStore
	n        uint32
	limit    int64
	header   bool // its header, which replayAt checked, is yet to be skipped
	replayer logReplayer
}

// scan applies f's records, returning the end of the last whole frame applied.
func (r *walFileReplay) scan(f *os.File) (int64, error) {
	end, err := wal.Scan(f, r.record)
	if errors.Is(err, errReplayStop) {
		return end, nil
	}

	return end, err
}

// record is scan's wal.Scan func: it skips the header, then applies each
// record before limit.
func (r *walFileReplay) record(ref wal.Ref, rec []byte) error {
	if r.limit >= 0 && int64(ref.Off) >= r.limit { //nolint:gosec // an offset
		return errReplayStop
	}

	if r.header {
		r.header = false

		return nil
	}

	ref.File = r.n

	op, err := r.replayer.op(rec, ref, r.s.ch)
	if err != nil {
		return fmt.Errorf("%w: wal file %08x at %d: %w", errStoreCorrupt, r.n, ref.Off, err)
	}

	r.s.state.apply(&op)

	return nil
}

// replayFile applies the records of wal file n up to limit (or its first
// damage if limit is -1), then truncates anything after its valid end, which
// it returns; whole is whether it starts with a whole header (see walHeader).
// It reports whether the file is a last file with a torn header, which the
// caller removes once the folded position is not past it (see
// replayFromCheckpoint). Before it truncates a file or reports it torn it notes
// the end it leaves (0 for torn) durably (see noteRecoveryCut), so the first
// incremental backup tick makes the backup's copy of it match (spec E4).
func (s *logStore) replayFile(ctx context.Context, n uint32, limit int64, last, whole bool) (bool, int64, error) {
	f, err := openStoreFile(wal.SegmentPath(s.dir, n), os.O_RDWR, errStoreNameTaken)
	if err != nil {
		return false, 0, err
	}

	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return false, 0, err
	}

	replay := walFileReplay{s: s, n: n, limit: limit, header: true}

	end, err := replay.scan(f)
	if err != nil {
		return false, 0, err
	}

	torn, err := s.settleWALEnd(ctx, f, n, info.Size(), end, limit, last, whole)

	return torn, end, err
}

// walEndCorrupt returns errStoreCorrupt if wal file n, whose records were
// applied up to end, is damaged before limit, or, with no recorded end (limit
// -1) and no whole header, is not the last file.
func walEndCorrupt(n uint32, end, limit int64, last bool) error {
	switch {
	case limit >= 0 && end < limit:
		return fmt.Errorf("%w: wal file %08x is damaged at %d, before its durable end %d",
			errStoreCorrupt, n, end, limit)
	case limit < 0 && end == 0 && !last:
		return fmt.Errorf("%w: wal file %08x has no header", errStoreCorrupt, n)
	default:
		return nil
	}
}

// checkTornHeader returns errStoreCorrupt for f, wal file n, a last or spent
// file of size bytes with no whole header, if any byte after a header's length
// is not zero. A header is written and made durable before any record, so a
// torn one is followed by nothing, or by zeros a crash left; a header failing
// its CRC followed by a non-zero byte is damage, not a header that was never
// durable.
func checkTornHeader(f *os.File, n uint32, size int64) error {
	const headerSize = wal.FrameHeader + wal.HeaderLen

	if size <= headerSize {
		return nil
	}

	data, err := io.ReadAll(io.NewSectionReader(f, headerSize, size-headerSize))
	if err != nil {
		return err
	}

	if slices.ContainsFunc(data, func(b byte) bool { return b != 0 }) {
		return fmt.Errorf("%w: wal file %08x starts with a damaged header, followed by %d bytes", errStoreCorrupt,
			n, size-headerSize)
	}

	return nil
}

// truncateWALTail truncates f, of size bytes, at end, its valid end, having
// first called cut with end, logging it under the name logged.
func truncateWALTail(ctx context.Context, f *os.File, logged string, size, end int64,
	cut func(at int64) error,
) error {
	clog.Warn(ctx, walTailTruncatedLogMsg, "file", logged, "bytes", size-end)

	if err := cut(end); err != nil {
		return err
	}

	if err := f.Truncate(end); err != nil {
		return err
	}

	return walTruncated()
}

// walTruncated calls logWALTruncatedHook, if set, returning its error.
func walTruncated() error {
	if hook := logWALTruncatedHook.Load(); hook != nil {
		return (*hook)()
	}

	return nil
}

// walFilesFrom returns the numbers of the wal files in dir numbered from on,
// ascending, checking that none is missing: from if it is not 0, else, with no
// checkpoint, file 1, if there is any file (see checkLogStart).
func walFilesFrom(dir string, from uint32) ([]uint32, error) {
	files, err := walFileNumbers(dir)
	if err != nil {
		return nil, err
	}

	files = slices.DeleteFunc(files, func(n uint32) bool { return n < from })

	if from != 0 && (len(files) == 0 || files[0] != from) {
		return files, fmt.Errorf("%w: wal file %08x", errWALFromMissing, from)
	}

	if from == 0 && len(files) > 0 {
		err = checkLogStart(files[0])
	}

	return files, errors.Join(err, checkWALSequence(files))
}

// walFileNumbers returns the numbers of the wal files in dir, ascending.
func walFileNumbers(dir string) ([]uint32, error) {
	entries, err := readStoreDir(dir)
	if err != nil {
		return nil, err
	}

	var numbers []uint32

	for _, entry := range entries {
		if n, ok := wal.SegmentNumber(entry.Name()); ok {
			numbers = append(numbers, n)
		}
	}

	slices.Sort(numbers)

	return numbers, nil
}

// removeTmpFiles deletes every file being written in dir, as one left by a
// crash is never used (spec "Recovery", step 1), but the folder's open history
// segment, NNNNNNNN.hist.tmp, which recovery keeps to its last commit (see
// loadHistOpen).
//
// Only a store's .tmp files are deleted (see isStoreTmpName): any other .tmp,
// file, directory or symbolic link, is not the store's, so it is left and its
// name logged at warn, with dir as name, dbFile as configured. Anything but a
// regular file under a store's name, .tmp or not, has already failed the open
// (see refuseStoreNamesTaken), so none is warned of here; one put there since
// is left too. The directory a tick downloads a backup's files into,
// backupStageName, is removed with all in it, as what is in it is what a
// download staged.
func removeTmpFiles(ctx context.Context, dir, name string) error {
	entries, err := readStoreDir(dir)
	if err != nil {
		return err
	}

	var (
		errs    []error
		foreign []string
	)

	for _, entry := range entries {
		isForeign, err := removeTmpEntry(dir, entry)
		if isForeign {
			foreign = append(foreign, entry.Name())
		}

		errs = append(errs, err)
	}

	if len(foreign) > 0 {
		clog.Warn(ctx, storeForeignTmpKeptLogMsg, "dir", name, "files", foreign)
	}

	return errors.Join(errs...)
}

// readStoreDir is os.ReadDir, after calling logDirReadHook.
func readStoreDir(dir string) ([]os.DirEntry, error) {
	callHook(&logDirReadHook)

	return os.ReadDir(dir)
}

// checkLogStart returns errStoreCorrupt unless first, the first wal file of a
// store with no checkpoint, is file 1. Only a checkpoint deletes wal files, of
// those before its cut, and the writer of a store with no checkpoint starts at
// file 1, or, after recovery, at the number after the last file or of a last
// file removed as torn, which is 1 if it was the only one: so a first file
// after 1 means file 1, or the checkpoint that made it redundant, was lost
// (spec "Recovery", step 4). Its header is not the test: one the writer makes
// with no file below it in the directory, as it does for a checkpoint's walFrom
// file after recovery removed it as torn, names no earlier file.
func checkLogStart(first uint32) error {
	if first == 1 {
		return nil
	}

	return fmt.Errorf("%w: wal file %08x is missing, and no checkpoint holds the files before %08x",
		errStoreCorrupt, 1, first)
}

// checkWALSequence returns errStoreCorrupt if files, ascending wal file
// numbers, skip a number. The writer never skips one (spec B2), so a missing
// file is one lost.
func checkWALSequence(files []uint32) error {
	for i := 1; i < len(files); i++ {
		if files[i] != files[i-1]+1 {
			return fmt.Errorf("%w: wal file %08x is missing", errStoreCorrupt, files[i-1]+1)
		}
	}

	return nil
}

// removeTmpEntry removes entry of the store directory dir if it is a store's
// leftover .tmp file or its backup stage, as removeTmpFiles says, returning
// whether it is instead a .tmp no store writes, which it leaves.
func removeTmpEntry(dir string, entry fs.DirEntry) (bool, error) {
	name := entry.Name()

	switch {
	case !strings.HasSuffix(name, storeTmpExt):
		return false, nil
	case isBackupStage(entry):
		return false, os.RemoveAll(filepath.Join(dir, name))
	case !isStoreTmpName(name):
		return true, nil
	case isHistSegmentTmp(name), !entry.Type().IsRegular():
		return false, nil
	default:
		return false, os.Remove(filepath.Join(dir, name))
	}
}

// readWALPrefix returns the first n bytes of the file at path, or all of it if
// it is shorter.
func readWALPrefix(path string, n int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	defer f.Close()

	buf := make([]byte, n)

	read, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}

	return buf[:read], nil
}

// walLengthNotHeader reports whether prefix, the start of a wal file, holds the
// length field of a first frame that is not a header: one neither a header's
// length nor zero, as a torn header's is.
func walLengthNotHeader(prefix []byte) bool {
	if len(prefix) < wal.LenFlagsLen {
		return false
	}

	lenFlags := binary.LittleEndian.Uint32(prefix)

	return lenFlags != 0 && lenFlags != wal.HeaderLen
}

// refFrames returns the offset of each frame holding one of refs' records, by
// file number.
func refFrames(refs map[wal.Ref]bool) map[uint32]map[uint64]bool {
	frames := make(map[uint32]map[uint64]bool)

	for ref := range refs {
		if frames[ref.File] == nil {
			frames[ref.File] = make(map[uint64]bool)
		}

		frames[ref.File][ref.Off] = true
	}

	return frames
}

// recoverLogStore is openBackedLogStore without starting the store's
// background goroutines, which the caller then starts (see startBackground),
// doing with redundant files as redundant says. Its error names every path in
// dir under name, dir as configured (see namedUnder).
func recoverLogStore(ctx context.Context, dir, name string, inc *incBackup,
	redundant redundantFiles) (*logStore, error) {
	s, err := recoverLogStoreAt(ctx, dir, name, inc, redundant)

	return s, namedUnder(err, dir, name)
}

// recoverLogStoreAt is recoverLogStore without naming its error's paths.
func recoverLogStoreAt(ctx context.Context, dir, name string, inc *incBackup,
	redundant redundantFiles) (*logStore, error) {
	identity, err := prepareStoreDir(dir, name)
	if err != nil {
		return nil, err
	}

	s := newLogStore(ctx, dir)
	s.name = name
	s.inc = inc
	s.redundant = redundant
	s.identity = identity

	next, err := s.recover(ctx)
	if err != nil {
		return nil, errors.Join(err, s.closeFiles(), s.closeOpen())
	}

	if s.w, err = wal.NewWriter(dir, next, walSegmentSize, s.writeFailed); err != nil {
		return nil, errors.Join(err, s.closeFiles(), s.closeOpen())
	}

	s.openNext = next
	s.foldTo = s.state.folded
	s.noteWALFilesTo(next)

	return s, nil
}

// refFileName names the file of Refs with file number file: "checkpoint
// NNNNNNNN" or "wal file NNNNNNNN".
func refFileName(file uint32) string {
	if file&checkpointRefFlag != 0 {
		return fmt.Sprintf("checkpoint %08x", file&^checkpointRefFlag)
	}

	return fmt.Sprintf("wal file %08x", file)
}

// settleWALEnd deals with what follows the valid end of wal file n, f, of size
// bytes, whose records were applied up to end, and which starts with a whole
// header if whole: damage before limit is errStoreCorrupt; a file with no
// whole header followed by a non-zero byte is errStoreCorrupt, whether its end
// is unrecorded or it is spent (limit 0); a file with no recorded end (limit
// -1) and no whole header is torn, which it reports for the caller to remove,
// if it is the last file, and errStoreCorrupt otherwise; anything else after
// end is truncated, a spent file's to empty. It calls cut with the end it
// leaves the file at, 0 for a torn one, before it truncates it or reports it
// torn (see noteRecoveryCut). Its errors name the file by number, and its logs
// under dbFile as configured.
func (s *logStore) settleWALEnd(ctx context.Context, f *os.File, n uint32, size, end, limit int64,
	last, whole bool,
) (bool, error) {
	if err := walEndCorrupt(n, end, limit, last); err != nil {
		return false, err
	}

	if !whole {
		if err := checkTornHeader(f, n, size); err != nil {
			return false, err
		}
	}

	cut := func(at int64) error { return s.noteRecoveryCut(n, at) }

	switch {
	case limit < 0 && end == 0:
		clog.Warn(ctx, walTornHeaderLogMsg, "file", pathUnder(s.name, wal.SegmentPath("", n)), "bytes", size)

		return true, cut(0)
	case size > end:
		return false, truncateWALTail(ctx, f, pathUnder(s.name, wal.SegmentPath("", n)), size, end, cut)
	default:
		return false, nil
	}
}

// walValidEnd returns the durable end of wal file files[i] that the first
// later file with a whole header records: the end it gives if it names
// files[i], or 0 if it names an earlier file, skipping files[i] as one a failed
// open spent (spec B2), which holds nothing durable. A later header naming a
// file after files[i] is errStoreCorrupt. If no later file has a whole header,
// files[i]'s end is unknown (-1), so it is valid up to its first damage, as a
// last file is. Usually files[i] was sealed whole before the next was started;
// but in the residual window (spec B2), where files[i] was abandoned and no
// later open made a header durable, it may hold a failed batch's records,
// which are then replayed.
func (s *logStore) walValidEnd(files []uint32, i int) (int64, error) {
	prev := files[i]

	for _, n := range files[i+1:] {
		prevFile, prevEnd, whole, err := s.walHeader(n)

		switch {
		case err != nil:
			return 0, err
		case !whole:
			continue
		case prevFile == prev:
			return prevEnd, nil
		case prevFile < prev:
			return 0, nil
		default:
			return 0, fmt.Errorf("%w: wal file %08x has no header naming %08x", errStoreCorrupt, n, prev)
		}
	}

	return -1, nil
}

// walHeader returns the previous file and its durable end that wal file n's
// header records, and whether n starts with a whole frame at all. A frame that
// is not a header is errStoreCorrupt, whether whole or not: a torn header's
// length field is a header's or zero, so any other length means a record that
// is not a header.
func (s *logStore) walHeader(n uint32) (uint32, int64, bool, error) {
	prefix, err := readWALPrefix(wal.SegmentPath(s.dir, n), wal.FrameHeader+wal.HeaderLen)
	if err != nil {
		return 0, 0, false, err
	}

	if walLengthNotHeader(prefix) {
		return 0, 0, true, fmt.Errorf("%w: wal file %08x does not start with a header", errStoreCorrupt, n)
	}

	var header []byte

	_, err = wal.Scan(bytes.NewReader(prefix), func(_ wal.Ref, rec []byte) error {
		header = slices.Clone(rec)

		return errReplayStop
	})
	if err != nil && !errors.Is(err, errReplayStop) {
		return 0, 0, false, err
	}

	if header == nil {
		return 0, 0, false, nil
	}

	prevFile, prevEnd, ok := wal.ParseHeader(header)
	if !ok {
		return 0, 0, true, fmt.Errorf("%w: wal file %08x does not start with a header", errStoreCorrupt, n)
	}

	return prevFile, int64(prevEnd), true, nil //nolint:gosec // a file size
}

// liveJobs returns every live job, as its latest durable spec and state, in key
// order. It reads each wal file holding one of their records through once,
// rather than each record through its Ref, since a block's records can only be
// read by decompressing the whole block; a checkpoint's blocks it reads one by
// one, each once. A record whose file is missing is errStoreCorrupt.
func (s *logStore) liveJobs() ([]*Job, error) {
	keys, refs, gen := s.liveRefs()
	defer s.releaseRefs(gen)

	want := make(map[wal.Ref]bool, 2*len(refs)) //nolint:mnd // a spec and a state each

	for _, r := range refs {
		want[r[0]], want[r[1]] = true, true
	}

	found, err := s.collectRecords(want)
	if err != nil {
		return nil, err
	}

	return s.jobsOf(keys, refs, found)
}

// liveRefs returns, in key order, every live key and the Refs of its spec and
// state records, with the hold (see holdRefs) the caller releases once it has
// read them.
func (s *logStore) liveRefs() ([]logKey, [][2]wal.Ref, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	keys := slices.SortedFunc(maps.Keys(s.state.live), func(a, b logKey) int { return bytes.Compare(a[:], b[:]) })
	refs := make([][2]wal.Ref, len(keys))

	for i, k := range keys {
		e := s.state.live[k]
		refs[i] = [2]wal.Ref{e.spec, e.state}
	}

	return keys, refs, s.holdRefs()
}

// collectRecords returns the body after the key of each record whose Ref is in
// want.
func (s *logStore) collectRecords(want map[wal.Ref]bool) (map[wal.Ref][]byte, error) {
	found := make(map[wal.Ref][]byte, len(want))
	frames := refFrames(want)

	keep := func(file uint32) func(ref wal.Ref, rec []byte) error {
		return func(ref wal.Ref, rec []byte) error {
			ref.File = file
			if !want[ref] {
				return nil
			}

			parsed, err := parseLogRecord(rec)
			if err != nil {
				return err
			}

			found[ref] = slices.Clone(parsed.body)

			return nil
		}
	}

	for _, file := range slices.Sorted(maps.Keys(frames)) {
		if err := s.collectFileRecords(file, slices.Sorted(maps.Keys(frames[file])), keep(file)); err != nil {
			return nil, err
		}
	}

	return found, nil
}

// collectFileRecords calls fn with the records of the file of Refs with file
// number file: each of a checkpoint's frames at offs, or the whole of a wal
// file. A missing file is errStoreCorrupt, naming it by number.
func (s *logStore) collectFileRecords(file uint32, offs []uint64, fn func(ref wal.Ref, rec []byte) error) error {
	f, err := s.segmentFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %s is missing", errStoreCorrupt, refFileName(file))
	}

	if err != nil {
		return err
	}

	if file&checkpointRefFlag == 0 {
		_, err = wal.Scan(io.NewSectionReader(f, 0, math.MaxInt64), fn)

		return err
	}

	for _, off := range offs {
		if err = wal.ReadFrame(f, off, fn); err != nil {
			return err
		}
	}

	return nil
}

// jobsOf returns the job of each of keys, from the bodies in found of the spec
// and state records at its refs.
func (s *logStore) jobsOf(keys []logKey, refs [][2]wal.Ref, found map[wal.Ref][]byte) ([]*Job, error) {
	jobs := make([]*Job, 0, len(keys))

	for i, k := range keys {
		spec, state := found[refs[i][0]], found[refs[i][1]]
		if spec == nil || state == nil {
			return nil, fmt.Errorf("%w: live job %s has no record", errStoreCorrupt, k)
		}

		job, err := s.jobOf(spec, state)
		if err != nil {
			return nil, err
		}

		jobs = append(jobs, job)
	}

	return jobs, nil
}

// replay applies every record of the valid part of each wal file in the
// store's directory to its state, truncating damaged or abandoned tails, and
// returns the number the next wal file must have.
//
// A file followed by another is valid up to the durable end the first later
// file with a whole header gives it (none, if that header skips it as spent);
// anything after is the tail of an abandoned file and is truncated, while
// damage before it is errStoreCorrupt. The last file is valid
// up to its first damage, its torn tail truncated, or, if its header itself was
// never made durable, it holds nothing durable and is removed.
//
// With a checkpoint, from is its walFrom: files before it, which the
// checkpoint holds the live state of, are not replayed, and file from must be
// there.
//
// It also returns the log's valid end: the last file it kept and that file's
// valid end, or the start of the first file if that is the one torn, and the
// number of a last file with a torn header, which the caller removes, or 0.
//
// A missing walFrom is errStoreCorrupt, unless no file from it on is there
// and an earlier recovery removed it as torn, having first moved history's
// folded position back to its start if it was past it, and noted the removal
// (see noteRecoveryCut), and the store closed before its writer made the file
// again (spec C5): the folded position is then at its start, or, as a
// checkpoint's backlog holds what history has yet to fold before it, before
// its start, and the note is there either way. The log then ends at walFrom's
// start, and it is the next file.
//
// With no checkpoint and no wal file, the log ends at file 1's start, unless
// history has folded past it (see emptyLogEnd).
func (s *logStore) replay(ctx context.Context, from uint32) (uint32, historyPos, uint32, error) {
	files, err := walFilesFrom(s.dir, from)
	if s.walFromAbsent(err, files, from) {
		clog.Warn(ctx, walFromAbsentLogMsg, "file", pathUnder(s.name, wal.SegmentPath("", from)))

		return from, historyPos{file: from}, 0, nil
	}

	if err != nil {
		return 0, historyPos{}, 0, err
	}

	if len(files) == 0 {
		return s.emptyLogEnd()
	}

	logEnd := historyPos{file: files[0]}

	for i, n := range files {
		torn, end, errf := s.replayAt(ctx, files, i)
		if errf != nil {
			return 0, historyPos{}, 0, errf
		}

		if torn {
			return n, logEnd, n, nil
		}

		logEnd = historyPos{file: n, off: uint64(end)} //nolint:gosec // an offset
	}

	return files[len(files)-1] + 1, logEnd, 0, nil
}

// emptyLogEnd is replay's result for a store with no checkpoint and no wal
// file: the log ends at file 1's start, the next file, as for a fresh store,
// one a crash left before its writer made file 1, or one whose recovery
// removed a torn file 1, having first moved history's folded position back to
// its start if it was past it (see rewindFoldedTo), and that closed before its
// writer made the file again. A folded position past file 1's start is
// errStoreCorrupt: history folded records of a file 1 that is gone, and only
// a checkpoint deletes wal files (spec "Recovery", step 4), so the live jobs
// those files held are lost.
func (s *logStore) emptyLogEnd() (uint32, historyPos, uint32, error) {
	start := historyPos{file: 1}
	if s.state.folded.after(start) {
		return 0, historyPos{}, 0, fmt.Errorf("%w: wal file %08x is missing, and history has folded the log "+
			"to wal file %08x at %d with no checkpoint", errStoreCorrupt, 1, s.state.folded.file, s.state.folded.off)
	}

	return 1, start, 0, nil
}

// walFromAbsent reports whether err, walFilesFrom's of files from walFrom
// from, is the walFrom file found missing with no file after it, history's
// folded position not past its start (before it, the checkpoint's backlog
// holds the rest), and an earlier recovery's note that it removed the file as
// torn (see replay). Without that note the file was lost, not removed: the
// folded position is at its start after a conversion, and after a fold that
// read the checkpoint's whole backlog, so it does not tell the two apart.
func (s *logStore) walFromAbsent(err error, files []uint32, from uint32) bool {
	if !errors.Is(err, errWALFromMissing) || len(files) != 0 {
		return false
	}

	return !s.state.folded.after(historyPos{file: from}) && s.removedAsTorn(from)
}

// removedAsTorn reports whether backup-cuts notes that a recovery removed wal
// file n as torn (a cut at 0, see noteRecoveryCut).
func (s *logStore) removedAsTorn(n uint32) bool {
	cut, noted := s.recoveryCuts[n]

	return noted && cut == 0
}

// replayAt is replayFile of files[i], valid up to the end a later file's
// header gives it (see walValidEnd). Every file is first checked to start with
// a header or a torn one (spec C5), even one that limit 0 skips as spent, whose
// replay stops before reading its header: records with no header are
// errStoreCorrupt, not a spent file's tail to truncate, as is a non-zero byte
// after a spent file's damaged header (see settleWALEnd).
func (s *logStore) replayAt(ctx context.Context, files []uint32, i int) (bool, int64, error) {
	limit, err := s.walValidEnd(files, i)
	if err != nil {
		return false, 0, err
	}

	_, _, whole, err := s.walHeader(files[i])
	if err != nil {
		return false, 0, err
	}

	return s.replayFile(ctx, files[i], limit, i == len(files)-1, whole)
}

// loadHistory loads the index of the sealed history segments and the
// folder's open segment, kept to its last commit (see loadHistOpen), returning
// the folded position, the open segment's if it has one, else the last sealed
// segment's if there is one, else the log's start, and the highest complete
// seq history holds.
func (s *logStore) loadHistory() (historyPos, uint64, error) {
	segments, err := loadHistIndex(s.dir)
	if err != nil {
		return historyPos{}, 0, err
	}

	var (
		folded historyPos
		n      uint32 = 1
	)

	if len(segments.segs) > 0 {
		folded, n = segments.folded, segments.segs[len(segments.segs)-1].n+1
	}

	if s.open, err = loadHistOpen(s.dir, n, s.ch); err != nil {
		return historyPos{}, 0, err
	}

	if s.open != nil {
		s.open.prior = segments
		s.open.open.live = s.state.pending
		segments.open, folded = s.open.open, s.open.open.folded
		s.publishLoadedOpenSamples()
	}

	s.segments.Store(segments)

	return folded, segments.highestSeq(), nil
}

// deleteRedundantAtOpen lists the store's wal and checkpoint files (see
// listRecordFiles), then deletes those its checkpoint, if any, made
// redundant.
func (s *logStore) deleteRedundantAtOpen() error {
	if err := s.listRecordFiles(); err != nil || s.ckptFrom == 0 {
		return err
	}

	return s.deleteRedundant(s.ckptFrom)
}

// replayFromCheckpoint replays the log from the checkpoint's walFrom (see
// replay), drops the live entries the log's lost deletes would have ended (see
// dropFoldedLive), noting their keys, and moves the folded position back to
// the log's end if it is past it (see rewindFoldedTo). Only then does it
// remove a last wal file with a torn header, so that a crash in between never
// leaves history's folded position past a log that no longer has the file
// (see replay). It returns the number the next wal file must have.
func (s *logStore) replayFromCheckpoint(ctx context.Context) (uint32, error) {
	next, logEnd, torn, err := s.replay(ctx, s.ckptFrom)
	if err != nil {
		return 0, err
	}

	s.droppedLive = s.state.dropFoldedLive()

	if err = s.rewindFoldedTo(ctx, logEnd, len(s.droppedLive)); err != nil || torn == 0 {
		return next, err
	}

	if err = os.Remove(wal.SegmentPath(s.dir, torn)); err != nil {
		return 0, err
	}

	if hook := logTornRemovedHook.Load(); hook != nil {
		return 0, (*hook)()
	}

	return next, nil
}

// rewindFoldedTo deals with damage that left the log's valid end, logEnd,
// before the folded position F: history then holds completions whose records
// the log has lost, as have the delete records that ended their jobs' live
// entries, which recovery has dropped (dropped of them, see dropFoldedLive),
// so no job recovers both complete and live. F is moved back to logEnd,
// durably, by sealing the open segment, or an empty one if there is none, as
// covering the log to logEnd, as a sealed segment is never changed, so that
// what is written from here on, which a folded position past it would take
// for folded, is folded. logEnd is never before the checkpoint's walFrom file:
// replay starts there, the file must exist, and if it is removed as torn the
// log ends at its start.
func (s *logStore) rewindFoldedTo(ctx context.Context, logEnd historyPos, dropped int) error {
	if !s.state.folded.after(logEnd) {
		return nil
	}

	clog.Warn(ctx, walFoldedRewoundLogMsg, "from_file", pathUnder(s.name, wal.SegmentPath("", s.state.folded.file)),
		"from_offset", s.state.folded.off, "to_file", pathUnder(s.name, wal.SegmentPath("", logEnd.file)),
		"to_offset", logEnd.off, "dropped", dropped)

	s.state.folded = logEnd

	if _, err := s.openSegmentFor(); err != nil {
		return err
	}

	return s.sealOpen()
}

// startRecovery deletes files left being written and loads the wal file cuts
// an earlier recovery noted for the backup (see readRecoveryCuts).
func (s *logStore) startRecovery() error {
	if err := errors.Join(removeTmpFiles(s.ctx, s.dir, s.name), removeConvertSource(s.dir)); err != nil {
		return err
	}

	cuts, err := readRecoveryCuts(s.dir, s.name)
	if err == nil {
		s.recoveryCuts = cuts
	}

	return err
}

// recover deletes files left being written, loads the wal file cuts an earlier
// recovery noted for the backup (see readRecoveryCuts), the index of the
// history segments and their folded position and the newest checkpoint, replays
// the log from the checkpoint's walFrom, resumes the seq counter above every
// seq the checkpoint, the log and the segments hold (spec "Recovery", steps 1
// to 5), and deletes the files the checkpoint made redundant that are left. It
// returns the number the next wal file must have.
func (s *logStore) recover(ctx context.Context) (uint32, error) {
	if err := s.startRecovery(); err != nil {
		return 0, err
	}

	folded, historySeq, err := s.loadHistory()
	if err != nil {
		return 0, err
	}

	s.state.folded = folded

	if s.ckptFrom, err = s.loadCheckpointAfter(folded); err != nil {
		return 0, err
	}

	next, err := s.replayFromCheckpoint(ctx)
	if err != nil {
		return 0, err
	}

	s.seq.Store(max(s.state.maxSeq, historySeq))

	if err = s.resolveRecovered(s.state.findLiveHist()); err != nil {
		return 0, err
	}

	s.state.dropped = s.state.folded
	s.delFrom = s.ckptFrom

	return next, s.deleteRedundantAtOpen()
}

// loadCheckpointAfter is loadCheckpoint, refusing as errStoreCorrupt a
// checkpoint whose cut is after folded, history's folded position, and whose
// backlog starts after it too: the wal from folded to the backlog's start is
// gone, and with it complete, rglookup and modify records history does not
// hold. A checkpoint's backlog starts at or before the
// folded position when it was made, which never moves back but for damage
// (see rewindFoldedTo), which leaves it at or after the newest checkpoint's
// cut. It returns the checkpoint's walFrom, 0 if there is none.
func (s *logStore) loadCheckpointAfter(folded historyPos) (uint32, error) {
	header, err := s.loadCheckpoint()
	if err == nil && header.walFrom != 0 && folded.file < header.walFrom && header.histFrom.after(folded) {
		err = fmt.Errorf("%w: history's folded position, in wal file %08x at %d, is before checkpoint %08x and its "+
			"backlog, from wal file %08x at %d", errStoreCorrupt, folded.file, folded.off,
			header.walFrom, header.histFrom.file, header.histFrom.off)
	}

	return header.walFrom, err
}

// recoverIncompleteJobs returns every live job, as its latest durable spec and
// state; every one has its latest state record applied.
func (s *logStore) recoverIncompleteJobs() (_ []*Job, _ runStateRecovery, retErr error) {
	defer s.nameErr(&retErr)

	jobs, err := s.liveJobs()

	return jobs, runStateRecovery{applied: len(jobs)}, err
}
