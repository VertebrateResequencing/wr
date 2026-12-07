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
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/jobqueue/scheduler"
)

// reqStatLoadHook, if not nil, is called at the start of each load of a
// ReqGroup's learned requirements; a non-nil error fails the load. It is a test
// seam, nil in production.
//
//nolint:gochecknoglobals // a test seam, nil in production
var reqStatLoadHook func(reqGroup string) error

// reqStatValueDigits is the width of the value in a sample's key (see
// reqStatKey), wide enough for any int64.
const reqStatValueDigits = 20

// reqStatEntry is one ReqGroup's cached learned requirements and the state of
// their loading.
type reqStatEntry struct {
	rec       *scheduler.Requirements // last loaded; nil if never loaded
	gen       uint64                  // incremented by invalidate
	loadedGen uint64                  // gen when rec's load started
	loaded    bool
	loadStart time.Time // when the last load started; zero if none has
	loading   bool
}

// current reports whether e was loaded and not invalidated since that load
// started.
func (e *reqStatEntry) current() bool {
	return e.loaded && e.loadedGen == e.gen
}

// reqStatLoad reads a ReqGroup's learned requirements from a store's samples.
type reqStatLoad func(reqGroup string) (*scheduler.Requirements, error)

// reqStatCache holds each ReqGroup's learned requirements, as
// recommendedReqForGroup computed them from the store's learned samples.
// Entries are never evicted (production has about 130 ReqGroups).
type reqStatCache struct {
	mu       sync.Mutex
	entries  map[string]*reqStatEntry
	interval time.Duration  // least time between load starts for one ReqGroup
	wg       sync.WaitGroup // loads started by refreshReqGroupRecsLater
	closed   bool

	// changes is a stamp that a load increments whenever it changes some
	// ReqGroup's learnedReqs. It starts at 1, so it never equals a Job's
	// preparedStamp of 0.
	changes atomic.Uint32
}

// newReqStatCache returns an empty reqStatCache with its changes stamp at 1.
func newReqStatCache() *reqStatCache {
	c := &reqStatCache{entries: make(map[string]*reqStatEntry)}
	c.changes.Store(1)

	return c
}

// loadInto does the load startLoadLocked marked e as doing, for gen, with c.mu
// not held, then stores the result in e and returns e's value.
func (c *reqStatCache) loadInto(reqGroup string, e *reqStatEntry, gen uint64,
	load reqStatLoad,
) *scheduler.Requirements {
	rec, err := load(reqGroup)

	c.mu.Lock()
	defer c.mu.Unlock()

	e.loading = false

	if err != nil {
		clog.Debug(context.Background(), "loading learned requirements failed", "reqgroup", reqGroup, "err", err)

		return e.rec
	}

	if learnedReqsOf(rec) != learnedReqsOf(e.rec) {
		c.changes.Add(1)
	}

	e.rec, e.loadedGen, e.loaded = rec, gen, true

	return rec
}

// startLoadLocked reports whether a load of e is due: e is not current, no
// load of it is in flight, and the last one started at least c.interval ago.
// If so it marks e loading and returns the gen the load is for. c.mu must be
// held.
func (c *reqStatCache) startLoadLocked(e *reqStatEntry) (uint64, bool) {
	if e.current() || e.loading || (!e.loadStart.IsZero() && time.Since(e.loadStart) < c.interval) {
		return 0, false
	}

	e.loading = true
	e.loadStart = time.Now()

	return e.gen, true
}

// close stops refreshReqGroupRecsLater starting loads and waits for those it
// started.
func (c *reqStatCache) close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()

	c.wg.Wait()
}

// entryLocked returns reqGroup's entry, creating it if needed. c.mu must be
// held.
func (c *reqStatCache) entryLocked(reqGroup string) *reqStatEntry {
	e, ok := c.entries[reqGroup]
	if !ok {
		e = &reqStatEntry{}
		c.entries[reqGroup] = e
	}

	return e
}

