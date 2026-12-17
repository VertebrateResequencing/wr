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

// Tests of how a history query reads record blocks (spec D3): several at once,
// ahead of the one whose records it gives, and through the store's cache of
// decompressed blocks.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/jobqueue/wal"
	"github.com/VertebrateResequencing/wr/queue"
	"github.com/klauspost/compress/s2"
	"github.com/klauspost/compress/zstd"
	. "github.com/smartystreets/goconvey/convey"
)

const (
	// blockTestJobs jobs of blockTestRepGroups RepGroups, with Cmds of
	// blockTestCmdBytes, folded fullDetailsFoldEvery at a time, make the
	// history of the tests of reading blocks: a block or two a fold.
	blockTestJobs      = 240
	blockTestRepGroups = 4
	blockTestCmdBytes  = 2048

	// blockTestSealAfter is how many of their folds go into a sealed
	// segment before the rest go into the open one.
	blockTestSealAfter = 24

	// eachInOrderCount is how many values TestEachInOrder loads, eachInOrderAhead
	// how many at once, and eachInOrderFailAt which fails, where it fails one.
	eachInOrderCount  = 200
	eachInOrderAhead  = 8
	eachInOrderFailAt = 57

	// byKeysSealedJobs is the histGrowStore size of
	// TestRetrieveCompleteJobsByKeysBlockReads, enough for its sealed segment
	// to hold several blocks, and byKeysFewJobs how many more it archives at a
	// time.
	byKeysSealedJobs = 1000
	byKeysFewJobs    = 20

	// elsewhereSealedJobs is how many jobs, with Cmds padded by
	// elsewhereCmdPad, TestAddCompleteElsewhereBlockReads seals in a segment
	// of many blocks, and elsewhereOpenJobs and elsewhereOverlayJobs how many
	// more of other rep groups it folds into the open segment and leaves
	// unfolded.
	elsewhereSealedJobs  = 10000
	elsewhereCmdPad      = 250
	elsewhereOpenJobs    = 3
	elsewhereOverlayJobs = 2

	// elsewhereTimeFactor and elsewhereTimeSlack bound the time a re-add of
	// elsewhereSealedJobs completed under another rep group may take: within
	// that multiple of a by-key read of their jobs, plus that slack. Reading
	// one block per job took over 20 times as long as the by-key read.
	elsewhereTimeFactor = 4
	elsewhereTimeSlack  = 100 * time.Millisecond
)

var (
	errEachInOrderTest = errors.New("each in order test error")
	errEachInOrderUse  = errors.New("use given another's value")
)

// mixedCodecBatches is how many batches of jobs TestHistoryMixedCodecs
// archives and folds, mixedCodecBatchJobs jobs each of mixedCodecBatchGroups
// RepGroups, the first mixedCodecZstdBatches of them written with zstd blocks.
const (
	mixedCodecBatches     = 6
	mixedCodecBatchJobs   = 40
	mixedCodecBatchGroups = 2
	mixedCodecZstdBatches = 3
)

func TestEachInOrderNoLoadAfterError(t *testing.T) {
	const (
		runs  = 200
		n     = 64
		ahead = 2
	)

	Convey("Given loads and a use, each of which can fail at the first value", t, func() {
		var failed atomic.Bool

		var loadsAfterFailure, loadsBeyondSlots atomic.Int64

		load := func(fail bool) func(i int) (int, error) {
			return func(i int) (int, error) {
				if failed.Load() {
					loadsAfterFailure.Add(1)
				}

				if i >= ahead {
					loadsBeyondSlots.Add(1)
				}

				if fail && i == 0 {
					failed.Store(true)

					return 0, errEachInOrderTest
				}

				return i, nil
			}
		}

		use := func(fail bool) func(i, v int) error {
			return func(int, int) error {
				if fail {
					failed.Store(true)

					return errEachInOrderTest
				}

				return nil
			}
		}

		Convey("a failed load's error is returned, and no load is started with a slot taking it would "+
			"have freed", func() {
			var wrongErrs int

			for range runs {
				failed.Store(false)

				if err := eachInOrder(n, ahead, load(true), use(false)); !errors.Is(err, errEachInOrderTest) {
					wrongErrs++
				}
			}

			So(wrongErrs, ShouldEqual, 0)
			So(loadsBeyondSlots.Load(), ShouldEqual, 0)
		})

		Convey("a failed use's error is returned, and no load begins after use returned it", func() {
			// With one P, a use that fails at once returns before any load
			// whose goroutine is not already running begins, so any load that
			// begins after it returned began once eachInOrder had the error.
			// (With more, a load may begin while the failing use runs.)
			procs := runtime.GOMAXPROCS(0)

			Reset(func() { runtime.GOMAXPROCS(procs) })

			runtime.GOMAXPROCS(1)

			var wrongErrs int

			for range runs {
				failed.Store(false)

				if err := eachInOrder(n, ahead, load(false), use(true)); !errors.Is(err, errEachInOrderTest) {
					wrongErrs++
				}
			}

			So(wrongErrs, ShouldEqual, 0)
			So(loadsAfterFailure.Load(), ShouldEqual, 0)
		})
	})
}

// mixedCodecHistory is TestHistoryMixedCodecs' history: of each RepGroup, the
// jobs read before they were folded, and the key and Cmd of every job.
type mixedCodecHistory struct {
	rng    *rand.Rand
	text   string
	groups []string
	want   map[string][]*Job
	keys   []string
	cmds   []string
}

