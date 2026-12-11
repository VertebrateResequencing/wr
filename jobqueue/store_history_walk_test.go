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

// This file is the per-key walk a limited status query of a rep group's
// history made before the 2g.3 gate failure of 2026-12-11, kept as the oracle
// the count deltas and attributions are checked against (see
// store_history_counts_test.go): it visits every key looked up under the rep
// group, reading each one's newest entry, so its answer is exact by
// construction, though its cost grows with the history.

import (
	"math"
	"slices"
	"sort"
)

// walkCompleteCount is the count retrieveCompleteJobStatusByRepGroup without
// details answers, by the per-key walk.
func walkCompleteCount(s *logStore, repgroup string) (int, error) {
	summary := NewRepGroupStatus()

	err := s.viewHistory(repgroup, func(r *historyRead) error {
		keys, err := r.repGroupKeys()
		if err != nil {
			return err
		}

		for _, k := range keys {
			if err = r.addStatus(summary, k, false, nil); err != nil {
				return err
			}
		}

		return nil
	})

	return summary.Counts[JobStateComplete], err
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

// walkSelectOldest offers each archived job of r's rep group that is not live
// to query's selectors, counting them in counted, and returns the
// oldest-started each can use, oldest-started first. It reads the facets of
// those in r's segments from their segments' facets, not their records (see
// store_facets.go), so it reads no record of them.
func (r *historyRead) walkSelectOldest(query completeJobsQuery,
	counted map[string]int,
) ([]archivedJobCandidate, error) {
	scan := &archivedScan{
		query:     query,
		counted:   counted,
		selectors: make(map[string]*oldestArchivedJobs),
	}

	facets := newHistFacetReader(r.segs)

	err := r.eachRepGroupKey(func(k logKey) error {
		return r.offerArchived(scan, k, facets)
	})
	if err != nil {
		return nil, err
	}

	return mergeOldestArchivedJobs(scan.selectors), nil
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

// offerArchived offers k's history entry to scan, unless r skips k or it has
// no entry, reading the facets of an entry in r's segments with facets.
func (r *historyRead) offerArchived(scan *archivedScan, k logKey, facets *histFacetReader) error {
	if ref, ok := r.segRef(k); ok {
		if r.segSkips(k, ref) {
			return nil
		}

		return offerSegmentEntry(scan, k, ref, facets)
	}

	if h, ok := r.overlay[k]; !ok || r.overlaySkips(k, h) {
		return nil
	}

	job, err := r.job(k)
	if err != nil {
		return err
	}

	scan.facets = facetsOf(job)
	scan.offer(k)

	return nil
}

// offerSegmentEntry offers scan the history entry ref names, of key, reading
// its facets with facets.
func offerSegmentEntry(scan *archivedScan, key logKey, ref histRef, facets *histFacetReader) error {
	f, err := facets.facets(ref)
	if err != nil {
		return err
	}

	scan.facets = f
	scan.offer(key)

	return nil
}

// walkRetrieveOldest is retrieveOldestCompleteJobsByRepGroup answered by the
// per-key walk.
func walkRetrieveOldest(s *logStore, repgroup string, query completeJobsQuery) (*completeJobsPage, error) {
	page := &completeJobsPage{fetched: make(map[string]int), counted: make(map[string]int)}

	err := s.viewHistory(repgroup, func(r *historyRead) error {
		selected, err := r.walkSelectOldest(query, page.counted)
		if err != nil {
			return err
		}

		return r.decodeSelected(selected, page)
	})

	return page, err
}
