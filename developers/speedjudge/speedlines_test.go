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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

// speedLines is the file of speed.sh's scenario-line and benchmark-file
// functions, relative to this package.
const speedLines = "../speedlines.sh"

// Summary lines in the format each scenario's test or wrdev.sh prints
// (jobqueue/reliable4_*_test.go, wrdev.sh), each with every figure.
const (
	addStormSummary = "ADDSTORM-SUMMARY lowClients=1 lowRate=50.00 highClients=700 highRate=100.00 " +
		"concurrencyFactor=700.0 throughputFactor=2.00 lowP50Ms=1 highP50Ms=5 highP99Ms=20 highMaxMs=40 " +
		"highMeanUs=6000 highP50Us=5100 highP99Us=20100 highMaxUs=40100 overSlow=0 overFloor=0 timedOut=0 " +
		"errors=0 adds=10 queueSize=1 cmdBytes=1 backupMb=1 backupMbPerSec=1.0\n"
	archCeilSummary = "ARCHCEIL-SUMMARY lowArchivers=1 lowRate=10.00 highArchivers=660 highRate=30.00 " +
		"concurrencyFactor=660.0 throughputFactor=3.00 lowMaxMs=2 highMaxMs=9 lowP99Ms=1 highP99Ms=7 " +
		"highMeanUs=3000 highP50Us=2500 highP99Us=7100 highMaxUs=9100 overFloor=0 errors=0 archives=5 " +
		"cmdBytes=1 backupMb=1 backupMbPerSec=1.0\n"
	archRateSummary = "ARCHRATE-SUMMARY archivers=4 archives=10 errors=0 rate=5.0/s meanMs=1 p50Ms=1 p99Ms=2 " +
		"maxMs=3 meanUs=1100 p50Us=1050 p99Us=2100 maxUs=3100 meanDepth=0 maxDepth=1 overFloor=0\n"
	depGranSummary = "DEPGRAN-SUMMARY waiters=1 members=2 peakRssMb=300 recoverySec=3 statusInWindow=1 " +
		"addSec=4 errors=0\n"
	reportStormPass = "VERDICT: completed=20000\narchive latency max=1m5.2s p99=1s\n" +
		"--- PASS: TestReliable4ReportStorm (50.0s)\n"

	addStormLine = "BenchmarkScenarioAddStorm 1 100.00 adds/s 5 p50-ms 20 p99-ms 40 max-ms"
	archCeilLine = "BenchmarkScenarioArchiveCeiling 1 30.00 archives/s 3.00 throughput-factor 7 p99-ms 9 max-ms"
	archRateLine = "BenchmarkScenarioArchiveRate 1 5.0 archives/s 1 mean-ms 2 p99-ms 3 max-ms"
)

// The scenarios speedlines.sh makes lines of, and a key of their summaries.
const (
	scenarioAddStorm        = "add-storm"
	scenarioArchiveCeiling  = "archive-ceiling"
	scenarioArchiveCapacity = "archive-capacity"
	scenarioArchiveRate     = "archive-rate"
	scenarioDepGranularity  = "dep-granularity-check"
	scenarioReportStorm     = "report-storm"
	keyHighRate             = "highRate"
)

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

func TestSpeedLinesKv(t *testing.T) {
	Convey("kv gives a summary's number for a key", t, func() {
		kv := func(sum, key string) string {
			got, err := runSpeedLines(`kv "$1" "$2"`, sum, key)
			So(err, ShouldBeNil)

			return got
		}

		So(kv("a=1 b=2.5", "b"), ShouldEqual, "2.5")
		So(kv("a=1 b=2.5", "a"), ShouldEqual, "1")

		Convey("only for that whole key, not one it ends", func() {
			So(kv("xrate=1 rate=2", "rate"), ShouldEqual, "2")
		})

		Convey("the first of a key given twice", func() {
			So(kv("a=1 a=2", "a"), ShouldEqual, "1")
		})

		Convey("of a number's leading digits, as in rate=5.0/s", func() {
			So(kv("rate=5.0/s", "rate"), ShouldEqual, "5.0")
		})

		Convey("nothing for a key that is missing or not measured, as wrdev.sh's - and -1", func() {
			So(kv("a=1", "b"), ShouldBeEmpty)
			So(kv("a=-", "a"), ShouldBeEmpty)
			So(kv("a=-1", "a"), ShouldBeEmpty)
		})
	})
}

