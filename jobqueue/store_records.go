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

// This file holds the log store's record types and their encoding (spec
// "Records"). Every record is [u8 type][u64 seq] then its body; keys are the
// 16 binary bytes of a job's 32-hex-digit key.

import (
	"cmp"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/VertebrateResequencing/wr/jobqueue/wal"
)

const (
	// logRecordHeader is the length of every record's type and seq.
	logRecordHeader = 1 + 8

	// logKeyLen is the length of a key in a record, and logKeyHexLen that of
	// a job's key.
	logKeyLen    = 16
	logKeyHexLen = 2 * logKeyLen

	// stdOut and stdErr are a std record's stream byte.
	stdOut uint8 = 0
	stdErr uint8 = 1

	// limitRemovedFlag is a limit record's removed byte for a removed group.
	limitRemovedFlag uint8 = 1
)

// errLogRecordMalformed is the error of parsing a record that is not one the
// log store writes.
var errLogRecordMalformed = errors.New("malformed log store record")

// logRecordType is the first byte of every log store record.
type logRecordType uint8

const (
	logRecSpec     logRecordType = 1  // key, flat spec
	logRecState    logRecordType = 2  // key, flat run state
	logRecDelete   logRecordType = 3  // key
	logRecModify   logRecordType = 4  // old key, new key
	logRecStd      logRecordType = 5  // key, u8 stream, bytes
	logRecEnv      logRecordType = 6  // env key, blob
	logRecLimit    logRecordType = 7  // group, u8 removed, i64 limit
	logRecRGLookup logRecordType = 8  // rep group, key
	logRecComplete logRecordType = 9  // key, flat run state
	logRecDepGroup logRecordType = 10 // dep group name
	logRecExitStat logRecordType = 11 // key, jobExitData's sample fields
	logRecBacklog  logRecordType = 12 // a checkpoint's backlog header (see backlogHeader)

	// logRecRemovedDeps is a removed live job's reverse dep group postings:
	// key, the dep groups its spec depended on.
	logRecRemovedDeps logRecordType = 13
)

// logRecord is a parsed record. Its byte slices and strings alias the record
// it was parsed from.
type logRecord struct {
	typ  logRecordType
	seq  uint64
	key  logKey
	body []byte // what follows the key, or the header if the type has no key

	// set by parseLogRecord for the types that have them.
	stream  uint8    // std
	newKey  logKey   // modify
	name    string   // env key, limit group, rep group, dep group name
	limit   int64    // limit
	removed bool     // limit
	names   []string // removed deps
}

// logRecordParsers parse the body of each type of record the log store reads.
//
//nolint:gochecknoglobals // a constant table
var logRecordParsers = [...]func(r *logRecord, body []byte) error{
	logRecSpec:     (*logRecord).takeKey,
	logRecState:    (*logRecord).takeKey,
	logRecDelete:   (*logRecord).takeKey,
	logRecModify:   (*logRecord).parseModify,
	logRecStd:      (*logRecord).parseStd,
	logRecEnv:      (*logRecord).parseEnv,
	logRecLimit:    (*logRecord).parseLimit,
	logRecRGLookup: (*logRecord).parseRGLookup,
	logRecComplete: (*logRecord).takeKey,
	logRecDepGroup: (*logRecord).parseDepGroup,
	logRecExitStat: (*logRecord).takeKey,
	logRecBacklog:  (*logRecord).keepBody,

	logRecRemovedDeps: (*logRecord).parseRemovedDeps,
}

// logHistKnown is what a spec record's writer knows of whether its key has a
// history entry, which spares the reducer looking it up in the segments when
// the spec makes its key live (see noteLive).
type logHistKnown uint8

const (
	// logHistUnknown is a writer's that does not know, so that the reducer
	// looks.
	logHistUnknown logHistKnown = iota

	// logHistNone is a writer's that knows the key has none.
	logHistNone

	// logHistHas is a writer's that knows the key has one.
	logHistHas
)

// logOp is one record as the reducer applies it: its type, seq and Ref, and
// what of its body the in-memory state keeps.
type logOp struct {
	typ  logRecordType
	seq  uint64
	key  logKey
	ref  wal.Ref
	name string // env key, limit group, rep group, dep group name
	blob []byte // env

	newKey    logKey       // modify: the new key it moves key, the old key, to
	index     logSpecIndex // spec
	hist      logHistKnown // spec: whether its key has a history entry, if its writer knows
	handedOut bool         // state: liveRecordHandedOut of it
	stream    uint8        // std
	hasStd    bool         // std: not empty
	limit     int64        // limit
	removed   bool         // limit
	endTime   time.Time    // complete: the job's EndTime
	start     histTime     // complete: the job's StartTime
	class     *histClass   // complete: the job's class, interned (see internedHistClass)

	// backlog is the header of a record of a checkpoint's fold backlog, which
	// applies as applyBacklog says, not as the reducer applies a record.
	backlog *backlogHeader
}

