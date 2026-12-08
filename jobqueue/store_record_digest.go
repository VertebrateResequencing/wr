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

// This file is the canonical digest of a store call's results that the store
// record/replay harness (spec A5) records and compares.

import (
	"crypto/sha256"
	"reflect"
	"slices"
	"sort"

	"github.com/VertebrateResequencing/wr/limiter"
)

// storeDigest hashes a call's results in a canonical form, so that two stores
// giving the same answer give the same digest: jobs are sorted by key and
// reduced to their persisted fields as recordJob encodes them, maps are
// sorted, and lists whose order a store does not promise are sorted.
func storeDigest(results ...any) [32]byte {
	canonical := make([]any, len(results))
	for i, result := range results {
		canonical[i] = canonicalResult(result)
	}

	return sha256.Sum256(encodeRecorded(canonical))
}

// canonicalResult is storeDigest's canonical form of one result.
func canonicalResult(result any) any {
	switch r := result.(type) {
	case error:
		return r.Error()
	case *Job:
		return recordJob(r)
	case []*Job:
		return canonicalJobs(r)
	case []string:
		return sortedStrings(r)
	case *rerunGuard, func():
		return !reflect.ValueOf(r).IsNil()
	default:
		return canonicalStoreResult(result)
	}
}

// jobKey is job's key, "" for nil.
func jobKey(job *Job) string {
	if job == nil {
		return ""
	}

	return job.Key()
}

// canonicalStoreResult is canonicalResult of the store's own result types.
func canonicalStoreResult(result any) any {
	switch r := result.(type) {
	case []resolvedJob:
		return canonicalResolved(r)
	case storedNewJobs:
		return []any{canonicalJobs(r.jobsToQueue), canonicalJobs(r.dependents.jobs), r.dependents.putBack,
			r.alreadyAdded}
	case *completeJobsPage:
		return canonicalPage(r)
	case *RepGroupStatus:
		return canonicalRepGroupStatus(r)
	case runStateRecovery:
		return canonicalRunStateRecovery(r)
	case *limiter.GroupData:
		return []any{r.IsValid(), r.IsCount(), r.LimitForDisplay()}
	default:
		return result
	}
}

// canonicalResolved is resolved sorted by job key, each with its dependency
// keys sorted.
func canonicalResolved(resolved []resolvedJob) []any {
	sorted := slices.Clone(resolved)
	sort.SliceStable(sorted, func(i, j int) bool { return jobKey(sorted[i].job) < jobKey(sorted[j].job) })

	canonical := make([]any, len(sorted))
	for i, r := range sorted {
		canonical[i] = []any{recordJob(r.job), sortedStrings(r.deps)}
	}

	return canonical
}

// canonicalJobs returns the persisted encodings of jobs, sorted by key.
func canonicalJobs(jobs []*Job) [][]byte {
	sorted := slices.Clone(jobs)
	sort.SliceStable(sorted, func(i, j int) bool { return jobKey(sorted[i]) < jobKey(sorted[j]) })

	encoded := make([][]byte, len(sorted))
	for i, job := range sorted {
		encoded[i] = recordJob(job)
	}

	return encoded
}

// canonicalPage is page with its jobs canonical.
func canonicalPage(page *completeJobsPage) any {
	if page == nil {
		return nil
	}

	return []any{canonicalJobs(page.jobs), page.fetched, page.counted}
}

// canonicalRepGroupStatus is status with each buried group's keys sorted.
func canonicalRepGroupStatus(status *RepGroupStatus) any {
	if status == nil {
		return nil
	}

	canonical := *status
	canonical.Buried = make(map[string][]string, len(status.Buried))

	for group, keys := range status.Buried {
		canonical.Buried[group] = sortedStrings(keys)
	}

	return canonical
}

// sortedStrings returns a sorted copy of s.
func sortedStrings(s []string) []string {
	sorted := slices.Clone(s)
	slices.Sort(sorted)

	return sorted
}

// canonicalRunStateRecovery is r in the shape bbolt's recovery report had:
// applied, then the count of dropped records, the keys of undecodable ones and
// why dropping failed. The log store drops nothing, so those are always zero,
// but recordings made by bbolt (the Phase 0 A5 recording and the bolt
// fixtures) hold digests of that shape, which a replay must still match.
func canonicalRunStateRecovery(r runStateRecovery) []any {
	const dropped = 0

	var (
		undecodable []string
		dropErr     any
	)

	return []any{r.applied, dropped, undecodable, dropErr}
}