func TestSpeedLinesFigures(t *testing.T) {
	Convey("figures prints \" <value> <unit>\" for each key the summary holds", t, func() {
		got, err := runSpeedLines(`printf '[%s]' "$(figures "$1" a a-u b b-u)"`, "a=1 b=2")
		So(err, ShouldBeNil)
		So(got, ShouldEqual, "[ 1 a-u 2 b-u]")
	})

	Convey("figures fails, printing nothing, if the summary lacks any key or does not measure it", t, func() {
		for _, sum := range []string{"a=1", "a=1 b=-", "b=2"} {
			got, err := runSpeedLines(`figures "$1" a a-u b b-u && echo printed || echo failed`, sum)
			So(err, ShouldBeNil)
			So(sum+": "+got, ShouldEqual, sum+": failed")
		}
	})
}

func TestSpeedLinesUsFigures(t *testing.T) {
	Convey("us_figures prints \" <value> <unit>\" for each key the summary holds, and nothing for one it "+
		"does not", t, func() {
		usFigures := func(sum string) string {
			got, err := runSpeedLines(`printf '[%s]' "$(us_figures "$1" aUs a-us bUs b-us)"`, sum)
			So(err, ShouldBeNil)

			return got
		}

		So(usFigures("aUs=1 bUs=2"), ShouldEqual, "[ 1 a-us 2 b-us]")
		So(usFigures("bUs=2"), ShouldEqual, "[ 2 b-us]")
		So(usFigures("aMs=1"), ShouldEqual, "[]")
	})
}

