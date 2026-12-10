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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

// errNotStoreDir is ExportStore's and ReadStore's error for a path that is not
// a store directory.
var errNotStoreDir = errors.New("not a store directory")

// readStoreChunk is how many complete jobs ReadStore decodes at a time, so
// that it never holds a big store's whole history in memory.
//
//nolint:gochecknoglobals // a test makes it smaller, to read in several chunks
var readStoreChunk = 1000

// ExportStore writes a self-contained file of the stopped store at dbDir to w
// (spec E7): the tar `wr manager backup -p` writes (see backup), which a
// manager started with it as its db file restores (spec E2). It opens the
// store as openStoppedStore does.
func ExportStore(dbDir string, w io.Writer) error {
	s, err := openStoppedStore(dbDir)
	if err != nil {
		return err
	}

	return errors.Join(s.backup(w), s.close(s.ctx))
}

// ReadStore calls fn for every live then every complete job in a stopped
// manager's store, taking the store lock (dbDir + ".lock"). It opens the store
// as openStoppedStore does. Each kind of job comes in key order, a live job
// with its latest durable run state, and a key both live and complete (a job
// being re-run) comes as both. It stops at the first error fn returns, and
// returns it.
func ReadStore(dbDir string, fn func(live bool, job *Job) error) error {
	s, err := openStoppedStore(dbDir)
	if err != nil {
		return err
	}

	return errors.Join(s.underName(s.readJobs(fn)), s.close(s.ctx))
}

// openStoppedStore opens the stopped log store at dbDir for ExportStore and
// ReadStore. It takes the store lock (dbDir + ".lock") first, so if a manager
// holds it, it fails with an error wrapping ErrDBLocked after waiting
// managerDBOpenTimeout for it, and recovers the store as a manager start
// would, making no backups and deleting no wal file or checkpoint, which the
// incremental backup of the manager that runs on dbDir may still need (see
// keepRedundantFiles). A dbDir that is missing is os.Stat's error, with
// nothing created; one that is not a directory is errNotStoreDir, as is one
// with no VERSION, rather than becoming a new, empty store. A dbDir that is a
// symbolic link is opened at the path resolveDBFile gives it, as a manager
// start's is, and its errors name dbDir.
func openStoppedStore(dbDir string) (*logStore, error) {
	dbDir = cleanStorePath(dbDir)

	if err := checkStoreDir(dbDir, dbDir); err != nil {
		return nil, err
	}

	ctx := context.Background()

	lock, err := lockStore(ctx, dbDir)
	if err != nil {
		return nil, err
	}

	dir, err := resolveDBFile(dbDir)
	if err != nil {
		return nil, errors.Join(err, lock.release())
	}

	s, err := recoverLogStore(ctx, dir, dbDir, nil, keepRedundantFiles)
	if err != nil {
		return nil, errors.Join(err, lock.release())
	}

	s.lock = lock
	s.startBackground()

	return s, nil
}

// checkStoreDir returns os.Stat's error for a dir that is missing, and
// errNotStoreDir, naming the store name, for one that is not a directory or
// has no VERSION, rather than one that would become a new, empty store. Any
// entry at VERSION counts, so that one that is not a regular file, even a
// dangling symbolic link, is refused as such when the store is opened (see
// refuseStoreNamesTaken). VERSION is looked for by appending it to dir, not
// joining it, which would clean a ".." in dir as text, so it is looked for in
// the directory the kernel reaches, as dir is stat'd (see cleanStorePath).
func checkStoreDir(dir, name string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}

	if !info.IsDir() {
		return fmt.Errorf("%w: %s", errNotStoreDir, name)
	}

	if _, err = os.Lstat(dir + string(filepath.Separator) + storeVersionFile); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %s has no %s", errNotStoreDir, name, storeVersionFile)
	}

	return nil
}

// callEach calls fn with live and each of jobs in turn, stopping at the first
// error it returns.
func callEach(fn func(live bool, job *Job) error, live bool, jobs []*Job) error {
	for _, job := range jobs {
		if err := fn(live, job); err != nil {
			return err
		}
	}

	return nil
}

// readJobs calls fn for each of s's live jobs, then each of its complete jobs,
// as ReadStore says.
func (s *logStore) readJobs(fn func(live bool, job *Job) error) error {
	live, err := s.liveJobs()
	if err != nil {
		return err
	}

	if err = callEach(fn, true, live); err != nil {
		return err
	}

	for chunk := range slices.Chunk(s.historyKeys(), readStoreChunk) {
		complete, errc := s.completeJobsOf(chunk)
		if errc != nil {
			return errc
		}

		if err = callEach(fn, false, complete); err != nil {
			return err
		}
	}

	return nil
}

// historyKeys returns every key in s's history key index or its segments,
// once each, in key order.
func (s *logStore) historyKeys() []logKey {
	s.mu.RLock()
	keys := slices.Collect(maps.Keys(s.state.history))
	s.mu.RUnlock()

	segs := s.segs()

	for _, seg := range segs.segs {
		for _, e := range seg.keys {
			keys = append(keys, e.key)
		}
	}

	if segs.open != nil {
		keys = append(keys, segs.open.keys()...)
	}

	slices.SortFunc(keys, func(a, b logKey) int { return bytes.Compare(a[:], b[:]) })

	return slices.Compact(keys)
}

// completeJobsOf returns the history entry's job of each of keys, in their
// order.
func (s *logStore) completeJobsOf(keys []logKey) ([]*Job, error) {
	jobs := make([]*Job, 0, len(keys))

	err := s.viewHistoryKeys(keys, func(r *historyRead) error {
		byKey, err := r.jobs(keys)
		if err != nil {
			return err
		}

		for _, k := range keys {
			job := byKey[k]
			if job == nil {
				return fmt.Errorf("%w: complete job %s has no history entry", errStoreCorrupt, k)
			}

			jobs = append(jobs, job)
		}

		return nil
	})

	return jobs, err
}