// archiveAndFold adds and archives batch b's jobs, of RepGroups of its own,
// interleaved, reads each RepGroup's jobs from the overlay, then folds them.
func (h *mixedCodecHistory) archiveAndFold(ctx context.Context, s *logStore, b int) {
	jobs := make([]*Job, mixedCodecBatchJobs)
	end := time.Date(2026, 12, 3, 10, b, 0, 0, time.UTC)

	for i := range jobs {
		off := h.rng.IntN(len(h.text) - blockTestCmdBytes)
		jobs[i] = testDBJob(fmt.Sprintf("echo %d %d %s", b, i, h.text[off:off+blockTestCmdBytes]),
			fmt.Sprintf("mixed-%d-%d", b, i%mixedCodecBatchGroups))
		jobs[i].PeakRAM = i
	}

	_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
	So(err, ShouldBeNil)
	So(archiveConcurrently(s, jobs, end), ShouldBeNil)

	if h.want == nil {
		h.want = make(map[string][]*Job)
	}

	for g := range mixedCodecBatchGroups {
		group := fmt.Sprintf("mixed-%d-%d", b, g)

		got, errr := s.retrieveCompleteJobsByRepGroup(group)
		So(errr, ShouldBeNil)
		So(got, ShouldHaveLength, mixedCodecBatchJobs/mixedCodecBatchGroups)

		h.groups = append(h.groups, group)
		h.want[group] = got
	}

	for _, job := range jobs {
		h.keys = append(h.keys, job.Key())
		h.cmds = append(h.cmds, job.Cmd)
	}

	So(s.foldNow(), ShouldBeNil)
}

// so asserts that s reads each RepGroup's jobs as read before they were
// folded, and the jobs of every key likewise (matched by Cmd, as a job whose
// Key has been called holds it).
func (h *mixedCodecHistory) so(s *logStore) {
	var all []*Job

	for _, group := range h.groups {
		got, err := s.retrieveCompleteJobsByRepGroup(group)
		So(err, ShouldBeNil)
		So(got, ShouldResemble, h.want[group])

		all = append(all, got...)
	}

	byCmd := make(map[string]*Job, len(all))
	for _, job := range all {
		byCmd[job.Cmd] = job
	}

	want := make([]*Job, len(h.cmds))
	for i, cmd := range h.cmds {
		want[i] = byCmd[cmd]
	}

	got, err := s.retrieveCompleteJobsByKeys(h.keys)
	So(err, ShouldBeNil)
	So(got, ShouldResemble, want)
}

// corruptReads returns how many of the RepGroups s reads fail as corrupt,
// asserting that the rest read the jobs read before they were folded.
func (h *mixedCodecHistory) corruptReads(s *logStore) int {
	corrupt := 0

	for _, group := range h.groups {
		got, err := s.retrieveCompleteJobsByRepGroup(group)
		if errors.Is(err, errStoreCorrupt) {
			corrupt++

			continue
		}

		So(err, ShouldBeNil)
		So(got, ShouldResemble, h.want[group])
	}

	return corrupt
}

func TestHistoryMixedCodecs(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given history folded as segments of zstd blocks, as written before 2026-12-03: one sealed, "+
		"and an open one left by a close, then, reopened, folded as s2 blocks into that open segment, "+
		"sealed, and into a new open one", t, func() {
		pauseLogFolder()

		old := histBlockCodec

		Reset(func() { histBlockCodec = old })

		histBlockCodec = wal.CodecZstd

		dbFile := filepath.Join(t.TempDir(), convertDBName)
		s := openLogStoreIn(ctx, dbFile)
		h := &mixedCodecHistory{rng: rand.New(rand.NewPCG(3, 4))} //nolint:gosec // a reproducible test history
		h.text = variedCmdText(h.rng, 4*blockTestCmdBytes)

		for b := range mixedCodecBatches {
			if b == mixedCodecZstdBatches {
				So(s.close(ctx), ShouldBeNil)

				histBlockCodec = old // the default, S2
				s = openLogStoreIn(ctx, dbFile)
			}

			h.archiveAndFold(ctx, s, b)

			if b == 1 || b == 3 {
				So(s.sealNow(), ShouldBeNil)
			}
		}

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		x := s.segs()
		So(x.segs, ShouldHaveLength, 2)
		So(x.open, ShouldNotBeNil)

		zstdOnly, s2Only := []byte{wal.CodecZstd}, []byte{wal.CodecS2}

		So(segmentCodecs(dbFile, x.segs[0]), ShouldResemble, zstdOnly)
		So(segmentCodecs(dbFile, x.segs[1]), ShouldResemble, []byte{wal.CodecZstd, wal.CodecS2})
		So(segmentCodecs(dbFile, x.open.seg), ShouldResemble, s2Only)

		Convey("every RepGroup reads the jobs read before they were folded, as do their keys across "+
			"the segments, from disk and from the cache", func() {
			for range 2 {
				h.so(s)
			}

			Convey("and after a reopen", func() {
				So(s.close(ctx), ShouldBeNil)

				s = openLogStoreIn(ctx, dbFile)
				h.so(s)
			})

			Convey("and once compacted, into s2 blocks alone", func() {
				So(s.close(ctx), ShouldBeNil)

				_, err := CompactDBFileStats(dbFile, "")
				So(err, ShouldBeNil)

				s = openLogStoreIn(ctx, dbFile)
				So(s.segs().segs, ShouldHaveLength, 1)
				So(segmentCodecs(dbFile, s.segs().segs[0]), ShouldResemble, s2Only)
				h.so(s)
			})
		})

		Convey("a damaged block of either codec fails the read as corrupt and is not cached, whether its "+
			"compressed bytes do not decompress or decompress to records that fail their CRCs", func() {
			So(s.close(ctx), ShouldBeNil)

			for _, c := range []struct {
				seg    int
				damage func(codec byte, compressed []byte)
			}{
				{0, damageCompressedLength},
				{0, damageDecompressedRecords},
				{1, damageCompressedLength},
				{1, damageDecompressedRecords},
			} {
				dir := filepath.Join(t.TempDir(), "damaged")
				So(copyCrashStore(dbFile, dir), ShouldBeNil)

				seg := x.segs[c.seg]
				off := seg.blocks[len(seg.blocks)-1]

				damageSegment(dir, seg.n, func(data []byte) []byte {
					damageBlockPayload(data, off, c.damage)

					return data
				})

				d := openLogStoreIn(ctx, dir)

				for range 2 {
					So(h.corruptReads(d), ShouldBeGreaterThan, 0)
				}

				_, cached := d.segs().blocks.cached(histBlockKey{n: seg.n, off: off})
				So(cached, ShouldBeFalse)
				So(d.close(ctx), ShouldBeNil)
			}

			s = openLogStoreIn(ctx, dbFile)
		})
	})
}