func TestSpeedLinesEveryScenario(t *testing.T) {
	Convey("Given scenario output", t, func() {
		line := func(scenario, content string) string {
			out := filepath.Join(t.TempDir(), "scenario.out")
			writeFile(t, out, content)

			got, err := runSpeedLines(`scenario_line "$1" "$2"`, scenario, out)
			So(err, ShouldBeNil)

			return got
		}

		Convey("add-storm gives its rate and latencies, in us too where the tree prints them", func() {
			So(line(scenarioAddStorm, addStormSummary), ShouldEqual, addStormLine+
				" 6000 mean-us 5100 p50-us 20100 p99-us 40100 max-us")
			So(line(scenarioAddStorm, withoutUs(addStormSummary)), ShouldEqual, addStormLine)
		})

		Convey("archive-ceiling gives its rate, throughput factor and latencies, in us too where the tree "+
			"prints them", func() {
			So(line(scenarioArchiveCeiling, archCeilSummary), ShouldEqual, archCeilLine+
				" 3000 mean-us 2500 p50-us 7100 p99-us 9100 max-us")
			So(line(scenarioArchiveCeiling, withoutUs(archCeilSummary)), ShouldEqual, archCeilLine)
		})

		Convey("archive-capacity gives only the rate of archive-ceiling's summary", func() {
			So(line(scenarioArchiveCapacity, archCeilSummary), ShouldEqual,
				"BenchmarkScenarioArchiveCapacity 1 30.00 archives/s")
		})

		Convey("archive-rate gives its rate and latencies, in us too where the tree prints them", func() {
			So(line(scenarioArchiveRate, archRateSummary), ShouldEqual, archRateLine+
				" 1100 mean-us 1050 p50-us 2100 p99-us 3100 max-us")
			So(line(scenarioArchiveRate, withoutUs(archRateSummary)), ShouldEqual, archRateLine)
		})

		Convey("dep-granularity-check gives its peak RSS, recovery and add times", func() {
			So(line(scenarioDepGranularity, depGranSummary), ShouldEqual,
				"BenchmarkScenarioDepGranularity 1 300 peak-rss-MB 3 recovery-sec 4 add-sec")
		})

		Convey("report-storm gives its rate, archive max in ms and wall time", func() {
			So(line(scenarioReportStorm, reportStormPass), ShouldEqual,
				"BenchmarkScenarioReportStorm 1 400.0 jobs/s 65200.000 max-archive-ms 50.0 wall-sec")
		})

		Convey("report-storm of a failed run, whose output repeats its lines in the tail wrdev.sh prints, "+
			"gives the first wall time and the last verdict and archive max", func() {
			So(line(scenarioReportStorm, "VERDICT: completed=100\narchive latency max=2s p99=1s\n"+
				"--- FAIL: TestReliable4ReportStorm (40.0s)\nVERDICT: completed=20000\n"+
				"archive latency max=3s p99=1s\n--- FAIL: TestReliable4ReportStorm (99.0s)\n"), ShouldEqual,
				"BenchmarkScenarioReportStorm 1 500.0 jobs/s 3000.000 max-archive-ms 40.0 wall-sec")
		})

		Convey("report-storm leaves out an archive max dur_ms cannot read, as not measured, not 0ms", func() {
			So(line(scenarioReportStorm, strings.Replace(reportStormPass, "1m5.2s", "soon", 1)), ShouldEqual,
				"BenchmarkScenarioReportStorm 1 400.0 jobs/s 50.0 wall-sec")
		})

		Convey("a summary given twice gives the last", func() {
			So(line(scenarioArchiveRate, strings.Replace(archRateSummary, "rate=5.0", "rate=9.0", 1)+archRateSummary),
				ShouldEqual, archRateLine+" 1100 mean-us 1050 p50-us 2100 p99-us 3100 max-us")
		})

		Convey("a scenario whose output has no summary, as a crashed run or a tree without it leaves, is not "+
			"measured", func() {
			for _, scenario := range []string{scenarioAddStorm, scenarioArchiveCeiling, scenarioArchiveCapacity,
				scenarioArchiveRate, scenarioDepGranularity, scenarioReportStorm, "no-such-scenario"} {
				So(scenario+": "+line(scenario, "--- FAIL: TestSomething (1.0s)\npanic: boom\n"),
					ShouldEqual, scenario+": ")
			}
		})

		Convey("report-storm with no VERDICT line, as a run that crashed leaves, is not measured, not 0 jobs/s",
			func() {
				So(line(scenarioReportStorm, "archive latency max=1s p99=1s\n"+
					"--- FAIL: TestReliable4ReportStorm (50.0s)\n"), ShouldBeEmpty)
			})

		Convey("report-storm with no wall time, as a run killed before its test ended leaves, is not measured",
			func() {
				So(line(scenarioReportStorm, "VERDICT: completed=20000\narchive latency max=1s p99=1s\n"),
					ShouldBeEmpty)
			})

		Convey("a scenario whose summary lacks one of its line's figures, or does not measure it, is not "+
			"measured", func() {
			for _, c := range []struct{ scenario, summary, key string }{
				{scenarioAddStorm, addStormSummary, keyHighRate},
				{scenarioAddStorm, addStormSummary, "highP50Ms"},
				{scenarioAddStorm, addStormSummary, "highP99Ms"},
				{scenarioAddStorm, addStormSummary, "highMaxMs"},
				{scenarioArchiveCeiling, archCeilSummary, keyHighRate},
				{scenarioArchiveCeiling, archCeilSummary, "throughputFactor"},
				{scenarioArchiveCeiling, archCeilSummary, "highP99Ms"},
				{scenarioArchiveCeiling, archCeilSummary, "highMaxMs"},
				{scenarioArchiveCapacity, archCeilSummary, keyHighRate},
				{scenarioArchiveRate, archRateSummary, "rate"},
				{scenarioArchiveRate, archRateSummary, "meanMs"},
				{scenarioArchiveRate, archRateSummary, "p99Ms"},
				{scenarioArchiveRate, archRateSummary, "maxMs"},
				{scenarioDepGranularity, depGranSummary, "peakRssMb"},
				{scenarioDepGranularity, depGranSummary, "recoverySec"},
				{scenarioDepGranularity, depGranSummary, "addSec"},
			} {
				missing := line(c.scenario, withoutFigure(c.summary, c.key, ""))
				unmeasured := line(c.scenario, withoutFigure(c.summary, c.key, c.key+"=-"))
				So(c.scenario+" "+c.key+": ["+missing+"] ["+unmeasured+"]", ShouldEqual,
					c.scenario+" "+c.key+": [] []")
			}
		})

		Convey("dep-granularity-check of a run whose recovery never finished, as wrdev.sh prints it, is not "+
			"measured", func() {
			So(line(scenarioDepGranularity, "DEPGRAN-SUMMARY waiters=1 members=2 peakRssMb=-1 recoverySec=- "+
				"statusInWindow=0 addSec=- errors=-\n"), ShouldBeEmpty)
		})
	})
}