// invalidate increments reqGroup's entry's gen, so its loaded value is no
// longer current.
func (c *reqStatCache) invalidate(reqGroup string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.entryLocked(reqGroup).gen++
}

// compareReqStatValues orders sample values as their keys sort (see
// reqStatKey): by value if neither is negative.
func compareReqStatValues(a, b int) int {
	if a >= 0 && b >= 0 {
		return cmp.Compare(a, b)
	}

	return bytes.Compare(reqStatKey("", a), reqStatKey("", b))
}

// reqStatKey returns the key a learned-requirement sample of val for reqGroup
// had in the bbolt store's buckets, so that a req group's samples sort
// together, by value for values that are not negative. The store sorts samples
// in that key order (compareReqStatValues).
func reqStatKey(reqGroup string, val int) []byte {
	return fmt.Appendf(nil, "%s%s%*d", reqGroup, dbDelimiter, reqStatValueDigits, val)
}

// cached returns reqGroup's last loaded learned requirements (nil if never
// loaded) and whether they are current: loaded, and not invalidated since the
// load started. It does no database I/O and is safe under the queue lock.
func (c *reqStatCache) cached(reqGroup string) (*scheduler.Requirements, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	e := c.entryLocked(reqGroup)

	return e.rec, e.current()
}

// refresh loads reqGroup's learned requirements with load if they are not
// current, the last load started at least interval ago, and no load is in
// flight; otherwise it loads nothing. It returns the cached value afterwards,
// which after a failed load is the previous value.
func (c *reqStatCache) refresh(reqGroup string, load reqStatLoad) *scheduler.Requirements {
	c.mu.Lock()
	e := c.entryLocked(reqGroup)
	gen, due := c.startLoadLocked(e)
	rec := e.rec
	c.mu.Unlock()

	if !due {
		return rec
	}

	return c.loadInto(reqGroup, e, gen, load)
}

// refreshLater is refresh in a goroutine tracked by wg, started only when a
// load is due. It does nothing once the cache has started closing.
func (c *reqStatCache) refreshLater(reqGroup string, load reqStatLoad) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return
	}

	e := c.entryLocked(reqGroup)

	gen, due := c.startLoadLocked(e)
	if !due {
		return
	}

	c.wg.Go(func() { c.loadInto(reqGroup, e, gen, load) })
}

// warm calls refresh once for each distinct ReqGroup of jobs.
func (c *reqStatCache) warm(jobs []*Job, load reqStatLoad) {
	seen := make(map[string]bool)

	for _, job := range jobs {
		job.RLock()
		reqGroup := job.ReqGroup
		job.RUnlock()

		if seen[reqGroup] {
			continue
		}

		seen[reqGroup] = true

		c.refresh(reqGroup, load)
	}
}

// loadLearnedReqsWith returns reqGroup's learned requirements, with stat giving
// the recommendation, rounded to round, of reqGroup's samples of kind: RAM as
// stat gives it, disk in GB rounded up, and time in seconds. A ReqGroup with no
// stats gets zero RAM, disk and time.
func loadLearnedReqsWith(reqGroup string, secRound, mbRound int,
	stat func(kind histSampleKind, round int) (int, error),
) (*scheduler.Requirements, error) {
	if reqStatLoadHook != nil {
		if err := reqStatLoadHook(reqGroup); err != nil {
			return nil, err
		}
	}

	recm, err := stat(histSampleRAM, mbRound)
	if err != nil {
		return nil, err
	}

	recd, err := stat(histSampleDisk, mbRound)
	if err != nil {
		return nil, err
	}

	recs, err := stat(histSampleSecs, secRound)
	if err != nil {
		return nil, err
	}

	return &scheduler.Requirements{
		RAM:     max(recm, 0),
		Disk:    mbToRoundedUpGB(recd),
		DiskSet: true,
		Time:    time.Duration(max(recs, 0)) * time.Second,
	}, nil
}

// mbToRoundedUpGB returns mb in GB, rounded up; 0 if mb is not positive.
func mbToRoundedUpGB(mb int) int {
	if mb <= 0 {
		return 0
	}

	return int(math.Ceil(float64(mb) / float64(mbPerGB)))
}

