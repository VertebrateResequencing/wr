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
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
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

				_, err := CompactDBFileStats(dbFile)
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
		var running, outstanding, maxRunning, maxOutstanding, loadsCalled atomic.Int64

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
				raise(&maxOutstanding, outstanding.Add(1))

				defer running.Add(-1)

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
				outstanding.Add(-1)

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

		Convey("each is given to use in order, loading up to ahead at once and holding no more than that "+
			"loaded and not yet used", func() {
			So(eachInOrder(eachInOrderCount, eachInOrderAhead, load(-1), use(-1)), ShouldBeNil)
			So(used, ShouldResemble, upTo(eachInOrderCount))
			So(maxRunning.Load(), ShouldBeGreaterThan, 1)
			So(maxRunning.Load(), ShouldBeLessThanOrEqualTo, eachInOrderAhead)
			So(maxOutstanding.Load(), ShouldBeLessThanOrEqualTo, eachInOrderAhead)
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
			_, err = CompactDBFileStats(dbFile)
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

// damageCompressedLength damages the start of compressed bytes, where both
// codecs say how long their contents are, so that they do not decompress.
func damageCompressedLength(codec byte, compressed []byte) {
	for i := range 4 {
		compressed[i] ^= 0xff
	}

	So(decompressBlock(codec, compressed), ShouldNotBeNil)
}

// damageDecompressedRecords damages the last byte of compressed bytes that
// still lets them decompress, so that they decompress to records one of whose
// CRCs fails.
func damageDecompressedRecords(codec byte, compressed []byte) {
	for i := len(compressed) - 1; i >= 0; i-- {
		compressed[i] ^= 0x01

		if decompressBlock(codec, compressed) == nil {
			return
		}

		compressed[i] ^= 0x01
	}

	So("no byte of the block decompresses when damaged", ShouldBeEmpty)
}

// decompressBlock returns the error of decompressing compressed with codec.
func decompressBlock(codec byte, compressed []byte) error {
	if codec == wal.CodecS2 {
		_, err := s2.Decode(nil, compressed)

		return err
	}

	dec, err := zstd.NewReader(nil)
	So(err, ShouldBeNil)

	defer dec.Close()

	_, err = dec.DecodeAll(compressed, nil)

	return err
}