func TestSpeedLinesFinestUnits(t *testing.T) {
	Convey("Given base and head benchmark files", t, func() {
		dir := t.TempDir()
		base, head := filepath.Join(dir, "base.txt"), filepath.Join(dir, "head.txt")

		finest := func(baseContent, headContent string) (string, string) {
			writeFile(t, base, baseContent)
			writeFile(t, head, headContent)

			_, err := runSpeedLines(`finest_units "$1" "$2"`, base, head)
			So(err, ShouldBeNil)

			return readTrimmed(t, base), readTrimmed(t, head)
		}

		const (
			goBench = "BenchmarkArchive-8 10 5 p99-ms 5000 p99-us"
			header  = "goos: linux"
			withUs  = archRateLine + " 1100 mean-us 2100 p99-us 3100 max-us"
			finer   = "BenchmarkScenarioArchiveRate 1 5.0 archives/s 1100 mean-us 2100 p99-us 3100 max-us"
		)

		Convey("finest_units drops a scenario's whole-ms figures that both files also give in us, and only "+
			"them, leaving other lines alone", func() {
			both := header + "\n" + goBench + "\n" + withUs + "\n"
			gotBase, gotHead := finest(both, both)
			So(gotBase, ShouldEqual, header+"\n"+goBench+"\n"+finer)
			So(gotHead, ShouldEqual, gotBase)
		})

		Convey("finest_units drops such a figure when it is the line's first", func() {
			both := "BenchmarkScenarioX 1 3 max-ms 3100 max-us 7 other/s\n"
			gotBase, gotHead := finest(both, both)
			So(gotBase, ShouldEqual, "BenchmarkScenarioX 1 3100 max-us 7 other/s")
			So(gotHead, ShouldEqual, gotBase)
		})

		Convey("finest_units keeps whole-ms figures when only one file gives them in us, so the latency is "+
			"still compared", func() {
			gotBase, gotHead := finest(archRateLine+"\n", withUs+"\n")
			So(gotBase, ShouldEqual, archRateLine)
			So(gotHead, ShouldEqual, withUs)
		})

		Convey("finest_units matches figures by scenario: us figures of different scenarios in each file drop "+
			"nothing", func() {
			ceil := archCeilLine + " 7100 p99-us"
			gotBase, gotHead := finest(withUs+"\n"+archCeilLine+"\n", archRateLine+"\n"+ceil+"\n")
			So(gotBase, ShouldEqual, withUs+"\n"+archCeilLine)
			So(gotHead, ShouldEqual, archRateLine+"\n"+ceil)
		})

		Convey("over speed.sh's repeated scenario rounds, finest_units drops whole-ms figures from every round's "+
			"line when both files give them in us", func() {
			gotBase, gotHead := finest(withUs+"\n"+withUs+"\n", withUs+"\n"+withUs+"\n")
			So(gotBase, ShouldEqual, finer+"\n"+finer)
			So(gotHead, ShouldEqual, gotBase)
		})

		Convey("over speed.sh's repeated scenario rounds, finest_units keeps whole-ms figures when only head "+
			"gives them in us, however many rounds repeat them", func() {
			gotBase, gotHead := finest(archRateLine+"\n"+archRateLine+"\n", withUs+"\n"+withUs+"\n")
			So(gotBase, ShouldEqual, archRateLine+"\n"+archRateLine)
			So(gotHead, ShouldEqual, withUs+"\n"+withUs)
		})

		Convey("finest_units keeps the whole-ms figures of a scenario only one file has, while dropping those "+
			"of a scenario both give in us", func() {
			ceil := archCeilLine + " 7100 p99-us"
			ceilFiner := "BenchmarkScenarioArchiveCeiling 1 30.00 archives/s 3.00 throughput-factor 9 max-ms " +
				"7100 p99-us"
			gotBase, gotHead := finest(ceil+"\n", ceil+"\n"+withUs+"\n")
			So(gotBase, ShouldEqual, ceilFiner)
			So(gotHead, ShouldEqual, ceilFiner+"\n"+withUs)
		})

		Convey("finest_units leaves files with no us figures as they were", func() {
			gotBase, gotHead := finest(header+"\n"+archRateLine+"\n", archRateLine+"\n")
			So(gotBase, ShouldEqual, header+"\n"+archRateLine)
			So(gotHead, ShouldEqual, archRateLine)
		})
	})
}