// logState is the log store's in-memory state (spec "In-memory state of
// logStore"), which the reducer, apply, changes.
type logState struct {
	live          map[logKey]*logLive
	envs          map[string][]byte
	limits        map[string]int64
	depGroupsSeen map[string]struct{}
	maxSeq        uint64

	// reverseDeps is the reverse dep group index, dep group to the keys
	// depending on it, and keyDeps its inverse, key to those dep groups, so
	// a key leaves it in time proportional to its own dep groups.
	reverseDeps map[string]map[logKey]struct{}
	keyDeps     map[logKey][]string

	// history is the history key index of the overlay: every key with an
	// entry in it to its last applied complete record's seq;
	// segments, if not nil, is the store's index of its history segments,
	// sealed and open, whose key indexes the reducer reads too (see
	// hasHistoryEntry and historyOutranks).
	history  map[logKey]uint64
	segments *atomic.Pointer[histIndex]

	// overlay is the history entries not yet folded into segments, and
	// repGroupKeys the rglookup records not yet folded, rep group to keys,
	// each with the seq of its latest such record, with keyRepGroups its
	// inverse, key to rep groups. overlayEnds is the latest EndTime, as a unix
	// time, of the completions that made overlay entries under each rep group,
	// kept, as bbolt's repgroupEndTime kept it, when an entry is replaced,
	// until a fold commits one as late.
	overlay      map[logKey]*logHistory
	repGroupKeys map[string]map[logKey]uint64
	keyRepGroups map[logKey][]string
	overlayEnds  map[string]int64

	// replaced is, by key, the overlay entries a later complete record of
	// their key replaced before they folded, oldest first, kept until they
	// fold, so that the folder pairs each complete record with the spec it
	// applied with (specOf) however late it reads it: by then a re-add or a
	// modify may have given its key a spec of another rep group or ReqGroup.
	replaced map[logKey][]*logHistory

	// lookedUpRGs is the rep groups of rglookup records not yet folded, each
	// with the Ref of its latest applied one: the rep groups ever added that
	// history may not hold yet. A fold drops a rep group once the folded
	// position covers that Ref, so that it is what a replay of the log from
	// the folded position rebuilds. That is the Ref, not the seq, as records
	// can reach the log out of seq order. It is kept when a modify drops the
	// rglookup, as repgroups keeps them.
	lookedUpRGs map[string]wal.Ref

	// unlooked is the keys a modify record not yet folded moved away, each
	// with that record's seq: history still holds the rglookups of the
	// key folded before it, which the modify dropped, so queries skip them
	// until the folder folds the modify and deletes them.
	unlooked map[logKey]uint64

	// unlookedChanges counts the changes made to unlooked, so a reader can
	// tell it did not change between two holds of the store's lock (see
	// logStore.reverseDepKeys).
	unlookedChanges uint64

	// overlayDrops and unlookedDrops count the entries deleted from overlay
	// and unlooked since each was made, and lookupDrops those deleted from
	// each rep group's repGroupKeys, for shrinkDropped.
	overlayDrops, unlookedDrops int
	lookupDrops                 map[string]int

	// folded is history's folded position: a complete, rglookup or modify
	// record before it is one history holds, whether replay or a
	// done func that a fold overtook applies it.
	folded historyPos

	// dropped is the folded position of the last fold that has dropped from
	// the overlay what it folded, at or before folded: no overlay entry is of
	// a complete record before it, so a checkpoint's backlog from it holds
	// every entry's records (see logStore.cut).
	dropped historyPos

	// liveHist is the live keys with a history entry, whose entries history
	// queries skip (see historyRead.skips), and pending what history has
	// folded of them and of the keys with a record it has yet to fold (see
	// histPending), so that a count of a rep group's archived jobs, and a
	// fold's commit, need not search the segments for them. The reducer
	// keeps both once liveHistReady, which recovery sets once it has found
	// them (see findLiveHist).
	liveHist      map[logKey]struct{}
	pending       *histPending
	liveHistReady bool
}

// logReducers apply each type of record that changes the in-memory state; an
// exitstat record changes none.
//
//nolint:gochecknoglobals // a constant table
var logReducers = [...]func(st *logState, op *logOp){
	logRecSpec:     (*logState).applySpec,
	logRecState:    (*logState).applyState,
	logRecDelete:   (*logState).applyDelete,
	logRecModify:   (*logState).applyModify,
	logRecStd:      (*logState).applyStd,
	logRecEnv:      (*logState).applyEnv,
	logRecLimit:    (*logState).applyLimit,
	logRecRGLookup: (*logState).applyRGLookup,
	logRecComplete: (*logState).applyComplete,
	logRecDepGroup: (*logState).applyDepGroup,

	logRecRemovedDeps: (*logState).applyRemovedDeps,
}

// parseExitStat returns the sample fields of an exitstat record from its body
// after the key, as appendExitStatRecord wrote them.
func parseExitStat(body []byte) (jobExitData, error) {
	fr := flatReader{b: body}

	var exit jobExitData

	exit.reqGroup = strings.Clone(fr.str())
	exit.failReason = strings.Clone(fr.str())
	exit.peakRAM = int(fr.varint())
	exit.requiredRAM = int(fr.varint())
	exit.peakDisk = fr.varint()
	exit.secs = int(fr.varint())

	return exit, fr.end()
}

// appendKeyedRecord appends a record of typ with key and body to dst.
func appendKeyedRecord(dst []byte, typ logRecordType, seq uint64, key logKey, body []byte) []byte {
	dst = appendRecordHeader(dst, typ, seq)
	dst = append(dst, key[:]...)

	return append(dst, body...)
}

// appendRecordHeader appends a record's type and seq to dst.
func appendRecordHeader(dst []byte, typ logRecordType, seq uint64) []byte {
	dst = append(dst, byte(typ))

	return binary.LittleEndian.AppendUint64(dst, seq)
}

// logKey is a job key as records hold it.
type logKey [logKeyLen]byte

// parseLogKey returns key, a job's 32-hex-digit key, as a logKey. A job's key
// is always lower-case, and keys are matched byte for byte, so a key with an
// upper-case digit is no job's key, and is rejected rather than taken as the
// lower-case key it decodes to.
func parseLogKey(key string) (logKey, error) {
	var k logKey

	if len(key) != logKeyHexLen {
		return k, fmt.Errorf("%w: key %q is not %d hex digits", errLogRecordMalformed, key, logKeyHexLen)
	}

	if strings.ContainsAny(key, "ABCDEF") {
		return k, fmt.Errorf("%w: key %q is not lower-case hex", errLogRecordMalformed, key)
	}

	if _, err := hex.Decode(k[:], []byte(key)); err != nil {
		return k, fmt.Errorf("%w: key %q: %w", errLogRecordMalformed, key, err)
	}

	return k, nil
}

// String returns k as a job's key.
func (k logKey) String() string {
	return hex.EncodeToString(k[:])
}