// segmentCodecs returns the codecs of seg's record blocks, in dir's history,
// in the order they are first met in the segment.
func segmentCodecs(dir string, seg *histSegment) []byte {
	path, offs := histSegmentPath(dir, seg.n), seg.blocks

	if seg.open != nil {
		path += storeTmpExt

		seg.open.mu.RLock()
		offs = slices.Clone(seg.open.blocks)
		seg.open.mu.RUnlock()
	}

	data, err := os.ReadFile(path)
	So(err, ShouldBeNil)
	So(offs, ShouldNotBeEmpty)

	var codecs []byte

	for _, off := range offs {
		if c := data[off+wal.FrameHeader]; !slices.Contains(codecs, c) {
			codecs = append(codecs, c)
		}
	}

	return codecs
}

// damageBlockPayload damages the compressed bytes of the block at off in data
// with damage, given the block's codec, then makes its frame's CRC match
// again, so that only decompressing it, or checking the records it
// decompresses to, finds the damage.
func damageBlockPayload(data []byte, off uint64, damage func(codec byte, compressed []byte)) {
	lenFlags := binary.LittleEndian.Uint32(data[off:])
	payload := data[off+wal.FrameHeader : off+wal.FrameHeader+uint64(lenFlags&^(1<<31))]

	damage(payload[0], payload[1:])

	table := crc32.MakeTable(crc32.Castagnoli)
	binary.LittleEndian.PutUint32(data[off+4:], crc32.Update(crc32.Checksum(data[off:off+4], table), table, payload))
}

func TestEachInOrder(t *testing.T) {
	Convey("Given loads of varied durations", t, func() {
		var running, maxRunning, loadsCalled, earlyLoads atomic.Int64

		loaded := make([]atomic.Bool, eachInOrderCount)

		raise := func(m *atomic.Int64, v int64) {
			for {
				old := m.Load()
				if v <= old || m.CompareAndSwap(old, v) {
					return
				}
			}
		}

		load := func(failAt int) func(i int) (int, error) {
			return func(i int) (int, error) {
				loadsCalled.Add(1)
				raise(&maxRunning, running.Add(1))

				// load i may only start with the slot taking value i-ahead
				// frees, so once load i-ahead has returned: then no more than
				// ahead are loading or loaded and not yet taken. That is read
				// without a race, where a count of values loaded and not yet
				// used, decremented in use, raced the slot freed as each value
				// is taken, before use is called with it.
				if i >= eachInOrderAhead && !loaded[i-eachInOrderAhead].Load() {
					earlyLoads.Add(1)
				}

				defer running.Add(-1)
				defer loaded[i].Store(true)

				time.Sleep(time.Duration((i*7919)%5) * 100 * time.Microsecond)

				if i == failAt {
					return 0, errEachInOrderTest
				}

				return i * 3, nil
			}
		}

		var used []int

		use := func(failAt int) func(i, v int) error {
			return func(i, v int) error {
				if v != i*3 {
					return errEachInOrderUse
				}

				if i == failAt {
					return errEachInOrderTest
				}

				used = append(used, i)

				return nil
			}
		}

		Convey("each is given to use in order, loading up to ahead at once and none before the load ahead "+
			"before it has returned", func() {
			So(eachInOrder(eachInOrderCount, eachInOrderAhead, load(-1), use(-1)), ShouldBeNil)
			So(used, ShouldResemble, upTo(eachInOrderCount))
			So(maxRunning.Load(), ShouldBeGreaterThan, 1)
			So(maxRunning.Load(), ShouldBeLessThanOrEqualTo, eachInOrderAhead)
			So(earlyLoads.Load(), ShouldEqual, 0)
		})

		Convey("with ahead 1 each is loaded alone, in order", func() {
			So(eachInOrder(eachInOrderCount, 1, load(-1), use(-1)), ShouldBeNil)
			So(used, ShouldResemble, upTo(eachInOrderCount))
			So(maxRunning.Load(), ShouldEqual, 1)
		})

		for _, ahead := range []int{1, eachInOrderAhead} {
			Convey("a failed load's error is returned with ahead "+map[bool]string{true: "1", false: "8"}[ahead == 1]+
				", none after it is used, few more are loaded, and none is still loading", func() {
				err := eachInOrder(eachInOrderCount, ahead, load(eachInOrderFailAt), use(-1))
				So(err, ShouldEqual, errEachInOrderTest)
				So(used, ShouldResemble, upTo(eachInOrderFailAt))
				So(running.Load(), ShouldEqual, 0)
				So(loadsCalled.Load(), ShouldBeLessThanOrEqualTo, eachInOrderFailAt+1+ahead)
			})

			Convey("a failed use's error is returned likewise with ahead "+
				map[bool]string{true: "1", false: "8"}[ahead == 1], func() {
				err := eachInOrder(eachInOrderCount, ahead, load(-1), use(eachInOrderFailAt))
				So(err, ShouldEqual, errEachInOrderTest)
				So(used, ShouldResemble, upTo(eachInOrderFailAt))
				So(running.Load(), ShouldEqual, 0)
				So(loadsCalled.Load(), ShouldBeLessThanOrEqualTo, eachInOrderFailAt+1+ahead)
			})
		}

		Convey("nothing is loaded or used of none", func() {
			So(eachInOrder(0, eachInOrderAhead, load(-1), use(-1)), ShouldBeNil)
			So(loadsCalled.Load(), ShouldEqual, 0)
			So(used, ShouldBeEmpty)
		})
	})
}

// upTo returns 0 to n-1.
func upTo(n int) []int {
	s := make([]int, n)
	for i := range s {
		s[i] = i
	}

	return s
}