func TestSpeedLinesTolerantCounts(t *testing.T) {
	Convey("Given a benchmark file", t, func() {
		tolerant := func(content string) string {
			f := filepath.Join(t.TempDir(), "head.txt")
			writeFile(t, f, content)

			got, err := runSpeedLines(`tolerant_counts "$1"`, f)
			So(err, ShouldBeNil)

			return got
		}

		Convey("tolerant_counts gives each -tol count under the plain unit, dropping the plain count", func() {
			So(tolerant("BenchmarkAddManyUnderReserveLoad/norc-8 6 100 sec/op 3 reserves-over-2ms/op "+
				"2 reserves-over-2ms-tol/op 5 reserves-over-0.5ms/op 4 reserves-over-0.5ms-tol/op\n"), ShouldEqual,
				"BenchmarkAddManyUnderReserveLoad/norc-8 6 100 sec/op 2 reserves-over-2ms/op "+
					"4 reserves-over-0.5ms/op")
		})

		Convey("tolerant_counts drops a plain count with no -tol count beside it", func() {
			So(tolerant("BenchmarkX-8 6 100 sec/op 3 reserves-over-2ms/op\n"), ShouldEqual,
				"BenchmarkX-8 6 100 sec/op")
		})

		Convey("tolerant_counts converts every line of a benchmark run more than once", func() {
			line := "BenchmarkX-8 6 100 sec/op 3 reserves-over-2ms/op 2 reserves-over-2ms-tol/op"
			want := "BenchmarkX-8 6 100 sec/op 2 reserves-over-2ms/op"
			So(tolerant(line+"\n"+line+"\n"), ShouldEqual, want+"\n"+want)
		})

		Convey("tolerant_counts leaves other figures and lines as they were", func() {
			So(tolerant("goos: linux\nBenchmarkX-8 6 100 sec/op 7 B/op\n"), ShouldEqual,
				"goos: linux\nBenchmarkX-8 6 100 sec/op 7 B/op")
		})
	})
}