// appendStdRecord appends a std record of key's stream to dst; an empty std
// clears the stream.
func appendStdRecord(dst []byte, seq uint64, key logKey, stream uint8, std []byte) []byte {
	dst = appendRecordHeader(dst, logRecStd, seq)
	dst = append(dst, key[:]...)
	dst = append(dst, stream)

	return append(dst, std...)
}

// appendModifyRecord appends a modify record of old to newKey to dst.
func appendModifyRecord(dst []byte, seq uint64, old, newKey logKey) []byte {
	return appendKeyedRecord(dst, logRecModify, seq, old, newKey[:])
}

// appendRGLookupRecord appends an rglookup record of key under repGroup to dst.
func appendRGLookupRecord(dst []byte, seq uint64, repGroup string, key logKey) []byte {
	dst = appendRecordHeader(dst, logRecRGLookup, seq)
	dst = appendFlatStrings(dst, repGroup)

	return append(dst, key[:]...)
}

// appendExitStatRecord appends key's exitstat record, holding exit's sample
// fields, to dst.
func appendExitStatRecord(dst []byte, seq uint64, key logKey, exit *jobExitData) []byte {
	dst = appendRecordHeader(dst, logRecExitStat, seq)
	dst = append(dst, key[:]...)
	dst = appendFlatStrings(dst, exit.reqGroup, exit.failReason)

	for _, v := range [...]int64{int64(exit.peakRAM), int64(exit.requiredRAM), exit.peakDisk, int64(exit.secs)} {
		dst = binary.AppendVarint(dst, v)
	}

	return dst
}

// appendRemovedDepsRecord appends key's removed deps record, of the dep groups
// depDeps of its removed spec, to dst.
func appendRemovedDepsRecord(dst []byte, seq uint64, key logKey, depDeps []string) []byte {
	dst = appendRecordHeader(dst, logRecRemovedDeps, seq)
	dst = append(dst, key[:]...)

	return appendFlatStringSlice(dst, depDeps)
}

// parseModify sets r's key to a modify record's old key and its newKey to its
// new key.
func (r *logRecord) parseModify(body []byte) error {
	if err := r.takeKey(body); err != nil {
		return err
	}

	if len(r.body) != logKeyLen {
		return fmt.Errorf("%w: modify record without a new key", errLogRecordMalformed)
	}

	r.newKey = logKey(r.body)

	return nil
}

// takeKey sets r's key from the start of body and its body to the rest.
func (r *logRecord) takeKey(body []byte) error {
	if len(body) < logKeyLen {
		return fmt.Errorf("%w: type %d without a key", errLogRecordMalformed, r.typ)
	}

	r.key = logKey(body[:logKeyLen])
	r.body = body[logKeyLen:]

	return nil
}

func (r *logRecord) parseRGLookup(body []byte) error {
	fr := flatReader{b: body}
	r.name = fr.str()

	key := fr.span(logKeyLen)
	if err := fr.end(); err != nil {
		return err
	}

	r.key = logKey(key)

	return nil
}

// notePendingDropped is notePending of k, of which a fold has dropped what it
// folded. A key pending tracks no longer was not pending before the drop, so
// is not now; and the reducer notes each change to liveHist at once, so
// pending holds whether k is in it.
func (st *logState) notePendingDropped(k logKey) {
	// notePending's gate: pending is kept only once liveHistReady. Folds
	// start only after recovery sets it, so this never returns today; it
	// keeps a fold started sooner from noting keys pending does not track.
	if !st.liveHistReady {
		return
	}

	st.pending.noteDropped(k, func() bool {
		if _, overlaid := st.overlay[k]; overlaid {
			return true
		}

		if _, looked := st.keyRepGroups[k]; looked {
			return true
		}

		if len(st.unlooked) == 0 {
			return false
		}

		_, unlooked := st.unlooked[k]

		return unlooked
	})
}

// forgetLiveHist forgets k, no longer live, as having a history entry.
func (st *logState) forgetLiveHist(k logKey) {
	if _, ok := st.liveHist[k]; ok {
		delete(st.liveHist, k)
		st.notePending(k)
	}
}

// hasHistoryEntry reports whether k has a history entry, in the history key
// index or a segment's key index, sealed or open.
func (st *logState) hasHistoryEntry(k logKey) bool {
	if _, complete := st.history[k]; complete || st.segments == nil {
		return complete
	}

	_, complete := st.segments.Load().lookup(k)

	return complete
}

// unindex removes key from the reverse dep group index entries of index.
func (st *logState) unindex(key logKey, index logSpecIndex) {
	for _, dg := range index.depDeps {
		removeFromIndex(st.reverseDeps, dg, key)
		removeFromKeyIndex(st.keyDeps, key, dg)
	}
}

// removeFromIndex removes member from index's set for name, and the set once
// empty.
func removeFromIndex[N, M comparable, V any](index map[N]map[M]V, name N, member M) {
	members := index[name]
	delete(members, member)

	if len(members) == 0 {
		delete(index, name)
	}
}

// removeFromKeyIndex removes name from key's names in index, an index by key,
// and key once it has none.
func removeFromKeyIndex(index map[logKey][]string, key logKey, name string) {
	names := slices.DeleteFunc(index[key], func(n string) bool { return n == name })
	if len(names) == 0 {
		delete(index, key)

		return
	}

	index[key] = names
}

// lookUp records key under repGroup's rglookups, by an rglookup record of seq
// at ref.
func (st *logState) lookUp(repGroup string, key logKey, seq uint64, ref wal.Ref) {
	keys := st.repGroupKeys[repGroup]
	if keys == nil {
		keys = make(map[logKey]uint64)
		st.repGroupKeys[repGroup] = keys
	}

	keys[key] = max(keys[key], seq)
	addToKeyIndex(st.keyRepGroups, key, repGroup)
	st.notePending(key)

	if latest, ok := st.lookedUpRGs[repGroup]; !ok || refAfter(ref, latest) {
		st.lookedUpRGs[repGroup] = ref
	}
}