func TestHistoryBlockReads(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a RepGroup's history of varied Cmds completing among others', folded a few at a time, "+
		"the first folds sealed and the rest in the open segment", t, func() {
		pauseLogFolder()

		s, dir := openTestLogStore(t, ctx)
		seedBlockTestHistory(ctx, s)

		So(s.segs().segs, ShouldHaveLength, 1)
		So(s.segs().open, ShouldNotBeNil)

		setReadAhead := func(n int) {
			old := histReadAhead
			histReadAhead = n

			Reset(func() { histReadAhead = old })
		}

		// read reads fullDetailsRepGroup's jobs fully decoded, returning them,
		// the blocks it read, from the cache or disk, and from disk alone, then
		// the keys of their records in the order eachRecord gives them.
		read := func() ([]*Job, int64, int64, []logKey) {
			x := s.segs()
			visited, fromDisk := x.blockReads.Load(), x.blocks.reads.Load()

			jobs, err := s.retrieveCompleteJobsByRepGroup(fullDetailsRepGroup)
			So(err, ShouldBeNil)

			blocks, disk := x.blockReads.Load()-visited, x.blocks.reads.Load()-fromDisk

			var order []logKey

			err = s.viewHistory(fullDetailsRepGroup, func(r *historyRead) error {
				keys, errk := r.repGroupKeys()
				if errk != nil {
					return errk
				}

				refs := make([]histRef, 0, len(keys))

				for _, k := range keys {
					if ref, ok := r.segRef(k); ok {
						refs = append(refs, ref)
					}
				}

				return r.segs.eachRecord(refs, func(rec histJobRecord) error {
					order = append(order, rec.key)

					return nil
				})
			})
			So(err, ShouldBeNil)

			return jobs, blocks, disk, order
		}

		setReadAhead(1)
		dropHistBlocks(s)

		want, wantBlocks, _, wantOrder := read()
		So(want, ShouldHaveLength, blockTestJobs/blockTestRepGroups)
		So(wantBlocks, ShouldBeGreaterThan, blockTestSealAfter)

		dropHistBlocks(s)

		histReadAhead = 32

		Convey("reading blocks ahead gives the same jobs, and their records in the same order, reading each "+
			"block from disk once", func() {
			got, blocks, fromDisk, order := read()
			So(got, ShouldResemble, want)
			So(order, ShouldResemble, wantOrder)
			So(blocks, ShouldEqual, wantBlocks)
			So(fromDisk, ShouldEqual, wantBlocks)

			Convey("and reading them again reads no block from disk", func() {
				got, blocks, fromDisk, order = read()
				So(got, ShouldResemble, want)
				So(order, ShouldResemble, wantOrder)
				So(blocks, ShouldEqual, wantBlocks)
				So(fromDisk, ShouldEqual, 0)
			})

			Convey("and once the open segment seals, its blocks are still read from the cache", func() {
				So(s.sealNow(), ShouldBeNil)
				So(s.segs().open, ShouldBeNil)

				got, blocks, fromDisk, _ = read()
				So(got, ShouldResemble, want)
				So(blocks, ShouldEqual, wantBlocks)
				So(fromDisk, ShouldEqual, 0)
			})
		})

		Convey("a damaged block fails the read as corrupt, and is not cached", func() {
			var ref histRef

			for _, job := range want {
				if r, found := s.segs().lookup(mustLogKey(job)); found && r.seg.open == nil {
					ref = r

					break
				}
			}

			So(ref.seg, ShouldNotBeNil)

			seg := ref.seg
			damaged := seg.blocks[ref.entry.block]

			So(s.close(ctx), ShouldBeNil)

			damageSegment(dir, seg.n, func(data []byte) []byte {
				data[damaged+wal.FrameHeader+1] ^= 0xff

				return data
			})

			s = reopenDamaged(ctx, dir)

			for range 2 {
				_, err := s.retrieveCompleteJobsByRepGroup(fullDetailsRepGroup)
				So(err, ShouldWrap, errStoreCorrupt)
			}

			_, cached := s.segs().blocks.cached(histBlockKey{n: seg.n, off: damaged})
			So(cached, ShouldBeFalse)

			key := ref.entry.key.String()

			jobs, errk := s.retrieveCompleteJobsByKeys([]string{key})
			So(errk, ShouldWrap, errStoreCorrupt)
			So(jobs, ShouldBeEmpty)

			server := &Server{q: queue.New(ctx, "damaged"), db: s}

			Reset(func() { So(server.q.Destroy(), ShouldBeNil) })

			exists, errc := server.checkJobByKey(key)
			So(errc, ShouldWrap, errStoreCorrupt)
			So(exists, ShouldBeFalse)
		})
	})

	Convey("Given that history and a block cache smaller than the blocks a read of the RepGroup reads", t, func() {
		pauseLogFolder()

		old := histBlockCacheBytes
		histBlockCacheBytes = 4 * blockTestCmdBytes * fullDetailsFoldEvery

		Reset(func() { histBlockCacheBytes = old })

		s, _ := openTestLogStore(t, ctx)
		seedBlockTestHistory(ctx, s)

		c := s.segs().blocks
		fromDisk := c.reads.Load()

		want, err := s.retrieveCompleteJobsByRepGroup(fullDetailsRepGroup)
		So(err, ShouldBeNil)

		read := c.reads.Load() - fromDisk

		Convey("the cache holds no more than its size, and a second read reads again from disk what it "+
			"dropped, giving the same jobs", func() {
			So(c.size, ShouldBeLessThanOrEqualTo, histBlockCacheBytes)
			So(c.order.Len(), ShouldBeGreaterThan, 0)
			So(int64(c.order.Len()), ShouldBeLessThan, read)

			fromDisk = c.reads.Load()

			got, errr := s.retrieveCompleteJobsByRepGroup(fullDetailsRepGroup)
			So(errr, ShouldBeNil)
			So(got, ShouldResemble, want)
			So(c.reads.Load()-fromDisk, ShouldBeGreaterThan, 0)
			So(c.size, ShouldBeLessThanOrEqualTo, histBlockCacheBytes)
		})
	})

	Convey("Given that history in 3 sealed segments, read, then the store closed", t, func() {
		pauseLogFolder()

		dbFile := filepath.Join(t.TempDir(), convertDBName)
		s := openLogStoreIn(ctx, dbFile)

		folds := 0

		So(seedVariedHistory(ctx, s, blockTestJobs, blockTestRepGroups, blockTestCmdBytes, func() error {
			if err := s.foldNow(); err != nil {
				return err
			}

			if folds++; folds%(blockTestJobs/fullDetailsFoldEvery/3) == 0 {
				return s.sealNow()
			}

			return nil
		}), ShouldBeNil)
		So(histNumbers(dbFile), ShouldResemble, []uint32{1, 2, 3})

		want, err := s.retrieveCompleteJobsByRepGroup(fullDetailsRepGroup)
		So(err, ShouldBeNil)
		So(s.segs().blocks.order.Len(), ShouldBeGreaterThan, 0)

		lastOffs := s.segs().segs[2].blocks

		So(s.close(ctx), ShouldBeNil)

		Convey("compacting them into one numbered as the last, at the same offsets, the reopened store reads "+
			"the merged segment's blocks, not those it read of the one replaced", func() {
			_, err = CompactDBFileStats(dbFile, "")
			So(err, ShouldBeNil)
			So(histNumbers(dbFile), ShouldResemble, []uint32{3})

			s = openLogStoreIn(ctx, dbFile)
			defer func() { So(s.close(ctx), ShouldBeNil) }()

			So(slices.ContainsFunc(s.segs().segs[0].blocks, func(off uint64) bool {
				return slices.Contains(lastOffs, off)
			}), ShouldBeTrue)

			got, errr := s.retrieveCompleteJobsByRepGroup(fullDetailsRepGroup)
			So(errr, ShouldBeNil)
			So(got, ShouldResemble, want)
		})
	})
}