func TestSpeedLinesLayouts(t *testing.T) {
	Convey("layout_count builds the layouts asked for, but no more than there are rounds to run them", t, func() {
		for _, c := range []struct{ rounds, layouts, want string }{
			{"12", "6", "6"}, {"4", "6", "4"}, {"6", "6", "6"}, {"1", "6", "1"}, {"0", "6", "6"}, {"3", "1", "1"},
		} {
			got, err := runSpeedLines(`layout_count "$1" "$2"`, c.rounds, c.layouts)
			So(err, ShouldBeNil)
			So(c.rounds+" rounds, "+c.layouts+" layouts: "+got, ShouldEqual,
				c.rounds+" rounds, "+c.layouts+" layouts: "+c.want)
		}
	})

	Convey("round_layout cycles rounds, from 1, through the layouts from 0, so that over speed.sh's rounds "+
		"every layout built runs, each as often as any other within one round", t, func() {
		for _, c := range []struct{ rounds, layouts, want string }{
			{"12", "6", "0 1 2 3 4 5 0 1 2 3 4 5"},
			{"7", "3", "0 1 2 0 1 2 0"},
			{"4", "4", "0 1 2 3"},
			{"3", "1", "0 0 0"},
		} {
			got, err := runSpeedLines(`L=$(layout_count "$1" "$2"); for r in $(seq 1 "$1"); do `+
				`printf '%s ' "$(round_layout "$r" "$L")"; done`, c.rounds, c.layouts)
			So(err, ShouldBeNil)
			So(c.rounds+"x"+c.layouts+": "+got, ShouldEqual, c.rounds+"x"+c.layouts+": "+c.want)
		}
	})

	Convey("bench_binary names one test binary per tree, package and layout, the one built in that layout "+
		"being the one each round in it runs", t, func() {
		got, err := runSpeedLines(`bench_binary "$1" base jobqueue 3; bench_binary "$1" head jobqueue 3; `+
			`bench_binary "$1" base queue 3; bench_binary "$1" base jobqueue 0`, "/run")
		So(err, ShouldBeNil)
		So(got, ShouldEqual, "/run/base.jobqueue.L3.test\n/run/head.jobqueue.L3.test\n"+
			"/run/base.queue.L3.test\n/run/base.jobqueue.L0.test")
	})
}

func TestSpeedLinesJudgeVerdict(t *testing.T) {
	Convey("Given a run dir and a stand-in speedjudge that records its arguments and prints a judgement", t,
		func() {
			run := t.TempDir()
			bin := t.TempDir()
			judge := filepath.Join(bin, "speedjudge")
			argsFile := filepath.Join(bin, "args")
			outFile := filepath.Join(bin, "out")
			writeFile(t, judge, "#!/bin/sh\nprintf '%s\\n' \"$@\" >"+argsFile+"\ncat "+outFile+"\nexit ${JUDGE_EXIT:-0}\n")
			So(os.Chmod(judge, 0o700), ShouldBeNil)

			judgeRun := func(judgement string) (string, error) {
				writeFile(t, outFile, judgement)

				return runSpeedLines(`judge_run "$1" 10 0.05 "$2" && cat "$2/regressions.txt"`, judge, run)
			}

			const (
				regression = "REGRESSION BenchmarkX: sec/op +20% (p=0.002)"
				missing    = "MISSING BenchmarkY: sec/op"
				accepted   = "ACCEPTED BenchmarkZ: sec/op +12%, within its own limit"
				window     = "WINDOW BenchmarkW: passes"
				note       = "NOTE BenchmarkV: retired"
			)

			Convey("judge_run judges benchstat.csv with benchstat-tol.csv as the tolerant CSV, at the "+
				"threshold and alpha given, keeping its judgement in judgement.txt", func() {
				judgement := accepted + "\n" + window + "\n"
				_, err := judgeRun(judgement)
				So(err, ShouldBeNil)
				So(readTrimmed(t, argsFile), ShouldEqual, strings.Join([]string{"-threshold", "10", "-alpha",
					"0.05", filepath.Join(run, "benchstat.csv"), filepath.Join(run, "benchstat-tol.csv")}, "\n"))
				So(readTrimmed(t, filepath.Join(run, "judgement.txt")), ShouldEqual, strings.TrimSpace(judgement))
			})

			Convey("each REGRESSION and MISSING line of the judgement is a problem that fails the verdict, "+
				"and no other line is", func() {
				got, err := judgeRun(note + "\n" + regression + "\n" + accepted + "\n" + missing + "\n" + window + "\n")
				So(err, ShouldBeNil)
				So(got, ShouldEqual, regression+"\n"+missing)

				got, err = judgeRun(missing + "\n")
				So(err, ShouldBeNil)
				So(got, ShouldEqual, missing)
			})

			Convey("a judgement with only ACCEPTED, WINDOW and NOTE lines, or none, passes", func() {
				for _, judgement := range []string{accepted + "\n" + window + "\n" + note + "\n", ""} {
					got, err := judgeRun(judgement)
					So(err, ShouldBeNil)
					So(got, ShouldBeEmpty)
				}
			})

			Convey("a line that only mentions a regression, not at its start, is not a problem", func() {
				got, err := judgeRun(note + ": no REGRESSION here\n" + "REGRESSIONS 2\n")
				So(err, ShouldBeNil)
				So(got, ShouldBeEmpty)
			})

			Convey("judge_run fails when speedjudge does, as speed.sh then dies rather than passing", func() {
				t.Setenv("JUDGE_EXIT", "1")

				_, err := judgeRun(accepted + "\n")
				So(err, ShouldNotBeNil)
			})
		})
}

