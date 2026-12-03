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
	"strings"
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

const (
	jobqueuePkg   = "pkg: github.com/VertebrateResequencing/wr/jobqueue\n"
	cold1400      = "RepGroupFullDetails/1400/cold-8"
	cold20480     = "RepGroupFullDetails/20480/cold-8"
	warm1400      = "RepGroupFullDetails/1400/warm-8"
	warm20480     = "RepGroupFullDetails/20480/warm-8"
	coldDetailsOf = "; cold full-details read, bugfix 261130 item 15"
)

func TestColdFullDetailsLimitOnRound4(t *testing.T) {
	Convey("Given round 4's recorded run, which the raw rule failed on the cold full-details rows alone", t, func() {
		So(recordedRegressions("item15-r4"), ShouldResemble, []string{
			"REGRESSION " + cold1400 + " sec/op: +47.02% (p=0.000)",
			"REGRESSION " + cold20480 + " sec/op: +40.01% (p=0.000)",
			"REGRESSION " + cold1400 + " B/op: +162.03% (p=0.000)",
			"REGRESSION " + cold20480 + " B/op: +223.45% (p=0.000)",
		})

		lines := judgeCase("item15-r4")

		Convey("nothing regresses, and each of those rows is accepted within its limit", func() {
			So(withPrefix(lines, "REGRESSION "), ShouldBeEmpty)
			So(withPrefix(lines, "ACCEPTED "), ShouldResemble, []string{
				"ACCEPTED " + cold1400 + " sec/op: +47.02% (p=0.000), within its limit: " +
					"1.47x base (limit 1.75x), 1.06975ms (limit 5ms)" + coldDetailsOf,
				"ACCEPTED " + cold20480 + " sec/op: +40.01% (p=0.000), within its limit: " +
					"1.40x base (limit 1.75x), 2.325042ms (limit 5ms)" + coldDetailsOf,
				"ACCEPTED " + cold1400 + " B/op: +162.03% (p=0.000), within its limit: " +
					"2.62x base (limit 3.50x)" + coldDetailsOf,
				"ACCEPTED " + cold20480 + " B/op: +223.45% (p=0.000), within its limit: " +
					"3.23x base (limit 3.50x)" + coldDetailsOf,
			})
		})
	})
}

func TestColdFullDetailsLimitFailsRealSlowdowns(t *testing.T) {
	for _, c := range []struct {
		name, why string
		want      []string
		accepted  int
	}{
		{
			"item15-cold-30pc-slower", "cold reads 30% slower than round 4's, past 1.75 times base",
			[]string{
				"REGRESSION " + cold1400 + " sec/op: +91.13% (p=0.000)",
				"REGRESSION " + cold20480 + " sec/op: +82.02% (p=0.000)",
			},
			2,
		},
		{
			"item15-cold-x2", "cold reads twice as slow as round 4's",
			[]string{
				"REGRESSION " + cold1400 + " sec/op: +194.05% (p=0.000)",
				"REGRESSION " + cold20480 + " sec/op: +180.02% (p=0.000)",
			},
			2,
		},
		{
			"item15-warm-15pc-slower", "warm reads 15% slower than base's, which have no limit",
			[]string{
				"REGRESSION " + warm1400 + " sec/op: +15.00% (p=0.000)",
				"REGRESSION " + warm20480 + " sec/op: +15.00% (p=0.000)",
			},
			4,
		},
		{
			"item15-cold-bytes-40pc-more", "cold reads allocating 40% more than round 4's, past 3.5 times base",
			[]string{
				"REGRESSION " + cold1400 + " B/op: +266.84% (p=0.000)",
				"REGRESSION " + cold20480 + " B/op: +352.83% (p=0.000)",
			},
			2,
		},
		{
			"item15-cold-over-5ms", "20KB cold reads at round 4's ratio but a median over 5ms",
			[]string{"REGRESSION " + cold20480 + " sec/op: +40.01% (p=0.000)"},
			3,
		},
	} {
		Convey("Given round 4's run with "+c.why, t, func() {
			lines := judgeCase(c.name)

			Convey("those rows regress, and the rest stay accepted", func() {
				So(withPrefix(lines, "REGRESSION "), ShouldResemble, c.want)
				So(withPrefix(lines, "ACCEPTED "), ShouldHaveLength, c.accepted)
			})
		})
	}
}

func TestColdFullDetailsLimitBoundaries(t *testing.T) {
	judgeRow := func(bench, unit, base, head, p string) string {
		var out strings.Builder

		csv := jobqueuePkg + benchstatTable(bench, unit, base, head, p)
		So(run(strings.NewReader(csv), noTolerant(), &out, testThreshold, testAlpha), ShouldBeNil)

		return out.String()
	}

	Convey("A cold read's time passes at exactly 1.75 times base and 5ms, and fails just past either", t, func() {
		So(judgeRow(cold20480, "sec/op", "0.002", "0.0035", "p=0.000 n=12"), ShouldStartWith, "ACCEPTED ")
		So(judgeRow(cold20480, "sec/op", "0.002857142857142857", "0.005", "p=0.000 n=12"), ShouldStartWith,
			"ACCEPTED ")
		So(judgeRow(cold20480, "sec/op", "0.002", "0.00351", "p=0.000 n=12"), ShouldStartWith, "REGRESSION ")
		So(judgeRow(cold20480, "sec/op", "0.004", "0.00501", "p=0.000 n=12"), ShouldStartWith, "REGRESSION ")
	})

	Convey("A cold read's B/op passes at exactly 3.5 times base, and fails just past it", t, func() {
		So(judgeRow(cold1400, "B/op", "100000", "350000", "p=0.000 n=12"), ShouldStartWith, "ACCEPTED ")
		So(judgeRow(cold1400, "B/op", "100000", "351000", "p=0.000 n=12"), ShouldStartWith, "REGRESSION ")
	})

	Convey("A cold read within the raw rule is neither accepted nor a regression", t, func() {
		So(judgeRow(cold1400, "sec/op", "0.001", "0.00109", "p=0.000 n=12"), ShouldBeEmpty)
		So(judgeRow(cold1400, "sec/op", "0.001", "0.003", "p=0.200 n=12"), ShouldBeEmpty)
	})

	Convey("Only the cold rows' time and B/op have the limit", t, func() {
		So(judgeRow(cold1400, "allocs/op", "1000", "1200", "p=0.000 n=12"), ShouldStartWith, "REGRESSION ")
		So(judgeRow(warm1400, "sec/op", "0.001", "0.00147", "p=0.000 n=12"), ShouldStartWith, "REGRESSION ")
		So(judgeRow("RepGroupStatusDetails/1000-8", "sec/op", "0.001", "0.00147", "p=0.000 n=12"),
			ShouldStartWith, "REGRESSION ")
		So(judgeRow("RepGroupFullDetails/1400/coldish-8", "sec/op", "0.001", "0.00147", "p=0.000 n=12"),
			ShouldStartWith, "REGRESSION ")

		var out strings.Builder

		csv := "pkg: github.com/VertebrateResequencing/wr/queue\n" +
			benchstatTable(cold1400, "sec/op", "0.001", "0.00147", "p=0.000 n=12")
		So(run(strings.NewReader(csv), noTolerant(), &out, testThreshold, testAlpha), ShouldBeNil)
		So(out.String(), ShouldStartWith, "REGRESSION ")
	})
}
