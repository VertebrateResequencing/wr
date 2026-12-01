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

// The store's lists of its wal and checkpoint files, kept in memory so that
// its periodic work never lists its directory, whose sealed history segments
// grow it for as long as the store is used.

import "slices"

// listRecordFiles sets the store's wal and checkpoint numbers to those of the
// files in its directory. Recovery calls it once it has removed any torn wal
// file, before it deletes the files its checkpoint made redundant.
func (s *logStore) listRecordFiles() error {
	wals, err := walFileNumbers(s.dir)
	if err != nil {
		return err
	}

	ckpts, err := checkpointNumbers(s.dir)
	if err != nil {
		return err
	}

	s.walMu.Lock()
	s.walNums = wals
	s.walMu.Unlock()

	s.ckptNums = ckpts

	return nil
}

// walFiles returns the numbers of the store's wal files, ascending: those
// recovery listed and those its writer has made since, as far as
// noteWALFilesTo has noted them, but for those the store has deleted.
func (s *logStore) walFiles() []uint32 {
	s.walMu.Lock()
	defer s.walMu.Unlock()

	return slices.Clone(s.walNums)
}

// noteWALFilesTo notes that the store's writer has made every wal file after
// the last noted up to last, or, if none is noted, last. The writer makes its
// files in turn, never skipping a number (spec B2), so last, a file it has
// made, comes after every other it has made since the last noted.
func (s *logStore) noteWALFilesTo(last uint32) {
	s.walMu.Lock()
	defer s.walMu.Unlock()

	next := last
	if n := len(s.walNums); n > 0 {
		next = s.walNums[n-1] + 1
	}

	for ; next <= last; next++ {
		s.walNums = append(s.walNums, next)
	}
}

// forgetWALFiles drops gone, the numbers of wal files the store has deleted,
// from its wal numbers.
func (s *logStore) forgetWALFiles(gone []uint32) {
	s.walMu.Lock()
	defer s.walMu.Unlock()

	s.walNums = slices.DeleteFunc(s.walNums, func(n uint32) bool { return slices.Contains(gone, n) })
}
