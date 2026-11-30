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

import "math"

// This file turns completed and failed jobs into learned-requirement samples,
// and samples into recommendations.

// Rec* variables are only exported for testing purposes (*** though they should
// probably be user configurable somewhere...).
//
//nolint:gochecknoglobals // exported tunables, overridable by tests
var (
	RecMBRound  = 100 // when we recommend amount of memory to reserve for a job, we round up to the nearest RecMBRound MBs
	RecSecRound = 1   // when we recommend time to reserve for a job, we round up to the nearest RecSecRound seconds
)

// jobStatWindowScaleThreshold is the prior-value count above which the 95th
// percentile window is scaled up proportionally.
const jobStatWindowScaleThreshold = 100

// failStatSamples returns the learned-requirement samples of the job's exit:
// its peak RAM if it is a high one worth recording (see
// shouldRecordHighPeakRAMStat), and the usage a resource-based failure ran
// out of.
func (e jobExitData) failStatSamples() []histSample {
	var samples []histSample

	if e.shouldRecordHighPeakRAMStat() {
		samples = append(samples, histSample{kind: histSampleRAM, reqGroup: e.reqGroup, value: e.peakRAM})
	}

	switch e.failReason {
	case FailReasonRAM:
		return append(samples, histSample{kind: histSampleRAM, reqGroup: e.reqGroup, value: e.peakRAM})
	case FailReasonDisk:
		return append(samples, histSample{kind: histSampleDisk, reqGroup: e.reqGroup, value: int(e.peakDisk)})
	case FailReasonTime:
		return append(samples, histSample{kind: histSampleSecs, reqGroup: e.reqGroup, value: e.secs})
	default:
		return samples
	}
}

// newJobExitData takes the exit op's data from job. A failed job's RAM is
// already raised for its retry by then, so the high-peak stat is judged
// against what its failed run reserved.
func newJobExitData(job *Job, stdo, stde []byte, forceStorage bool) jobExitData {
	requiredRAM := 0
	if reqs := job.lastRunReqs(); reqs != nil {
		requiredRAM = reqs.RAM
	}

	return jobExitData{
		key:          job.Key(),
		stdo:         stdo,
		stde:         stde,
		exitcode:     job.Exitcode,
		forceStorage: forceStorage,
		failReason:   job.FailReason,
		reqGroup:     job.ReqGroup,
		peakRAM:      job.PeakRAM,
		requiredRAM:  requiredRAM,
		peakDisk:     job.PeakDisk,
		secs:         int(math.Ceil(job.EndTime.Sub(job.StartTime).Seconds())),
	}
}

func (e jobExitData) shouldRecordHighPeakRAMStat() bool {
	return e.failReason != "" &&
		e.failReason != FailReasonRAM &&
		commandExceededMemoryEstimate(e.peakRAM, e.requiredRAM)
}

// reqStatWindow is scanReqGroupStat's walk of a req group's samples, given in
// the order their keys sort in (see reqStatKey): the last given, and the
// recommendation, the first of those past the window over the rest.
type reqStatWindow struct {
	count                  int
	window                 float32
	prev                   []int
	maxVal, recommendation int
}

// newReqStatWindow returns a walk given no samples yet.
func newReqStatWindow() reqStatWindow {
	return reqStatWindow{window: jobStatWindowPercent}
}

// add gives w the next sample, val.
func (w *reqStatWindow) add(val int) {
	w.maxVal = val

	w.count++
	if w.count > jobStatWindowScaleThreshold {
		w.window = (float32(w.count) / jobStatWindowScaleThreshold) * jobStatWindowPercent
	}

	w.prev = append(w.prev, val)
	if float32(len(w.prev)) > w.window {
		w.recommendation, w.prev = w.prev[0], w.prev[1:]
	}
}

// jobStatSamples returns a completed job's learned-requirement samples: its
// peak RAM, its peak disk and, if it has an EndTime after its StartTime, its
// runtime in seconds, rounded up.
func jobStatSamples(job *Job) []histSample {
	samples := make([]histSample, 0, histSampleKinds)
	samples = append(samples, histSample{kind: histSampleRAM, reqGroup: job.ReqGroup, value: job.PeakRAM},
		histSample{kind: histSampleDisk, reqGroup: job.ReqGroup, value: int(job.PeakDisk)})

	if job.EndTime.IsZero() {
		return samples
	}

	duration := job.EndTime.Sub(job.StartTime)
	if duration <= 0 {
		return samples
	}

	return append(samples, histSample{kind: histSampleSecs, reqGroup: job.ReqGroup,
		value: int(math.Ceil(duration.Seconds()))})
}

// jobExitData is the snapshot of a job's state needed to persist it after it
// exits, used by updateJobAfterExit.
type jobExitData struct {
	key          string
	stdo         []byte
	stde         []byte
	exitcode     int
	forceStorage bool
	failReason   string
	reqGroup     string
	peakRAM      int
	requiredRAM  int
	peakDisk     int64
	secs         int
}

// recommendationRound returns round, or defaultRound if round is not positive.
func recommendationRound(round, defaultRound int) int {
	if round <= 0 {
		return defaultRound
	}

	return round
}

// roundRecommendation applies the recommend*() fallback and rounding rules: it
// falls back to maxVal when the recommendation is unset or very close to the
// max, then rounds up to the nearest roundAmount.
func roundRecommendation(recommendation, maxVal, roundAmount int) int {
	if recommendation == 0 {
		if maxVal == 0 {
			return 0
		}

		recommendation = maxVal
	}

	if maxVal-recommendation < roundAmount {
		recommendation = maxVal
	}

	if recommendation < roundAmount {
		recommendation = roundAmount
	}

	if recommendation%roundAmount > 0 {
		recommendation = int(math.Ceil(float64(recommendation)/float64(roundAmount))) * roundAmount
	}

	return recommendation
}

// jobStatWindowPercent sizes reqStatWindow's trailing window of a req group's
// highest samples (for up to jobStatWindowScaleThreshold samples, a count; past
// it, a percentage), so the recommendation is about the 95th percentile.
const jobStatWindowPercent = float32(5)
