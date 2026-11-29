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

// This file is the log store's Phase 1 history (spec "Folder and history"):
// history.bolt in the store directory, holding today's history buckets plus
// meta and completeSeq, and the in-memory overlay of completions not yet
// folded into it. Every history query answers from both, filtering live keys
// exactly where the bbolt store's does.
//
// A query copies the overlay before it opens its history.bolt read
// transaction. The folder commits a fold to history.bolt before it drops what
// it folded from the overlay, so a completion is in the copy, the
// transaction, or both, and never in neither. Where both hold a key, the
// copy's entry is used, so the query answers for that key as of its copy,
// though a newer completion may since have been folded. Copying the whole
// overlay is O(overlay), which the folder keeps to about a second of
// completions.

import (
	"archive/tar"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/ugorji/go/codec"
	bolt "go.etcd.io/bbolt"
)

const (
	// historyBoltFile names history.bolt in the store directory.
	historyBoltFile = "history.bolt"

	// historyPosLen is the length of the folded position meta holds: its wal
	// file and offset.
	historyPosLen = 4 + 8

	// historySeqLen is the length of a seq in meta and completeSeq.
	historySeqLen = 8
)

var (
	// bucketHistoryMeta holds historyMetaFolded and historyMetaMaxSeq.
	bucketHistoryMeta = []byte("meta") //nolint:gochecknoglobals

	// bucketCompleteSeq maps each folded key to its last folded complete
	// record's seq.
	bucketCompleteSeq = []byte("completeSeq") //nolint:gochecknoglobals

	// bucketKeyRGs is repgroupToKey's reverse, key then rep group, which a
	// conversion writes and Phase 1's folds of modifies read.
	bucketKeyRGs = []byte("keyRepgroups") //nolint:gochecknoglobals

	// historyMetaFolded is meta's key of the folded position, and
	// historyMetaMaxSeq of the highest folded complete record's seq.
	historyMetaFolded = []byte("folded") //nolint:gochecknoglobals
	historyMetaMaxSeq = []byte("maxSeq") //nolint:gochecknoglobals

	// historyBoltBuckets are the buckets history.bolt has.
	historyBoltBuckets = [][]byte{ //nolint:gochecknoglobals
		bucketJobsComplete, bucketRTK, bucketRGs, bucketDTK, bucketRDTK, bucketDepGroups,
		bucketEndTimeToKey, bucketRGEndTime, bucketJobRAM, bucketJobDisk, bucketJobSecs,
		bucketHistoryMeta, bucketCompleteSeq, bucketKeyRGs,
	}
)

// foldApplyBatch is how many of a fold's records it drops from the in-memory
// state per hold of the store's lock (see dropFolded), so that a fold of one
// large block, which no chunk splits, never holds it for long.
const foldApplyBatch = 1024

// historyPos is a position in the log: a wal file and an offset in it. The
// folded position is the end of the log the folder has folded.
type historyPos struct {
	file uint32
	off  uint64
}

// historyFoldedPos returns the folded position meta holds.
func historyFoldedPos(meta *bolt.Bucket) historyPos {
	v := meta.Get(historyMetaFolded)
	if len(v) != historyPosLen {
		return historyPos{}
	}

	return historyPos{file: binary.BigEndian.Uint32(v), off: binary.BigEndian.Uint64(v[4:])}
}

// covers reports whether ref's record is before p, so folded if p is the
// folded position.
func (p historyPos) covers(ref wal.Ref) bool {
	return ref.File < p.file || (ref.File == p.file && ref.Off < p.off)
}

// after reports whether p is later in the log than q.
func (p historyPos) after(q historyPos) bool {
	return p.file > q.file || (p.file == q.file && p.off > q.off)
}

// historyFolded is one complete record a fold commits: its key, its seq and
// the job of the history entry it makes, which nothing else holds.
type historyFolded struct {
	key logKey
	seq uint64
	job *Job
}

// historyLookup is one rglookup record a fold commits, or, if dropped, one
// modify record, which drops every rglookup of its old key, key. seq is the
// record's.
type historyLookup struct {
	repGroup string
	key      logKey
	seq      uint64
	dropped  bool
}

// historyRemovedDeps is a removed deps record a fold reads: its key and seq,
// and the dep groups the removed spec depended on.
type historyRemovedDeps struct {
	key     logKey
	seq     uint64
	depDeps []string
}

// historyFold is what one fold writes into the open history segment:
// complete records, each with the job of its history entry, rglookup and
// modify records in log order, the learned-requirement samples of exitstat
// records, the postings of removed deps records, and the position in the log
// it reaches.
type historyFold struct {
	complete    []historyFolded
	lookups     []historyLookup
	samples     []jobExitData
	removedDeps []historyRemovedDeps
	to          historyPos
}

// items returns how many records f folds.
func (f *historyFold) items() int {
	return len(f.complete) + len(f.lookups) + len(f.samples) + len(f.removedDeps)
}

// empty reports whether f folds no record.
func (f *historyFold) empty() bool {
	return f.items() == 0
}

// historyBolt is history.bolt: Phase 1's history, as a conversion writes it,
// which Phase 2 reads but never changes, as the folder writes segments.
type historyBolt struct {
	bolt *bolt.DB
	ch   codec.Handle
}

