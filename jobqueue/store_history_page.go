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

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"
)

// This file pages and budgets the complete jobs a history query returns.

// ErrArchivedHistoryTooBig is what a request that asks for complete jobs with no
// limit gets when the history it matches is too large to materialise. It is a
// deliberate, operator-visible refusal: the alternative is what production
// actually did, which was to take the manager's heap from 0.35GB to over 12GB
// (and, for 2.15M complete jobs, would be over 12GB again through
// `wr status -o plain`). The message names the way out, since every route to
// this request has one.
var ErrArchivedHistoryTooBig = errors.New("too much completed-job history to return at once: " +
	"re-run with --limit, or a state filter, or -o counts")

// maxArchivedBytesDefault caps how many bytes of encoded archived records ONE
// request that cannot push its limit down (see newCompleteJobsBudget) will
// decode. It is a byte budget rather than a job count because archived records
// vary by three orders of magnitude in size - a job with a 130KB command line
// costs as much as a hundred ordinary ones - so only bytes bound the heap.
// Production's 12.1GB excursion came from roughly 3GB of records; at this cap
// that request is refused instead, while everything that fits (the 154,000-record
// group the 2026-08-20 validation gate measured is ~230MB) is returned exactly as
// before.
const maxArchivedBytesDefault = 256 * 1024 * 1024

// maxArchivedBytes is the live cap. It is a var only so tests can drive it down;
// nothing in the manager writes it, so it needs no synchronisation.
//
//nolint:gochecknoglobals // internal tuning knob; a var only so tests can vary it
var maxArchivedBytes = maxArchivedBytesDefault

// archivedJobFacets are the few fields of an archived job needed to place it in a
// bounded page of its RepGroup's history: the two times it is ordered by, and the
// state, exit code, fail reason and lost flag that decide which of limitJobs'
// groups it falls in. Its field names are Job's.
type archivedJobFacets struct {
	StartTime  time.Time
	EndTime    time.Time
	State      JobState
	Exitcode   int
	FailReason string
	Lost       bool
}

// facetsOf returns job's archivedJobFacets. The caller holds job's read lock,
// or job is not shared.
func facetsOf(job *Job) archivedJobFacets {
	return archivedJobFacets{StartTime: job.StartTime, EndTime: job.EndTime, State: job.State,
		Exitcode: job.Exitcode, FailReason: job.FailReason, Lost: job.Lost}
}

// completeJobsQuery describes how the caller of
// retrieveOldestCompleteJobsByRepGroup will group and limit the archived jobs it
// asks for, so that the ones it could never return are counted instead of
// decoded.
type completeJobsQuery struct {
	// group returns the key of the group the caller will put an archived job with
	// these facets in, and false if the caller's filters discard it outright.
	// It must depend on the facets' State, Exitcode, FailReason and Lost
	// alone, a job's class: it is called once for each class the RepGroup's
	// archived jobs have, with facets holding no times (see
	// historyRead.selectOldest), as history counts jobs by class.
	group func(*archivedJobFacets) (string, bool)

	// limit returns how many more jobs of the given group the caller can still
	// use. Any beyond that are only counted. It is called once for each group
	// holding a kept job.
	limit func(string) int
}

// completeJobsPage is a bounded page of one RepGroup's archived jobs.
type completeJobsPage struct {
	// jobs are the archived jobs that were decoded, oldest-started first.
	jobs []*Job

	// fetched is how many of jobs fell in each group.
	fetched map[string]int

	// counted is how many of the RepGroup's archived jobs fall in each group,
	// including the ones jobs does not contain.
	counted map[string]int
}

// uncount takes one job of group out of p's counted, leaving out a group it
// takes the last out of, as a group of none is not counted.
func (p *completeJobsPage) uncount(group string) {
	if p.counted[group]--; p.counted[group] == 0 {
		delete(p.counted, group)
	}
}

// archivedJobCandidate is an archived job a bounded page might contain: its key,
// its group, and the times it is ordered by.
type archivedJobCandidate struct {
	key   logKey
	group string
	start time.Time
	end   time.Time
}

