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

// Command speedjudge reads the CSV benchstat writes comparing a base and a head
// tree, and prints developers/speed.sh's judgement of it: a "REGRESSION" line
// for each figure that fails the gate and a "MISSING" line for each figure
// base reports and head does not (a "NOTE" instead if limits.go lists it as
// retired), then a "WINDOW" block for each benchmark judged by the
// window-aware rule and a "NOTE" for each under-load benchmark that could not
// be. A CSV with no figure both trees report is an error. The rule judges its
// counts of reserves over each threshold on a second, tolerant CSV, comparing
// head's counts over 1.1 times each threshold with base's (see judge.go). See
// DEVELOPERS.md "Performance gate". It is developer tooling, not part of the
// shipped binary.
//
//	speedjudge [-threshold 10] [-alpha 0.05] benchstat.csv benchstat-tol.csv
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
)

const (
	defaultThreshold = 10
	defaultAlpha     = 0.05
	exitUsage        = 2
)

// errNothingCompared is the judge's error for a CSV with no figure both trees
// report, such as an empty one: there is nothing to judge, which must not read
// as a pass.
var errNothingCompared = errors.New("no figure is compared on both trees")

func main() {
	os.Exit(speedjudge(os.Args[1:], os.Stdout, os.Stderr))
}

// speedjudge is the command given args, writing its judgement to stdout and
// any problem to stderr, returning its exit code.
func speedjudge(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("speedjudge", flag.ContinueOnError)
	flags.SetOutput(stderr)

	threshold := flags.Float64("threshold", defaultThreshold, "percent worsening that fails the gate")
	alpha := flags.Float64("alpha", defaultAlpha, "significance a worsening needs to fail the gate")

	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return exitUsage
	}

	if flags.NArg() != 2 { //nolint:mnd
		fmt.Fprintln(stderr, "usage: speedjudge [-threshold pct] [-alpha p] benchstat.csv benchstat-tol.csv")

		return exitUsage
	}

	if err := judgeFiles(flags.Arg(0), flags.Arg(1), stdout, *threshold, *alpha); err != nil {
		fmt.Fprintln(stderr, "speedjudge:", err)

		return 1
	}

	return 0
}

// judgeFiles is run of the benchstat CSV at path and the tolerant one at
// tolerantPath.
func judgeFiles(path, tolerantPath string, w io.Writer, threshold, alpha float64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}

	defer f.Close()

	tf, err := os.Open(tolerantPath)
	if err != nil {
		return err
	}

	defer tf.Close()

	return run(f, tf, w, threshold, alpha)
}

// run judges the benchstat CSV read from r, and the tolerant one read from
// tolerant, writing the judgement to w.
func run(r, tolerant io.Reader, w io.Writer, threshold, alpha float64) error {
	figures, err := parseBenchstatCSV(r)
	if err != nil {
		return err
	}

	if !slices.ContainsFunc(figures, func(f figure) bool { return f.compared }) {
		return errNothingCompared
	}

	tolerantFigures, err := parseBenchstatCSV(tolerant)
	if err != nil {
		return fmt.Errorf("tolerant CSV: %w", err)
	}

	_, err = io.WriteString(w, judge(figures, tolerantFigures, threshold, alpha))

	return err
}
