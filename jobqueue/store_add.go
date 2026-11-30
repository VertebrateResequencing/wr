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
	"cmp"
	"slices"
)

// This file holds what an add of new jobs reports, and how it guards the
// dependents it read.

// dependentsReadHook, when non-nil, is called by storeNewJobs once the add has
// read its live and archived dependents and before it writes anything. It is
// nil in production and exists so tests can have a dependent finish in between.
//
//nolint:gochecknoglobals // prod-inert test seam, like archiveTxObserver above.
var dependentsReadHook func()

// dependentsGuardHook, when non-nil, is called by storeNewJobs once the add has
// read its live and archived dependents and before it guards them. It is nil in
// production and exists so tests can have a dependent finish in between.
//
//nolint:gochecknoglobals // prod-inert test seam, like archiveTxObserver above.
var dependentsGuardHook func()

// liveDependents are the jobs an add read as live dependents (storeNewJobs'
// jobsToUpdate), and the keys of those among them whose run the add's write
// found had been archived since, and so put back in the live bucket to run again
// (see putBackArchivedDependentsTx).
type liveDependents struct {
	jobs    []*Job
	putBack map[string]bool

	// guard is the add's rerunGuard, if it has one.
	guard *rerunGuard
}

// wasPutBack reports whether the keyed dependent was put back in the live
// bucket to run again, by the add's write or, because of the add's guard, by its
// archive.
func (d liveDependents) wasPutBack(key string) bool {
	return d.putBack[key] || d.guard.keptLive(key)
}

// storedNewJobs is what storeNewJobsGuarded did.
type storedNewJobs struct {
	jobsToQueue  []*Job
	dependents   liveDependents
	alreadyAdded DuplicateBreakdown
}

// guardDependentsRead gives guard the keys of the dependents an add read, and
// returns what reports, in the add's write transaction, the keys of those that
// may have left the live bucket: nil if it read none, or all of them if there is
// no guard. The test hooks around it let a dependent finish either side of it.
func guardDependentsRead(guard *rerunGuard, dependents []*Job, member []byte) func() []string {
	if dependentsGuardHook != nil {
		dependentsGuardHook()
	}

	var atRisk func() []string

	keys := jobKeys(dependents)

	switch {
	case guard != nil:
		guard.setDependents(keys, member)

		if len(keys) > 0 {
			atRisk = guard.atRiskKeys
		}
	case len(keys) > 0:
		atRisk = func() []string { return keys }
	}

	if dependentsReadHook != nil {
		dependentsReadHook()
	}

	return atRisk
}

// duplicateCounter accumulates the attribution of an Add's already-complete
// input jobs, so they can be reported as a DuplicateBreakdown.
type duplicateCounter struct {
	complete       int
	sameRepGroup   int
	otherRepGroups map[string]*DuplicateRepGroup
}

// count records one input job that had already completed. A nil elsewhere means
// it had completed under the RepGroup it was being added with; otherwise
// elsewhere describes the RepGroup it had actually completed under.
func (d *duplicateCounter) count(elsewhere *completedElsewhere) {
	d.complete++

	if elsewhere == nil {
		d.sameRepGroup++

		return
	}

	if d.otherRepGroups == nil {
		d.otherRepGroups = make(map[string]*DuplicateRepGroup)
	}

	group, exists := d.otherRepGroups[elsewhere.repGroup]
	if !exists {
		group = &DuplicateRepGroup{RepGroup: elsewhere.repGroup}
		d.otherRepGroups[elsewhere.repGroup] = group
	}

	group.Count++

	if elsewhere.endTime.After(group.LastCompleted) {
		group.LastCompleted = elsewhere.endTime
	}
}

// duplicates returns what was counted, with the other RepGroups ordered biggest
// count first and then by RepGroup, so that what an operator is told is
// deterministic.
func (d *duplicateCounter) duplicates() DuplicateBreakdown {
	dups := DuplicateBreakdown{Complete: d.complete, CompleteSameRepGroup: d.sameRepGroup}

	for _, group := range d.otherRepGroups {
		dups.OtherRepGroups = append(dups.OtherRepGroups, *group)
	}

	slices.SortFunc(dups.OtherRepGroups, func(a, b DuplicateRepGroup) int {
		if byCount := cmp.Compare(b.Count, a.Count); byCount != 0 {
			return byCount
		}

		return cmp.Compare(a.RepGroup, b.RepGroup)
	})

	return dups
}