func TestSpeedLinesAcFloatAndAcGt(t *testing.T) {
	Convey("ac_float gives the last key=<float> of a summary, and nothing for a key without one", t, func() {
		acFloat := func(sum, key string) string {
			got, err := runSpeedLines(`ac_float "$1" "$2"`, sum, key)
			So(err, ShouldBeNil)

			return got
		}

		So(acFloat("lowRate=1.50 highRate=30.25", "highRate"), ShouldEqual, "30.25")
		So(acFloat("highRate=1.00 highRate=2.00", "highRate"), ShouldEqual, "2.00")
		So(acFloat("highRate=30", "highRate"), ShouldBeEmpty)
		So(acFloat("highRate=-", "highRate"), ShouldBeEmpty)
		So(acFloat("lowRate=1.50", "highRate"), ShouldBeEmpty)
	})

	Convey("ac_gt gives 1 when a >= b as numbers, else 0, an empty one counting as 0", t, func() {
		for _, c := range []struct{ a, b, want string }{
			{"7.75", "7.5", "1"}, {"7.5", "7.75", "0"}, {"3.0", "3", "1"}, {"10", "9.5", "1"},
			{"0.5", "0", "1"}, {"", "0", "1"}, {"", "0.1", "0"}, {"1", "", "1"},
		} {
			got, err := runSpeedLines(`ac_gt "$1" "$2"`, c.a, c.b)
			So(err, ShouldBeNil)
			So(c.a+" >= "+c.b+": "+got, ShouldEqual, c.a+" >= "+c.b+": "+c.want)
		}
	})
}

// runSpeedLines runs script in bash with speedlines.sh sourced and args as $1
// on, returning what it printed, or an error holding its stderr.
func runSpeedLines(script string, args ...string) (string, error) {
	//nolint:noctx,gosec // A short local script.
	cmd := exec.Command("bash", append([]string{"-c", `. "$0" && ` + script, speedLines}, args...)...)

	var stderr strings.Builder

	cmd.Stderr = &stderr

	stdout, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, stderr.String())
	}

	return strings.TrimSpace(string(stdout)), nil
}

// readTrimmed returns the content of path without its surrounding space.
func readTrimmed(t *testing.T, path string) string {
	t.Helper()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return strings.TrimSpace(string(b))
}

// withoutUs returns summary without its us figures, as a tree from before
// customdb 2g.8 prints it.
func withoutUs(summary string) string {
	fields := strings.Fields(summary)
	kept := fields[:0]

	for _, f := range fields {
		if k, _, _ := strings.Cut(f, "="); !strings.HasSuffix(k, "Us") {
			kept = append(kept, f)
		}
	}

	return strings.Join(kept, " ") + "\n"
}

// withoutFigure returns summary with its key=value field replaced by
// replacement, or dropped if that is empty.
func withoutFigure(summary, key, replacement string) string {
	fields := strings.Fields(summary)
	kept := fields[:0]

	for _, f := range fields {
		switch k, _, _ := strings.Cut(f, "="); {
		case k != key:
			kept = append(kept, f)
		case replacement != "":
			kept = append(kept, replacement)
		}
	}

	return strings.Join(kept, " ") + "\n"
}
