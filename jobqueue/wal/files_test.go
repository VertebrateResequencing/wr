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

package wal

import (
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

func TestParseNameNumber(t *testing.T) {
	Convey("ParseNameNumber takes only a number wr writes in a file name, numbered from 1", t, func() {
		for digits, want := range map[string]uint32{"00000001": 1, "0000000a": 10, "ffffffff": 0xffffffff} {
			n, ok := ParseNameNumber(digits)
			So(ok, ShouldBeTrue)
			So(n, ShouldEqual, want)
		}

		for _, digits := range []string{"00000000", "0000000A", "000000001", "0000001", "+0000001"} {
			_, ok := ParseNameNumber(digits)
			So(ok, ShouldBeFalse)
		}
	})

	Convey("SegmentNumber takes 00000001.wal for segment 1, but 00000000.wal for no segment's", t, func() {
		n, ok := SegmentNumber("00000001.wal")
		So(ok, ShouldBeTrue)
		So(n, ShouldEqual, 1)

		_, ok = SegmentNumber("00000000.wal")
		So(ok, ShouldBeFalse)
	})
}