// startedBefore orders archived jobs by start time, then end time. Both the
// unbounded fetch and the bounded one must order by it, or a limited request
// would return different jobs from the ones the same request without a limit puts
// first.
func startedBefore(aStart, aEnd, bStart, bEnd time.Time) bool {
	if aStart.Equal(bStart) {
		return aEnd.Before(bEnd)
	}

	return aStart.Before(bStart)
}

// spendLen charges n bytes, a record's length, to the budget and counts one more
// priced job, failing with ErrArchivedHistoryTooBig once the budget is
// overspent. A nil budget is unlimited.
func (b *archivedBytesBudget) spendLen(n int) error {
	if b == nil {
		return nil
	}

	b.remaining -= n
	b.priced++

	if b.remaining < 0 {
		return fmt.Errorf("%w (over %d bytes at %d complete jobs)", ErrArchivedHistoryTooBig,
			maxArchivedBytes, b.priced)
	}

	return nil
}

// endTimeSeekKey returns the end-time index seek key for a cutoff time: its
// end-time UnixNano as 8 big-endian bytes. Stored index keys use real
// (post-1970, positive) end-time UnixNano values, but a very large recent
// window can put cutoff before 1970, giving a negative UnixNano; uint64(negative)
// would set the high bit and sort the seek key after every entry, matching
// nothing. A non-positive cutoff therefore returns all-zero bytes, which sort at
// or before the first entry, so the forward scan returns every archived job (the
// cutoff precedes them all).
func endTimeSeekKey(cutoff time.Time) []byte {
	return endTimeToBytes(cutoff.UnixNano())
}

// endTimeToBytes encodes a UnixNano end time as endTimeBytes big-endian bytes,
// clamping a non-positive value to all-zero bytes so a zero/pre-1970 time cannot
// wrap through uint64 into a high-sorting key.
func endTimeToBytes(nanos int64) []byte {
	b := make([]byte, endTimeBytes)
	if nanos > 0 {
		binary.BigEndian.PutUint64(b, uint64(nanos))
	}

	return b
}

// endTimeIndexKey returns the end-time index key for an archived job:
// 8-byte big-endian end-time UnixNano, then dbDelimiter, then its job key.
// Sorts chronologically as raw bytes.
func endTimeIndexKey(endNanos, jobKey []byte) []byte {
	key := make([]byte, 0, len(endNanos)+len(dbDelimiter)+len(jobKey))
	key = append(key, endNanos...)
	key = append(key, dbDelimiter...)

	return append(key, jobKey...)
}

// completedElsewhere describes the archived record of a job that last completed
// under a RepGroup other than the one it is now being added with.
type completedElsewhere struct {
	repGroup string
	endTime  time.Time
}

// isArchivedHistoryTooBig reports whether a getJobsByRepGroup error string is the
// ErrArchivedHistoryTooBig refusal rather than a genuine failure. spendLen wraps
// the sentinel with the numbers that produced it, so it is recognised by its prefix -
// the pricing pass returns no other error of its own. It exists so that a caller
// which has to translate the refusal (restJobsStatusByID, into an HTTP status)
// does not have to decide what the message looks like for itself.
func isArchivedHistoryTooBig(err string) bool {
	return strings.HasPrefix(err, ErrArchivedHistoryTooBig.Error())
}

// archivedBytesBudget is the byte budget one unbounded archived fetch may spend
// across all the RepGroups its request matches, spent by
// spendArchivedBytesByRepGroup before anything is decoded. A nil budget is
// unlimited.
type archivedBytesBudget struct {
	remaining int
	priced    int
}

// newArchivedBytesBudget returns a budget of maxArchivedBytes bytes.
func newArchivedBytesBudget() *archivedBytesBudget {
	return &archivedBytesBudget{remaining: maxArchivedBytes}
}

// endTimeBytes is the length of an end time as endTimeToBytes encodes it.
const endTimeBytes = 8