// addToKeyIndex adds name to key's names in index, an index by key, unless it
// is there already. An index by key holds a slice per key rather than a set, as
// a key has a handful of names: a set per key cost 370 bytes, so 100,000 live
// keys' rglookups alone took 37MB of the store's 40MB budget (spec C5 test 6).
func addToKeyIndex(index map[logKey][]string, key logKey, name string) {
	if !slices.Contains(index[key], name) {
		index[key] = append(index[key], name)
	}
}

// refAfter reports whether a's record is later in the log than b's.
func refAfter(a, b wal.Ref) bool {
	return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.Off, b.Off), cmp.Compare(a.Idx, b.Idx)) > 0
}

// unlookUp removes key from repGroup's rglookups, now that history holds
// its rglookup record of seq, unless a later one applied: that one is not
// folded yet, and a modify folded with it may have dropped the earlier.
func (st *logState) unlookUp(repGroup string, key logKey, seq uint64) {
	if latest, ok := st.repGroupKeys[repGroup][key]; !ok || latest > seq {
		return
	}

	st.dropLookup(repGroup, key)
	removeFromKeyIndex(st.keyRepGroups, key, repGroup)
}

// relook stops queries skipping the rglookups history holds of key, a
// modify's old key, now that it has folded the modify of seq and deleted them,
// unless a later modify of key applied, which is not folded yet.
func (st *logState) relook(key logKey, seq uint64) {
	if latest, ok := st.unlooked[key]; ok && latest <= seq {
		delete(st.unlooked, key)

		st.unlookedDrops++
		st.unlookedChanges++
	}
}

// dropLookups removes key from the rglookups of every rep group it is under.
func (st *logState) dropLookups(key logKey) {
	for _, rg := range st.keyRepGroups[key] {
		st.dropLookup(rg, key)
	}

	delete(st.keyRepGroups, key)
	st.notePending(key)
}

// dropLookup removes key from repGroup's rglookups, counting it in
// lookupDrops.
func (st *logState) dropLookup(repGroup string, key logKey) {
	removeFromIndex(st.repGroupKeys, repGroup, key)

	st.lookupDrops[repGroup]++
}

// unindexAll removes key from every reverse dep group index entry it is in.
func (st *logState) unindexAll(key logKey) {
	for _, dg := range st.keyDeps[key] {
		removeFromIndex(st.reverseDeps, dg, key)
	}

	delete(st.keyDeps, key)
}

// unlook makes queries skip the rglookups and reverse dep group postings
// history holds of key, a modify's old key, until the folder folds the modify
// of seq (see relook).
func (st *logState) unlook(key logKey, seq uint64) {
	st.unlooked[key] = max(st.unlooked[key], seq)
	st.unlookedChanges++
	st.notePending(key)
}

// stdRefs returns the Refs of a key's std streams, and which it has.
func (st *logState) stdRefs(k logKey) ([2]wal.Ref, [2]bool) {
	e := st.live[k]
	if e == nil {
		return [2]wal.Ref{}, [2]bool{}
	}

	return e.std, e.hasStd
}

// putOverlay makes h k's overlay entry, keeping the entry it replaces in
// replaced until that folds. Entries are replaced, never changed, so a query
// may read one it copied without the lock.
func (st *logState) putOverlay(k logKey, h *logHistory) {
	if old := st.overlay[k]; old != nil {
		st.replaced[k] = append(st.replaced[k], old)
	}

	st.overlay[k] = h
	noteLatest(st.overlayEnds, h.repGroup, h.endTime.Unix())
	st.notePending(k)
}

// noteLatest sets latest[rg] to end if it has none or an earlier one.
func noteLatest(latest map[string]int64, rg string, end int64) {
	if last, ok := latest[rg]; !ok || end > last {
		latest[rg] = end
	}
}

// unfold drops k's overlay entry, and each of k's replaced entries, that
// history now holds: one whose seq is at most seq, the folded one.
func (st *logState) unfold(k logKey, seq uint64) {
	if replaced := slices.DeleteFunc(st.replaced[k], func(h *logHistory) bool { return h.seq <= seq }); len(replaced) > 0 {
		st.replaced[k] = replaced
	} else {
		delete(st.replaced, k)
	}

	h := st.overlay[k]
	if h == nil || h.seq > seq {
		return
	}

	delete(st.overlay, k)

	st.overlayDrops++
}

// unhistory drops k from the history key index if it holds k at seq or
// lower, now that a segment holds k's complete record of seq.
func (st *logState) unhistory(k logKey, seq uint64) {
	if held, ok := st.history[k]; ok && held <= seq {
		delete(st.history, k)
	}
}

// index adds key to the reverse dep group index entries of index.
func (st *logState) index(key logKey, index logSpecIndex) {
	for _, dg := range index.depDeps {
		addToIndex(st.reverseDeps, dg, key)
		addToKeyIndex(st.keyDeps, key, dg)
	}
}

// findLiveHist sets liveHist to the live keys with a history entry, in the
// overlay or the segments, searching each segment's key index once for all of
// them (see histIndex.newestRefs), and sets liveHistReady, so that the reducer
// keeps it from here on, and pending's keys, which it returns, sorted, for
// recovery to resolve (see resetPending). Recovery calls it once it has
// applied the log.
func (st *logState) findLiveHist() []logKey {
	st.liveHist = make(map[logKey]struct{})

	var keys []logKey

	for k := range st.live {
		if _, ok := st.history[k]; ok {
			st.liveHist[k] = struct{}{}
		} else {
			keys = append(keys, k)
		}
	}

	st.findSegmentsHist(keys)
	st.liveHistReady = true

	return st.resetPending()
}