// seedBlockTestHistory gives s TestHistoryBlockReads' history: seedVariedHistory
// of blockTestJobs jobs, folded, its first blockTestSealAfter folds sealed.
func seedBlockTestHistory(ctx context.Context, s *logStore) {
	folds := 0

	So(seedVariedHistory(ctx, s, blockTestJobs, blockTestRepGroups, blockTestCmdBytes, func() error {
		if err := s.foldNow(); err != nil {
			return err
		}

		if folds++; folds == blockTestSealAfter {
			return s.sealNow()
		}

		return nil
	}), ShouldBeNil)
}

// reopenDamaged opens the log store in dir, whose segments were damaged since
// it closed, closed when the Convey block ends.
func reopenDamaged(ctx context.Context, dir string) *logStore {
	s := openLogStoreIn(ctx, dir)

	Reset(func() { So(s.close(ctx), ShouldBeNil) })

	return s
}

func TestRetrieveCompleteJobsByKeysBlockReads(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey(fmt.Sprintf("Given %d completions sealed in a segment of several blocks, %d more folded into "+
		"the open segment, and %d not yet folded", 3*byKeysSealedJobs, byKeysFewJobs, byKeysFewJobs), t, func() {
		pauseLogFolder()

		s := histGrowStore(ctx, t, byKeysSealedJobs, 1)
		openKeys := byKeysArchive(ctx, s, "bykeys-open", byKeysFewJobs)

		So(s.foldNow(), ShouldBeNil)

		overlayKeys := byKeysArchive(ctx, s, "bykeys-overlay", byKeysFewJobs)

		var sealedKeys []string

		want := make(map[string]*Job)

		for _, rg := range []string{histGrowRepGroup, histGrowOtherRepGroup, "bykeys-open", "bykeys-overlay"} {
			jobs, err := s.retrieveCompleteJobsByRepGroup(rg)
			So(err, ShouldBeNil)

			// keyed by a second read's Keys, as a job holds its Key once that
			// has been called, and the jobs read by key have not had it called
			keyed, err := s.retrieveCompleteJobsByRepGroup(rg)
			So(err, ShouldBeNil)
			So(keyed, ShouldHaveLength, len(jobs))

			for i, job := range jobs {
				key := keyed[i].Key()
				want[key] = job

				if rg == histGrowRepGroup || rg == histGrowOtherRepGroup {
					sealedKeys = append(sealedKeys, key)
				}
			}
		}

		x := s.segs()
		So(x.segs, ShouldHaveLength, 1)
		So(x.open, ShouldNotBeNil)
		So(sealedKeys, ShouldHaveLength, 3*byKeysSealedJobs)
		So(openKeys, ShouldHaveLength, byKeysFewJobs)
		So(overlayKeys, ShouldHaveLength, byKeysFewJobs)

		blocks := int64(len(x.segs[0].blocks))
		So(blocks, ShouldBeGreaterThan, 1)

		rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // a deterministic test order

		Convey("reading every sealed key reads each block of the sealed segment at most once, giving each "+
			"key's job in the keys' order", func() {
			rng.Shuffle(len(sealedKeys), func(i, j int) { sealedKeys[i], sealedKeys[j] = sealedKeys[j], sealedKeys[i] })
			dropHistBlocks(s)

			before := x.blockReads.Load()

			got, err := s.retrieveCompleteJobsByKeys(sealedKeys)
			So(err, ShouldBeNil)
			So(x.blockReads.Load()-before, ShouldBeLessThanOrEqualTo, blocks)
			soByKeys(got, want, sealedKeys)
		})

		Convey("keys of sealed, open and unfolded entries, keys with no entry, and repeated keys, in mixed "+
			"order, give the job of each key with an entry, each time it is given, in the keys' order", func() {
			never := testDBJob("echo never archived", "bykeys-never").Key()
			keys := slices.Concat(sealedKeys[:byKeysFewJobs], openKeys, overlayKeys,
				[]string{never, sealedKeys[0], openKeys[0], overlayKeys[0], never})
			rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })

			got, err := s.retrieveCompleteJobsByKeys(keys)
			So(err, ShouldBeNil)
			soByKeys(got, want, keys)
			So(got, ShouldHaveLength, len(keys)-2)

			for _, key := range []string{sealedKeys[0], openKeys[0], overlayKeys[0]} {
				var twice []*Job

				for _, job := range got {
					if job.Key() == key {
						twice = append(twice, job)
					}
				}

				So(twice, ShouldHaveLength, 2)
				So(twice[0], ShouldNotPointTo, twice[1])
			}
		})

		plant := func(key string, version byte) {
			k, err := parseLogKey(key)
			So(err, ShouldBeNil)

			ref, found := x.lookup(k)
			So(found, ShouldBeTrue)
			So(ref.seg.open, ShouldBeNil)

			plantRecordVersion(x, ref, version)
			dropHistBlocks(s)
		}

		Convey("a sealed entry that cannot be decoded is skipped, the others returned", func() {
			plant(sealedKeys[1], 0)

			keys := []string{sealedKeys[0], sealedKeys[1], openKeys[0], overlayKeys[0], sealedKeys[2]}

			got, err := s.retrieveCompleteJobsByKeys(keys)
			So(err, ShouldBeNil)
			soByKeys(got, want, slices.Delete(slices.Clone(keys), 1, 2))
		})

		Convey("a sealed entry written by a newer release fails the read, not skipped", func() {
			plant(sealedKeys[1], flatVersion+1)

			got, err := s.retrieveCompleteJobsByKeys([]string{sealedKeys[0], sealedKeys[1], overlayKeys[0]})
			So(err, ShouldWrap, errStoreVersionTooNew)
			So(got, ShouldBeEmpty)
		})

		Convey("a failure to read a block or an unfolded entry is returned, not taken for the key having no "+
			"entry or one that cannot be decoded", func() {
			dropHistBlocks(s)

			var inHistory atomic.Bool

			restore := wal.SetTestReadHook(func(name string) error {
				history := strings.HasSuffix(name, histFileExt) || strings.HasSuffix(name, histFileExt+storeTmpExt)
				if history == inHistory.Load() {
					return syscall.EIO
				}

				return nil
			})

			Reset(restore)

			for _, history := range []bool{true, false} {
				inHistory.Store(history)

				got, err := s.retrieveCompleteJobsByKeys([]string{sealedKeys[0], overlayKeys[0], openKeys[0]})
				So(err, ShouldWrap, syscall.EIO)
				So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
				So(got, ShouldBeEmpty)
			}
		})
	})
}

