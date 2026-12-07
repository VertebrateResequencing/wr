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
	"context"
	"os"
	"strings"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

// A job's key is always lower-case hex, and develop looked keys up byte for
// byte, so a key in any other case finds no job, live or complete, wherever a
// caller's key reaches the store.

func TestUpperCaseJobKeyFindsNoCompleteJob(t *testing.T) {
	if runnermode || servermode {
		return
	}

	ctx := context.Background()

	Convey("Given a log store holding a completed job", t, func() {
		s, _ := openTestLogStore(t, ctx)

		job := testDBJob("echo upper case key", "upperKey")
		_, err := s.storeNewJobsGuarded(ctx, []*Job{job}, false, nil)
		So(err, ShouldBeNil)

		archiveTestJob(s, job, time.Unix(1_750_000_000, 0), time.Unix(1_750_000_001, 0))

		upper := strings.ToUpper(job.Key())
		So(upper, ShouldNotEqual, job.Key())

		Convey("its key finds it", func() {
			found, errr := s.retrieveCompleteJobsByKeys([]string{job.Key()})
			So(errr, ShouldBeNil)
			So(found, ShouldHaveLength, 1)

			complete, errc := s.checkIfComplete(job.Key())
			So(errc, ShouldBeNil)
			So(complete, ShouldBeTrue)
		})

		Convey("its key in upper case finds nothing, and is no error", func() {
			found, errr := s.retrieveCompleteJobsByKeys([]string{upper})
			So(errr, ShouldBeNil)
			So(found, ShouldBeEmpty)

			complete, errc := s.checkIfComplete(upper)
			So(errc, ShouldBeNil)
			So(complete, ShouldBeFalse)

			live, errl := s.checkIfLive(upper)
			So(errl, ShouldBeNil)
			So(live, ShouldBeFalse)
		})

		Convey("its key with any one of its letters in upper case finds nothing", func() {
			variants := oneUpperCaseLetterVariants(job.Key())
			So(variants, ShouldNotBeEmpty)

			found, errr := s.retrieveCompleteJobsByKeys(variants)
			So(errr, ShouldBeNil)
			So(found, ShouldBeEmpty)

			var completes int

			for _, variant := range variants {
				if complete, errc := s.checkIfComplete(variant); errc != nil || complete {
					completes++
				}
			}

			So(completes, ShouldEqual, 0)
		})
	})

	Convey("Given a manager with a job a runner completed", t, func() {
		_, serverConfig, addr, standardReqs, clientConnectTime := startDurabilityConfig(t)

		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		Reset(func() { server.Stop(ctx, true) })

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		Reset(func() { disconnect(jq) })

		job := &Job{Cmd: "echo upper case key client", Cwd: testCwd, RepGroup: "upperKeyClient",
			ReqGroup: "upperKeyClient", Requirements: standardReqs}
		inserts, _, err := jq.Add([]*Job{job}, os.Environ(), true)
		So(err, ShouldBeNil)
		So(inserts, ShouldEqual, 1)

		reserved, err := jq.Reserve(time.Second)
		So(err, ShouldBeNil)
		So(reserved, ShouldNotBeNil)
		So(jq.Started(reserved, os.Getpid()), ShouldBeNil)
		So(jq.Archive(reserved, &JobEndState{Cwd: testCwd, Exited: true, EndTime: time.Now()}), ShouldBeNil)

		Convey("a client getting it by its key gets it complete", func() {
			got, errg := jq.GetByEssence(&JobEssence{JobKey: job.Key()}, false, false)
			So(errg, ShouldBeNil)
			So(got, ShouldNotBeNil)
			So(got.State, ShouldEqual, JobStateComplete)
		})

		Convey("a client getting it by its key in upper case gets nothing, as on develop", func() {
			got, errg := jq.GetByEssence(&JobEssence{JobKey: strings.ToUpper(job.Key())}, false, false)
			So(errg, ShouldBeNil)
			So(got, ShouldBeNil)
		})
	})
}

// oneUpperCaseLetterVariants returns key once for each of its letters, with
// that letter alone in upper case.
func oneUpperCaseLetterVariants(key string) []string {
	var variants []string

	for i, c := range key {
		if c >= 'a' && c <= 'f' {
			variants = append(variants, key[:i]+strings.ToUpper(key[i:i+1])+key[i+1:])
		}
	}

	return variants
}