// findSegmentsHist adds to liveHist each of keys the segments hold an entry
// of, sorting keys.
func (st *logState) findSegmentsHist(keys []logKey) {
	if st.segments == nil || len(keys) == 0 {
		return
	}

	sortByLogKey(keys, func(k logKey) logKey { return k })

	_, found := st.segments.Load().newestRefs(keys)
	for i, ok := range found {
		if ok {
			st.liveHist[keys[i]] = struct{}{}
		}
	}
}

// resetPending makes pending track every pending key, each with an overlay
// entry, an unfolded rglookup or modify, or live with a history entry, and
// returns them, sorted, for recovery to resolve (see
// logStore.resolveRecovered).
func (st *logState) resetPending() []logKey {
	unfolded := []iter.Seq[logKey]{maps.Keys(st.overlay), maps.Keys(st.unlooked), maps.Keys(st.keyRepGroups)}

	return st.pending.reset(maps.Keys(st.liveHist), unfolded)
}

// noteLiveHist notes k, live, as having a history entry.
func (st *logState) noteLiveHist(k logKey) {
	st.liveHist[k] = struct{}{}
	st.notePending(k)
}

// notePending notes in pending, once liveHistReady, why k is pending, if it
// is (see histPending): the reducer calls it whenever it changes k's overlay
// entry, unfolded rglookups, unfolded modify or liveHist, but for a fold's
// drops of what it folded, which note each key it dropped once it has dropped
// them all (see logStore.dropFolded). Until then pending holds such a key as
// it was, pending for an unfolded record it no longer has: a count then
// corrects for it, as it would have, for an answer it reads from the store's
// state, which is history's (see logStore.countView).
func (st *logState) notePending(k logKey) {
	if st.liveHistReady {
		st.pending.note(k, st.pendingWhy(k))
	}
}

// pendingWhy returns why k is pending.
func (st *logState) pendingWhy(k logKey) histPendingWhy {
	_, overlaid := st.overlay[k]
	_, unlooked := st.unlooked[k]
	_, looked := st.keyRepGroups[k]
	_, liveHist := st.liveHist[k]

	return histPendingWhy{unfolded: overlaid || unlooked || looked, liveHist: liveHist}
}

// historyOutranks reports whether k's last applied complete record is of seq
// or higher: by the history key index, or the seq of the record the
// segments' key index maps k to (spec "In-memory state of logStore").
func (st *logState) historyOutranks(k logKey, seq uint64) bool {
	var segs *histIndex
	if st.segments != nil {
		segs = st.segments.Load()
	}

	return st.historyOutranksIn(segs, k, seq)
}

// historyOutranksIn is historyOutranks by segs, which may be nil, in place of
// st's segments.
func (st *logState) historyOutranksIn(segs *histIndex, k logKey, seq uint64) bool {
	if held, complete := st.history[k]; complete && held >= seq {
		return true
	}

	return segs != nil && segs.holdsSince(k, seq)
}

// parseLogRecord parses rec.
func parseLogRecord(rec []byte) (logRecord, error) {
	if len(rec) < logRecordHeader {
		return logRecord{}, fmt.Errorf("%w: %d bytes", errLogRecordMalformed, len(rec))
	}

	r := logRecord{typ: logRecordType(rec[0]), seq: binary.LittleEndian.Uint64(rec[1:])}

	if int(r.typ) >= len(logRecordParsers) || logRecordParsers[r.typ] == nil {
		return r, fmt.Errorf("%w: type %d", errLogRecordMalformed, r.typ)
	}

	err := logRecordParsers[r.typ](&r, rec[logRecordHeader:])

	return r, err
}

// parseRemovedDeps sets r's key and names from a removed deps record's body.
func (r *logRecord) parseRemovedDeps(body []byte) error {
	if err := r.takeKey(body); err != nil {
		return err
	}

	fr := flatReader{b: r.body}
	r.names = fr.stringSlice(nil)

	return fr.end()
}

func (r *logRecord) parseDepGroup(body []byte) error {
	r.name = string(body)

	return nil
}

func (r *logRecord) parseStd(body []byte) error {
	if err := r.takeKey(body); err != nil {
		return err
	}

	if len(r.body) == 0 || r.body[0] > stdErr {
		return fmt.Errorf("%w: std record without a stream", errLogRecordMalformed)
	}

	r.stream = r.body[0]
	r.body = r.body[1:]

	return nil
}

func (r *logRecord) parseEnv(body []byte) error {
	fr := flatReader{b: body}
	r.name = fr.str()
	r.body = fr.span(fr.left())

	return fr.end()
}

func (r *logRecord) parseLimit(body []byte) error {
	fr := flatReader{b: body}
	r.name = fr.str()
	removed := fr.u8()
	r.removed = removed == limitRemovedFlag
	r.limit = fr.varint()

	if removed > limitRemovedFlag {
		return fmt.Errorf("%w: limit record removed byte %d", errLogRecordMalformed, removed)
	}

	return fr.end()
}

// logSpecIndex is what of a spec record the in-memory indexes hold.
type logSpecIndex struct {
	repGroup string
	depDeps  []string // Dependencies.DepGroups(): the reverse dep group index
}

// newLogSpecIndex returns job's index fields. The caller holds job's read lock,
// or job is not shared; the strings may alias a record job was decoded from.
func newLogSpecIndex(job *Job) logSpecIndex {
	return logSpecIndex{repGroup: job.RepGroup, depDeps: job.Dependencies.DepGroups()}
}

// cloned returns i with strings that alias nothing.
func (i logSpecIndex) cloned() logSpecIndex {
	deps := make([]string, len(i.depDeps))
	for n, d := range i.depDeps {
		deps[n] = strings.Clone(d)
	}

	return logSpecIndex{repGroup: strings.Clone(i.repGroup), depDeps: deps}
}

// apply applies ops, in order, to the store's state.
func (s *logStore) apply(ops []logOp) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range ops {
		s.state.apply(&ops[i])
	}
}