// openHistoryBolt opens, creating if need be, history.bolt in dir, with every
// bucket it has. The caller holds the store's lock.
//
// It maps the file with managerInitialMmapSize's headroom, as openManagerBolt
// does the bbolt store, since a backup copies history.bolt whole under one
// read transaction (spec E4, E5): a fold commit growing the file past its
// mapping would remap, which waits for that transaction while blocking every
// new history read until the copy ends. With the headroom that happens only
// once history.bolt has doubled in size since the store opened. If the
// process may not map that much address space it falls back to bbolt's
// default mapping.
func openHistoryBolt(dir string, ch codec.Handle) (*historyBolt, error) {
	bdb, err := openBoltWithHeadroom(filepath.Join(dir, historyBoltFile),
		bolt.Options{Timeout: managerDBOpenTimeout, FreelistType: bolt.FreelistMapType})
	if err != nil {
		return nil, err
	}

	err = bdb.Update(func(tx *bolt.Tx) error {
		for _, name := range historyBoltBuckets {
			if _, errc := tx.CreateBucketIfNotExists(name); errc != nil {
				return errc
			}
		}

		return nil
	})
	if err != nil {
		return nil, errors.Join(err, bdb.Close())
	}

	return &historyBolt{bolt: bdb, ch: ch}, nil
}

// load returns the folded position and the highest folded complete record's
// seq, and adds each folded key's seq to index.
func (h *historyBolt) load(index map[logKey]uint64) (historyPos, uint64, error) {
	var (
		pos    historyPos
		maxSeq uint64
	)

	err := h.bolt.View(func(tx *bolt.Tx) error {
		pos = historyFoldedPos(tx.Bucket(bucketHistoryMeta))
		maxSeq = historyMaxSeq(tx)

		return loadCompleteSeqs(tx, index)
	})

	return pos, maxSeq, err
}

// historyMaxSeq returns meta's highest folded complete record's seq.
func historyMaxSeq(tx *bolt.Tx) uint64 {
	v := tx.Bucket(bucketHistoryMeta).Get(historyMetaMaxSeq)
	if len(v) != historySeqLen {
		return 0
	}

	return binary.BigEndian.Uint64(v)
}

// loadCompleteSeqs adds each key in completeSeq to index with its seq.
func loadCompleteSeqs(tx *bolt.Tx, index map[logKey]uint64) error {
	return tx.Bucket(bucketCompleteSeq).ForEach(func(key, seq []byte) error {
		k, err := parseLogKey(string(key))
		if err == nil && len(seq) != historySeqLen {
			err = fmt.Errorf("%w: %s has a %d byte seq", errLogRecordMalformed, key, len(seq))
		}

		if err != nil {
			return fmt.Errorf("%w: %s %s: %w", errStoreCorrupt, historyBoltFile, bucketCompleteSeq, err)
		}

		index[k] = binary.BigEndian.Uint64(seq)

		return nil
	})
}

// putHistoryMeta records the folded position, unless meta holds a later one,
// which a fold never moves it back from (only rewind does), and the highest
// folded seq in meta.
func putHistoryMeta(tx *bolt.Tx, to historyPos, maxSeq uint64) error {
	meta := tx.Bucket(bucketHistoryMeta)

	if !historyFoldedPos(meta).after(to) {
		pos := binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(nil, to.file), to.off)
		if err := meta.Put(historyMetaFolded, pos); err != nil {
			return err
		}
	}

	return meta.Put(historyMetaMaxSeq, binary.BigEndian.AppendUint64(nil, maxSeq))
}

// close closes history.bolt.
func (h *historyBolt) close() error {
	return h.bolt.Close()
}

// backup writes history.bolt to tw as one tar member, under a read
// transaction that also reads its folded position, which it returns.
func (h *historyBolt) backup(tw *tar.Writer) (historyPos, error) {
	var folded historyPos

	err := h.bolt.View(func(tx *bolt.Tx) error {
		folded = historyFoldedPos(tx.Bucket(bucketHistoryMeta))

		if err := tw.WriteHeader(backupTarHeader(historyBoltFile, tx.Size())); err != nil {
			return err
		}

		_, err := tx.WriteTo(tw)

		return err
	})

	return folded, err
}

// copyTo writes history.bolt to w, under a read transaction that also reads
// its folded position, which it returns.
func (h *historyBolt) copyTo(w io.Writer) (historyPos, error) {
	var folded historyPos

	err := h.bolt.View(func(tx *bolt.Tx) error {
		folded = historyFoldedPos(tx.Bucket(bucketHistoryMeta))

		_, err := tx.WriteTo(w)

		return err
	})

	return folded, err
}

// foldedPos returns the folded position history.bolt holds.
func (h *historyBolt) foldedPos() (historyPos, error) {
	var folded historyPos

	err := h.bolt.View(func(tx *bolt.Tx) error {
		folded = historyFoldedPos(tx.Bucket(bucketHistoryMeta))

		return nil
	})

	return folded, err
}

// historyRecent is an archived job retrieveCompleteJobsRecent returns, with
// its endTimeToKey key, which orders them.
type historyRecent struct {
	order []byte
	job   *Job
}

