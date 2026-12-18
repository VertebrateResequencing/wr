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
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

func TestCommandJudgesItsFilesInTheirRoles(t *testing.T) {
	Convey("Given a benchstat.csv and benchstat-tol.csv whose roles change the judgement", t, func() {
		dir := filepath.Join("testdata", "longer-hold")
		csv, tol := filepath.Join(dir, "benchstat.csv"), filepath.Join(dir, "benchstat-tol.csv")

		want := runOn(csv, tol, testThreshold, testAlpha)
		So(want, ShouldNotBeEmpty)
		So(runOn(tol, csv, testThreshold, testAlpha), ShouldNotEqual, want)

		Convey("speedjudge benchstat.csv benchstat-tol.csv, as speed.sh runs it, prints run's judgement of "+
			"them in those roles and exits 0", func() {
			code, stdout, stderr := runCommand(csv, tol)
			So(code, ShouldEqual, 0)
			So(stderr, ShouldBeEmpty)
			So(stdout, ShouldEqual, want)
		})

		Convey("-threshold and -alpha are judged with, each in its own role", func() {
			const threshold, alpha = 1000, 0.001

			strict := runOn(csv, tol, testThreshold, alpha)
			lenient := runOn(csv, tol, threshold, testAlpha)

			So(strict, ShouldNotEqual, want)
			So(lenient, ShouldNotEqual, want)

			_, stdout, _ := runCommand("-alpha", strconv.FormatFloat(alpha, 'g', -1, 64), csv, tol)
			So(stdout, ShouldEqual, strict)

			_, stdout, _ = runCommand("-threshold", strconv.Itoa(threshold), csv, tol)
			So(stdout, ShouldEqual, lenient)
		})

		Convey("one file, or three, is a usage error: exit 2, judging nothing", func() {
			for _, args := range [][]string{{csv}, {csv, tol, tol}} {
				code, stdout, stderr := runCommand(args...)
				So(code, ShouldEqual, exitUsage)
				So(stdout, ShouldBeEmpty)
				So(stderr, ShouldStartWith, "usage: speedjudge")
			}
		})

		Convey("an unknown flag is a usage error", func() {
			code, stdout, _ := runCommand("-nosuch", csv, tol)
			So(code, ShouldEqual, exitUsage)
			So(stdout, ShouldBeEmpty)
		})

		Convey("a file that cannot be read exits 1 naming it", func() {
			missing := filepath.Join(t.TempDir(), "missing.csv")

			for _, args := range [][]string{{missing, tol}, {csv, missing}} {
				code, stdout, stderr := runCommand(args...)
				So(code, ShouldEqual, 1)
				So(stdout, ShouldBeEmpty)
				So(stderr, ShouldStartWith, "speedjudge: ")
				So(stderr, ShouldContainSubstring, missing)
			}
		})
	})
}

// runOn returns run's judgement of the CSV at path with the tolerant one at
// tolerantPath, or its error's text.
func runOn(path, tolerantPath string, threshold, alpha float64) string {
	f, err := os.Open(path)
	So(err, ShouldBeNil)

	defer f.Close()

	tf, err := os.Open(tolerantPath)
	So(err, ShouldBeNil)

	defer tf.Close()

	var out strings.Builder
	if err = run(f, tf, &out, threshold, alpha); err != nil {
		return "error: " + err.Error()
	}

	return out.String()
}

// runCommand runs speedjudge with args, returning its exit code and what it
// wrote to stdout and stderr.
func runCommand(args ...string) (int, string, string) {
	var stdout, stderr strings.Builder

	code := speedjudge(args, &stdout, &stderr)

	return code, stdout.String(), stderr.String()
}
