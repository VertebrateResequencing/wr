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
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

// speedLines is the file of speed.sh's scenario-line functions, relative to
// this package.
const speedLines = "../speedlines.sh"

func TestSpeedLinesDurMs(t *testing.T) {
	Convey("dur_ms reads a Go duration as ms", t, func() {
		for _, c := range []struct{ in, want string }{
			{"35ms", "35.000"}, {"1.2s", "1200.000"}, {"800µs", "0.800"}, {"800us", "0.800"},
			{"<=50ms", "50.000"}, {"1m5.2s", "65200.000"}, {"1h2m3s", "3723000.000"}, {"2m", "120000.000"},
			{"0s", "0.000"}, {"1500ns", "0.002"}, {"1h", "3600000.000"},
		} {
			got, err := runSpeedLines(`dur_ms "$1"`, c.in)
			So(err, ShouldBeNil)
			So(c.in+" = "+got, ShouldEqual, c.in+" = "+c.want)
		}
	})

	Convey("dur_ms fails on what is not a Go duration", t, func() {
		const unitless = "1.5"

		for _, in := range []string{unitless, "", "abc", "1m5"} {
			_, err := runSpeedLines(`dur_ms "$1"`, in)
			So(err, ShouldNotBeNil)
		}
	})
}

func TestSpeedLinesReportStorm(t *testing.T) {
	Convey("Given report-storm output whose run took 50s and completed 20000 jobs", t, func() {
		reportStorm := func(archiveMax string) string {
			out := filepath.Join(t.TempDir(), "report-storm.out")
			writeFile(t, out, "VERDICT: completed=20000\narchive latency max="+archiveMax+" p99=1s\n"+
				"--- PASS: TestReliable4ReportStorm (50.0s)\n")

			line, err := runSpeedLines(`scenario_line report-storm "$1"`, out)
			So(err, ShouldBeNil)

			return line
		}

		Convey("its line gives an archive max of a minute or more in ms", func() {
			So(reportStorm("1m5.2s"), ShouldEqual,
				"BenchmarkScenarioReportStorm 1 400.0 jobs/s 65200.000 max-archive-ms 50.0 wall-sec")
		})

		Convey("its line leaves out an archive max dur_ms cannot read, as not measured, not 0ms", func() {
			So(reportStorm("soon"), ShouldEqual, "BenchmarkScenarioReportStorm 1 400.0 jobs/s 50.0 wall-sec")
		})
	})
}

func TestSpeedLinesMissingFigures(t *testing.T) {
	Convey("Given scenario output whose summary lacks some figures", t, func() {
		line := func(scenario, content string) string {
			out := filepath.Join(t.TempDir(), scenario+".out")
			writeFile(t, out, content)

			got, err := runSpeedLines(`scenario_line `+scenario+` "$1"`, out)
			So(err, ShouldBeNil)

			return got
		}

		Convey("archive-rate from a tree printing whole ms only, as an older baseline does, gets no us "+
			"figures", func() {
			So(line("archive-rate", "ARCHRATE-SUMMARY archivers=4 archives=10 errors=0 rate=5.0/s meanMs=1 "+
				"p50Ms=1 p99Ms=2 maxMs=3 meanDepth=0 maxDepth=1 overFloor=0\n"), ShouldEqual,
				"BenchmarkScenarioArchiveRate 1 5.0 archives/s 1 mean-ms 2 p99-ms 3 max-ms")
		})

		Convey("dep-granularity-check with no peakRssMb is not measured", func() {
			So(line("dep-granularity-check", "DEPGRAN-SUMMARY waiters=1 members=2 recoverySec=3 addSec=4\n"),
				ShouldBeEmpty)
		})
	})
}

// runSpeedLines runs script in bash with speedlines.sh sourced and arg as $1,
// returning what it printed, or an error holding its stderr.
func runSpeedLines(script, arg string) (string, error) {
	//nolint:noctx,gosec // A short local script.
	cmd := exec.Command("bash", "-c", `. "$0" && `+script, speedLines, arg)

	var stderr strings.Builder

	cmd.Stderr = &stderr

	stdout, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, stderr.String())
	}

	return strings.TrimSpace(string(stdout)), nil
}