// mergeReqStatValues returns the distinct values of each of values, in the
// order the bbolt store's keys of samples sorted in (see reqStatKey).
func mergeReqStatValues(values ...[]int) []int {
	merged := slices.SortedFunc(slices.Values(slices.Concat(values...)), compareReqStatValues)

	return slices.Compact(merged)
}

// cachedReqGroupRecs returns reqGroup's last loaded learned requirements (nil
// if never loaded) and whether they are current. It does no I/O.
func (s *logStore) cachedReqGroupRecs(reqGroup string) (*scheduler.Requirements, bool) {
	return s.reqStats.cached(reqGroup)
}

// refreshReqGroupRecs loads reqGroup's learned requirements if they are not
// current (the folder invalidates them as it folds new samples), the last load
// started at least the refresh interval ago, and no load is in flight; it
// returns the cached value afterwards.
func (s *logStore) refreshReqGroupRecs(reqGroup string) *scheduler.Requirements {
	return s.reqStats.refresh(reqGroup, s.loadReqGroupRecs)
}

// refreshReqGroupRecsLater is refreshReqGroupRecs in the background, started
// only when a load is due, and not once the store has started closing. As the
// bbolt store's did, it takes no context.
//
//nolint:contextcheck,nolintlint // see above
func (s *logStore) refreshReqGroupRecsLater(reqGroup string) {
	s.reqStats.refreshLater(reqGroup, s.loadReqGroupRecs)
}

// warmReqGroupRecs calls refreshReqGroupRecs once for each distinct ReqGroup of
// jobs.
//
//nolint:contextcheck,nolintlint // as refreshReqGroupRecsLater
func (s *logStore) warmReqGroupRecs(jobs []*Job) {
	s.reqStats.warm(jobs, s.loadReqGroupRecs)
}

// reqStatChanges returns the learned-requirements cache's change stamp.
func (s *logStore) reqStatChanges() uint32 {
	return s.reqStats.changes.Load()
}

// setReqStatRefreshInterval sets the least time between loads of one ReqGroup's
// learned requirements.
func (s *logStore) setReqStatRefreshInterval(d time.Duration) {
	s.reqStats.interval = d
}

// setRecRounding sets the rounding, in seconds and MBs, of recommended reserve
// times and memory/disk.
func (s *logStore) setRecRounding(secRound, mbRound int) {
	s.recSecRound = secRound
	s.recMBRound = mbRound
}

// loadReqGroupRecs reads reqGroup's learned requirements from the samples
// history holds: those of the sealed segments and those the folder has
// published of the open one, each distinct value once, in the order the
// bbolt store's keys sorted them in (see reqStatKey).
func (s *logStore) loadReqGroupRecs(reqGroup string) (*scheduler.Requirements, error) {
	secRound := recommendationRound(s.recSecRound, RecSecRound)
	mbRound := recommendationRound(s.recMBRound, RecMBRound)

	return loadLearnedReqsWith(reqGroup, secRound, mbRound, func(kind histSampleKind, round int) (int, error) {
		// taken as each kind is read, once the load has begun (see
		// loadLearnedReqsWith), so that it reads every sample published before
		// then, as the invalidation that made it due expects. The open
		// segment's samples are read before the segment index, the reverse of
		// the order a seal publishes them in (the index, then cleared open
		// samples; see sealOpen), so that a load racing a seal reads the
		// sealed segment's samples in one or the other, perhaps both, which
		// the merge reads once. A fold changes only the open samples, so the
		// order does not matter to it.
		open := s.openSampled()

		callHook(&logReqStatReadHook)

		segs := s.segs()

		w := newReqStatWindow()
		for _, v := range mergeReqStatValues(segs.sampleValues(reqGroup, kind), open.values(reqGroup, kind)) {
			w.add(v)
		}

		return roundRecommendation(w.recommendation, w.maxVal, round), nil
	})
}