// apply is the reducer (spec "Records"): it applies op to the state by the seq
// rules, so the order ops are applied in does not matter.
func (st *logState) apply(op *logOp) {
	st.maxSeq = max(st.maxSeq, op.seq)

	if op.backlog != nil {
		st.applyBacklog(op)

		return
	}

	if int(op.typ) < len(logReducers) && logReducers[op.typ] != nil {
		logReducers[op.typ](st, op)
	}
}

// applyEnv stores an env's blob.
func (st *logState) applyEnv(op *logOp) {
	st.envs[op.name] = op.blob
}

// applyRGLookup records a key under a rep group, unless history holds
// the record.
func (st *logState) applyRGLookup(op *logOp) {
	if !st.folded.covers(op.ref) {
		st.lookUp(op.name, op.key, op.seq, op.ref)
	}
}

// addToIndex adds member to index's set for name.
func addToIndex[N, M comparable](index map[N]map[M]struct{}, name N, member M) {
	members := index[name]
	if members == nil {
		members = make(map[M]struct{})
		index[name] = members
	}

	members[member] = struct{}{}
}

// applyDepGroup records a dep group as seen.
func (st *logState) applyDepGroup(op *logOp) {
	st.depGroupsSeen[op.name] = struct{}{}
}

// applySpec makes the key live with op's spec, unless a later spec is live. It
// drops the key's state and std records earlier than op and keeps later ones,
// which outrank it, so a state or std record outranks a spec it is later than
// whichever applies first. The reverse dep group index follows the live spec:
// a replaced spec's dep groups no longer find the key, so two specs applied in
// either order leave the later one's.
func (st *logState) applySpec(op *logOp) {
	e := st.live[op.key]

	switch {
	case e == nil:
		e = &logLive{}
		st.live[op.key] = e
		st.noteLive(op)
	case op.seq <= e.specSeq:
		return
	default:
		st.unindex(op.key, e.index)
	}

	e.specSeq, e.spec, e.index = op.seq, op.ref, op.index
	e.dropBefore(op.seq)
	st.index(op.key, op.index)
}

// noteLive notes op's key, which op's spec has just made live, in liveHist if
// it has a history entry, once liveHistReady, looking the key up only if op's
// writer did not know (see logHistKnown).
func (st *logState) noteLive(op *logOp) {
	if !st.liveHistReady || op.hist == logHistNone {
		return
	}

	if op.hist == logHistHas || st.hasHistoryEntry(op.key) {
		st.noteLiveHist(op.key)
	}
}

// applyState sets a live key's state, if op is later than its spec and state.
func (st *logState) applyState(op *logOp) {
	e := st.live[op.key]
	if e == nil || op.seq <= e.specSeq || op.seq <= e.stateSeq {
		return
	}

	e.stateSeq, e.state, e.handedOut = op.seq, op.ref, op.handedOut
}

// applyDelete removes a live key, with its state and std, unless its spec is
// later than op.
func (st *logState) applyDelete(op *logOp) {
	e := st.live[op.key]
	if e == nil || op.seq <= e.specSeq {
		return
	}

	delete(st.live, op.key)
	st.forgetLiveHist(op.key)

	if !st.hasHistoryEntry(op.key) {
		st.unindex(op.key, e.index)
	}
}

// applyModify, as the bbolt store's modify dropped every lookup of the old key
// (deleteLookupEntriesForJobKey) whether or not it was live, removes a modify's
// old key from every rep group's lookups and from the reverse dep group index
// even if it is complete, so neither its rep groups nor a dep group it
// depended on find it, and removes its live entry, with its state and std. It
// does nothing if the key's live spec is later than op. A modify keeping its
// key leaves it live, and the new spec, rglookup and std records after it in
// its block put back its new spec, lookup, dep groups and std. The old key's
// rglookups history holds are skipped by queries until the folder folds op
// and drops them (unlooked), unless history already holds op.
func (st *logState) applyModify(op *logOp) {
	e := st.live[op.key]
	if e != nil && op.seq <= e.specSeq {
		return
	}

	st.dropLookups(op.key)
	st.unindexAll(op.key)

	if !st.folded.covers(op.ref) {
		st.unlook(op.key, op.seq)
	}

	if op.newKey != op.key {
		delete(st.live, op.key)
		st.forgetLiveHist(op.key)
	}
}

// applyStd sets or, if empty, clears a live key's std stream, if op is later
// than its spec and that stream's last std. A cleared stream keeps no Ref, as
// nothing reads it and a checkpoint copies no record of it (see clearStd).
func (st *logState) applyStd(op *logOp) {
	e := st.live[op.key]
	if e == nil || op.seq <= e.specSeq || op.seq <= e.stdSeq[op.stream] {
		return
	}

	ref := op.ref
	if !op.hasStd {
		ref = wal.Ref{}
	}

	e.stdSeq[op.stream], e.std[op.stream], e.hasStd[op.stream] = op.seq, ref, op.hasStd
}

// applyComplete makes op the key's history entry, in the overlay, with the
// key's live spec, unless a later complete record applied. It drops a live
// key's std. A key with neither a live spec nor an overlay entry has no spec
// to complete, so op is dropped, as an orphan state record is. No archive
// writes one: it claims its key, so decides once any delete or modify of it
// in flight has applied (logClaim), and puts
// the job's spec record before its complete record if the key is not live
// (logStore.decideArchive), so its complete record always finds a spec. The
// live spec it finds may be later than it: a put-back's of the job it
// archives, whose spec is the same. A record before the folded position,
// which history holds, changes only the live plane, clearing the key's std.
// So does one at or below its key's seq in the history index: a later
// complete record applied first, or a segment holding this record or a later
// one past the folded position. clearStd is the same
// whichever order complete records apply in.
func (st *logState) applyComplete(op *logOp) {
	e := st.live[op.key]

	if st.completeOutranked(op) {
		if e != nil {
			e.clearStd(op.seq)
		}

		return
	}

	h := st.overlay[op.key]

	switch {
	case e != nil:
		st.putOverlay(op.key, &logHistory{seq: op.seq, complete: op.ref, spec: e.spec,
			repGroup: e.index.repGroup, endTime: op.endTime, start: op.start, class: op.class})
		e.clearStd(op.seq)

		if st.liveHistReady {
			st.noteLiveHist(op.key)
		}
	case h != nil:
		st.putOverlay(op.key, &logHistory{seq: op.seq, complete: op.ref, spec: h.spec,
			repGroup: h.repGroup, endTime: op.endTime, start: op.start, class: op.class})
	default:
		return
	}

	st.history[op.key] = op.seq
}