// retrieveCompleteJobsRecent returns the archived jobs that are not live and
// ended at or after cutoff, in ascending end time order (then key order), as
// the bbolt store's endTimeToKey walk gives them.
func (s *logStore) retrieveCompleteJobsRecent(cutoff time.Time) ([]*Job, error) {
	var recent []historyRecent

	err := s.viewHistory("", func(r *historyRead) error {
		var err error

		if recent, err = r.foldedRecent(cutoff); err != nil {
			return err
		}

		more, err := r.overlayRecent(cutoff)
		if err != nil {
			return err
		}

		recent = append(recent, more...)
		more, err = r.segRecent(cutoff)
		recent = append(recent, more...)

		return err
	})

	slices.SortFunc(recent, func(a, b historyRecent) int { return bytes.Compare(a.order, b.order) })

	jobs := make([]*Job, len(recent))
	for i := range recent {
		jobs[i] = recent[i].job
	}

	return jobs, err
}

// historyRead is one history query's view: a copy of the overlay (of its
// entries' pointers, as entries are replaced, never changed), of the
// overlay's rglookups of repGroup, and of the keys whose rglookups in
// history.bolt a modify dropped (unlooked), taken before segs, the store's
// index of its history segments, and tx, its history.bolt read transaction.
// A fold commits into the open segment, which segs holds, before the overlay
// drops what it folded, and a seal publishes its segment in place of the open
// one, so a completion is in the copy, segs or both.
type historyRead struct {
	s        *logStore
	segs     *histIndex
	overlay  map[logKey]*logHistory
	repGroup string
	lookups  map[logKey]uint64
	unlooked map[logKey]uint64
	tx       *bolt.Tx

	// records holds the records of overlay entries the read has read, by Ref,
	// and unread the index of each of the others by its frame's Ref (see
	// overlayRecord).
	records map[wal.Ref][]byte
	unread  map[wal.Ref]map[uint32]bool
}

// view calls fn with r in a history.bolt read transaction.
func (r *historyRead) view(fn func(r *historyRead) error) error {
	return r.s.history.bolt.View(func(tx *bolt.Tx) error {
		r.tx = tx

		return fn(r)
	})
}

// repGroupKeys returns, in key order as bbolt's repgroupToKey walk gives
// them, the keys looked up under r's rep group, skipping those history.bolt
// and r's segments hold of a key a modify not yet folded dropped, and those
// history.bolt holds of a key a modify a segment holds dropped.
func (r *historyRead) repGroupKeys() ([]logKey, error) {
	keys := make(map[logKey]struct{}, len(r.lookups))
	for k := range r.lookups {
		keys[k] = struct{}{}
	}

	prefix := []byte(r.repGroup + dbDelimiter)
	cursor := r.tx.Bucket(bucketRTK).Cursor()

	for k, _ := cursor.Seek(prefix); bytes.HasPrefix(k, prefix); k, _ = cursor.Next() {
		key, err := parseLogKey(string(k[len(prefix):]))
		if err != nil {
			return nil, err
		}

		if !r.boltDropped(key) {
			keys[key] = struct{}{}
		}
	}

	err := r.segs.lookedUp(r.repGroup, func(k logKey) {
		if _, dropped := r.unlooked[k]; !dropped {
			keys[k] = struct{}{}
		}
	})
	if err != nil {
		return nil, err
	}

	return slices.SortedFunc(maps.Keys(keys), func(a, b logKey) int { return bytes.Compare(a[:], b[:]) }), nil
}

// boltDropped reports whether a modify dropped k's rglookups and reverse dep
// group postings that history.bolt holds: one not yet folded (unlooked), or
// one in r's segments, which are newer than history.bolt.
func (r *historyRead) boltDropped(k logKey) bool {
	_, dropped := r.unlooked[k]

	return dropped || r.segs.droppedAny(k)
}

// folded returns k's complete record in history.bolt, or nil.
func (r *historyRead) folded(k logKey) []byte {
	return r.tx.Bucket(bucketJobsComplete).Get([]byte(k.String()))
}

// job returns k's history entry's job, from the overlay, else r's segments,
// else history.bolt (see segRef), or nil if it has none, counting each it
// decodes in s.archivedDecodes.
func (r *historyRead) job(k logKey) (*Job, error) {
	if h, ok := r.overlay[k]; ok {
		r.s.archivedDecodes.Add(1)

		return r.overlayJob(h)
	}

	if ref, ok := r.segRef(k); ok {
		return r.segJob(ref)
	}

	encoded := r.folded(k)
	if len(encoded) == 0 {
		return nil, nil //nolint:nilnil // no history entry is not an error
	}

	r.s.archivedDecodes.Add(1)

	return decodeStoredJob(encoded, r.s.ch)
}

// archivedJobs returns archivedJob of each of keys that is not nil, in keys'
// order, reading the entries in r's segments first, each block once.
func (r *historyRead) archivedJobs(keys []logKey) ([]*Job, error) {
	segJobs := make(map[logKey]*Job)
	if err := r.segJobs(r.segRefs(keys, true), segJobs); err != nil {
		return nil, err
	}

	var jobs []*Job

	for _, k := range keys {
		job, ok := segJobs[k]
		if !ok {
			var err error
			if job, err = r.archivedJob(k); err != nil {
				return nil, err
			}
		}

		if job != nil {
			jobs = append(jobs, job)
		}
	}

	return jobs, nil
}

// archivedJob is job, but nil for a key that is live (being re-run), as the
// bbolt store's decodeArchivedJob.
func (r *historyRead) archivedJob(k logKey) (*Job, error) {
	if r.s.liveKey(k) {
		return nil, nil //nolint:nilnil // a live key is skipped, not an error
	}

	return r.job(k)
}