// byKeysArchive adds and archives n jobs of repGroup in s, returning their
// keys.
func byKeysArchive(ctx context.Context, s *logStore, repGroup string, n int) []string {
	return jobKeys(archiveCompleted(ctx, s, repGroup, "", n))
}

// soByKeys asserts that got are the jobs in want of each of keys that has one,
// in keys' order.
func soByKeys(got []*Job, want map[string]*Job, keys []string) {
	var wantKeys []string

	var wantJobs []*Job

	for _, key := range keys {
		if job, ok := want[key]; ok {
			wantKeys = append(wantKeys, key)
			wantJobs = append(wantJobs, job)
		}
	}

	// asserted first, as a job holds its Key once that has been called
	So(got, ShouldResemble, wantJobs)
	So(jobKeys(got), ShouldResemble, wantKeys)
}

func TestAddCompleteElsewhereBlockReads(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	const (
		sealedRG  = "elsewhere-a"
		addRG     = "elsewhere-b"
		openRG    = "elsewhere-c"
		overlayRG = "elsewhere-d"
	)

	Convey(fmt.Sprintf("Given %d completions of %s, one also looked up under %s, and %d of %s sealed in a "+
		"segment of several blocks, %d of %s folded into the open segment, and %d of %s not yet folded",
		elsewhereSealedJobs, sealedRG, addRG, byKeysFewJobs, addRG, elsewhereOpenJobs, openRG, elsewhereOverlayJobs,
		overlayRG), t, func() {
		pauseLogFolder()

		s := openLogStoreIn(ctx, t.TempDir())

		Reset(func() { So(s.close(ctx), ShouldBeNil) })

		sealed := archiveCompleted(ctx, s, sealedRG, strings.Repeat("x", elsewhereCmdPad), elsewhereSealedJobs)
		own := archiveCompleted(ctx, s, addRG, "", byKeysFewJobs)

		linked := sealed[7]
		So(s.storeRepGroupLookups(ctx, underRepGroup([]*Job{linked}, addRG)), ShouldBeNil)

		So(s.foldNow(), ShouldBeNil)
		So(s.sealNow(), ShouldBeNil)

		open := archiveCompleted(ctx, s, openRG, "", elsewhereOpenJobs)

		So(s.foldNow(), ShouldBeNil)

		overlay := archiveCompleted(ctx, s, overlayRG, "", elsewhereOverlayJobs)

		x := s.segs()
		So(x.segs, ShouldHaveLength, 1)
		So(x.open, ShouldNotBeNil)

		blocks := int64(len(x.segs[0].blocks))
		So(blocks, ShouldBeGreaterThan, 1)

		Convey("re-adding every sealed job of "+sealedRG+" under "+addRG+" reads each block of the segment at "+
			"most once, in a small multiple of the time a by-key read of their jobs takes, and counts each as "+
			"completed under "+sealedRG+" but the one looked up under "+addRG, func() {
			readd := underRepGroup(sealed, addRG)
			keys := jobKeys(readd)

			dropHistBlocks(s)

			start := time.Now()
			got, err := s.retrieveCompleteJobsByKeys(keys)
			byKeys := time.Since(start)

			So(err, ShouldBeNil)
			So(got, ShouldHaveLength, len(keys))

			dropHistBlocks(s)

			before := x.blockReads.Load()
			start = time.Now()
			stored, err := s.storeNewJobsGuarded(ctx, readd, true, nil)
			took := time.Since(start)

			So(err, ShouldBeNil)
			So(x.blockReads.Load()-before, ShouldBeLessThanOrEqualTo, blocks)
			So(took, ShouldBeLessThan, elsewhereTimeFactor*byKeys+elsewhereTimeSlack)
			So(stored.jobsToQueue, ShouldBeEmpty)
			So(utcDuplicates(stored.alreadyAdded), ShouldResemble, DuplicateBreakdown{
				Complete:             elsewhereSealedJobs,
				CompleteSameRepGroup: 1,
				OtherRepGroups: []DuplicateRepGroup{{RepGroup: sealedRG, Count: elsewhereSealedJobs - 1,
					LastCompleted: sealed[elsewhereSealedJobs-1].EndTime}},
			})
		})

		Convey("re-adding, in mixed order under "+addRG+", sealed, open and unfolded jobs of other rep groups, "+
			"one twice, sealed ones of "+addRG+", sealed ones of "+sealedRG+" looked up under "+addRG+" before "+
			"and after the seal, a live job and a new one, counts each complete one under the rep group it "+
			"completed under, or "+addRG+" if looked up under it, and keeps the rest",
			func() {
				looked := sealed[1]
				So(s.storeRepGroupLookups(ctx, underRepGroup([]*Job{looked}, addRG)), ShouldBeNil)

				live := testDBJob("echo elsewhere live", "elsewhere-live")
				_, err := s.storeNewJobsGuarded(ctx, []*Job{live}, false, nil)
				So(err, ShouldBeNil)

				fresh := testDBJob("echo elsewhere new", addRG)
				others := sealed[2:7]
				mix := slices.Concat(others, others[:1], own, []*Job{looked, linked}, open, overlay, []*Job{live, fresh})
				readd := underRepGroup(mix, addRG)

				rng := rand.New(rand.NewPCG(3, 4)) //nolint:gosec // a deterministic test order
				rng.Shuffle(len(readd), func(i, j int) { readd[i], readd[j] = readd[j], readd[i] })

				var kept []string

				for _, job := range readd {
					if key := job.Key(); key == live.Key() || key == fresh.Key() {
						kept = append(kept, key)
					}
				}

				stored, err := s.storeNewJobsGuarded(ctx, readd, true, nil)
				So(err, ShouldBeNil)
				So(jobKeys(stored.jobsToQueue), ShouldResemble, kept)
				So(utcDuplicates(stored.alreadyAdded), ShouldResemble, DuplicateBreakdown{
					Complete:             len(mix) - 2,
					CompleteSameRepGroup: len(own) + 2,
					OtherRepGroups: []DuplicateRepGroup{
						{RepGroup: sealedRG, Count: len(others) + 1, LastCompleted: others[len(others)-1].EndTime},
						{RepGroup: openRG, Count: len(open), LastCompleted: open[len(open)-1].EndTime},
						{RepGroup: overlayRG, Count: len(overlay), LastCompleted: overlay[len(overlay)-1].EndTime},
					},
				})
			})

		Convey("a sealed job of "+sealedRG+" run again and completed under another rep group, not yet folded, "+
			"re-added under "+addRG+" counts as completed under the rep group of that newer entry", func() {
			const rerunRG = "elsewhere-rerun"

			rerun := underRepGroup(sealed[8:9], rerunRG)
			_, err := s.storeNewJobsGuarded(ctx, rerun, false, nil)
			So(err, ShouldBeNil)

			rerun[0].State, rerun[0].Exited = JobStateComplete, true
			rerun[0].EndTime = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
			rerun[0].StartTime = rerun[0].EndTime.Add(-time.Minute)
			So(archiveJobsInStore(s, rerun), ShouldBeNil)

			stored, err := s.storeNewJobsGuarded(ctx, underRepGroup(sealed[8:9], addRG), true, nil)
			So(err, ShouldBeNil)
			So(utcDuplicates(stored.alreadyAdded), ShouldResemble, DuplicateBreakdown{
				Complete:       1,
				OtherRepGroups: []DuplicateRepGroup{{RepGroup: rerunRG, Count: 1, LastCompleted: rerun[0].EndTime}},
			})
		})

		plant := func(job *Job, version byte) {
			k, err := parseLogKey(job.Key())
			So(err, ShouldBeNil)

			ref, found := x.lookup(k)
			So(found, ShouldBeTrue)
			So(ref.seg.open, ShouldBeNil)

			plantRecordVersion(x, ref, version)
			dropHistBlocks(s)
		}

		Convey("a sealed entry that cannot be decoded fails a re-add under another rep group, which reads it, "+
			"but not one under its own, which does not", func() {
			plant(sealed[1], 0)

			_, err := s.storeNewJobsGuarded(ctx, underRepGroup(sealed[:3], addRG), true, nil)
			So(err, ShouldWrap, errFlatMalformed)

			stored, err := s.storeNewJobsGuarded(ctx, underRepGroup(sealed[:3], sealedRG), true, nil)
			So(err, ShouldBeNil)
			So(stored.alreadyAdded, ShouldResemble, DuplicateBreakdown{Complete: 3, CompleteSameRepGroup: 3})
		})

		Convey("a sealed entry written by a newer release fails a re-add under another rep group", func() {
			plant(sealed[1], flatVersion+1)

			_, err := s.storeNewJobsGuarded(ctx, underRepGroup(sealed[:3], addRG), true, nil)
			So(err, ShouldWrap, errStoreVersionTooNew)
		})

		Convey("a failure to read a block or an unfolded entry fails a re-add under another rep group, not "+
			"taken for the entry being damaged", func() {
			dropHistBlocks(s)

			var inHistory atomic.Bool

			restore := wal.SetTestReadHook(func(name string) error {
				history := strings.HasSuffix(name, histFileExt) || strings.HasSuffix(name, histFileExt+storeTmpExt)
				if history == inHistory.Load() {
					return syscall.EIO
				}

				return nil
			})

			Reset(restore)

			for _, c := range []struct {
				history bool
				job     *Job
			}{{true, sealed[0]}, {false, overlay[0]}} {
				inHistory.Store(c.history)

				_, err := s.storeNewJobsGuarded(ctx, underRepGroup([]*Job{sealed[2], c.job}, addRG), true, nil)
				So(err, ShouldWrap, syscall.EIO)
				So(errors.Is(err, errStoreCorrupt), ShouldBeFalse)
			}
		})

		Convey("a failure to read the postings of the re-add's rep group fails it, though the entry's block "+
			"is cached", func() {
			_, err := s.retrieveCompleteJobsByKeys([]string{sealed[0].Key()})
			So(err, ShouldBeNil)

			dropHistFooters(s)

			restore := wal.SetTestReadHook(func(name string) error {
				if strings.HasSuffix(name, histFileExt) {
					return syscall.EIO
				}

				return nil
			})

			Reset(restore)

			_, err = s.storeNewJobsGuarded(ctx, underRepGroup(sealed[:1], addRG), true, nil)
			So(err, ShouldWrap, syscall.EIO)
		})
	})
}