// applyRemovedDeps puts a removed live job's key in the reverse dep group
// index under each dep group its spec depended on, which its delete record
// may have taken it out of, as the bbolt store kept the postings of a job it
// removed: were the same command added again with other dependencies and
// completed, an add of a member of one of these dep groups puts it back too.
// A record before the folded position changes nothing, as a segment
// holds its postings.
func (st *logState) applyRemovedDeps(op *logOp) {
	if !st.folded.covers(op.ref) {
		st.index(op.key, op.index)
	}
}

// applyLimit sets or removes a limit group's limit.
func (st *logState) applyLimit(op *logOp) {
	if op.removed {
		delete(st.limits, op.name)

		return
	}

	st.limits[op.name] = op.limit
}

// completeOutranked reports whether complete record op is before the folded
// position or at or below its key's seq in the history index (see
// applyComplete), so changes only the live plane.
func (st *logState) completeOutranked(op *logOp) bool {
	if st.folded.covers(op.ref) {
		return true
	}

	return st.historyOutranks(op.key, op.seq)
}

// logLive is a live key's in-memory state.
type logLive struct {
	specSeq, stateSeq uint64
	stdSeq            [2]uint64
	spec, state       wal.Ref
	std               [2]wal.Ref
	hasStd            [2]bool
	handedOut         bool
	index             logSpecIndex
}

// clearStd marks e's std streams cleared by a complete record of seq, except
// one whose last std record is later, which outranks it whichever applies
// first. A cleared stream keeps no Ref: a checkpoint holds it as an empty std
// record, which replays to no Ref, and its old Ref would name a record in a
// file the checkpoint deletes.
func (e *logLive) clearStd(seq uint64) {
	for stream := range e.stdSeq {
		if e.stdSeq[stream] < seq {
			e.stdSeq[stream], e.std[stream], e.hasStd[stream] = seq, wal.Ref{}, false
		}
	}
}

// dropBefore forgets e's state, and each std stream, whose last applied record
// is earlier than seq, keeping no Ref of a forgotten record, which could name
// one in a file a checkpoint deletes, as for clearStd.
func (e *logLive) dropBefore(seq uint64) {
	if e.stateSeq < seq {
		e.stateSeq, e.state, e.handedOut = 0, wal.Ref{}, false
	}

	for stream := range e.stdSeq {
		if e.stdSeq[stream] < seq {
			e.stdSeq[stream], e.std[stream], e.hasStd[stream] = 0, wal.Ref{}, false
		}
	}
}

// latestSeq returns the seq of e's latest spec, state or std record.
func (e *logLive) latestSeq() uint64 {
	return max(e.specSeq, e.stateSeq, e.stdSeq[stdOut], e.stdSeq[stdErr])
}

// logHistory is a key's overlay entry: its last applied complete record and
// the spec record current when it applied, the rep group of that spec and the
// EndTime of that complete record. start and class are the StartTime and
// class, interned (see internedHistClass), of the complete record's job, so
// that a count of its rep group's classes, and a selection of its
// oldest-started, decode no job (see currentOf).
type logHistory struct {
	seq            uint64
	complete, spec wal.Ref
	repGroup       string
	endTime        time.Time
	start          histTime
	class          *histClass
}

func newLogState() logState {
	return logState{
		live:          make(map[logKey]*logLive),
		history:       make(map[logKey]uint64),
		overlay:       make(map[logKey]*logHistory),
		overlayEnds:   make(map[string]int64),
		replaced:      make(map[logKey][]*logHistory),
		envs:          make(map[string][]byte),
		limits:        make(map[string]int64),
		depGroupsSeen: make(map[string]struct{}),
		repGroupKeys:  make(map[string]map[logKey]uint64),
		lookedUpRGs:   make(map[string]wal.Ref),
		unlooked:      make(map[logKey]uint64),
		lookupDrops:   make(map[string]int),
		keyRepGroups:  make(map[logKey][]string),
		reverseDeps:   make(map[string]map[logKey]struct{}),
		keyDeps:       make(map[logKey][]string),
		liveHist:      make(map[logKey]struct{}),
		pending:       newHistPending(),
	}
}

// dropFoldedLive drops every live entry whose spec, state and std records are
// all older than its key's folded or overlaid completion, returning their
// keys. An archive writes a delete record after the complete record, or,
// keeping the job live to run again, a state record, and a rerun of a
// completed job writes a spec record later than its completion; so such an
// entry is one whose delete record damage cut from the log after history had
// folded its completion. The comparison is strict, relying on clearStd setting
// stdSeq to the seq of a complete record recovery applies, replayed or from a
// checkpoint: that entry's complete record was not lost, so it is not one to
// drop.
func (st *logState) dropFoldedLive() []logKey {
	var dropped []logKey

	for k, e := range st.live {
		if st.historyOutranks(k, e.latestSeq()+1) {
			delete(st.live, k)

			dropped = append(dropped, k)
		}
	}

	return dropped
}

