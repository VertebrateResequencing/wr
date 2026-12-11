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
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

const trueCmd = "true"

func TestParseBsub(t *testing.T) {
	Convey("parseBsub takes what it needs from the args wr's LSF scheduler gives bsub", t, func() {
		b, err := parseBsub([]string{
			"-q", "normal", "-M", "300", "-R", "select[mem>300] rusage[mem=300] span[hosts=1]",
			"-G", "grp", "-n", "2", "-J", "wrp_abc[1-5]", "-o", "/dev/null", "-e", "/dev/null",
			"/path/wr runner -s 'grp' --deployment production",
		})
		So(err, ShouldBeNil)
		So(b.queue, ShouldEqual, "normal")
		So(b.memMB, ShouldEqual, 300)
		So(b.name, ShouldEqual, "wrp_abc")
		So(b.spec, ShouldEqual, "wrp_abc[1-5]")
		So(b.isArray, ShouldBeTrue)
		So(b.first, ShouldEqual, 1)
		So(b.last, ShouldEqual, 5)
		So(b.out, ShouldEqual, "/dev/null")
		So(b.cmd, ShouldEqual, "/path/wr runner -s 'grp' --deployment production")

		Convey("a name with no index list is one non-array job with index 0", func() {
			b, err = parseBsub([]string{"-J", "single", "-M", "50", trueCmd})
			So(err, ShouldBeNil)
			So(b.isArray, ShouldBeFalse)
			So(b.first, ShouldEqual, 0)
			So(b.last, ShouldEqual, 0)
			So(b.memMB, ShouldEqual, 50)
		})

		Convey("a single index and a slot limit are understood", func() {
			b, err = parseBsub([]string{"-J", "x[7]%3", trueCmd})
			So(err, ShouldBeNil)
			So(b.first, ShouldEqual, 7)
			So(b.last, ShouldEqual, 7)
		})

		Convey("a bad index list, a missing value and a missing command are refused", func() {
			_, err = parseBsub([]string{"-J", "x[5-1]", trueCmd})
			So(err, ShouldWrap, errBsubJobName)

			_, err = parseBsub([]string{"-J", "x[a]", trueCmd})
			So(err, ShouldWrap, errBsubJobName)

			_, err = parseBsub([]string{"-q"})
			So(err, ShouldWrap, errBsubNoValue)

			_, err = parseBsub([]string{"-q", "normal"})
			So(err, ShouldEqual, errBsubNoCmd)
		})
	})
}

func TestParseBjobsAndBkill(t *testing.T) {
	Convey("parseBjobs takes the options wr and the soak tooling use", t, func() {
		b, err := parseBjobs([]string{"-J", "wrp_x*", "-r", "-o", "jobid jobindex stat", "-noheader", "-a", "-w"})
		So(err, ShouldBeNil)
		So(b.pattern, ShouldEqual, "wrp_x*")
		So(b.running, ShouldBeTrue)
		So(b.all, ShouldBeTrue)
		So(b.noHeader, ShouldBeTrue)
		So(b.fields, ShouldResemble, []string{"jobid", "jobindex", "stat"})

		b, err = parseBjobs([]string{"-w", "123[4]", "125"})
		So(err, ShouldBeNil)
		So(b.ids, ShouldResemble, []string{"123[4]", "125"})

		_, err = parseBjobs([]string{"-l"})
		So(err, ShouldWrap, errBjobsOption)

		_, err = parseBjobs([]string{"-o", "jobid cpu_used"})
		So(err, ShouldWrap, errBjobsField)
	})

	Convey("parseBkill takes -b, -r, -J and ids", t, func() {
		b, err := parseBkill([]string{"-b", "-r", "-J", "wrp_x*", "0"})
		So(err, ShouldBeNil)
		So(b.bulk, ShouldBeTrue)
		So(b.remove, ShouldBeTrue)
		So(b.pattern, ShouldEqual, "wrp_x*")
		So(b.ids, ShouldResemble, []string{"0"})

		_, err = parseBkill([]string{"-z"})
		So(err, ShouldWrap, errBkillOption)
	})
}
