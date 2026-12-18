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

import (
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

func TestRoundRecommendation(t *testing.T) {
	Convey("A recommendation closer to the max than one rounding step is replaced by the max", t, func() {
		So(roundRecommendation(150, 200, 100), ShouldEqual, 200)
	})

	Convey("A recommendation exactly one rounding step below the max is kept", t, func() {
		So(roundRecommendation(100, 200, 100), ShouldEqual, 100)
	})
}

// TestExitSecsRoundUp proves a run's seconds, as a learned-time sample, are
// rounded up, so a run killed for time teaches at least its time.
func TestExitSecsRoundUp(t *testing.T) {
	Convey("Given a run of 1.5s killed for time", t, func() {
		start := time.Now()
		job := &Job{ReqGroup: "g", StartTime: start, EndTime: start.Add(1500 * time.Millisecond),
			FailReason: FailReasonTime, Exited: true}

		Convey("its exit data has 2 seconds, so it teaches at least its time", func() {
			So(newJobExitData(job, nil, nil, false).secs, ShouldEqual, 2)
		})

		Convey("its stat samples have 2 seconds", func() {
			var secs []int

			for _, sample := range jobStatSamples(job) {
				if sample.kind == histSampleSecs {
					secs = append(secs, sample.value)
				}
			}

			So(secs, ShouldResemble, []int{2})
		})
	})
}