// shrinkDropped replaces overlay, unlooked and each rep group's repGroupKeys
// with a copy sized to its entries once at least as many have been deleted
// from it since it was made as it holds. Go maps never shrink, and maps.Clone
// copies a map's whole table, so without this every history query, which
// clones them (see viewHistory), would pay until restart for the most entries
// they ever held, such as after an archive burst or a replay. Copying only
// once the deletes match the entries keeps each table within a constant
// factor of its entries, at an amortised constant cost per delete. The copy
// is made in one hold of the store's lock, so after a fold that leaves many
// entries it holds it for a time in proportion to them, where the fold
// dropped as many in batches (see inFoldBatches).
func (st *logState) shrinkDropped() {
	st.overlay = shrunk(st.overlay, &st.overlayDrops)
	st.unlooked = shrunk(st.unlooked, &st.unlookedDrops)

	for rg, drops := range st.lookupDrops {
		keys, ok := st.repGroupKeys[rg]
		if ok {
			st.repGroupKeys[rg] = shrunk(keys, &drops)
		}

		if !ok || drops == 0 {
			delete(st.lookupDrops, rg)
		}
	}
}

// shrunk returns m, or, if *drops, the entries deleted from m since it was
// made, are some and at least as many as m holds, a copy of m sized to its
// entries, zeroing *drops.
func shrunk[K comparable, V any](m map[K]V, drops *int) map[K]V {
	if *drops == 0 || *drops < len(m) {
		return m
	}

	*drops = 0
	c := make(map[K]V, len(m))
	maps.Copy(c, m)

	return c
}

// unlookUpRG drops repGroup from lookedUpRGs, now that history holds an
// rglookup of it, if the folded position covers its latest one too.
func (st *logState) unlookUpRG(repGroup string) {
	if latest, ok := st.lookedUpRGs[repGroup]; ok && st.folded.covers(latest) {
		delete(st.lookedUpRGs, repGroup)
	}
}

// unfoldEnd drops repGroup's overlayEnds entry if it is no later than end, the
// EndTime of a completion under repGroup that history now holds.
func (st *logState) unfoldEnd(repGroup string, end time.Time) {
	if latest, ok := st.overlayEnds[repGroup]; ok && latest <= end.Unix() {
		delete(st.overlayEnds, repGroup)
	}
}

// limitBytes returns group's limit as the bbolt store kept it, for
// planLimitGroup, or nil if it has none.
func (st *logState) limitBytes(group string) []byte {
	limit, stored := st.limits[group]
	if !stored {
		return nil
	}

	return binary.BigEndian.AppendUint64(nil, uint64(limit)) //nolint:gosec // limits stored are never negative
}

// logFrames builds the frames of one write: its records, each framed, and the
// ops that apply them, in the same order. Its records are in groups that a
// split into blocks never separates (see group).
type logFrames struct {
	frames []byte
	ops    []logOp
	ends   []int  // where each op's frame ends in frames
	groups []int  // the first op of each group after the first
	rec    []byte // scratch for the record being framed
}

// group starts a new group with the next record added: the records added since
// the last group started stay in one block, so a crash or a failed batch never
// leaves some of them durable without the rest (a job's spec without its
// state).
func (f *logFrames) group() {
	if n := len(f.ops); n > 0 && (len(f.groups) == 0 || f.groups[len(f.groups)-1] != n) {
		f.groups = append(f.groups, n)
	}
}

// add frames rec, the record op applies, which it copies.
func (f *logFrames) add(rec []byte, op logOp) {
	f.frames = wal.AppendFrame(f.frames, rec)
	f.ops = append(f.ops, op)
	f.ends = append(f.ends, len(f.frames))
	f.rec = rec[:0]
}

// chunks splits f's ops into runs of whole groups whose frames fit in limit
// bytes, or of one group whose frames alone do not, returning each run's first
// op and the op after its last.
func (f *logFrames) chunks(limit int) [][2]int {
	var (
		chunks [][2]int
		start  int
	)

	for i, first := range f.groups {
		end := len(f.ops)
		if i+1 < len(f.groups) {
			end = f.groups[i+1]
		}

		if f.ends[end-1]-f.start(start) > limit {
			chunks = append(chunks, [2]int{start, first})
			start = first
		}
	}

	return append(chunks, [2]int{start, len(f.ops)})
}

// start returns where op i's frame starts in frames.
func (f *logFrames) start(i int) int {
	if i == 0 {
		return 0
	}

	return f.ends[i-1]
}

// blocks returns chunks' frames, each as one block compressed with s2, and how
// many records each holds.
func (f *logFrames) blocks(chunks [][2]int) ([][]byte, []int, error) {
	if hook := logBlocksHook.Load(); hook != nil {
		if err := (*hook)(f.ops); err != nil {
			return nil, nil, err
		}
	}

	blocks := make([][]byte, len(chunks))
	ns := make([]int, len(chunks))

	for i, c := range chunks {
		block, err := wal.AppendBlock(nil, wal.CodecS2, f.frames[f.start(c[0]):f.ends[c[1]-1]])
		if err != nil {
			return nil, nil, err
		}

		blocks[i], ns[i] = block, c[1]-c[0]
	}

	return blocks, ns, nil
}

// appendEnvRecord appends an env record of envkey's blob to dst.
func appendEnvRecord(dst []byte, seq uint64, envkey string, blob []byte) []byte {
	dst = appendRecordHeader(dst, logRecEnv, seq)
	dst = appendFlatStrings(dst, envkey)

	return append(dst, blob...)
}

// appendLimitRecord appends a limit record of group to dst: its limit, or that
// it was removed.
func appendLimitRecord(dst []byte, seq uint64, group string, limit int64, removed bool) []byte {
	dst = appendRecordHeader(dst, logRecLimit, seq)
	dst = appendFlatStrings(dst, group)

	var flag uint8
	if removed {
		flag = limitRemovedFlag
	}

	dst = append(dst, flag)

	return binary.AppendVarint(dst, limit)
}

// appendDepGroupRecord appends a depgroup record of name to dst.
func appendDepGroupRecord(dst []byte, seq uint64, name string) []byte {
	dst = appendRecordHeader(dst, logRecDepGroup, seq)

	return append(dst, name...)
}
