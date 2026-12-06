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

	"github.com/VertebrateResequencing/wr/limiter"
)

// This file decides what storing a limit group does.

const (
	limitGroupUnchanged limitGroupOutcome = iota
	limitGroupChanged
	limitGroupRemoved

	// limitGroupBytes is the number of bytes used to store a limit group's
	// count (a uint64).
	limitGroupBytes = 8
)

// limitGroupWrite is the store write that achieving a limit group's outcome
// needs.
type limitGroupWrite int

const (
	limitGroupWriteNone limitGroupWrite = iota
	limitGroupWritePut
	limitGroupWriteDelete
)

// planLimitGroup decides what should happen to a single limit group: the
// outcome to report, and the store write (if any) that achieving it needs. The
// outcome does not imply a write, and vice versa: a group whose limit is being
// forgotten is reported removed whether or not it had a record to delete, while
// a group whose limit is stored again unaltered is reported unchanged without a
// write.
//
// existing is the group's stored limit record, or nil if it has none. Planning
// only reads, so a store can find out whether a write is needed at all.
func planLimitGroup(existing []byte, limitG *limiter.GroupData) (limitGroupOutcome, limitGroupWrite) {
	if limitG.IsCount() {
		return planLimitGroupStore(existing, limitG.Limit())
	}

	// a time-based group derives its limit from its own name, so is never
	// stored, and naming it changes nothing: the limiter's group for it must be
	// left alone.
	if limitG.IsValid() {
		return limitGroupUnchanged, limitGroupWriteNone
	}

	// what is left is the invalid GroupData that limiter.NewCountGroupData()
	// makes of the negative limit a user gives (name:-1) to forget a group's
	// limit entirely. That has to take any record with it: the limiter vivifies
	// groups from the stored limits on demand, so a surviving record brings the
	// removed limit straight back. With no record it is still reported removed,
	// so the limiter forgets any limit it has for the group.
	if existing == nil {
		return limitGroupRemoved, limitGroupWriteNone
	}

	return limitGroupRemoved, limitGroupWriteDelete
}

// planLimitGroupStore decides the outcome and write for a limit group with a
// non-negative limit, given the value currently stored for it (nil if it has
// none).
//
// A limit stored for the first time is a change: until then the group had no
// limit, and the limiter may already be counting its jobs without one, so the
// caller must give the new limit to the limiter.
func planLimitGroupStore(existing []byte, limit int64) (limitGroupOutcome, limitGroupWrite) {
	if existing == nil {
		return limitGroupChanged, limitGroupWritePut
	}

	//nolint:gosec // limit is >= 0 here, so fits in a uint64
	if binary.BigEndian.Uint64(existing) == uint64(limit) {
		return limitGroupUnchanged, limitGroupWriteNone
	}

	return limitGroupChanged, limitGroupWritePut
}

// limitGroupOutcome describes what planLimitGroup decided for a single group.
type limitGroupOutcome int

// recordLimitGroupOutcome appends group to changed or removed as its outcome
// requires, returning both slices.
func recordLimitGroupOutcome(outcome limitGroupOutcome, group string,
	changed, removed []string,
) ([]string, []string) {
	switch outcome {
	case limitGroupRemoved:
		removed = append(removed, group)
	case limitGroupChanged:
		changed = append(changed, group)
	case limitGroupUnchanged:
	}

	return changed, removed
}