// selectOldest offers each archived job of r's rep group that is not live to
// query's selectors, counting them in counted, and returns the oldest-started
// each can use, oldest-started first. It reads the facets of those in r's
// segments from their segments' facets, not their records (see
// store_facets.go), so it reads no record of them.
func (r *historyRead) selectOldest(query completeJobsQuery, counted map[string]int) ([]archivedJobCandidate, error) {
	keys, err := r.repGroupKeys()
	if err != nil {
		return nil, err
	}

	scan := &archivedScan{
		query:     query,
		counted:   counted,
		selectors: make(map[string]*oldestArchivedJobs),
		decoder:   codec.NewDecoderBytes(nil, r.s.ch),
	}

	facets := newHistFacetReader(r.segs)

	for _, k := range keys {
		if err = r.offerArchived(scan, k, facets); err != nil {
			return nil, err
		}
	}

	return mergeOldestArchivedJobs(scan.selectors), nil
}

// decodeSelected decodes the selected candidates into page.jobs, counting how
// many fell in each group. Each was selected in this read, so has an entry.
func (r *historyRead) decodeSelected(selected []archivedJobCandidate, page *completeJobsPage) error {
	keys := make([]logKey, len(selected))

	for i := range selected {
		k, err := parseLogKey(string(selected[i].key))
		if err != nil {
			return err
		}

		keys[i] = k
	}

	jobs, err := r.jobs(keys)
	if err != nil {
		return err
	}

	page.jobs = make([]*Job, 0, len(selected))

	for i, k := range keys {
		page.jobs = append(page.jobs, jobs[k])
		page.fetched[selected[i].group]++
	}

	return nil
}

// offerArchived offers k's history entry to scan, unless k is live or has no
// entry, reading the facets of an entry in r's segments with facets.
func (r *historyRead) offerArchived(scan *archivedScan, k logKey, facets *histFacetReader) error {
	if r.s.liveKey(k) {
		return nil
	}

	key := []byte(k.String())

	if ref, ok := r.segRef(k); ok {
		return offerSegmentEntry(scan, key, ref, facets)
	}

	if _, ok := r.overlay[k]; !ok {
		if encoded := r.folded(k); len(encoded) > 0 {
			return scan.consider(key, encoded)
		}

		return nil
	}

	job, err := r.job(k)
	if err != nil {
		return err
	}

	scan.facets = facetsOf(job)
	scan.offer(key)

	return nil
}

// offerSegmentEntry offers scan the history entry ref names, of key, reading
// its facets with facets.
func offerSegmentEntry(scan *archivedScan, key []byte, ref histRef, facets *histFacetReader) error {
	f, err := facets.facets(ref)
	if err != nil {
		return err
	}

	scan.facets = f
	scan.offer(key)

	return nil
}

// addStatus adds k's history entry to summary, unless k is live or has no
// entry. With includeDetails, seg is the usage of k's entry if r found it in
// its segments, nil if r has no segments; without, such an entry is counted
// unread.
func (r *historyRead) addStatus(summary *RepGroupStatus, k logKey, includeDetails bool,
	decoder *codec.Decoder, seg *segUsage,
) error {
	if r.s.liveKey(k) {
		return nil
	}

	if _, ok := r.overlay[k]; ok {
		return r.addOverlayStatus(summary, k, includeDetails)
	}

	if r.addSegStatus(summary, k, includeDetails, seg) {
		return nil
	}

	encoded := r.folded(k)

	switch {
	case len(encoded) == 0:
		return nil
	case !includeDetails:
		summary.AddState(JobStateComplete, 1)

		return nil
	}

	return addFoldedUsage(summary, encoded, decoder)
}

// addFoldedUsage adds the usage of a folded complete record to summary,
// decoding its usage fields alone.
func addFoldedUsage(summary *RepGroupStatus, encoded []byte, decoder *codec.Decoder) error {
	var usage completeJobUsage

	decoder.ResetBytes(encoded)

	if err := decoder.Decode(&usage); err != nil {
		return err
	}

	summary.addCompleteUsage(&usage)

	return nil
}

// addSegStatus is addStatus for k's entry in r's segments, if r finds it there,
// reporting whether it did.
func (r *historyRead) addSegStatus(summary *RepGroupStatus, k logKey, includeDetails bool, seg *segUsage) bool {
	if !includeDetails {
		_, ok := r.segRef(k)
		if ok {
			summary.AddState(JobStateComplete, 1)
		}

		return ok
	}

	ok := seg != nil && seg.ok
	if ok {
		summary.addCompleteUsage(&seg.usage)
	}

	return ok
}

// addOverlayStatus is addStatus for k's overlay entry.
func (r *historyRead) addOverlayStatus(summary *RepGroupStatus, k logKey, includeDetails bool) error {
	if !includeDetails {
		summary.AddState(JobStateComplete, 1)

		return nil
	}

	job, err := r.job(k)
	if err != nil {
		return err
	}

	summary.AddCompleteJob(job)

	return nil
}