// archiveCompleted adds and archives n jobs of repGroup in s, with Cmds ending
// in pad, the ith ending i seconds after the same time for every repGroup,
// returning them.
func archiveCompleted(ctx context.Context, s *logStore, repGroup, pad string, n int) []*Job {
	jobs := make([]*Job, n)
	end := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

	for i := range jobs {
		jobs[i] = testDBJob(fmt.Sprintf("echo %s %d%s", repGroup, i, pad), repGroup)
	}

	_, err := s.storeNewJobsGuarded(ctx, jobs, false, nil)
	So(err, ShouldBeNil)

	for i, job := range jobs {
		job.State, job.Exited = JobStateComplete, true
		job.EndTime = end.Add(time.Duration(i) * time.Second)
		job.StartTime = job.EndTime.Add(-time.Minute)
	}

	So(archiveJobsInStore(s, jobs), ShouldBeNil)

	return jobs
}

// underRepGroup returns a job of each of jobs' Cmds, so of its key, of
// repGroup.
func underRepGroup(jobs []*Job, repGroup string) []*Job {
	under := make([]*Job, len(jobs))
	for i, job := range jobs {
		under[i] = testDBJob(job.Cmd, repGroup)
	}

	return under
}

// utcDuplicates returns d with each LastCompleted in UTC, so that it compares
// equal to one of the same instant however it was decoded.
func utcDuplicates(d DuplicateBreakdown) DuplicateBreakdown {
	d.OtherRepGroups = slices.Clone(d.OtherRepGroups)
	for i := range d.OtherRepGroups {
		d.OtherRepGroups[i].LastCompleted = d.OtherRepGroups[i].LastCompleted.UTC()
	}

	return d
}

