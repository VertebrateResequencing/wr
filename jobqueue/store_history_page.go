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
	"math"
	"slices"
	"sort"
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
	// It is called once an archived job, in the key order jobs are selected in.
	group func(*archivedJobFacets) (string, bool)

	// limit returns how many more jobs of the given group the caller can still
	// use. Any beyond that are only counted. It is called once a group, on
	// the group's first kept job in key order.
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

// archivedJobCandidate is an archived job a bounded page might contain: its key,
// its group, and the times it is ordered by.
type archivedJobCandidate struct {
	key   logKey
	group string
	start time.Time
	end   time.Time
}

// oldestArchivedJobs keeps the limit oldest-started of the archived jobs offered
// to it, without holding on to the rest.
//
// It sorts and truncates only once it has twice as many candidates as it needs,
// so offering the whole of a RepGroup's history costs O(history log limit) time
// but only O(limit) memory - which is the entire point, since it is the memory
// that took production's manager to a 12.1GB heap. The sort is stable, so jobs
// with identical times stay in the order the cursor produced them.
type oldestArchivedJobs struct {
	limit      int
	pruneAt    int
	candidates []archivedJobCandidate
}

// newOldestArchivedJobs returns a selector that keeps the limit oldest-started of
// the jobs offered to it, pruning once it holds twice that many - or never, if
// twice that many would overflow, which can only mean the limit already exceeds
// any history it could be asked about.
func newOldestArchivedJobs(limit int) *oldestArchivedJobs {
	limit = max(limit, 0)

	pruneAt := limit + limit
	if pruneAt < limit {
		pruneAt = math.MaxInt
	}

	return &oldestArchivedJobs{limit: limit, pruneAt: pruneAt}
}

// offer gives the selector another of the group's archived jobs to consider.
func (o *oldestArchivedJobs) offer(key logKey, group string, facets *archivedJobFacets) {
	// NOTE: this early-out is a memory optimisation, NOT a protected guarantee: with
	// limit 0 pruneAt is 0 too, so without it every offer would append and then
	// immediately have oldest() truncate back to nothing, returning the same (empty)
	// selection. It matters because a group whose budget is already spent is offered
	// every remaining record of the history, and that is exactly the append this fix
	// exists to avoid.
	if o.limit == 0 {
		return
	}

	o.candidates = append(o.candidates, archivedJobCandidate{
		key:   key,
		group: group,
		start: facets.StartTime,
		end:   facets.EndTime,
	})

	if len(o.candidates) >= o.pruneAt {
		o.oldest()
	}
}

// oldest sorts the candidates offered so far oldest-started first, drops any
// beyond the limit, and returns what is left.
func (o *oldestArchivedJobs) oldest() []archivedJobCandidate {
	slices.SortStableFunc(o.candidates, func(a, b archivedJobCandidate) int {
		switch {
		case startedBefore(a.start, a.end, b.start, b.end):
			return -1
		case startedBefore(b.start, b.end, a.start, a.end):
			return 1
		default:
			return 0
		}
	})

	if len(o.candidates) > o.limit {
		o.candidates = o.candidates[:o.limit]
	}

	return o.candidates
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

// offer counts the archived job of key, whose facets are a.facets, and offers
// it to its group's selector, if the query keeps it.
func (a *archivedScan) offer(key logKey) {
	if group, keep := a.query.group(&a.facets); keep {
		a.offerIn(key, group)
	}
}

// offerIn counts the archived job of key, of a.facets, in group and offers it
// to group's selector.
func (a *archivedScan) offerIn(key logKey, group string) {
	a.counted[group]++
	a.selector(group).offer(key, group, &a.facets)
}

// archivedScan is the state historyRead.selectOldest carries across the keys it
// offers: the caller's query, the per-group counts and selections being built,
// and a facets buffer reused for every key so that offering a whole history
// allocates nothing per key.
type archivedScan struct {
	query     completeJobsQuery
	counted   map[string]int
	selectors map[string]*oldestArchivedJobs
	facets    archivedJobFacets
}

// selector returns the selector keeping group's oldest jobs, creating it with the
// group's limit if this is the first job seen in it.
func (a *archivedScan) selector(group string) *oldestArchivedJobs {
	selector, exists := a.selectors[group]
	if !exists {
		selector = newOldestArchivedJobs(a.query.limit(group))
		a.selectors[group] = selector
	}

	return selector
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

// mergeOldestArchivedJobs flattens the per-group selections into the single
// oldest-started-first order retrieveCompleteJobsByRepGroup's caller sorts a
// RepGroup's whole history into.
func mergeOldestArchivedJobs(selectors map[string]*oldestArchivedJobs) []archivedJobCandidate {
	var merged []archivedJobCandidate

	for _, selector := range selectors {
		merged = append(merged, selector.oldest()...)
	}

	// NOTE: this cross-group sort is presentation only, and is NOT a protected
	// guarantee: each selector's output is already oldest-first, and limitJobs
	// re-groups the page by the same key the selectors are keyed on, so removing
	// the sort changes no answer. It is here so that a page reads like the
	// unbounded fetch it stands in for (which sorts the same way), and so that a
	// future caller of this that does not re-group is not silently handed a
	// map-ordered list.
	sort.SliceStable(merged, func(i, j int) bool {
		return startedBefore(merged[i].start, merged[i].end, merged[j].start, merged[j].end)
	})

	return merged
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