// foldedRecent returns the folded archived jobs that ended at or after cutoff,
// skipping those live and those r's overlay copy or segments have an entry of,
// which overlayRecent and segRecent give instead.
func (r *historyRead) foldedRecent(cutoff time.Time) ([]historyRecent, error) {
	var recent []historyRecent

	cursor := r.tx.Bucket(bucketEndTimeToKey).Cursor()

	for ik, _ := cursor.Seek(endTimeSeekKey(cutoff)); ik != nil; ik, _ = cursor.Next() {
		k, err := parseLogKey(string(lookupEntryJobKey(ik)))
		if err != nil {
			return nil, err
		}

		if r.newerThanFolded(k) {
			continue
		}

		job, err := r.archivedJob(k)
		if err != nil {
			return nil, err
		}

		if job != nil {
			recent = append(recent, historyRecent{order: slices.Clone(ik), job: job})
		}
	}

	return recent, nil
}

// newerThanFolded reports whether r's overlay copy or segments have a newer
// history entry of k than history.bolt's.
func (r *historyRead) newerThanFolded(k logKey) bool {
	if _, newer := r.overlay[k]; newer {
		return true
	}

	_, newer := r.segRef(k)

	return newer
}

// overlayRecent returns the overlay's archived jobs that ended at or after
// cutoff and are not live.
func (r *historyRead) overlayRecent(cutoff time.Time) ([]historyRecent, error) {
	var recent []historyRecent

	seek := endTimeSeekKey(cutoff)

	for k, h := range r.overlay {
		end := endTimeToBytes(h.endTime.UnixNano())
		if bytes.Compare(end, seek) < 0 {
			continue
		}

		job, err := r.archivedJob(k)
		if err != nil {
			return nil, err
		}

		if job != nil {
			recent = append(recent, historyRecent{order: endTimeIndexKey(end, []byte(k.String())), job: job})
		}
	}

	return recent, nil
}

// archivedBytes returns how many bytes spendArchivedBytesByRepGroup charges for
// k's entry in r's overlay copy (see archivedFlatPrice) or history.bolt.
func (r *historyRead) archivedBytes(k logKey) (int, error) {
	h, ok := r.overlay[k]
	if !ok {
		return len(r.folded(k)), nil
	}

	spec, err := r.overlayRecord(h.spec)
	if err != nil {
		return 0, err
	}

	complete, err := r.overlayRecord(h.complete)
	header := logRecordHeader + logKeyLen

	return archivedFlatPrice(len(spec)-header, len(complete)-header), err
}

// overlayJob returns the job made of overlay entry h's spec and complete
// records.
func (r *historyRead) overlayJob(h *logHistory) (*Job, error) {
	spec, err := r.overlayRecord(h.spec)
	if err != nil {
		return nil, err
	}

	complete, err := r.overlayRecord(h.complete)
	if err != nil {
		return nil, err
	}

	specBody, err := keyedBody(spec, h.spec, logRecSpec)
	if err != nil {
		return nil, err
	}

	completeBody, err := keyedBody(complete, h.complete, logRecComplete)
	if err != nil {
		return nil, err
	}

	return r.s.jobOf(specBody, completeBody)
}

// overlayRecord returns the record at ref, the spec or complete record of one
// of r's overlay entries. The first time it needs one of a frame's records, it
// reads the frame once for all the overlay entries' records it holds, since a
// block's records can only be read by decompressing the whole block: reading
// each through its Ref would cost a block per record, quadratic in the jobs
// one add stored in one block when a query reads many of them. It keeps a copy
// of every overlay entry's record in each frame it reads, whether or not the
// query asks for it, for as long as r lives, so a query's memory grows with
// the overlay records sharing frames with those it reads, at most the whole
// overlay.
func (r *historyRead) overlayRecord(ref wal.Ref) ([]byte, error) {
	if rec, ok := r.records[ref]; ok {
		return rec, nil
	}

	if r.records == nil {
		r.indexOverlay()
	}

	frame := wal.Ref{File: ref.File, Off: ref.Off}
	idxs := r.unread[frame]
	delete(r.unread, frame)

	err := r.s.readFrameRecords(frame, idxs, func(got wal.Ref, rec []byte) error {
		r.records[got] = slices.Clone(rec)

		return nil
	})
	if err != nil {
		return nil, err
	}

	rec, ok := r.records[ref]
	if !ok {
		return nil, fmt.Errorf("%w: %+v", wal.ErrBadRef, ref)
	}

	return rec, nil
}

// indexOverlay notes, as unread, the index of the spec and complete records of
// each of r's overlay entries by its frame's Ref.
func (r *historyRead) indexOverlay() {
	r.records = make(map[wal.Ref][]byte)
	r.unread, _ = frameIdxs(func(yield func(wal.Ref) bool) {
		for _, h := range r.overlay {
			if !yield(h.spec) || !yield(h.complete) {
				return
			}
		}
	})
}

// completedElsewhere is the bbolt store's checkIfCompleteUnderRepGroupTx for
// k, whose history entry no overlay rglookup links to repGroup: nil if
// history.bolt's repgroupToKey links it (and no modify not yet folded dropped
// that), or its entry's rep group is repGroup; else that rep group and the
// entry's EndTime.
func (r *historyRead) completedElsewhere(k logKey, repGroup string) (*completedElsewhere, error) {
	if under, err := r.completedUnder(k, repGroup); under || err != nil {
		return nil, err
	}

	job, err := r.job(k)
	if err != nil || job == nil || job.RepGroup == repGroup {
		return nil, err
	}

	return &completedElsewhere{repGroup: job.RepGroup, endTime: job.EndTime}, nil
}

