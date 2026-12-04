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

package main

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
)

const (
	unitSecPerOp = "sec/op"

	// jobqueueSuffix ends jobqueue's import path.
	jobqueueSuffix = "/jobqueue"

	coldDetailsMaxTimeRatio  = 1.75
	coldDetailsMaxSecPerOp   = 0.005
	coldDetailsMaxBytesRatio = 3.5
	coldDetailsWhy           = "cold full-details read, bugfix 261130 item 15"
)

// boltCountsWhy is why head does not report the bbolt page, write and
// transaction counts per job of d1a4b6d7's add, update and archive benchmarks.
const boltCountsWhy = "bbolt's page, write and transaction counts per job; " +
	"the log store that replaced bbolt (spec F5) has none to count"

var coldDetailsBench = regexp.MustCompile(`^RepGroupFullDetails/[0-9]+/cold(-[0-9]+)?$`)

// A limit lets a figure the raw rule fails pass anyway, when it stays within
// the limit's bounds. It exists for a row whose slowdown against an old base
// is accepted on purpose, and must still catch a slowdown past what was
// accepted.
//
// The owner's rule (2026-12-03): speed only needs to be fast enough. A CLI
// response under about 100ms is not noticeable to a human; job-execution
// paths must not stall or error at scale; and between internal rounds the
// code must not regress on its own past speeds. So a limit bounds the ratio
// to base just above the speed the change was accepted at, and, for a time,
// the head's absolute median far below perception.
//
// The one limit is for BenchmarkRepGroupFullDetails' cold rows (bugfix
// 261130 item 15): a full-details read of a rep group's complete jobs with
// the history block cache empty. History segments are compressed and a cold
// read decompresses every block holding one of the group's records, most of
// them other groups' records, where d1a4b6d7's bbolt read its mmap without
// decompressing. Round 4 (S2 blocks, read ahead) measured cold 1.47 and 1.40
// times d1a4b6d7's time (1.07ms against 0.73ms and 2.33ms against 1.66ms per
// 100 jobs: 0.34 to 0.66ms more, far below perception), and 2.62 and 3.23
// times its B/op. B/op is what one read allocates, mostly the blocks it
// decompresses, so it grows with the blocks a read touches; the 64MiB cache
// bounds only what is kept after a read, so the B/op ratio limit is what
// bounds it. Warm reads are 53 to 55% faster than bbolt's and keep the raw
// rule, as does every other figure of these rows (allocs/op).
//
//   - sec/op passes the raw rule, or is at most 1.75 times base's with a
//     median of at most 5ms per query: a further 19 to 25% over round 4's
//     1.40 to 1.47 passes, and more fails.
//   - B/op passes the raw rule, or is at most 3.5 times base's.
type limit struct {
	pkgSuffix string
	bench     *regexp.Regexp
	unit      string
	// maxRatio is the most head's figure may be, as a multiple of base's.
	maxRatio float64
	// maxHead is the most head's figure may be, in the unit's own terms
	// (seconds for sec/op); infinite for no bound.
	maxHead float64
	why     string
}

//nolint:gochecknoglobals // A fixed table.
var limits = []limit{
	{jobqueueSuffix, coldDetailsBench, unitSecPerOp, coldDetailsMaxTimeRatio, coldDetailsMaxSecPerOp, coldDetailsWhy},
	{jobqueueSuffix, coldDetailsBench, "B/op", coldDetailsMaxBytesRatio, math.Inf(1), coldDetailsWhy},
}

// A retiredFigure is a figure base reports that head stopped reporting on
// purpose. The judge notes it, where it reports any other figure base has and
// head lacks as MISSING, which fails the gate: a renamed or dropped benchmark,
// or a harness that stopped reporting a figure, must not pass by omission.
type retiredFigure struct {
	pkgSuffix   string
	bench, unit *regexp.Regexp
	why         string
}

// retiredFigures are the figures the gate's base, d1a4b6d7, reports and head
// no longer does.
//
//nolint:gochecknoglobals // A fixed table.
var retiredFigures = []retiredFigure{
	{
		jobqueueSuffix,
		regexp.MustCompile(`^(AddJobs|UpdateJobState|ArchiveJobs)(-[0-9]+)?$`),
		regexp.MustCompile(`^bolt_(pages|writes|txns)/job$`),
		boltCountsWhy,
	},
}

// limitFor returns the limit for f's benchmark and unit, if it has one.
func limitFor(f figure) (limit, bool) {
	for _, l := range limits {
		if f.unit == l.unit && strings.HasSuffix(f.pkg, l.pkgSuffix) && l.bench.MatchString(f.bench) {
			return l, true
		}
	}

	return limit{}, false
}

// within says if f, compared on both trees, stays within l's bounds.
func (l limit) within(f figure) bool {
	return f.compared && f.base > 0 && f.head/f.base <= l.maxRatio && f.head <= l.maxHead
}

// accepted returns the ACCEPTED line for f, which failed the raw rule but is
// within l.
func (l limit) accepted(f figure) string {
	bounds := fmt.Sprintf("%.2fx base (limit %.2fx)", f.head/f.base, l.maxRatio)

	if !math.IsInf(l.maxHead, 1) {
		bounds += fmt.Sprintf(", %s (limit %s)", formatHead(f.unit, f.head), formatHead(f.unit, l.maxHead))
	}

	return fmt.Sprintf("ACCEPTED %s %s: %s (p=%s), within its limit: %s; %s",
		f.bench, f.unit, describeChange(f), f.pText, bounds, l.why)
}

// formatHead writes v in unit's terms, as a duration for sec/op.
func formatHead(unit string, v float64) string {
	if unit == unitSecPerOp {
		return time.Duration(v * float64(time.Second)).String()
	}

	return fmt.Sprintf("%g %s", v, unit)
}

// retiredFor returns the retiredFigure f is, if it is one.
func retiredFor(f figure) (retiredFigure, bool) {
	for _, r := range retiredFigures {
		if strings.HasSuffix(f.pkg, r.pkgSuffix) && r.bench.MatchString(f.bench) && r.unit.MatchString(f.unit) {
			return r, true
		}
	}

	return retiredFigure{}, false
}