// plantRecordVersion rewrites the block of x's sealed segment holding the
// record ref names, with that record's flat spec cut to a version byte and its
// run state dropped: version 0 makes a record that parses but whose job cannot
// be decoded, and a version above flatVersion one written by a newer release.
// It recompresses the block with zstd, which compresses these records much
// smaller than S2, the default, so that it fits where the block was.
func plantRecordVersion(x *histIndex, ref histRef, version byte) {
	path := histSegmentPath(x.dir, ref.seg.n)

	data, err := os.ReadFile(path)
	So(err, ShouldBeNil)

	off := ref.seg.blockOff(ref.entry.block)
	frameLen := wal.FrameHeader + uint64(binary.LittleEndian.Uint32(data[off:])&^(1<<31))
	payload := data[off+wal.FrameHeader : off+frameLen]
	So(payload[0], ShouldEqual, wal.CodecS2)

	plain, err := decompressedBlock(payload[0], payload[1:])
	So(err, ShouldBeNil)

	var frames []byte

	So(wal.EachRecord(plain, wal.Ref{}, func(r wal.Ref, rec []byte) error {
		if r.Idx == ref.entry.idx {
			parsed, errp := parseHistJobRecord(rec)
			So(errp, ShouldBeNil)
			So(parsed.key, ShouldEqual, ref.entry.key)

			rec = append(binary.AppendUvarint(slices.Clone(rec[:histRecHeader]), 1), version)
		}

		frames = wal.AppendFrame(frames, rec)

		return nil
	}), ShouldBeNil)

	block, err := wal.AppendBlock(nil, wal.CodecZstd, frames)
	So(err, ShouldBeNil)
	So(uint64(len(block)), ShouldBeLessThanOrEqualTo, frameLen)

	copy(data[off:], block)
	So(os.WriteFile(path, data, dbFilePermission), ShouldBeNil)
}

// dropHistFooters empties s's cache of history segment footer sections.
func dropHistFooters(s *logStore) {
	c := s.segs().footers

	c.mu.Lock()
	defer c.mu.Unlock()

	c.order.Init()
	clear(c.byN)
	c.size = 0
}

// damageCompressedLength damages the start of compressed bytes, where both
// codecs say how long their contents are, so that they do not decompress.
func damageCompressedLength(codec byte, compressed []byte) {
	for i := range 4 {
		compressed[i] ^= 0xff
	}

	So(decompressBlock(codec, compressed), ShouldNotBeNil)
}

// damageDecompressedRecords damages the last byte of compressed bytes that
// still lets them decompress, to bytes other than the original's, so that they
// decompress to records one of whose CRCs fails. A flip that decompresses to
// the original bytes (a bit compression ignores) is undone and the search goes
// on.
func damageDecompressedRecords(codec byte, compressed []byte) {
	orig, err := decompressedBlock(codec, compressed)
	So(err, ShouldBeNil)

	for i := len(compressed) - 1; i >= 0; i-- {
		compressed[i] ^= 0x01

		if got, errd := decompressedBlock(codec, compressed); errd == nil && !bytes.Equal(got, orig) {
			return
		}

		compressed[i] ^= 0x01
	}

	So("no byte of the block decompresses to other bytes when damaged", ShouldBeEmpty)
}

// decompressBlock returns the error of decompressing compressed with codec.
func decompressBlock(codec byte, compressed []byte) error {
	_, err := decompressedBlock(codec, compressed)

	return err
}

// decompressedBlock returns compressed decompressed with codec.
func decompressedBlock(codec byte, compressed []byte) ([]byte, error) {
	if codec == wal.CodecS2 {
		return s2.Decode(nil, compressed)
	}

	dec, err := zstd.NewReader(nil)
	So(err, ShouldBeNil)

	defer dec.Close()

	return dec.DecodeAll(compressed, nil)
}