// completedUnder reports whether history.bolt's repgroupToKey or an
// rglookup in r's segments links k to repGroup, unless a modify not yet folded
// dropped that (or, of history.bolt's, one a segment holds), or k's overlay
// entry is of repGroup.
func (r *historyRead) completedUnder(k logKey, repGroup string) (bool, error) {
	if !r.boltDropped(k) && r.tx.Bucket(bucketRTK).Get([]byte(repGroup+dbDelimiter+k.String())) != nil {
		return true, nil
	}

	if h, ok := r.overlay[k]; ok && h.repGroup == repGroup {
		return true, nil
	}

	if _, dropped := r.unlooked[k]; dropped {
		return false, nil
	}

	return r.segs.lookedUpUnder(k, repGroup)
}

// addRepGroupStatus adds to summary each archived job of r's rep group that is
// not live (see addStatus), in key order, reading the run states of those in
// r's segments first if includeDetails.
func (r *historyRead) addRepGroupStatus(summary *RepGroupStatus, includeDetails bool,
	decoder *codec.Decoder,
) error {
	keys, err := r.repGroupKeys()
	if err != nil {
		return err
	}

	var usages []segUsage

	if includeDetails {
		if usages, err = r.segUsages(keys); err != nil {
			return err
		}
	}

	for i, k := range keys {
		var seg *segUsage
		if usages != nil {
			seg = &usages[i]
		}

		if err = r.addStatus(summary, k, includeDetails, decoder, seg); err != nil {
			return err
		}
	}

	return nil
}

// spend charges budget for k's entry in r's overlay copy or history.bolt (see
// archivedBytes).
func (r *historyRead) spend(k logKey, budget *archivedBytesBudget) error {
	n, err := r.archivedBytes(k)
	if err != nil {
		return err
	}

	return budget.spendLen(n)
}

// historyJobs returns the history entry's job of each of keys that has one, by
// key, in one read, so that the overlay entries' frames and segment blocks are
// each read once (see historyRead.jobs).
func (s *logStore) historyJobs(keys []logKey) (map[logKey]*Job, error) {
	var jobs map[logKey]*Job

	err := s.viewHistoryKeys(keys, func(r *historyRead) error {
		var err error

		jobs, err = r.jobs(keys)

		return err
	})

	return jobs, err
}

// segSamplesNotInBolt returns how many of segs' samples history.bolt does not
// hold in tx.
func segSamplesNotInBolt(tx *bolt.Tx, segs *histIndex) int {
	n := 0

	for reqGroup, samples := range segs.samples {
		for kind := range histSampleKinds {
			n += valuesNotInBolt(tx, kind, reqGroup, samples[kind])
		}
	}

	return n
}

// valuesNotInBolt returns how many of values history.bolt does not hold, in
// tx, as samples of kind of reqGroup.
func valuesNotInBolt(tx *bolt.Tx, kind histSampleKind, reqGroup string, values []int) int {
	n := 0

	for _, v := range values {
		if !boltHasSample(tx, kind, reqGroup, v) {
			n++
		}
	}

	return n
}

// boltHasSample reports whether history.bolt holds, in tx, value as a sample
// of kind of reqGroup, keyed as reqStatCache.putStat keys it.
func boltHasSample(tx *bolt.Tx, kind histSampleKind, reqGroup string, value int) bool {
	return tx.Bucket(histSampleBuckets[kind]).Get(reqStatKey(reqGroup, value)) != nil
}

// foldedReverseDeps calls fn with the key of each reverse dep group posting
// under depGroup that the segments' index, sealed or open, or history.bolt's
// reverseDepgroupToKey holds and no modify a segment holds has dropped since
// (see histIndex.reverseDeps). A posting whose key is not a job's is skipped,
// as the bbolt store finds no job of it.
func (s *logStore) foldedReverseDeps(depGroup string, fn func(k logKey)) error {
	segs := s.segs()
	prefix := []byte(depGroup + dbDelimiter)

	err := s.history.bolt.View(func(tx *bolt.Tx) error {
		cursor := tx.Bucket(bucketRDTK).Cursor()

		for posting, _ := cursor.Seek(prefix); bytes.HasPrefix(posting, prefix); posting, _ = cursor.Next() {
			if k, err := parseLogKey(string(posting[len(prefix):])); err == nil && !segs.droppedAny(k) {
				fn(k)
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	return segs.reverseDeps(depGroup, fn)
}

// historyJob returns the keyed job's history entry's job and true, or false if
// it has none.
func (s *logStore) historyJob(k logKey) (*Job, bool, error) {
	jobs, err := s.historyJobs([]logKey{k})
	job := jobs[k]

	return job, job != nil, err
}

// retrieveCompleteJobsByKeys returns the history entry's job of each of keys
// that has one, live or not, in keys' order. A key that is not a job's key, or
// whose entry cannot be decoded, is skipped, as the bbolt store skips it.
func (s *logStore) retrieveCompleteJobsByKeys(keys []string) ([]*Job, error) {
	parsed := make([]logKey, 0, len(keys))

	for _, key := range keys {
		if k, err := parseLogKey(key); err == nil {
			parsed = append(parsed, k)
		}
	}

	var jobs []*Job

	err := s.viewHistoryKeys(parsed, func(r *historyRead) error {
		for _, k := range parsed {
			if job, errj := r.job(k); errj == nil && job != nil {
				jobs = append(jobs, job)
			}
		}

		return nil
	})

	return jobs, err
}

// viewHistoryKeys calls fn with a historyRead of the overlay entries, and
// unlooked keys, of keys alone.
func (s *logStore) viewHistoryKeys(keys []logKey, fn func(r *historyRead) error) error {
	r := &historyRead{s: s, overlay: make(map[logKey]*logHistory), unlooked: make(map[logKey]uint64)}

	s.mu.RLock()

	for _, k := range keys {
		if h := s.state.overlay[k]; h != nil {
			r.overlay[k] = h
		}

		if seq, ok := s.state.unlooked[k]; ok {
			r.unlooked[k] = seq
		}
	}

	gen := s.holdRefs()
	s.mu.RUnlock()

	defer s.releaseRefs(gen)

	callHook(&logViewHistoryHook)

	r.segs = s.segs()

	return r.view(fn)
}

// retrieveCompleteJobsByRepGroup returns the history entry's job of each key
// looked up under repgroup that is not live, in key order.
func (s *logStore) retrieveCompleteJobsByRepGroup(repgroup string) ([]*Job, error) {
	var jobs []*Job

	err := s.viewHistory(repgroup, func(r *historyRead) error {
		keys, err := r.repGroupKeys()
		if err != nil {
			return err
		}

		jobs, err = r.archivedJobs(keys)

		return err
	})

	return jobs, err
}

// retrieveOldestCompleteJobsByRepGroup is retrieveCompleteJobsByRepGroup with
// query's limits pushed down, as the bbolt store's: it counts every archived
// job query keeps and decodes only the oldest-started it can use. Folded
// records are read for their facets alone.
func (s *logStore) retrieveOldestCompleteJobsByRepGroup(repgroup string,
	query completeJobsQuery,
) (*completeJobsPage, error) {
	page := &completeJobsPage{fetched: make(map[string]int), counted: make(map[string]int)}

	err := s.viewHistory(repgroup, func(r *historyRead) error {
		selected, err := r.selectOldest(query, page.counted)
		if err != nil {
			return err
		}

		return r.decodeSelected(selected, page)
	})

	return page, err
}

// retrieveCompleteJobStatusByRepGroup returns a status summary of the archived
// jobs of repgroup that are not live: their count, or, with includeDetails,
// their usage too, read from folded records' usage fields alone.
func (s *logStore) retrieveCompleteJobStatusByRepGroup(repgroup string,
	includeDetails bool,
) (*RepGroupStatus, error) {
	summary := NewRepGroupStatus()

	decoder := codec.NewDecoderBytes(nil, s.ch)

	err := s.viewHistory(repgroup, func(r *historyRead) error {
		return r.addRepGroupStatus(summary, includeDetails, decoder)
	})

	return summary, err
}

// spendArchivedBytesByRepGroup charges budget for every key looked up under
// repgroup, live or not, as the bbolt store's does: a folded record's encoded
// length, an overlay or segment entry's archivedFlatPrice, and nothing, though
// it is still counted, for a key with no history entry. It decodes nothing.
// It charges the others in key order, as the bbolt store does, then the
// segment entries in the order they are in the segments, reading each block
// once, so when the budget trips, how many it has priced can differ from the
// bbolt store's, as the prices do.
func (s *logStore) spendArchivedBytesByRepGroup(repgroup string, budget *archivedBytesBudget) error {
	return s.viewHistory(repgroup, func(r *historyRead) error {
		keys, err := r.repGroupKeys()
		if err != nil {
			return err
		}

		var refs []histRef

		for _, k := range keys {
			if ref, ok := r.segRef(k); ok {
				refs = append(refs, ref)
			} else if err = r.spend(k, budget); err != nil {
				return err
			}
		}

		return r.spendSegments(refs, budget)
	})
}

// viewHistory calls fn with a historyRead of the whole overlay, whose lookups
// are repGroup's.
func (s *logStore) viewHistory(repGroup string, fn func(r *historyRead) error) error {
	r := &historyRead{s: s, repGroup: repGroup}

	s.mu.RLock()
	r.overlay = maps.Clone(s.state.overlay)

	r.lookups = maps.Clone(s.state.repGroupKeys[repGroup])
	r.unlooked = maps.Clone(s.state.unlooked)
	gen := s.holdRefs()
	s.mu.RUnlock()

	defer s.releaseRefs(gen)

	callHook(&logViewHistoryHook)

	r.segs = s.segs()

	return r.view(fn)
}

// openBoltWithHeadroom opens the bbolt file at path with opts, mapped with
// managerInitialMmapSize's headroom for the file's size, or with bbolt's
// default mapping if the process may not map that much (see openHistoryBolt
// and openManagerBolt).
func openBoltWithHeadroom(path string, opts bolt.Options) (*bolt.DB, error) {
	var fileSize int64
	if info, err := os.Stat(path); err == nil { //nolint:gosec // G703: path is one of the manager's own db files
		fileSize = info.Size()
	}

	opts.InitialMmapSize = managerInitialMmapSize(fileSize)

	bdb, err := bolt.Open(path, dbFilePermission, &opts)
	if err == nil || opts.InitialMmapSize == 0 || !errors.Is(err, syscall.ENOMEM) {
		return bdb, err
	}

	opts.InitialMmapSize = 0

	return bolt.Open(path, dbFilePermission, &opts)
}

// inFoldBatches calls fn with each index below n, foldApplyBatch at a time
// under the store's lock.
func (s *logStore) inFoldBatches(n int, fn func(i int)) {
	for start := 0; start < n; start += foldApplyBatch {
		s.mu.Lock()

		for i := start; i < min(start+foldApplyBatch, n); i++ {
			fn(i)
		}

		s.mu.Unlock()
		callHook(&logFoldBatchHook)
	}
}

// sampleCount returns how many distinct learned-requirement samples history
// holds: history.bolt's, those of the sealed segments it does not hold, and
// those of the open segment neither holds.
func (s *logStore) sampleCount() (int, error) {
	segs := s.segs()
	open := s.openSampled()
	n := 0

	err := s.history.bolt.View(func(tx *bolt.Tx) error {
		for _, bucket := range histSampleBuckets {
			n += tx.Bucket(bucket).Stats().KeyN
		}

		n += segSamplesNotInBolt(tx, segs)

		for reqGroup, samples := range open {
			for kind := range histSampleKinds {
				n += valuesNotInBolt(tx, kind, reqGroup, slices.DeleteFunc(slices.Clone(samples[kind]), func(v int) bool {
					_, sealed := slices.BinarySearch(segs.sampleValues(reqGroup, kind), v)

					return sealed
				}))
			}
		}

		return nil
	})

	return n, err
}

// boltSampleValues returns, in key order, the values of reqGroup's samples in
// history.bolt's sample bucket.
func (s *logStore) boltSampleValues(bucket []byte, reqGroup string) ([]int, error) {
	var values []int

	prefix := []byte(reqGroup + dbDelimiter)

	err := s.history.bolt.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bucket).Cursor()

		for k, v := c.Seek(prefix); bytes.HasPrefix(k, prefix); k, v = c.Next() {
			val, err := strconv.Atoi(string(v))
			if err != nil {
				return err
			}

			values = append(values, val)
		}

		return nil
	})

	return values, err
}

// newSampleReqGroups returns, once each, the req group of each of samples that
// history.bolt does not hold.
func (s *logStore) newSampleReqGroups(samples []histSample) ([]string, error) {
	if len(samples) == 0 {
		return nil, nil
	}

	var reqGroups []string

	err := s.history.bolt.View(func(tx *bolt.Tx) error {
		for _, sample := range samples {
			if !boltHasSample(tx, sample.kind, sample.reqGroup, sample.value) {
				reqGroups = append(reqGroups, sample.reqGroup)
			}
		}

		return nil
	})

	slices.Sort(reqGroups)

	return slices.Compact(reqGroups), err
}

// retrieveLastCompletionTimeByRepGroup returns, as UTC instants to the second,
// the latest EndTime of a completion under each of repGroups that has one,
// live or not.
func (s *logStore) retrieveLastCompletionTimeByRepGroup(repGroups []string) (map[string]time.Time, error) {
	latest := s.overlayLastCompletions(repGroups)

	segs := s.segs()

	for _, rg := range repGroups {
		if end, ok := segs.groupEnd(rg); ok {
			noteLatest(latest, rg, end)
		}
	}

	err := s.history.bolt.View(func(tx *bolt.Tx) error {
		ends := tx.Bucket(bucketRGEndTime)

		for _, rg := range repGroups {
			if v := ends.Get([]byte(rg)); len(v) == rgEndTimeBytes {
				noteLatest(latest, rg, int64(binary.BigEndian.Uint64(v))) //nolint:gosec // a unix time
			}
		}

		return nil
	})

	times := make(map[string]time.Time, len(latest))
	for rg, end := range latest {
		times[rg] = time.Unix(end, 0).UTC()
	}

	return times, err
}

// overlayLastCompletions returns overlayEnds of each of repGroups that has
// one.
func (s *logStore) overlayLastCompletions(repGroups []string) map[string]int64 {
	latest := make(map[string]int64, len(repGroups))

	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, rg := range repGroups {
		if end, ok := s.state.overlayEnds[rg]; ok {
			latest[rg] = end
		}
	}

	return latest
}

// repGroupHasHistory says whether any job has completed under repGroup.
func (s *logStore) repGroupHasHistory(repGroup string) bool {
	s.mu.RLock()
	_, inOverlay := s.state.overlayEnds[repGroup]
	s.mu.RUnlock()

	if _, inSegments := s.segs().groupEnd(repGroup); inOverlay || inSegments {
		return true
	}

	has := false

	err := s.history.bolt.View(func(tx *bolt.Tx) error {
		has = len(tx.Bucket(bucketRGEndTime).Get([]byte(repGroup))) == rgEndTimeBytes

		return nil
	})

	return err == nil && has
}

// retrieveRepGroups returns, sorted, the rep group of every rglookup record:
// every rep group a job has ever been added under.
func (s *logStore) retrieveRepGroups() ([]string, error) {
	s.mu.RLock()
	rgs := slices.Collect(maps.Keys(s.state.lookedUpRGs))
	s.mu.RUnlock()

	segs := s.segs()
	rgs = slices.AppendSeq(rgs, maps.Keys(segs.repGroups))

	if segs.open != nil {
		rgs = append(rgs, segs.open.repGroups()...)
	}

	err := s.history.bolt.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketRGs).ForEach(func(k, _ []byte) error {
			rgs = append(rgs, string(k))

			return nil
		})
	})

	slices.Sort(rgs)

	return slices.Compact(rgs), err
}
