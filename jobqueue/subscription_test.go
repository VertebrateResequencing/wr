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
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	jqs "github.com/VertebrateResequencing/wr/jobqueue/scheduler"
	"github.com/VertebrateResequencing/wr/queue"
	"github.com/gofrs/uuid/v5"
	"github.com/gorilla/websocket"
	log15 "github.com/inconshreveable/log15/v3"
	gpnet "github.com/shirou/gopsutil/v4/net"
	. "github.com/smartystreets/goconvey/convey"
	"github.com/ugorji/go/codec"
	"go.nanomsg.org/mangos/v3"
)

const (
	subscriptionA1ReqGroup          = "subscription-a1"
	liveSubscriptionNoUpdateTimeout = 100 * time.Millisecond

	// subscriptionSafeItemTTR is a server ItemTTR with enough headroom that a
	// runner-client's reserve -> Started (jstart) -> touch -> archive sequence
	// cannot be reclaimed mid-flight, even under the race detector on a heavily
	// oversubscribed CI runner. The TTR countdown starts at Reserve (the queue
	// touches the item then), so the whole reserve-response + Started round-trip
	// must fit inside it; a sub-second TTR can fire before Started lands under
	// load, reclaiming the job so jstart fails with "bad job (not in queue or
	// correct sub-queue)". A touched/short-lived job is never reclaimed, so this
	// generous value is free on the success path and does not slow the suite.
	subscriptionSafeItemTTR = 5 * time.Second

	// subscriptionLostItemTTR is used only by tests that intentionally let the
	// TTR expire to induce a "lost" (reclaimed) job. It is long enough that the
	// reserve -> Started setup completes first (so jstart can't race it under
	// load), yet short enough that the lost update still fires well within the
	// test's lost-update receive budget (the server emits the lost update at
	// roughly reserve_time + TTR). Tests pairing this with a sleep/deadline keep
	// that wait safely above this value so the lost state is still induced.
	subscriptionLostItemTTR = 1 * time.Second

	// wrAddWaitConnectTimeout is cmd/add.go's defaultAddTimeout: the connect
	// timeout `wr add -w` gives Connect() before subscribing with that same
	// client. It is deliberately larger than ClientMinRequestTimeout, which is
	// what makes a resubscribe cap recomputed from it a widening rather than a
	// narrowing.
	wrAddWaitConnectTimeout = 120 * time.Second

	// socketSwapReconnects, socketSwapDeadlineOps and socketSwapDeadlineWait
	// bound TestSubscriptionReconnectSocketSwap: the reconnecting goroutine
	// decides when the test ends, and the deadline goroutine paces itself so it
	// is still running when each socket swap lands without spinning a core to do
	// it. socketSwapDeadlineOps caps that goroutine's own iterations and nothing
	// else; reconnectWhileUsingRecvDeadline waits on both goroutines, so
	// reaching the cap does not end the test. Runtime is bounded by the
	// reconnect loop instead: socketSwapReconnects reconnects, each of which
	// only calls Connect() with the connect timeout it was given. If a reconnect
	// ever stalled past that, only go test's own timeout would end the run.
	// Observed runs use under 400 deadline ops, so the cap sits well above what
	// pacing at socketSwapDeadlineWait needs.
	socketSwapReconnects   = 20
	socketSwapDeadlineOps  = 20000
	socketSwapDeadlineWait = 100 * time.Microsecond

	// schedulingSlack is what a bounded wait may overrun its bound by on a
	// loaded runner. It is less than half the gap between a correctly bounded
	// wait and the wait each regression it guards against would produce.
	schedulingSlack = 400 * time.Millisecond
)

var (
	errAddAndWaitTimeout = errors.New("timed out waiting for AddAndWait")
	errNoReservedJob     = errors.New("reserve returned no job")
	errAsyncDriverWait   = errors.New("timed out waiting for async job driver")
	errNoRideOutWarning  = errors.New("timed out waiting for a request to ride out an outage")
)

var errNoRandomness = errors.New("no randomness")

// subscriptionRestartRetryTime is the reconnect retry budget for tests whose
// subscription must survive a manager restart. The budget starts when Stop
// breaks the long poll, so it has to cover the rest of Stop and the whole of
// the restart: 1.3-1.6s of a 2s budget with the test pinned to a busy core, and
// past it under more load. Only a failing reconnect ever waits it out.
const subscriptionRestartRetryTime = 30 * time.Second

// subscriptionUpdateWait bounds the wait for updates that must arrive. Only a
// missing update waits it out.
const subscriptionUpdateWait = 10 * time.Second

func TestLiveJobUpdateCwd(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("Live job updates normalise cwd display paths", t, func() {
		cwdBase := filepath.Dir(liveJTouchActualCwd)
		outsideCwd := filepath.Join(filepath.Dir(cwdBase), "other", "job1")
		job := &Job{
			Cmd:       "echo cwd",
			Cwd:       cwdBase,
			ActualCwd: cwdBase,
			State:     JobStateRunning,
		}

		update, err := jobUpdateFromLiveJob(job)
		So(err, ShouldBeNil)
		So(update.Cwd, ShouldEqual, "/")

		job.ActualCwd = outsideCwd
		update, err = jobUpdateFromLiveJob(job)
		So(err, ShouldBeNil)
		So(update.Cwd, ShouldEqual, outsideCwd)
	})
}

type addAndWaitResult struct {
	jobs []*Job
	err  error
}

func receiveAddAndWaitResult(resultCh <-chan addAndWaitResult, timeout time.Duration) addAndWaitResult {
	select {
	case result := <-resultCh:
		return result
	case <-time.After(timeout):
		return addAndWaitResult{err: errAddAndWaitTimeout}
	}
}

// TestClientAddAndWaitCancelledDuringOutage checks that an AddAndWait ended by
// its ctx while the manager is down returns within about the client timeout,
// instead of riding out the outage to fetch the jobs it saw finish.
func TestClientAddAndWaitCancelledDuringOutage(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("Given an AddAndWait that saw one of its two jobs finish, on a client that rides out outages", t, func() {
		const (
			unsubscribeWait = 500 * time.Millisecond
			// closeWait is how long Unsubscribe waits for the subscription's
			// poll goroutine, which may be resubscribing through the outage.
			closeWait = time.Second
		)

		defer setSubscriptionUnsubscribeTimeout(unsubscribeWait)()

		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionReconnectTimings(&serverConfig, 250*time.Millisecond, subscriptionRestartRetryTime)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		jq.RetryWhileManagerUnreachable(ctx)

		runner, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		waitCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		resultCh := addAndWaitAsync(waitCtx, jq, subscriptionTestJobs("subscription-outage-cancel", standardReqs, 2))

		archiveNextAddAndWaitJob(runner)
		disconnect(runner)

		// let the archive's update reach the subscription
		time.Sleep(time.Second)

		Convey("cancelling it after the manager stops returns within about the client timeout", func() {
			server.Stop(ctx, true)

			cancelledAt := time.Now()

			cancel()

			result := receiveAddAndWaitResult(resultCh, 2*subscriptionRestartRetryTime)

			So(time.Since(cancelledAt), ShouldBeLessThan,
				clientConnectTime+unsubscribeWait+closeWait+2*schedulingSlack)
			So(errors.Is(result.err, context.Canceled), ShouldBeTrue)
			So(result.jobs, ShouldBeEmpty)

			_, unfinished, found := strings.Cut(strings.SplitN(result.err.Error(), "\n", 2)[0],
				"unfinished job keys: ")
			So(found, ShouldBeTrue)
			So(strings.Split(unfinished, ", "), ShouldHaveLength, 1)
		})

		Convey("cancelling it while another request holds the client's lock returns within about the client "+
			"timeout", func() {
			// stands in for the subscription's resubscribe, which can hold
			// the lock through the outage. It is taken before the manager
			// stops, as that resubscribe could otherwise hold it for the rest
			// of its budget, the subscription give up first and the cancel
			// below then end a fetch that is riding out the outage instead.
			jq.Lock()

			server.Stop(ctx, true)

			cancelledAt := time.Now()

			cancel()

			result := receiveAddAndWaitResult(resultCh, 2*subscriptionRestartRetryTime)
			took := time.Since(cancelledAt)

			jq.Unlock()

			So(took, ShouldBeLessThan, clientConnectTime+unsubscribeWait+closeWait+2*schedulingSlack)
			So(errors.Is(result.err, context.Canceled), ShouldBeTrue)
			So(errors.Is(result.err, errClientBusy), ShouldBeTrue)
			So(result.jobs, ShouldBeEmpty)
		})
	})
}

// TestClientAddAndWaitCancelledAfterSubscriptionGaveUp checks that an
// AddAndWait whose subscription gave up on an outage, so that it rides out the
// outage to fetch the job it saw finish, still returns within about the client
// timeout once its ctx is cancelled, even while another request holds the
// client's lock.
func TestClientAddAndWaitCancelledAfterSubscriptionGaveUp(t *testing.T) {
	if runnermode || servermode {
		return
	}

	const (
		unsubscribeWait = 500 * time.Millisecond
		closeWait       = time.Second
		retryWait       = 250 * time.Millisecond
		// outageRetryTime is both the subscription's reconnect budget and the
		// fetch's ride-out budget. A fetch that ignored the cancel would go on
		// riding out for most of it, well past the bound below.
		outageRetryTime = 8 * time.Second
	)

	Convey("Given an AddAndWait that saw one of its two jobs finish, whose subscription then gave up on an "+
		"outage", t, func() {
		defer setSubscriptionUnsubscribeTimeout(unsubscribeWait)()

		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionReconnectTimings(&serverConfig, retryWait, outageRetryTime)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		logCtx, ridingOut := rideOutWarningCtx(ctx, requestMethodGetByCmd)
		jq.RetryWhileManagerUnreachable(logCtx)

		runner, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		waitCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		resultCh := addAndWaitAsync(waitCtx, jq, subscriptionTestJobs("subscription-gave-up-cancel", standardReqs, 2))

		archiveNextAddAndWaitJob(runner)
		disconnect(runner)

		// let the archive's update reach the subscription
		time.Sleep(time.Second)

		server.Stop(ctx, true)

		// the subscription gives up after its budget and its last reconnect
		// attempt, then the fetch's first attempt fails within the client
		// timeout; only a fetch that never rides out waits this out
		riding := receiveRideOutWarning(ridingOut,
			2*(outageRetryTime+subscriptionReconnectTimeout+retryWait+clientConnectTime))
		So(riding, ShouldBeNil)
		So(resultCh, ShouldHaveLength, 0)

		bound := clientConnectTime + unsubscribeWait + closeWait + 2*schedulingSlack

		Convey("cancelling it returns within about the client timeout", func() {
			cancelledAt := time.Now()

			cancel()

			result := receiveAddAndWaitResult(resultCh, 2*outageRetryTime)

			So(time.Since(cancelledAt), ShouldBeLessThan, bound)
			So(errors.Is(result.err, context.Canceled), ShouldBeTrue)
			So(result.jobs, ShouldBeEmpty)

			_, unfinished, found := strings.Cut(strings.SplitN(result.err.Error(), "\n", 2)[0],
				"unfinished job keys: ")
			So(found, ShouldBeTrue)
			So(strings.Split(unfinished, ", "), ShouldHaveLength, 1)
		})

		Convey("cancelling it while another request holds the client's lock returns within about the client "+
			"timeout", func() {
			jq.Lock()

			// the fetch waits at most retryWait between attempts, so its next
			// attempt is now waiting for the lock
			time.Sleep(retryWait + schedulingSlack)

			cancelledAt := time.Now()

			cancel()

			result := receiveAddAndWaitResult(resultCh, 2*bound)
			took := time.Since(cancelledAt)

			jq.Unlock()

			So(took, ShouldBeLessThan, bound)
			So(errors.Is(result.err, context.Canceled), ShouldBeTrue)
			So(result.jobs, ShouldBeEmpty)
		})
	})
}

// rideOutWarningCtx returns a ctx whose log handler closes the returned channel
// once a client riding out an outage (see RetryWhileManagerUnreachable) warns
// that a request of method could not reach the manager.
func rideOutWarningCtx(ctx context.Context, method string) (context.Context, <-chan struct{}) {
	warned := make(chan struct{})

	var once sync.Once

	handler := log15.FuncHandler(func(r log15.Record) error {
		if r.Msg != "manager unreachable; retrying request" {
			return nil
		}

		for i := 0; i+1 < len(r.Ctx); i += 2 {
			if r.Ctx[i] == "method" && r.Ctx[i+1] == method {
				once.Do(func() { close(warned) })
			}
		}

		return nil
	})

	return clog.ContextWithLogHandler(ctx, handler), warned
}

// receiveRideOutWarning waits up to timeout for warned to close, returning
// errNoRideOutWarning if it does not.
func receiveRideOutWarning(warned <-chan struct{}, timeout time.Duration) error {
	select {
	case <-warned:
		return nil
	case <-time.After(timeout):
		return errNoRideOutWarning
	}
}

// TestClientAddAndWaitCancelledWhileFetchWaitsForLock checks that an
// AddAndWait on a client that rides out outages, all of whose jobs finished,
// still returns them when its ctx is cancelled while the fetch of those jobs
// is waiting for the client's lock, since the manager can still be reached.
func TestClientAddAndWaitCancelledWhileFetchWaitsForLock(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("Given an AddAndWait on a client that rides out outages, whose only job finishes while another "+
		"request holds the client's lock", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		jq.RetryWhileManagerUnreachable(ctx)

		runner, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(runner)

		waitCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		resultCh := addAndWaitAsync(waitCtx, jq, subscriptionTestJobs("subscription-cancel-lock-wait", standardReqs, 1))

		// the manager registers the subscription before replying, and Lock
		// then waits for that request to let go of the lock
		So(serverClientSubscriptionCountBecomes(server, 1, subscriptionUpdateWait), ShouldBeTrue)

		// stands in for another request of this client in flight
		jq.Lock()

		locked := true

		defer func() {
			if locked {
				jq.Unlock()
			}
		}()

		archiveNextAddAndWaitJob(runner)

		Convey("cancelling it while the fetch waits for the lock still returns the job", func() {
			fetchWaited := fetchRideOutLockWaitBecomes(true, subscriptionUpdateWait)

			cancel()

			// the lock is let go only once the fetch's wait for it has ended,
			// so that the fetch cannot take it before seeing the cancel
			waitEnded := fetchRideOutLockWaitBecomes(false, subscriptionUpdateWait)

			locked = false

			jq.Unlock()

			So(fetchWaited, ShouldBeTrue)
			So(waitEnded, ShouldBeTrue)

			result := receiveAddAndWaitResult(resultCh, subscriptionUpdateWait)
			So(result.err, ShouldBeNil)
			So(result.jobs, ShouldHaveLength, 1)
			So(result.jobs[0].State, ShouldEqual, JobStateComplete)
		})
	})
}

// fetchRideOutLockWaitBecomes reports whether, within timeout, it becomes want
// that an AddAndWait's fetch of its finished jobs, riding out outages, is
// waiting for its client's lock.
func fetchRideOutLockWaitBecomes(want bool, timeout time.Duration) bool {
	deadline := time.After(timeout)

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		if waiting, ok := fetchRideOutWaitingForLock(); ok && waiting == want {
			return true
		}

		select {
		case <-deadline:
			return false
		case <-ticker.C:
		}
	}
}

// fetchRideOutWaitingForLock reports whether some goroutine is an AddAndWait's
// fetch, riding out outages, that is waiting for its client's lock, and false
// for ok if the goroutines could not be listed.
func fetchRideOutWaitingForLock() (waiting bool, ok bool) {
	var buf bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&buf, 2); err != nil {
		return false, false
	}

	for stack := range strings.SplitSeq(buf.String(), "\n\n") {
		ridingOut := strings.Contains(stack, "(*Client).fetchSeenTerminalJobs") &&
			strings.Contains(stack, "(*Client).requestOnceUnlessDone")
		if ridingOut && strings.Contains(stack, "(*Client).lockUnlessDone") {
			return true, true
		}
	}

	return false, true
}

func TestClientAddAndWait(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("AddAndWait returns all just-added complete and buried jobs by key", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		runner, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(runner)

		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		input := subscriptionTestJobs("subscription-e1-mixed", standardReqs, 3)
		resultCh := addAndWaitAsync(waitCtx, jq, input)

		archiveNextAddAndWaitJob(runner)
		buryNextAddAndWaitJob(runner, 12, "subscription e1 buried", "subscription e1 stderr")
		archiveNextAddAndWaitJob(runner)

		result := receiveAddAndWaitResult(resultCh, 6*time.Second)
		So(result.err, ShouldBeNil)
		So(result.jobs, ShouldHaveLength, 3)
		So(addAndWaitStatesByKey(result.jobs, input), ShouldResemble, []JobState{
			JobStateComplete,
			JobStateBuried,
			JobStateComplete,
		})
		So(addAndWaitExitCodesByKey(result.jobs, input), ShouldResemble, []int{0, 12, 0})
	})

	Convey("AddAndWait of a job given twice returns it once", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		runner, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(runner)

		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		one := subscriptionTestJobs("subscription-e1-twice", standardReqs, 1)
		resultCh := addAndWaitAsync(waitCtx, jq, []*Job{one[0], one[0]})

		archiveNextAddAndWaitJob(runner)

		result := receiveAddAndWaitResult(resultCh, 6*time.Second)
		So(result.err, ShouldBeNil)
		So(result.jobs, ShouldHaveLength, 1)
	})

	Convey("AddAndWait returns a successful complete job with exit code 0", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		runner, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(runner)

		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		input := subscriptionTestJobs("subscription-e1-complete", standardReqs, 1)
		resultCh := addAndWaitAsync(waitCtx, jq, input)

		archiveNextAddAndWaitJobWithOutput(runner, "subscription e1 stdout", "subscription e1 stderr")

		result := receiveAddAndWaitResult(resultCh, 6*time.Second)
		So(result.err, ShouldBeNil)
		So(result.jobs, ShouldHaveLength, 1)
		So(result.jobs[0].State, ShouldEqual, JobStateComplete)
		So(result.jobs[0].Exitcode, ShouldEqual, 0)

		stdout, err := result.jobs[0].StdOut()
		So(err, ShouldBeNil)
		So(stdout, ShouldEqual, "")

		stderr, err := result.jobs[0].StdErr()
		So(err, ShouldBeNil)
		So(stderr, ShouldEqual, "")
	})

	Convey("AddAndWait returns a buried job with non-zero exit code and inline stderr without a Go error", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		runner, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(runner)

		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		input := subscriptionTestJobs("subscription-e1-buried", standardReqs, 1)
		resultCh := addAndWaitAsync(waitCtx, jq, input)

		buryNextAddAndWaitJob(runner, 29, "subscription e1 failed", "subscription e1 failed stderr")

		result := receiveAddAndWaitResult(resultCh, 6*time.Second)
		So(result.err, ShouldBeNil)
		So(result.jobs, ShouldHaveLength, 1)
		So(result.jobs[0].State, ShouldEqual, JobStateBuried)
		So(result.jobs[0].Exitcode, ShouldEqual, 29)

		stderr, err := result.jobs[0].StdErr()
		So(err, ShouldBeNil)
		So(stderr, ShouldContainSubstring, "subscription e1 failed stderr")
	})

	Convey("AddAndWait catch-up counts a job that completes before its internal subscription", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		runner, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(runner)

		workerDone := archiveNextAddAndWaitJobAsync(runner)

		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		input := subscriptionTestJobs("subscription-e1-catch-up", standardReqs, 1)
		resultCh := addAndWaitAsync(waitCtx, jq, input)

		So(receiveAsyncError(workerDone, 2*time.Second), ShouldBeNil)

		result := receiveAddAndWaitResult(resultCh, 6*time.Second)
		So(result.err, ShouldBeNil)
		So(result.jobs, ShouldHaveLength, 1)
		So(result.jobs[0].State, ShouldEqual, JobStateComplete)
		So(result.jobs[0].Key(), ShouldEqual, input[0].Key())
	})

	Convey("AddAndWait rerun waits for the live job instead of archived catch-up", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		runner, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(runner)

		prefix := "subscription-e1-rerun-live"
		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs(prefix, standardReqs, 1), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		archiveNextAddAndWaitJob(runner)

		waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()

		input := subscriptionTestJobs(prefix, standardReqs, 1)
		resultCh := addAndWaitAsyncWithIgnoreComplete(waitCtx, jq, input, false)

		job := startNextAddAndWaitJob(runner)

		time.Sleep(200 * time.Millisecond)

		select {
		case result := <-resultCh:
			So(result.err, ShouldNotBeNil)
			So("AddAndWait returned before the live rerun terminal event", ShouldBeBlank)
		default:
		}

		So(runner.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)

		result := receiveAddAndWaitResult(resultCh, 3*time.Second)
		So(result.err, ShouldBeNil)
		So(result.jobs, ShouldHaveLength, 1)
		So(result.jobs[0].State, ShouldEqual, JobStateComplete)
		So(result.jobs[0].Key(), ShouldEqual, ids[0])
	})

	Convey("AddAndWait deadline returns gathered jobs and names unfinished lost keys", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		// This test is driven by the wait DEADLINE firing while the second job
		// is unfinished, not by the TTR: a key is "unfinished" simply because no
		// terminal event was seen for it, regardless of whether the server has
		// reclaimed it. So use a TTR with headroom that won't fire within the
		// deadline (a sub-second TTR previously raced the reserve -> jstart setup
		// under load, failing jstart with "bad job" before the deadline logic
		// ran at all).
		applySubscriptionTimings(&serverConfig, subscriptionSafeItemTTR)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		runner, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(runner)

		// The deadline must fire while the second job is still unfinished, but
		// only after the first job's completion has been gathered. The first
		// job can only be gathered while the wait is in progress (a job that is
		// already complete when AddAndWait is called is excluded by
		// AddAndReturnIDs), so the deadline has to outlast the runner
		// reserve+start+archive round-trips and their event propagation. A few
		// hundred ms is plenty on an idle machine, but under heavily
		// oversubscribed CI those round-trips can stretch, so give a generous
		// margin rather than racing a sub-second deadline (the previous 200ms
		// intermittently fired before the first job was gathered, wrongly
		// listing it among the unfinished keys). It also stays below the TTR so
		// the second job is still cleanly running (not yet reclaimed) when it
		// fires.
		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()

		input := subscriptionTestJobs("subscription-e1-deadline", standardReqs, 2)
		resultCh := addAndWaitAsync(waitCtx, jq, input)

		archiveNextAddAndWaitJob(runner)
		_ = startNextAddAndWaitJob(runner)

		result := receiveAddAndWaitResult(resultCh, 5*time.Second)
		So(errors.Is(result.err, context.DeadlineExceeded), ShouldBeTrue)
		So(result.err.Error(), ShouldContainSubstring, input[1].Key())
		So(result.err.Error(), ShouldNotContainSubstring, input[0].Key())
		So(result.jobs, ShouldHaveLength, 1)
		So(result.jobs[0].Key(), ShouldEqual, input[0].Key())
		So(result.jobs[0].State, ShouldEqual, JobStateComplete)
	})

	Convey("AddAndWait ignores a lost update and waits for the later terminal event", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		// This test intentionally lets the TTR expire while the runner stalls, so
		// the server reclaims the job and emits a (non-terminal) lost update; the
		// point is that AddAndWait ignores it and only returns on the real
		// terminal event (the later archive). subscriptionLostItemTTR is large
		// enough that the reserve -> jstart setup below completes first (so jstart
		// can't race it under the race detector on a loaded CI runner, which used
		// to fail with "bad job"), while the stall sleep is kept comfortably above
		// it so the lost update still fires mid-stall.
		applySubscriptionTimings(&serverConfig, subscriptionLostItemTTR)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		runner, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(runner)

		// The wait deadline must outlast the whole induced sequence (setup + stall
		// + archive + terminal-event propagation) so AddAndWait waits for the
		// terminal event rather than deadlining; keep it well above lostStallSleep.
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		input := subscriptionTestJobs("subscription-e1-lost-then-complete", standardReqs, 1)
		resultCh := addAndWaitAsync(waitCtx, jq, input)

		job := startNextAddAndWaitJob(runner)

		// Stall longer than the TTR so the server reclaims the job and emits the
		// lost update during the stall (TTR < this sleep), then archive to deliver
		// the terminal event AddAndWait must wait for.
		const lostStallSleep = 3 * subscriptionLostItemTTR / 2 // 1.5s, > 1s TTR
		time.Sleep(lostStallSleep)

		select {
		case result := <-resultCh:
			So(result.err, ShouldNotBeNil)
			So("AddAndWait returned before the terminal event", ShouldBeBlank)
		default:
		}

		So(runner.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)

		result := receiveAddAndWaitResult(resultCh, 3*time.Second)
		So(result.err, ShouldBeNil)
		So(result.jobs, ShouldHaveLength, 1)
		So(result.jobs[0].State, ShouldEqual, JobStateComplete)
		So(result.jobs[0].Key(), ShouldEqual, input[0].Key())
	})
}

func archiveNextAddAndWaitJob(jq *Client) {
	archiveNextAddAndWaitJobWithOutput(jq, "", "")
}

func archiveNextAddAndWaitJobWithOutput(jq *Client, stdout string, stderr string) {
	job := startNextAddAndWaitJob(jq)
	endState := &JobEndState{
		Exited:   true,
		Exitcode: 0,
		EndTime:  time.Now(),
		Stdout:   compressStd([]byte(stdout)),
		Stderr:   compressStd([]byte(stderr)),
	}

	So(jq.Archive(job, endState), ShouldBeNil)
}

func startNextAddAndWaitJob(jq *Client) *Job {
	job, err := reserveAndStartAddAndWaitJob(jq)
	So(err, ShouldBeNil)
	So(job, ShouldNotBeNil)

	if job == nil {
		return &Job{}
	}

	return job
}

func reserveAndStartAddAndWaitJob(jq *Client) (*Job, error) {
	job, err := jq.Reserve(2 * time.Second)
	if err != nil {
		return nil, err
	}

	if job == nil {
		return nil, errNoReservedJob
	}

	if err = jq.Started(job, os.Getpid()); err != nil {
		return nil, err
	}

	return job, nil
}

func buryNextAddAndWaitJob(jq *Client, exitCode int, failReason string, stderr string) {
	job := startNextAddAndWaitJob(jq)
	endState := &JobEndState{
		Exited:   true,
		Exitcode: exitCode,
		EndTime:  time.Now(),
		Stderr:   compressStd([]byte(stderr)),
	}

	So(jq.Bury(job, endState, failReason), ShouldBeNil)
}

func addAndWaitStatesByKey(got []*Job, input []*Job) []JobState {
	byKey := addAndWaitJobsByKey(got)
	states := make([]JobState, 0, len(input))

	for _, job := range input {
		if gotJob := byKey[job.Key()]; gotJob != nil {
			states = append(states, gotJob.State)
		} else {
			states = append(states, JobState("missing"))
		}
	}

	return states
}

func addAndWaitJobsByKey(jobs []*Job) map[string]*Job {
	byKey := make(map[string]*Job, len(jobs))

	for _, job := range jobs {
		byKey[job.Key()] = job
	}

	return byKey
}

func addAndWaitExitCodesByKey(got []*Job, input []*Job) []int {
	byKey := addAndWaitJobsByKey(got)
	exitCodes := make([]int, 0, len(input))

	for _, job := range input {
		if gotJob := byKey[job.Key()]; gotJob != nil {
			exitCodes = append(exitCodes, gotJob.Exitcode)
		} else {
			exitCodes = append(exitCodes, -999999)
		}
	}

	return exitCodes
}

func archiveNextAddAndWaitJobAsync(jq *Client) <-chan error {
	done := make(chan error, 1)

	go func() {
		job, err := reserveAndStartAddAndWaitJob(jq)
		if err != nil {
			done <- err

			return
		}

		done <- jq.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()})
	}()

	return done
}

func receiveAsyncError(done <-chan error, timeout time.Duration) error {
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		return errAsyncDriverWait
	}
}

func addAndWaitAsync(ctx context.Context, jq *Client, jobs []*Job) <-chan addAndWaitResult {
	return addAndWaitAsyncWithIgnoreComplete(ctx, jq, jobs, true)
}

func addAndWaitAsyncWithIgnoreComplete(
	ctx context.Context,
	jq *Client,
	jobs []*Job,
	ignoreComplete bool,
) <-chan addAndWaitResult {
	resultCh := make(chan addAndWaitResult, 1)

	go func() {
		got, err := jq.AddAndWait(ctx, jobs, envVars, ignoreComplete)
		resultCh <- addAndWaitResult{jobs: got, err: err}
	}()

	return resultCh
}

func TestLiveJobSubscriptions(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("A live jtouch is delivered to key and status details subscribers", t, func() {
		ctx := context.Background()

		server, jq, runner, token, standardReqs := startSubscriptionIntegration(ctx, t)
		defer server.Stop(ctx, true)
		defer disconnect(jq)
		defer disconnect(runner)

		job := addAndStartLiveSubscriptionJob(server, jq, runner, standardReqs, "subscription-b2-live")
		sub, err := jq.SubscribeToJobKeys(ctx, []string{job.Key()})
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		ws, cleanup := openStatusDetailsSubscription(ctx, server, token, job.RepGroup, job.Key())
		defer cleanup()

		_, err = runner.touch(job, &JobEndState{
			Cwd:     liveJTouchActualCwd,
			PeakRAM: 321,
			CPUtime: 4 * time.Second,
			Stdout:  compressStd([]byte("out\n")),
			Stderr:  compressStd([]byte("err\n")),
		})
		So(err, ShouldBeNil)

		updates, ok := collectSubscriptionUpdates(sub, 1)
		So(ok, ShouldBeTrue)
		So(updates, ShouldHaveLength, 1)
		assertLiveJobUpdate(updates[0], job.Key())

		status, ok := readJStatusMatching(ws, func(status JStatus) bool {
			return status.Key == job.Key() && status.IsPushUpdate && status.PeakRAM == 321
		})
		So(ok, ShouldBeTrue)
		So(status.State, ShouldEqual, JobStateRunning)
		So(status.CPUtime, ShouldEqual, 4)
		So(status.StdOut, ShouldEqual, "out\n")
		So(status.StdErr, ShouldEqual, "err\n")
	})

	Convey("AddAndWait ignores live updates and waits for the terminal event", t, func() {
		ctx := context.Background()

		server, jq, runner, _, standardReqs := startSubscriptionIntegration(ctx, t)
		defer server.Stop(ctx, true)
		defer disconnect(jq)
		defer disconnect(runner)

		input := subscriptionTestJobs("subscription-b2-add-and-wait-live", standardReqs, 1)

		waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()

		resultCh := addAndWaitAsync(waitCtx, jq, input)

		So(pollUntil(func() bool {
			return server.hasClientSubscriptionsForJobUpdate(input[0].Key(), input[0].RepGroup, JobStateComplete, false)
		}), ShouldBeTrue)

		job := startNextAddAndWaitJob(runner)
		_, err := runner.touch(job, &JobEndState{
			Cwd:     liveJTouchActualCwd,
			PeakRAM: 321,
			CPUtime: 4 * time.Second,
			Stdout:  compressStd([]byte("out\n")),
		})
		So(err, ShouldBeNil)

		select {
		case result := <-resultCh:
			So(result.err, ShouldNotBeNil)
			So("AddAndWait returned after a live update", ShouldBeBlank)
		case <-time.After(100 * time.Millisecond):
		}

		So(runner.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)

		result := receiveAddAndWaitResult(resultCh, 3*time.Second)
		So(result.err, ShouldBeNil)
		So(result.jobs, ShouldHaveLength, 1)
		So(result.jobs[0].State, ShouldEqual, JobStateComplete)
		So(result.jobs[0].Key(), ShouldEqual, input[0].Key())
	})

	Convey("A RepGroup subscription does not complete from a live update", t, func() {
		ctx := context.Background()

		server, jq, runner, _, standardReqs := startSubscriptionIntegration(ctx, t)
		defer server.Stop(ctx, true)
		defer disconnect(jq)
		defer disconnect(runner)

		job := addAndStartLiveSubscriptionJob(server, jq, runner, standardReqs, "subscription-b2-repgroup-live")
		sub, err := jq.SubscribeToRepGroup(ctx, job.RepGroup)
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		_, err = runner.touch(job, &JobEndState{
			Cwd:     liveJTouchActualCwd,
			PeakRAM: 321,
			Stdout:  compressStd([]byte("out\n")),
		})
		So(err, ShouldBeNil)

		assertNoJobUpdateKind(sub.Updates(), JobUpdateRepGroupDone)
	})

	Convey("An older runner touch sends no live subscription or status update", t, func() {
		ctx := context.Background()

		server, jq, runner, token, standardReqs := startSubscriptionIntegration(ctx, t)
		defer server.Stop(ctx, true)
		defer disconnect(jq)
		defer disconnect(runner)

		job, sub, ws, cleanup := watchLiveSubscriptionJob(ctx, server, jq, runner, token, standardReqs,
			"subscription-b2-older-runner")
		defer sub.Unsubscribe()
		defer cleanup()

		_, err := runner.touch(job, &JobEndState{})
		So(err, ShouldBeNil)

		assertNoJobUpdateKind(sub.Updates(), JobUpdateLive)
		assertNoPushedJStatus(ws, job.Key(), 100*time.Millisecond)
	})

	Convey("A live touch with the secure gate disabled sends no live updates", t, func() {
		ctx := context.Background()

		server, jq, runner, token, standardReqs := startSubscriptionIntegration(ctx, t)
		defer server.Stop(ctx, true)
		defer disconnect(jq)
		defer disconnect(runner)

		job, sub, ws, cleanup := watchLiveSubscriptionJob(ctx, server, jq, runner, token, standardReqs,
			"subscription-b2-disabled-live")
		defer sub.Unsubscribe()
		defer cleanup()

		server.ssmutex.Lock()
		server.ServerInfo.WebPort = ""
		server.ssmutex.Unlock()

		_, err := runner.touch(job, &JobEndState{
			Cwd:     liveJTouchActualCwd,
			PeakRAM: 321,
			Stdout:  compressStd([]byte("out\n")),
		})
		So(err, ShouldBeNil)

		assertNoJobUpdateKind(sub.Updates(), JobUpdateLive)
		assertNoPushedJStatus(ws, job.Key(), 100*time.Millisecond)
	})

	Convey("A live touch with an invalid token is denied without live updates", t, func() {
		ctx := context.Background()

		server, jq, runner, token, standardReqs := startSubscriptionIntegration(ctx, t)
		defer server.Stop(ctx, true)
		defer disconnect(jq)
		defer disconnect(runner)

		job, sub, ws, cleanup := watchLiveSubscriptionJob(ctx, server, jq, runner, token, standardReqs,
			"subscription-b2-invalid-live")
		defer sub.Unsubscribe()
		defer cleanup()

		runner.token = []byte(strings.Repeat("y", tokenLength))
		_, err := runner.touch(job, &JobEndState{
			Cwd:     liveJTouchActualCwd,
			PeakRAM: 321,
			Stdout:  compressStd([]byte("out\n")),
		})
		So(err, ShouldNotBeNil)

		var jqErr Error
		So(errors.As(err, &jqErr), ShouldBeTrue)
		So(jqErr.Err, ShouldEqual, ErrPermissionDenied)
		assertNoJobUpdateKind(sub.Updates(), JobUpdateLive)
		assertNoPushedJStatus(ws, job.Key(), 100*time.Millisecond)
	})
}

func startSubscriptionIntegration(
	ctx context.Context,
	t *testing.T,
) (*Server, *Client, *Client, []byte, *jqs.Requirements) {
	t.Helper()

	serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
	server, _, token, err := serve(ctx, serverConfig)
	So(err, ShouldBeNil)

	jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
	So(err, ShouldBeNil)

	runner, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
	So(err, ShouldBeNil)

	return server, jq, runner, token, standardReqs
}

func addAndStartLiveSubscriptionJob(
	server *Server,
	jq *Client,
	runner *Client,
	standardReqs *jqs.Requirements,
	prefix string,
) *Job {
	reqs := *standardReqs
	reqs.Other = map[string]string{liveStatusCloudUser: liveStatusCloudUser}
	job := &Job{
		Cmd:          "echo " + prefix,
		Cwd:          testCwd,
		ReqGroup:     prefix,
		Requirements: &reqs,
		RepGroup:     prefix,
	}

	ids, err := jq.AddAndReturnIDs([]*Job{job}, envVars, true)
	So(err, ShouldBeNil)
	So(ids, ShouldHaveLength, 1)

	running, err := runner.Reserve(2 * time.Second)
	So(err, ShouldBeNil)
	So(running, ShouldNotBeNil)

	if running == nil {
		return &Job{}
	}

	So(running.Key(), ShouldEqual, ids[0])
	So(runner.Started(running, 44), ShouldBeNil)

	running.Host = liveStatusHost
	running.HostIP = liveStatusHostIP
	running.Pid = 44
	item, err := server.q.Get(running.Key())
	So(err, ShouldBeNil)

	serverJob, ok := item.Data().(*Job)
	So(ok, ShouldBeTrue)
	serverJob.Lock()
	serverJob.Host = liveStatusHost
	serverJob.HostIP = liveStatusHostIP
	serverJob.Pid = 44
	serverJob.Unlock()

	return running
}

func openStatusDetailsSubscription(
	ctx context.Context,
	server *Server,
	token []byte,
	repGroup string,
	key string,
) (*websocket.Conn, func()) {
	testServer := httptest.NewServer(webInterfaceStatusWS(ctx, server))
	wsURL := "ws" + strings.TrimPrefix(testServer.URL, "http")
	header := http.Header{}
	header.Add("Authorization", "Bearer "+string(token))

	ws, err := drainWebSocket(wsURL, header)
	So(err, ShouldBeNil)

	err = ws.WriteJSON(jstatusReq{
		Request:  jstatusRequestDetails,
		RepGroup: repGroup,
		State:    JobStateRunning,
	})
	So(err, ShouldBeNil)

	status, ok := readJStatusMatching(ws, func(status JStatus) bool {
		return status.Key == key && !status.IsPushUpdate
	})
	So(ok, ShouldBeTrue)
	So(status.State, ShouldEqual, JobStateRunning)

	return ws, func() {
		_ = ws.Close()
		testServer.Close()
	}
}

func assertLiveJobUpdate(update *JobUpdate, key string) {
	So(update.Kind, ShouldEqual, JobUpdateLive)
	So(update.Key, ShouldEqual, key)
	So(update.State, ShouldEqual, JobStateRunning)
	So(update.PeakRAM, ShouldEqual, 321)
	So(update.CPUtime, ShouldEqual, 4*time.Second)
	So(update.StdOut, ShouldEqual, "out\n")
	So(update.StdErr, ShouldEqual, "err\n")
	So(update.Host, ShouldEqual, "worker1")
	So(update.HostIP, ShouldEqual, "10.0.0.8")
	So(update.Pid, ShouldEqual, 44)
	So(update.CwdBase, ShouldEqual, testCwd)
	So(update.Cwd, ShouldEqual, "/wr/job1")
	So(update.SSHCommand, ShouldNotBeBlank)
}

func assertNoJobUpdateKind(updates <-chan *JobUpdate, kind JobUpdateKind) {
	timer := time.NewTimer(liveSubscriptionNoUpdateTimeout)
	defer timer.Stop()

	for {
		select {
		case update, ok := <-updates:
			if !ok {
				return
			}

			So(update.Kind, ShouldNotEqual, kind)
		case <-timer.C:
			return
		}
	}
}

func watchLiveSubscriptionJob(
	ctx context.Context,
	server *Server,
	jq *Client,
	runner *Client,
	token []byte,
	standardReqs *jqs.Requirements,
	prefix string,
) (*Job, *Subscription, *websocket.Conn, func()) {
	job := addAndStartLiveSubscriptionJob(server, jq, runner, standardReqs, prefix)
	sub, err := jq.SubscribeToJobKeys(ctx, []string{job.Key()})
	So(err, ShouldBeNil)

	ws, cleanup := openStatusDetailsSubscription(ctx, server, token, job.RepGroup, job.Key())

	return job, sub, ws, cleanup
}

func assertNoPushedJStatus(ws *websocket.Conn, key string, timeout time.Duration) {
	So(ws.SetReadDeadline(time.Now().Add(timeout)), ShouldBeNil)
	defer clearReadDeadlineBestEffort(ws)

	for {
		var status JStatus

		err := ws.ReadJSON(&status)
		if err != nil {
			return
		}

		So(status.Key == key && status.IsPushUpdate, ShouldBeFalse)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) {
	return 0, errNoRandomness
}

func TestSubscriptionIDMintFailure(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("A subscription id that can't be minted fails the subscribe, not the manager", t, func() {
		ctx := context.Background()
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)

		// swapped before serve, so every handler goroutine is started after it
		// and restored only after Stop has waited for them
		realGen := subscriptionIDGen
		subscriptionIDGen = uuid.NewGenWithOptions(uuid.WithRandomReader(failingReader{}))

		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer func() {
			server.Stop(ctx, true)

			subscriptionIDGen = realGen
		}()

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-mint-failure"})
		So(sub, ShouldBeNil)

		var jqErr Error

		So(errors.As(err, &jqErr), ShouldBeTrue)
		So(jqErr.Err, ShouldEqual, ErrInternalError)
		So(serverClientSubscriptionCount(server), ShouldEqual, 0)

		_, err = server.registerStatusSubscription()
		So(err, ShouldNotBeNil)
		So(errors.Is(err, errSubscriptionClosed), ShouldBeFalse)

		_, err = jq.Ping(clientConnectTime)
		So(err, ShouldBeNil)
	})
}

func TestSubscriptionLongPollOverExistingPort(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("SubscribeToJobKeys opens one dedicated long-poll socket to the existing mangos port", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		ids, err := jq.AddAndReturnIDs([]*Job{{
			Cmd:          "echo subscription a1 dial",
			Cwd:          testCwd,
			ReqGroup:     subscriptionA1ReqGroup,
			Requirements: standardReqs,
			RepGroup:     subscriptionA1ReqGroup,
		}}, envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		sub, err := jq.SubscribeToJobKeys(ctx, ids)
		So(err, ShouldBeNil)
		So(sub, ShouldNotBeNil)
		So(sub.Err(), ShouldBeNil)
		So(sub.dialAddr, ShouldEqual, jq.ServerInfo.Addr)
		sub.Unsubscribe()
	})

	Convey("A subscribed complete transition is delivered promptly through the parked waitForUpdates reply", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		ids, err := jq.AddAndReturnIDs([]*Job{{
			Cmd:          "echo subscription a1 complete",
			Cwd:          testCwd,
			ReqGroup:     subscriptionA1ReqGroup,
			Requirements: standardReqs,
			RepGroup:     subscriptionA1ReqGroup,
		}}, envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		sub, err := jq.SubscribeToJobKeys(ctx, ids)
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		job, err := jq.Reserve(50 * time.Millisecond)
		So(err, ShouldBeNil)
		So(job.Key(), ShouldEqual, ids[0])
		err = jq.Started(job, os.Getpid())
		So(err, ShouldBeNil)

		transitioned := time.Now()
		err = jq.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: transitioned})
		So(err, ShouldBeNil)

		select {
		case update := <-sub.Updates():
			So(time.Since(transitioned), ShouldBeLessThan, time.Second)
			So(update.Kind, ShouldEqual, JobUpdateTerminal)
			So(update.State, ShouldEqual, JobStateComplete)
			So(update.Key, ShouldEqual, ids[0])
		case <-time.After(time.Second):
			So("timed out waiting for subscription update", ShouldBeBlank)
		}
	})

	Convey("A subscribed job receives suspended and resumed state changes", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		job := &Job{
			Cmd:          "echo subscription suspend resume",
			Cwd:          testCwd,
			ReqGroup:     subscriptionA1ReqGroup,
			Requirements: standardReqs,
			RepGroup:     subscriptionA1ReqGroup,
		}
		ids, err := jq.AddAndReturnIDs([]*Job{job}, envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		sub, err := jq.SubscribeToJobKeys(ctx, ids)
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		changed, err := jq.Suspend([]*JobEssence{job.ToEssense()})
		So(err, ShouldBeNil)
		So(changed, ShouldEqual, 1)

		update := receiveSubscriptionUpdate(sub, time.Second)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateStateChange)
		So(update.Key, ShouldEqual, ids[0])
		So(update.State, ShouldEqual, JobStateSuspended)

		changed, err = jq.Resume([]*JobEssence{job.ToEssense()})
		So(err, ShouldBeNil)
		So(changed, ShouldEqual, 1)

		update = receiveSubscriptionUpdate(sub, time.Second)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateStateChange)
		So(update.Key, ShouldEqual, ids[0])
		So(update.State, ShouldEqual, JobStateReady)
	})

	Convey("Active subscriptions do not add any new server listening ports", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		before, err := listeningTCPPortsForCurrentProcess()
		So(err, ShouldBeNil)
		So(before, ShouldContain, portNumber(server.ServerInfo.Port))
		So(before, ShouldContain, portNumber(server.ServerInfo.WebPort))

		ids, err := jq.AddAndReturnIDs([]*Job{{
			Cmd:          "echo subscription a1 ports",
			Cwd:          testCwd,
			ReqGroup:     subscriptionA1ReqGroup,
			Requirements: standardReqs,
			RepGroup:     subscriptionA1ReqGroup,
		}}, envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		sub, err := jq.SubscribeToJobKeys(ctx, ids)
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		after, err := listeningTCPPortsForCurrentProcess()
		So(err, ShouldBeNil)
		So(after, ShouldResemble, before)
		So(server.ServerInfo.Port, ShouldNotBeBlank)
		So(server.ServerInfo.WebPort, ShouldNotBeBlank)
	})

	Convey("Existing Add and Get client behaviour is unchanged when no subscription is used", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		job := &Job{
			Cmd:          "echo subscription a1 unchanged",
			Cwd:          testCwd,
			ReqGroup:     subscriptionA1ReqGroup,
			Requirements: standardReqs,
			RepGroup:     subscriptionA1ReqGroup,
		}
		added, existed, err := jq.Add([]*Job{job}, envVars, true)
		So(err, ShouldBeNil)
		So(added, ShouldEqual, 1)
		So(existed, ShouldEqual, 0)

		got, err := jq.GetByEssence(job.ToEssense(), false, false)
		So(err, ShouldBeNil)
		So(got, ShouldNotBeNil)
		So(got.Cmd, ShouldEqual, job.Cmd)
		So(got.State, ShouldEqual, JobStateReady)
	})
}

func TestSubscriptionBoundedIsolatedBuffer(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("A full subscriber parks one delivery worker instead of one goroutine per blocked event", t, func() {
		total := serverSubscriptionQueueSize + 16
		keys := subscriptionTestKeys("subscription-d2-worker", total)
		sub := newServerSubscription(keys, "", nil)

		defer sub.close()

		deliveries := make([]repGroupSubscriptionUpdate, 0, total)
		for _, key := range keys {
			deliveries = append(deliveries, repGroupSubscriptionUpdate{
				sub: sub,
				update: &JobUpdate{
					Kind:  JobUpdateTerminal,
					Key:   key,
					State: JobStateComplete,
				},
			})
		}

		before := subscriptionEnqueueGoroutines()

		(&Server{}).enqueueSubscriptionDeliveries(deliveries)

		So(serverSubscriptionQueueDepthBecomes(sub, serverSubscriptionQueueSize, time.Second), ShouldBeTrue)
		So(maxSubscriptionEnqueueGoroutines(100*time.Millisecond), ShouldBeLessThanOrEqualTo, before+1)
	})

	Convey("A full subscriber does not stall a peer receiving many terminal updates", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		total := serverSubscriptionQueueSize + 8
		itemdefs, ids := buriedSubscriptionItemDefs("subscription-d2-shared", standardReqs, total)

		stalledID, err := server.registerClientSubscription(ids, "")
		So(err, ShouldBeNil)

		peerID, err := server.registerClientSubscription(ids, "")
		So(err, ShouldBeNil)

		defer server.unregisterClientSubscription(peerID)

		added, dups, err := server.enqueueItems(ctx, itemdefs)
		So(err, ShouldBeNil)
		So(added, ShouldEqual, total)
		So(dups, ShouldEqual, 0)

		updates, ok := collectServerSubscriptionUpdatesByID(server, peerID, total, time.Second)
		peerCount := len(updates)

		server.unregisterClientSubscription(stalledID)

		So(ok, ShouldBeTrue)
		So(peerCount, ShouldEqual, total)
		So(distinctSubscriptionUpdateKeys(updates), ShouldEqual, total)
	})

	Convey("A subscriber receives every terminal event after its full queue resumes", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		total := serverSubscriptionQueueSize + 8
		itemdefs, ids := buriedSubscriptionItemDefs("subscription-d2-resume", standardReqs, total)

		subID, err := server.registerClientSubscription(ids, "")
		So(err, ShouldBeNil)

		defer server.unregisterClientSubscription(subID)

		sub, exists := server.clientSubscription(subID)
		So(exists, ShouldBeTrue)

		added, dups, err := server.enqueueItems(ctx, itemdefs)
		So(err, ShouldBeNil)
		So(added, ShouldEqual, total)
		So(dups, ShouldEqual, 0)
		So(serverSubscriptionQueueDepthBecomes(sub, serverSubscriptionQueueSize, time.Second), ShouldBeTrue)

		updates, ok := collectServerSubscriptionUpdatesByID(server, subID, total, time.Second)
		So(ok, ShouldBeTrue)
		So(updates, ShouldHaveLength, total)
		So(distinctSubscriptionUpdateKeys(updates), ShouldEqual, total)
	})

	Convey("A stalled subscriber does not stop unrelated terminal transitions becoming observable", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		total := serverSubscriptionQueueSize + 1
		itemdefs, stalledIDs := buriedSubscriptionItemDefs("subscription-d2-stalled", standardReqs, total)

		stalledID, err := server.registerClientSubscription(stalledIDs, "")
		So(err, ShouldBeNil)

		defer server.unregisterClientSubscription(stalledID)

		stalled, exists := server.clientSubscription(stalledID)
		So(exists, ShouldBeTrue)

		added, dups, err := server.enqueueItems(ctx, itemdefs)
		So(err, ShouldBeNil)
		So(added, ShouldEqual, total)
		So(dups, ShouldEqual, 0)
		So(serverSubscriptionQueueDepthBecomes(stalled, serverSubscriptionQueueSize, time.Second), ShouldBeTrue)

		independentDone := archiveIndependentSubscriptionJob(jq, standardReqs, "subscription-d2-independent")
		So(completeJobsByRepGroupBecome(jq, "subscription-d2-independent", 1, time.Second), ShouldBeTrue)

		server.unregisterClientSubscription(stalledID)
		So(completionFinished(independentDone, time.Second), ShouldBeTrue)
	})
}

func subscriptionTestKeys(prefix string, count int) []string {
	keys := make([]string, 0, count)

	for i := range count {
		keys = append(keys, fmt.Sprintf("%s-%d", prefix, i))
	}

	return keys
}

func TestSubscriptionAtLeastOnceDedup(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("SubscribeToJobKeys delivers a terminal update when completion races the subscribe call", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs("subscription-d3-race", standardReqs, 1), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		job, err := jq.Reserve(50 * time.Millisecond)
		So(err, ShouldBeNil)
		So(job.Key(), ShouldEqual, ids[0])
		So(jq.Started(job, os.Getpid()), ShouldBeNil)

		type subscribeResult struct {
			sub *Subscription
			err error
		}

		subscribed := make(chan subscribeResult, 1)

		go func() {
			sub, subErr := jq.SubscribeToJobKeys(ctx, ids)
			subscribed <- subscribeResult{sub: sub, err: subErr}
		}()

		So(jq.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)

		var result subscribeResult
		select {
		case result = <-subscribed:
		case <-time.After(time.Second):
			So("timed out waiting for SubscribeToJobKeys", ShouldBeBlank)

			return
		}

		So(result.err, ShouldBeNil)
		So(result.sub, ShouldNotBeNil)

		if result.err != nil || result.sub == nil {
			return
		}

		defer result.sub.Unsubscribe()

		updates, ok := collectSubscriptionUpdates(result.sub, 1)
		So(ok, ShouldBeTrue)
		So(updates, ShouldHaveLength, 1)

		if second := receiveSubscriptionUpdate(result.sub, 150*time.Millisecond); second != nil {
			updates = append(updates, second)
		}

		for _, update := range updates {
			So(update.Kind, ShouldEqual, JobUpdateTerminal)
			So(update.Key, ShouldEqual, ids[0])
			So(update.State, ShouldEqual, JobStateComplete)
		}

		if len(updates) == 2 {
			So(updates[1].Key, ShouldEqual, updates[0].Key)
			So(updates[1].State, ShouldEqual, updates[0].State)
		}
	})

	Convey("A key completed during subscribe catch-up can be seen as an identical catch-up/live duplicate", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs("subscription-d3-duplicate", standardReqs, 1), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		job, err := jq.Reserve(50 * time.Millisecond)
		So(err, ShouldBeNil)
		So(job.Key(), ShouldEqual, ids[0])
		So(jq.Started(job, os.Getpid()), ShouldBeNil)

		subID, err := server.registerClientSubscription(ids, "")
		So(err, ShouldBeNil)

		defer server.unregisterClientSubscription(subID)

		So(jq.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)

		catchUp, err := server.subscriptionCatchUpForRegistered(ctx, subID, ids, "")
		So(err, ShouldBeNil)
		So(catchUp, ShouldHaveLength, 1)

		live, ok := collectServerSubscriptionUpdatesByID(server, subID, 1, time.Second)
		So(ok, ShouldBeTrue)
		So(live, ShouldHaveLength, 1)

		for _, update := range []*JobUpdate{catchUp[0], live[0]} {
			So(update.Kind, ShouldEqual, JobUpdateTerminal)
			So(update.Key, ShouldEqual, ids[0])
			So(update.State, ShouldEqual, JobStateComplete)
		}

		So(live[0].Key, ShouldEqual, catchUp[0].Key)
		So(live[0].State, ShouldEqual, catchUp[0].State)
	})

	Convey("The AddAndWait terminal collector counts distinct keys "+
		"when a duplicate terminal event is injected", t, func() {
		updates := make(chan *JobUpdate, 4)
		keys := []string{"subscription-d3-a", "subscription-d3-b", "subscription-d3-c"}

		updates <- &JobUpdate{Kind: JobUpdateTerminal, Key: keys[0], State: JobStateComplete}

		updates <- &JobUpdate{Kind: JobUpdateTerminal, Key: keys[1], State: JobStateBuried}

		updates <- &JobUpdate{Kind: JobUpdateTerminal, Key: keys[1], State: JobStateBuried}

		updates <- &JobUpdate{Kind: JobUpdateTerminal, Key: keys[2], State: JobStateComplete}

		seen, err := collectDistinctTerminalKeys(context.Background(), updates, keys)
		So(err, ShouldBeNil)
		So(seen, ShouldResemble, map[string]JobState{
			keys[0]: JobStateComplete,
			keys[1]: JobStateBuried,
			keys[2]: JobStateComplete,
		})
	})
}

func TestSubscriptionReconnectResync(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("A restarted manager delivers a resync marker and catch-up terminal update", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionReconnectTimings(&serverConfig, 250*time.Millisecond, subscriptionRestartRetryTime)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer func() {
			server.Stop(ctx, true)
		}()

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs("subscription-d4-catch-up", standardReqs, 1), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		job, err := jq.Reserve(50 * time.Millisecond)
		So(err, ShouldBeNil)
		So(job.Key(), ShouldEqual, ids[0])
		So(jq.Started(job, os.Getpid()), ShouldBeNil)

		sub, err := jq.SubscribeToJobKeys(ctx, ids)
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		server.Stop(ctx, true)
		sub.closeSock()
		time.Sleep(100 * time.Millisecond)

		server = restartSubscriptionTestServer(ctx, serverConfig)

		// recovery now runs in the background (spec B1), so wait for the prior
		// running job to be restored before archiving it; otherwise the archive
		// races the recovery window and is refused with ErrRecovering.
		So(waitUntilRecovered(server), ShouldBeTrue)

		catchUpClient, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		catchUpClient.clientid = jq.clientid

		defer disconnect(catchUpClient)

		So(catchUpClient.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)

		updates, ok := collectSubscriptionUpdates(sub, 2)
		So(ok, ShouldBeTrue)
		So(updates, ShouldHaveLength, 2)
		So(updates[0].Kind, ShouldEqual, JobUpdateResync)
		So(updates[1].Kind, ShouldEqual, JobUpdateTerminal)
		So(updates[1].Key, ShouldEqual, ids[0])
		So(updates[1].State, ShouldEqual, JobStateComplete)
		So(sub.Err(), ShouldBeNil)
		So(subscriptionUpdatesStillOpen(sub, 150*time.Millisecond), ShouldBeTrue)
	})

	Convey("A permanently stopped manager closes only after reconnect retries are exhausted", t, func() {
		const retryTime = time.Second

		ctx := context.Background()
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionReconnectTimings(&serverConfig, 50*time.Millisecond, retryTime)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		// aim the client's reconnect attempts at a port nothing listens on, so
		// that every attempt fails at once, which is what "the manager is
		// permanently gone" means. Aiming them at the manager's own address
		// instead races its shutdown: the server closes our subscription (which
		// is what breaks the long poll and so starts the retry budget) before it
		// closes its command socket, so an attempt landing in that window
		// connects and then blocks on a subscribe request the dying manager
		// never answers, for the client's generous receive-deadline floor
		// (ClientMinRequestTimeout, 60s) instead of for the retry budget under
		// test. Measured: without this, the Convey hung past its bound in 4 of
		// 12 runs under load. args[0] is read only while reconnecting, and this
		// writes it before SubscribeToJobKeys creates the polling goroutine.
		// The redirect works because reconnectOnce calls client.reconnect (which
		// dials args[0]) before subscriptionDialAddr (which prefers
		// ServerInfo.Addr): swap that order and every attempt reaches the real
		// manager again, silently restoring the hang this avoids.
		// port 0 rather than freeTestPort(): that returns a port nothing holds
		// at the moment it looks, which another process can bind before the
		// reconnect attempts get there, quietly restoring the hang this avoids.
		// Port 0 is never a valid destination, so every attempt fails at once,
		// which is what "the manager is permanently gone" has to mean here.
		jq.args[0] = "localhost:0"

		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-d4-permanent"})
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		// the retry budget starts when the polling goroutine notices the broken
		// socket, on its own clock, and Stop breaks it partway through. Taking
		// wentAway before anything can break it makes "the channel did not close
		// until at least a whole retry budget after the manager began going
		// away" an ordering claim that no deschedule can defeat, where sampling
		// the channel at a fixed instant after the break is a claim about
		// scheduling, and was this Convey's original flake.
		//
		// The claim is loose by however long Stop keeps this goroutine from
		// reading the channel: 56-62ms measured here, loaded and unloaded,
		// dominated by the fixed 50ms ShutdownSocketWait (server.go:6105). That
		// direction is the safe one, since wentAway can only precede the break,
		// so the assertion cannot fail falsely; but it is budget the assertion
		// gets for free, and were Stop ever to reach retryTime the assertion
		// would stop being able to fail at all. Hence a retryTime of a second
		// rather than the 200ms this Convey used to run with: that puts the free
		// budget at ~6% instead of ~31%, while still closing ~1.05s in, well
		// inside the 3s bound below.
		//
		// Breaking the socket ourselves before Stop does NOT tighten this,
		// though it looks like it should: it only moves the same ~60ms from
		// before the break to after the close, because either way this goroutine
		// spends the whole of Stop unable to observe the channel. Measured with
		// the budget mutated to zero: 61.6ms of slack with closeSock after Stop,
		// 62.4ms with it before.
		//
		// The wait itself runs in its own goroutine, started BEFORE Stop, so
		// the close is timed from when it happens rather than from whenever
		// this goroutine gets out of Stop. That is what removes the free budget
		// described above, instead of merely bounding it.
		type closeObservation struct {
			after  time.Duration
			closed bool
		}

		observed := make(chan closeObservation, 1)
		wentAway := time.Now()

		go func() {
			after, closed := subscriptionUpdatesClosedAfter(sub, wentAway, 3*time.Second)
			observed <- closeObservation{after: after, closed: closed}
		}()

		server.Stop(ctx, true)
		sub.closeSock()

		// closedAfter also covers "no fatal error while it is still retrying":
		// only finish() sets a fatal error here, and it closes the channel in
		// the same sync.Once, so an error set early is an early close.
		result := <-observed
		closedAfter, closed := result.after, result.closed
		So(closed, ShouldBeTrue)
		So(closedAfter, ShouldBeGreaterThanOrEqualTo, retryTime)
		So(errors.Is(sub.Err(), ErrSubscriptionClosed), ShouldBeTrue)
		So(ErrSubscriptionClosed.Error(), ShouldEqual, "jobqueue subscription closed: unrecoverable disconnect")
	})

	Convey("A successful transient reconnect never sets a fatal subscription error", t, func() {
		ctx := context.Background()
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionReconnectTimings(&serverConfig, 200*time.Millisecond, subscriptionRestartRetryTime)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer func() {
			server.Stop(ctx, true)
		}()

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-d4-transient"})
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		server.Stop(ctx, true)
		sub.closeSock()
		time.Sleep(75 * time.Millisecond)
		So(sub.Err(), ShouldBeNil)

		server = restartSubscriptionTestServer(ctx, serverConfig)

		update := receiveSubscriptionUpdate(sub, subscriptionUpdateWait)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateResync)
		So(sub.Err(), ShouldBeNil)
		So(subscriptionUpdatesStillOpen(sub, 150*time.Millisecond), ShouldBeTrue)
	})
}

// TestSubscriptionStaleIDResync covers a subscription whose poll reaches a
// restarted manager still carrying the previous manager's subscription id, as
// when mangos resends an in-flight poll over the socket it redialled: the new
// manager answers "unknown subscription", and the client must resubscribe and
// deliver the catch-up for what changed while it was not subscribed.
func TestSubscriptionStaleIDResync(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("A poll answered with unknown subscription by a restarted manager resyncs with a catch-up update", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionReconnectTimings(&serverConfig, 250*time.Millisecond, subscriptionRestartRetryTime)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer func() {
			server.Stop(ctx, true)
		}()

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs("subscription-stale-id", standardReqs, 1), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		job, err := jq.Reserve(50 * time.Millisecond)
		So(err, ShouldBeNil)
		So(job.Key(), ShouldEqual, ids[0])
		So(jq.Started(job, os.Getpid()), ShouldBeNil)

		resp, err := jq.request(&clientRequest{Method: requestMethodSubscribe, Keys: ids})
		So(err, ShouldBeNil)

		staleID := resp.SubscriptionID

		server.Stop(ctx, true)
		server = restartSubscriptionTestServer(ctx, serverConfig)
		So(waitUntilRecovered(server), ShouldBeTrue)

		_, known := server.clientSubscription(staleID)
		So(known, ShouldBeFalse)

		So(jq.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)

		// a Subscription built on the old id stands in for one whose poll
		// mangos resent to the restarted manager: its first poll carries that
		// id, which only the stopped manager knew.
		dialAddr := jq.subscriptionDialAddr()
		sock, err := dialSubscriptionSocket(dialAddr, jq.args[1], jq.args[2],
			serverSubscriptionHoldTime+subscriptionSocketRecvMargin)
		So(err, ShouldBeNil)

		sub := newSubscription(jq, sock, staleID, dialAddr, ids, "")

		go sub.poll(ctx, nil)

		defer sub.Unsubscribe()

		updates, ok := collectSubscriptionUpdates(sub, 2)
		So(ok, ShouldBeTrue)
		So(updates, ShouldHaveLength, 2)
		So(updates[0].Kind, ShouldEqual, JobUpdateResync)
		So(updates[1].Kind, ShouldEqual, JobUpdateTerminal)
		So(updates[1].Key, ShouldEqual, ids[0])
		So(updates[1].State, ShouldEqual, JobStateComplete)
		So(sub.Err(), ShouldBeNil)
		So(subscriptionUpdatesStillOpen(sub, 150*time.Millisecond), ShouldBeTrue)
	})
}

func TestSubscriptionReconnectAdoptsManagerTimings(t *testing.T) {
	if runnermode || servermode {
		return
	}

	const (
		oldTouchInterval = 2 * time.Second
		oldRetryWait     = 250 * time.Millisecond
		oldRetryTime     = subscriptionRestartRetryTime
		newTouchInterval = 3 * time.Second
		newRetryWait     = 300 * time.Millisecond
		newRetryTime     = subscriptionRestartRetryTime + time.Second
	)

	// subscribeAcrossTimingChange connects a client to a manager using the old
	// timings, lets override adjust the client before it subscribes, then
	// restarts the manager with the new timings and waits for the subscription
	// to resync with it.
	subscribeAcrossTimingChange := func(override func(jq *Client)) *Client {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		serverConfig.Timings.TouchInterval = oldTouchInterval
		applySubscriptionReconnectTimings(&serverConfig, oldRetryWait, oldRetryTime)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		// unsubscribe before stopping the manager, or the subscription spends
		// its whole retry time trying to reconnect to it.
		var sub *Subscription

		Reset(func() {
			if sub != nil {
				sub.Unsubscribe()
			}

			server.Stop(ctx, true)
		})

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		Reset(func() {
			disconnect(jq)
		})

		So(jq.touchInterval, ShouldEqual, oldTouchInterval)
		So(jq.retryWait, ShouldEqual, oldRetryWait)
		So(jq.retryTime, ShouldEqual, oldRetryTime)

		override(jq)

		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs("subscription-timings", standardReqs, 1), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		sub, err = jq.SubscribeToJobKeys(ctx, ids)
		So(err, ShouldBeNil)

		server.Stop(ctx, true)
		sub.closeSock()
		time.Sleep(100 * time.Millisecond)

		serverConfig.Timings.TouchInterval = newTouchInterval
		applySubscriptionReconnectTimings(&serverConfig, newRetryWait, newRetryTime)
		server = restartSubscriptionTestServer(ctx, serverConfig)

		updates, ok := collectSubscriptionUpdates(sub, 1)
		So(ok, ShouldBeTrue)
		So(updates[0].Kind, ShouldEqual, JobUpdateResync)
		So(jq.CurrentServerInfo().RetryTime, ShouldEqual, newRetryTime)

		return jq
	}

	Convey("A subscription reconnect adopts the restarted manager's timings", t, func() {
		jq := subscribeAcrossTimingChange(func(*Client) {})

		So(jq.touchInterval, ShouldEqual, newTouchInterval)
		So(jq.retryWait, ShouldEqual, newRetryWait)
		So(jq.retryTime, ShouldEqual, newRetryTime)
	})

	Convey("A subscription reconnect keeps timings overridden on the client", t, func() {
		const overriddenRetryWait = 400 * time.Millisecond

		jq := subscribeAcrossTimingChange(func(jq *Client) {
			jq.retryWait = overriddenRetryWait
		})

		So(jq.retryWait, ShouldEqual, overriddenRetryWait)
		So(jq.touchInterval, ShouldEqual, newTouchInterval)
		So(jq.retryTime, ShouldEqual, newRetryTime)
	})

	Convey("A reconnect adopts the timings of the manager that answers its resubscribe", t, func() {
		ctx := context.Background()
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		serverConfig.Timings.TouchInterval = oldTouchInterval
		applySubscriptionReconnectTimings(&serverConfig, oldRetryWait, oldRetryTime)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		var sub *Subscription

		Reset(func() {
			reconnectConnectedHook = nil

			if sub != nil {
				sub.Unsubscribe()
			}

			server.Stop(ctx, true)
		})

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		Reset(func() {
			disconnect(jq)
		})

		sub, err = jq.SubscribeToJobKeys(ctx, []string{"subscription-timings-resubscribe"})
		So(err, ShouldBeNil)

		// the manager restarts with new timings after the reconnect has
		// connected to it and before the resubscribe, so the old manager
		// answers the connect and the restarted one the resubscribe
		type restart struct {
			server *Server
			err    error
		}

		restarted := make(chan restart, 1)

		var restartOnce sync.Once

		reconnectConnectedHook = func() {
			restartOnce.Do(func() {
				server.Stop(ctx, true)

				restartConfig := serverConfig
				restartConfig.dontWipeDevDB = true
				restartConfig.Timings.TouchInterval = newTouchInterval
				applySubscriptionReconnectTimings(&restartConfig, newRetryWait, newRetryTime)

				newServer, _, _, errs := serve(ctx, restartConfig)
				restarted <- restart{server: newServer, err: errs}
			})
		}

		sub.closeSock()

		var r restart

		reconnected := false

		select {
		case r = <-restarted:
			reconnected = true
		case <-time.After(subscriptionUpdateWait):
		}

		So(reconnected, ShouldBeTrue)
		So(r.err, ShouldBeNil)

		server = r.server

		update := receiveSubscriptionUpdate(sub, subscriptionUpdateWait)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateResync)
		So(jq.CurrentServerInfo().RetryTime, ShouldEqual, newRetryTime)
		So(jq.currentTouchInterval(), ShouldEqual, newTouchInterval)
		So(jq.currentRetryWait(), ShouldEqual, newRetryWait)
		So(jq.currentRetryTime(), ShouldEqual, newRetryTime)
	})
}

func TestSubscriptionReconnectReleasesOldRegistration(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("A reconnect to a manager that is still up leaves it holding only the replacement", t, func() {
		ctx := context.Background()
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionReconnectTimings(&serverConfig, 50*time.Millisecond, 5*time.Second)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer func() {
			server.Stop(ctx, true)
		}()

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-reconnect-leak"})
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		oldID := subscriptionIDOf(sub)

		So(serverClientSubscriptionCount(server), ShouldEqual, 1)

		// a transient poll error with the manager alive, as a network blip
		// breaking the subscription socket would cause
		sub.closeSock()

		update := receiveSubscriptionUpdate(sub, 5*time.Second)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateResync)
		So(subscriptionIDOf(sub), ShouldNotEqual, oldID)

		_, oldStillRegistered := server.clientSubscription(oldID)
		So(oldStillRegistered, ShouldBeFalse)
		So(serverClientSubscriptionCount(server), ShouldEqual, 1)

		sub.Unsubscribe()
		So(serverClientSubscriptionCount(server), ShouldEqual, 0)
	})

	Convey("A resubscribe naming an old manager's subscription leaves a restarted manager's own ones alone", t, func() {
		ctx := context.Background()
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		resp, err := jq.request(&clientRequest{Method: requestMethodSubscribe, Keys: []string{"subscription-restart-a"}})
		So(err, ShouldBeNil)

		previousManagersID := resp.SubscriptionID

		server.Stop(ctx, true)
		server = restartSubscriptionTestServer(ctx, serverConfig)

		defer func() {
			server.Stop(ctx, true)
		}()

		other, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(other)

		otherSub, err := other.SubscribeToJobKeys(ctx, []string{"subscription-restart-b"})
		So(err, ShouldBeNil)

		defer otherSub.Unsubscribe()

		So(jq.reconnect(clientConnectTime), ShouldBeNil)

		_, err = jq.request(&clientRequest{
			Method:         requestMethodSubscribe,
			Keys:           []string{"subscription-restart-a"},
			SubscriptionID: previousManagersID,
		})
		So(err, ShouldBeNil)

		_, otherStillRegistered := server.clientSubscription(subscriptionIDOf(otherSub))
		So(otherStillRegistered, ShouldBeTrue)
		So(serverClientSubscriptionCount(server), ShouldEqual, 2)
	})
}

func TestSubscriptionReconnectDuringManagerShutdown(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("A subscription gives up on its own retry budget while a stopping manager's socket lingers", t, func() {
		ctx := context.Background()

		// a single RPC reader makes the shutdown window deterministic. A reader
		// admits one last request after client handling stops, so this one answers
		// the reconnecting client's connect-time Ping and then exits, leaving the
		// resubscribe that follows unanswered while the command socket stays open
		// for ShutdownSocketWait. In production the same thing happens whenever
		// concurrent reconnects use up the last of the six readers. InterruptTime
		// is long so the reader is certainly still waiting when the Ping arrives,
		// rather than having already timed out of its receive.
		defer setNumRPCReaders(1)()

		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionReconnectTimings(&serverConfig, 50*time.Millisecond, 200*time.Millisecond)
		serverConfig.Timings.InterruptTime = 5 * time.Second
		serverConfig.Timings.ShutdownSocketWait = 2 * time.Second

		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-shutdown-window"})
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		// a real client is a separate process, so its retry budget runs while the
		// manager works through the rest of its shutdown
		stopped := make(chan struct{})
		start := time.Now()

		go func() {
			server.Stop(ctx, true)
			close(stopped)
		}()

		So(subscriptionUpdatesClosed(sub), ShouldBeTrue)

		gaveUpAfter := time.Since(start)

		So(gaveUpAfter, ShouldBeLessThan, serverConfig.Timings.ShutdownSocketWait)
		So(errors.Is(sub.Err(), ErrSubscriptionClosed), ShouldBeTrue)

		<-stopped
	})

	Convey("A subscribe arriving after the manager's subscription sweep is refused, not registered", t, func() {
		ctx := context.Background()
		serverConfig, _, _, _ := subscriptionTestConfig(t)

		server, _, _, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		server.closeClientSubscriptions()

		// handleSubscribe directly, since the point is that registration itself
		// refuses: a request admitted before shutdown began has already passed the
		// up-flag check by the time it gets here
		sr, srerr, _ := server.handleSubscribe(ctx, &clientRequest{
			Method: requestMethodSubscribe,
			Keys:   []string{"subscription-late-subscribe"},
		})
		So(srerr, ShouldEqual, ErrClosedStop)
		So(sr, ShouldBeNil)
		So(serverClientSubscriptionCount(server), ShouldEqual, 0)
	})

	Convey("A reconnect's retry budget can only narrow a request's deadline, never widen it", t, func() {
		ctx := context.Background()
		serverConfig, addr, _, _ := subscriptionTestConfig(t)

		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, wrAddWaitConnectTimeout)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		// give the socket a deadline narrower than the client's own
		// requestTimeout(wrAddWaitConnectTimeout), so a requestWithin that
		// recomputed the deadline from the client's timeout, rather than
		// restoring what the socket had, would be caught widening it
		reconnected := requestTimeout(subscriptionReconnectTimeout)
		So(reconnected, ShouldEqual, ClientMinRequestTimeout)
		So(setRecvDeadlineUnderLock(jq, reconnected), ShouldBeNil)

		// the production reconnect budget is ClientRetryTime, far wider than that
		// floor, so capping the resubscribe by it must change nothing
		So(ClientRetryTime, ShouldBeGreaterThan, reconnected)

		resp, reqErr := jq.requestWithin(&clientRequest{Method: requestMethodPing}, ClientRetryTime)

		deadline, optErr := recvDeadlineUnderLock(jq)
		So(optErr, ShouldBeNil)
		So(deadline, ShouldEqual, reconnected)

		So(reqErr, ShouldBeNil)
		So(resp, ShouldNotBeNil)
	})

	Convey("A reconnect whose budget is spent gives up instead of blocking on the socket's floor", t, func() {
		ctx := context.Background()

		// as in the first Convey, a single RPC reader makes the shutdown window
		// deterministic: it answers the reconnecting client's connect-time Ping
		// and then exits, leaving the resubscribe that follows unanswered.
		defer setNumRPCReaders(1)()

		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)

		// a budget this small is already spent when the first attempt starts,
		// which is what a budget spent by an attempt's own connect step looks
		// like from the resubscribe: time.Until(retryEnd) is non-positive, and a
		// non-positive timeout asks requestWithin for no bound at all, handing
		// the resubscribe the socket's ClientMinRequestTimeout floor.
		applySubscriptionReconnectTimings(&serverConfig, 50*time.Millisecond, time.Nanosecond)
		serverConfig.Timings.InterruptTime = 5 * time.Second
		serverConfig.Timings.ShutdownSocketWait = 2 * time.Second

		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		So(jq.retryTime, ShouldEqual, time.Nanosecond)

		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-spent-budget"})
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		stopped := make(chan struct{})
		start := time.Now()

		go func() {
			server.Stop(ctx, true)
			close(stopped)
		}()

		So(subscriptionUpdatesClosed(sub), ShouldBeTrue)

		gaveUpAfter := time.Since(start)

		So(gaveUpAfter, ShouldBeLessThan, ClientMinRequestTimeout)
		So(errors.Is(sub.Err(), ErrSubscriptionClosed), ShouldBeTrue)

		<-stopped
	})

	Convey("A reconnect attempt whose budget is spent sends no resubscribe, even to a healthy manager", t, func() {
		ctx := context.Background()
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)

		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-spent-budget-live"})
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		So(serverClientSubscriptionCount(server), ShouldEqual, 1)

		catchUp, reconnectErr := sub.reconnectOnce(time.Now().Add(-time.Millisecond))

		// the manager would happily answer a resubscribe; the point is that a
		// spent budget means the attempt is not made at all, so nothing new is
		// registered and there is no request left waiting on the socket's floor
		So(serverClientSubscriptionCount(server), ShouldEqual, 1)
		So(catchUp, ShouldBeNil)
		So(reconnectErr, ShouldNotBeNil)
	})

	Convey("The unsubscribe cleaning up a rejected replacement is bounded by the retry budget", t, func() {
		ctx := context.Background()

		// as in the first Convey, a single RPC reader makes the shutdown window
		// deterministic: once one request goes unread, nothing else the client
		// sends is answered while the command socket stays open.
		defer setNumRPCReaders(1)()

		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		serverConfig.Timings.InterruptTime = 5 * time.Second
		serverConfig.Timings.ShutdownSocketWait = 3 * time.Second

		// this measures the step's own deadline narrowing in isolation. The
		// subscription's poll goroutine is still live, and on the default budget
		// it reconnects the same client once the shutdown sweep closes its
		// subscription, holding the client lock to swap the socket and again for
		// a resubscribe that waits out the ClientMinRequestTimeout floor, so this
		// step would be timed behind it. A spent budget makes it give up without
		// touching the client. Contention for that lock is real in production,
		// between this step and the Unsubscribe that makes it run; see
		// .docs/bugfixes/260926-subscription-shutdown-timing.md.
		applySubscriptionReconnectTimings(&serverConfig, 50*time.Millisecond, time.Nanosecond)

		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		So(jq.retryTime, ShouldEqual, time.Nanosecond)

		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-rejected-replacement"})
		So(err, ShouldBeNil)

		stopped := make(chan struct{})

		go func() {
			server.Stop(ctx, true)
			close(stopped)
		}()

		_, unread := pingUntilUnread(jq, server, serverConfig.Timings.ShutdownSocketWait)
		So(unread, ShouldBeTrue)

		// a reconnect re-Connect()s, which leaves the client on the
		// ClientMinRequestTimeout floor, so that is the deadline this step has
		// to narrow to stay inside its budget
		So(setRecvDeadlineUnderLock(jq, requestTimeout(subscriptionReconnectTimeout)), ShouldBeNil)

		took, returned, unsubErr := unsubscribeRejectedWithin(sub, unboundedRequestBudget, unreadPingWait)

		// the step waits out its own budget and no more. The bound sits halfway
		// between that and the subscriptionReconnectTimeout a step ignoring its
		// budget for the spent-budget fallback would wait, and a step left on
		// the socket's floor does not return within unreadPingWait at all
		bound := unboundedRequestBudget + schedulingSlack
		So(subscriptionReconnectTimeout-bound, ShouldBeGreaterThanOrEqualTo, schedulingSlack)

		So(returned, ShouldBeTrue)
		So(took, ShouldBeGreaterThanOrEqualTo, unboundedRequestBudget)
		So(took, ShouldBeLessThan, bound)
		So(errors.Is(unsubErr, ErrSubscriptionClosed), ShouldBeTrue)
		So(errors.Is(unsubErr, mangos.ErrRecvTimeout), ShouldBeTrue)

		<-stopped
	})

	Convey("A rejected replacement is unsubscribed even when the retry budget is spent", t, func() {
		ctx := context.Background()
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)

		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-rejected-replacement-spent"})
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		// stands in for the replacement a reconnect registers moments before the
		// subscription rejects it: nothing else knows that id, since Unsubscribe
		// sends the id the subscription is still holding, so an unsubscribe
		// skipped here leaves the manager holding it for life
		replacement, err := jq.request(&clientRequest{
			Method: requestMethodSubscribe,
			Keys:   []string{"subscription-rejected-replacement-spent"},
		})
		So(err, ShouldBeNil)
		So(serverClientSubscriptionCount(server), ShouldEqual, 2)

		unsubErr := sub.unsubscribeRejectedReplacement(replacement.SubscriptionID, time.Now().Add(-time.Millisecond))

		So(serverClientSubscriptionCount(server), ShouldEqual, 1)
		So(errors.Is(unsubErr, ErrSubscriptionClosed), ShouldBeTrue)
	})

	Convey("Unsubscribe against an unresponsive manager is bounded, even behind a reconnect step", t, func() {
		ctx := context.Background()

		// as in the first Convey, a single RPC reader makes the shutdown window
		// deterministic: once one request goes unread, nothing else the client
		// sends is answered while the command socket stays open.
		defer setNumRPCReaders(1)()

		// a short unsubscribe bound, and a floor twice that, keep the test short
		// while leaving a wait on the floor unmistakable
		defer setSubscriptionUnsubscribeTimeout(time.Second)()
		defer setClientMinRequestTimeout(2 * subscriptionUnsubscribeTimeout)()

		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		serverConfig.Timings.InterruptTime = 5 * time.Second
		serverConfig.Timings.ShutdownSocketWait = 3 * time.Second

		// keeps the poll goroutine's own reconnect off the client, so the step
		// holding it below is the only one and pingUntilUnread is not queued
		// behind it
		applySubscriptionReconnectTimings(&serverConfig, 50*time.Millisecond, time.Nanosecond)

		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-unsubscribe-bounded"})
		So(err, ShouldBeNil)

		stopped := make(chan struct{})

		go func() {
			server.Stop(ctx, true)
			close(stopped)
		}()

		_, unread := pingUntilUnread(jq, server, serverConfig.Timings.ShutdownSocketWait)
		So(unread, ShouldBeTrue)

		// the resubscribe of a reconnect in flight when the user unsubscribes.
		// The production ClientRetryTime budget does not narrow it, so it holds
		// the client lock for the whole ClientMinRequestTimeout floor.
		resubscribed := make(chan error, 1)

		go func() {
			_, resubErr := sub.resubscribeWithinBudget(time.Now().Add(ClientRetryTime))

			resubscribed <- resubErr
		}()

		So(clientLockTakenWithin(jq, time.Second), ShouldBeTrue)

		start := time.Now()

		sub.Unsubscribe()

		took := time.Since(start)

		// Unsubscribe also waits up to a second for the poll goroutine to finish
		So(took, ShouldBeLessThan, subscriptionUnsubscribeTimeout+time.Second+schedulingSlack)

		So(errors.Is(<-resubscribed, mangos.ErrRecvTimeout), ShouldBeTrue)

		<-stopped
	})

	Convey("Unsubscribe after cancelling the context is bounded against an unresponsive manager", t, func() {
		defer setNumRPCReaders(1)()
		defer setSubscriptionUnsubscribeTimeout(time.Second)()
		defer setClientMinRequestTimeout(2 * subscriptionUnsubscribeTimeout)()

		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		serverConfig.Timings.InterruptTime = 5 * time.Second

		// the command socket stays open, and unread, for the whole of the
		// wait for the manager to stop reading (up to the floor, if the poll
		// goroutine's resubscribe holds the client meanwhile), the step
		// holding the client below, and the bounded unsubscribe
		serverConfig.Timings.ShutdownSocketWait = 4 * subscriptionUnsubscribeTimeout

		// the context must still be live when it is cancelled, so the
		// subscription has to outlast the shutdown sweep: a full budget keeps
		// it retrying, and a long wait between attempts keeps it off the client
		// after its first attempt fails
		applySubscriptionReconnectTimings(&serverConfig, time.Minute, ClientRetryTime)

		server, _, token, err := serve(context.Background(), serverConfig)
		So(err, ShouldBeNil)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		subCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		sub, err := jq.SubscribeToJobKeys(subCtx, []string{"subscription-cancel-then-unsubscribe"})
		So(err, ShouldBeNil)

		stopped := make(chan struct{})

		go func() {
			server.Stop(context.Background(), true)
			close(stopped)
		}()

		_, unread := pingUntilUnread(jq, server, serverConfig.Timings.ShutdownSocketWait)
		So(unread, ShouldBeTrue)
		So(sub.isStopping(), ShouldBeFalse)

		resubscribed := make(chan error, 1)

		go func() {
			_, resubErr := sub.resubscribeWithinBudget(time.Now().Add(ClientRetryTime))

			resubscribed <- resubErr
		}()

		So(clientLockTakenWithin(jq, time.Second), ShouldBeTrue)

		start := time.Now()

		cancel()

		// the cancellation, not Unsubscribe, is what stops the subscription and
		// starts its unsubscribe, which Unsubscribe then waits on
		So(subscriptionStoppingWithin(sub, time.Second), ShouldBeTrue)

		sub.Unsubscribe()

		took := time.Since(start)

		So(took, ShouldBeLessThan, subscriptionUnsubscribeTimeout+time.Second+schedulingSlack)
		So(errors.Is(sub.Err(), context.Canceled), ShouldBeTrue)

		So(errors.Is(<-resubscribed, mangos.ErrRecvTimeout), ShouldBeTrue)

		<-stopped
	})
}

func subscriptionIDOf(sub *Subscription) string {
	sub.sockMu.RLock()
	defer sub.sockMu.RUnlock()

	return sub.id
}

func TestSubscriptionStopDuringReplace(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("An Unsubscribe landing while a reconnect swaps in its replacement removes the replacement", t, func() {
		ctx := context.Background()
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)

		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		keys := []string{"subscription-stop-during-replace"}

		sub, err := jq.SubscribeToJobKeys(ctx, keys)
		So(err, ShouldBeNil)

		// the replacement registration and socket a reconnect attempt has made
		// by the time it calls replaceSock
		replacement, err := jq.request(&clientRequest{Method: requestMethodSubscribe, Keys: keys})
		So(err, ShouldBeNil)

		replacementSock, err := dialSubscriptionSocket(jq.subscriptionDialAddr(), serverConfig.CAFile,
			serverConfig.CertDomain, serverSubscriptionHoldTime+subscriptionSocketRecvMargin)
		So(err, ShouldBeNil)

		unsubscribed := make(chan struct{})

		replaceSockDecidedHook = func() {
			go func() {
				sub.Unsubscribe()
				close(unsubscribed)
			}()

			// give the stop every chance to land between replaceSock's decision
			// and its swap
			subscriptionStoppingWithin(sub, 200*time.Millisecond)
		}

		defer func() { replaceSockDecidedHook = nil }()

		So(sub.replaceSock(replacementSock, replacement.SubscriptionID, jq.subscriptionDialAddr()), ShouldBeTrue)

		<-unsubscribed

		_, stillRegistered := server.clientSubscription(replacement.SubscriptionID)
		So(stillRegistered, ShouldBeFalse)
	})
}

// setSubscriptionUnsubscribeTimeout sets subscriptionUnsubscribeTimeout,
// returning a func that restores it.
func setSubscriptionUnsubscribeTimeout(d time.Duration) func() {
	prev := subscriptionUnsubscribeTimeout
	subscriptionUnsubscribeTimeout = d

	return func() { subscriptionUnsubscribeTimeout = prev }
}

// setClientMinRequestTimeout sets ClientMinRequestTimeout for Clients connected
// afterwards, returning a func that restores it. No test in this package calls
// t.Parallel(), so nothing else reads it meanwhile.
func setClientMinRequestTimeout(d time.Duration) func() {
	prev := ClientMinRequestTimeout
	ClientMinRequestTimeout = d

	return func() { ClientMinRequestTimeout = prev }
}

// clientLockTakenWithin reports whether something else takes jq's lock within
// limit.
func clientLockTakenWithin(jq *Client, limit time.Duration) bool {
	giveUp := time.Now().Add(limit)

	for time.Now().Before(giveUp) {
		if !jq.TryLock() {
			return true
		}

		jq.Unlock()
		time.Sleep(time.Millisecond)
	}

	return false
}

// subscriptionStoppingWithin reports whether sub starts stopping within limit.
func subscriptionStoppingWithin(sub *Subscription, limit time.Duration) bool {
	giveUp := time.Now().Add(limit)

	for time.Now().Before(giveUp) {
		if sub.isStopping() {
			return true
		}

		time.Sleep(time.Millisecond)
	}

	return false
}

func TestSubscriptionReconnectSocketSwap(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("A reconnect can replace a client's socket while its receive deadline is set and read", t, func() {
		ctx := context.Background()
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)

		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		reconnectErrs, deadlineErrs := reconnectWhileUsingRecvDeadline(jq, clientConnectTime)

		So(reconnectErrs, ShouldEqual, 0)
		So(deadlineErrs, ShouldEqual, 0)
	})
}

// reconnectWhileUsingRecvDeadline reconnects jq socketSwapReconnects times on
// one goroutine while another sets and reads jq's receive deadline, and returns
// how many reconnects and how many deadline operations failed.
//
// This is the minimal form of what a subscription's poll goroutine does to a
// client its test is also touching: reconnect() swaps c.sock and closes the old
// socket, so both goroutines must go through the client's lock.
func reconnectWhileUsingRecvDeadline(jq *Client, timeout time.Duration) (int, int) {
	var (
		wg                          sync.WaitGroup
		reconnectErrs, deadlineErrs int
	)

	reconnected := make(chan struct{})

	wg.Add(1)

	go func() {
		defer wg.Done()
		defer close(reconnected)

		for range socketSwapReconnects {
			if err := jq.reconnect(timeout); err != nil {
				reconnectErrs++
			}
		}
	}()

	wg.Add(1)

	go func() {
		defer wg.Done()

		deadlineErrs = countRecvDeadlineErrors(jq, reconnected)
	}()

	wg.Wait()

	return reconnectErrs, deadlineErrs
}

// countRecvDeadlineErrors sets and reads jq's receive deadline until done is
// closed, or until socketSwapDeadlineOps operations have been done, and returns
// how many of those failed.
func countRecvDeadlineErrors(jq *Client, done <-chan struct{}) int {
	errs := 0

	timer := time.NewTimer(socketSwapDeadlineWait)
	defer timer.Stop()

	for range socketSwapDeadlineOps {
		select {
		case <-done:
			return errs
		case <-timer.C:
		}

		if !recvDeadlineRoundTripped(jq) {
			errs++
		}

		// Resetting after the deadline operations, rather than as soon as the
		// timer fires, means each wait starts when the previous iteration's
		// deadline work finished. Do not simplify this to a ticker: a ticker
		// keeps its own schedule, so an iteration that outlasts the period
		// leaves a tick already due and the next receive returns immediately
		// instead of waiting a full period. That collapses the pacing and
		// changes how often these operations meet a socket swap.
		timer.Reset(socketSwapDeadlineWait)
	}

	return errs
}

// recvDeadlineRoundTripped sets jq's receive deadline to
// ClientMinRequestTimeout, reads it straight back, and says whether the value
// that came back is the value that went in. Both operations share one hold of
// jq's lock, so no concurrent reconnect() can swap jq.sock or close it between
// them: the value read is from the socket just written, which is what makes the
// equality both deterministic and evidence that the option took effect. The
// value compared against is positive, so a socket left non-positive - which
// mangos reads as "wait forever", and no live client socket is set to - fails
// here too.
func recvDeadlineRoundTripped(jq *Client) bool {
	jq.Lock()
	defer jq.Unlock()

	if err := jq.sock.SetOption(mangos.OptionRecvDeadline, ClientMinRequestTimeout); err != nil {
		return false
	}

	deadline, err := jq.recvDeadline()

	return err == nil && deadline == ClientMinRequestTimeout
}

// setRecvDeadlineUnderLock sets the receive deadline of jq's socket while
// holding jq's lock, so that a concurrent reconnect() can neither swap the
// socket out from under the call nor close the socket it is setting the option
// on.
func setRecvDeadlineUnderLock(jq *Client, deadline time.Duration) error {
	jq.Lock()
	defer jq.Unlock()

	return jq.sock.SetOption(mangos.OptionRecvDeadline, deadline)
}

// recvDeadlineUnderLock returns the receive deadline of jq's socket, taking the
// lock that recvDeadline() requires its caller to hold.
func recvDeadlineUnderLock(jq *Client) (time.Duration, error) {
	jq.Lock()
	defer jq.Unlock()

	return jq.recvDeadline()
}

// applySubscriptionReconnectTimings sets the reconnect backoff/total-retry-time
// the server will hand to its clients, for tests exercising reconnection.
func applySubscriptionReconnectTimings(sc *ServerConfig, retryWait, retryTime time.Duration) {
	sc.Timings.RetryWait = retryWait
	sc.Timings.RetryTime = retryTime
}

// subscriptionUpdatesClosedAfter waits for sub's updates channel to close,
// discarding any updates delivered first, and reports how much time elapsed
// between since and the close. It returns false if the channel is still open
// after timeout, so callers can tell a subscription that closed too soon (a
// short duration) from one that never closed at all.
func subscriptionUpdatesClosedAfter(
	sub *Subscription,
	since time.Time,
	timeout time.Duration,
) (time.Duration, bool) {
	deadline := time.After(timeout)

	for {
		select {
		case _, ok := <-sub.Updates():
			if !ok {
				return time.Since(since), true
			}
		case <-deadline:
			return 0, false
		}
	}
}

func TestSubscriptionAuthorization(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("A client with a mismatched token cannot subscribe to job keys", t, func() {
		ctx := context.Background()
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, mismatchedToken(token), clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-a2-client"})
		So(err, ShouldNotBeNil)
		So(err.Error(), ShouldContainSubstring, ErrPermissionDenied)
		So(sub, ShouldBeNil)
		So(serverClientSubscriptionCount(server), ShouldEqual, 0)
	})

	Convey("A dedicated long-poll socket with a mismatched token receives no subscription updates", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		ids, err := jq.AddAndReturnIDs([]*Job{{
			Cmd:          "echo subscription a2 unauthorised",
			Cwd:          testCwd,
			ReqGroup:     "subscription-a2",
			Requirements: standardReqs,
			RepGroup:     "subscription-a2",
		}}, envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		sock, err := dialSubscriptionSocket(jq.ServerInfo.Addr, serverConfig.CAFile, serverConfig.CertDomain, 2*time.Second)
		So(err, ShouldBeNil)

		defer func() {
			So(sock.Close(), ShouldBeNil)
		}()

		wrongToken := mismatchedToken(token)
		subscribeResp, err := sendRawSubscriptionRequest(sock, &clientRequest{
			Method: requestMethodSubscribe,
			Keys:   ids,
			Token:  wrongToken,
		})
		So(err, ShouldBeNil)
		So(subscribeResp.Err, ShouldEqual, ErrPermissionDenied)
		So(subscribeResp.SubscriptionID, ShouldBeBlank)
		So(subscribeResp.JobUpdates, ShouldHaveLength, 0)
		So(serverClientSubscriptionCount(server), ShouldEqual, 0)

		waitResp, err := sendRawSubscriptionRequest(sock, &clientRequest{
			Method:         requestMethodWaitForUpdates,
			SubscriptionID: "sub-unauthorised",
			Token:          wrongToken,
			Timeout:        2 * time.Second,
		})
		So(err, ShouldBeNil)
		So(waitResp.Err, ShouldEqual, ErrPermissionDenied)
		So(waitResp.JobUpdates, ShouldHaveLength, 0)

		job, err := jq.Reserve(50 * time.Millisecond)
		So(err, ShouldBeNil)
		So(job.Key(), ShouldEqual, ids[0])
		So(jq.Started(job, os.Getpid()), ShouldBeNil)
		So(jq.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)
		So(serverClientSubscriptionCount(server), ShouldEqual, 0)
	})
}

func TestSubscriptionCatchUp(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("An archived subscribed key is returned in the synchronous subscribe reply and emitted", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs("subscription-c1-archived-key", standardReqs, 1), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		job, err := jq.Reserve(50 * time.Millisecond)
		So(err, ShouldBeNil)
		So(job.Key(), ShouldEqual, ids[0])
		So(jq.Started(job, os.Getpid()), ShouldBeNil)
		So(jq.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)

		sock, err := dialSubscriptionSocket(jq.ServerInfo.Addr, serverConfig.CAFile, serverConfig.CertDomain, 2*time.Second)
		So(err, ShouldBeNil)

		defer func() {
			So(sock.Close(), ShouldBeNil)
		}()

		subscribeResp, err := sendRawSubscriptionRequest(sock, &clientRequest{
			Method: requestMethodSubscribe,
			Keys:   ids,
			Token:  token,
		})
		So(err, ShouldBeNil)
		So(subscribeResp.Err, ShouldBeBlank)
		So(subscribeResp.SubscriptionID, ShouldNotBeBlank)
		So(subscribeResp.JobUpdates, ShouldHaveLength, 1)
		So(subscribeResp.JobUpdates[0].Kind, ShouldEqual, JobUpdateTerminal)
		So(subscribeResp.JobUpdates[0].State, ShouldEqual, JobStateComplete)
		So(subscribeResp.JobUpdates[0].Key, ShouldEqual, ids[0])

		unsubscribeResp, err := sendRawSubscriptionRequest(sock, &clientRequest{
			Method:         requestMethodUnsubscribe,
			SubscriptionID: subscribeResp.SubscriptionID,
			Token:          token,
		})
		So(err, ShouldBeNil)
		So(unsubscribeResp.Err, ShouldBeBlank)

		sub, err := jq.SubscribeToJobKeys(ctx, ids)
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		update := receiveSubscriptionUpdate(sub, time.Second)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateTerminal)
		So(update.State, ShouldEqual, JobStateComplete)
		So(update.Key, ShouldEqual, ids[0])
	})

	Convey("An archived RepGroup catch-up returns one aggregate update with counts", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		repGroup := "subscription-c1-archived-rg"
		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs(repGroup, standardReqs, 2), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 2)

		for range ids {
			job, errr := jq.Reserve(50 * time.Millisecond)
			So(errr, ShouldBeNil)
			So(jq.Started(job, os.Getpid()), ShouldBeNil)
			So(jq.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)
		}

		sub, err := jq.SubscribeToRepGroup(ctx, repGroup)
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		update := receiveSubscriptionUpdate(sub, time.Second)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateRepGroupDone)
		So(update.RepGroup, ShouldEqual, repGroup)
		So(update.Complete, ShouldEqual, 2)
		So(update.Buried, ShouldEqual, 0)
		So(update.Lost, ShouldEqual, 0)
		So(update.Total, ShouldEqual, 2)
		So(receiveSubscriptionUpdate(sub, 150*time.Millisecond), ShouldBeNil)
	})

	Convey("A running subscribed key emits no catch-up until it becomes terminal", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionTimings(&serverConfig, subscriptionSafeItemTTR)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs("subscription-c1-running", standardReqs, 1), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		job, err := jq.Reserve(50 * time.Millisecond)
		So(err, ShouldBeNil)
		So(job.Key(), ShouldEqual, ids[0])
		So(jq.Started(job, os.Getpid()), ShouldBeNil)

		sub, err := jq.SubscribeToJobKeys(ctx, ids)
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		So(receiveSubscriptionUpdate(sub, 150*time.Millisecond), ShouldBeNil)
		So(jq.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)

		update := receiveSubscriptionUpdate(sub, 2*time.Second)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateTerminal)
		So(update.Key, ShouldEqual, ids[0])
		So(update.State, ShouldEqual, JobStateComplete)
		So(receiveSubscriptionUpdate(sub, 150*time.Millisecond), ShouldBeNil)
	})

	Convey("A live rerun subscribed key suppresses archived terminal catch-up", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionTimings(&serverConfig, subscriptionSafeItemTTR)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		prefix := "subscription-c1-rerun-live"
		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs(prefix, standardReqs, 1), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		archiveNextSubscriptionJob(jq)

		liveIDs, err := jq.AddAndReturnIDs(subscriptionTestJobs(prefix, standardReqs, 1), envVars, false)
		So(err, ShouldBeNil)
		So(liveIDs, ShouldResemble, ids)

		job := startNextSubscriptionJob(jq)
		sub, err := jq.SubscribeToJobKeys(ctx, ids)
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		So(receiveSubscriptionUpdate(sub, 150*time.Millisecond), ShouldBeNil)
		So(jq.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)

		update := receiveSubscriptionUpdate(sub, 2*time.Second)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateTerminal)
		So(update.Key, ShouldEqual, ids[0])
		So(update.State, ShouldEqual, JobStateComplete)
		So(receiveSubscriptionUpdate(sub, 150*time.Millisecond), ShouldBeNil)
	})

	Convey("A subscribed missing key emits no catch-up event", t, func() {
		ctx := context.Background()
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-c1-missing-key"})
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		So(receiveSubscriptionUpdate(sub, 150*time.Millisecond), ShouldBeNil)
	})

	Convey("A catch-up DB read failure returns ErrDBError without registering a subscription", t, func() {
		ctx := context.Background()
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		So(server.db.close(ctx), ShouldBeNil)

		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-c1-db-error"})
		So(err, ShouldNotBeNil)
		So(err.Error(), ShouldContainSubstring, ErrDBError)
		So(sub, ShouldBeNil)
		So(serverClientSubscriptionCount(server), ShouldEqual, 0)
	})
}

func TestSubscriptionTeardown(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("Unsubscribe closes Updates with nil Err and removes server registration", t, func() {
		ctx := context.Background()
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-d1-unsubscribe"})
		So(err, ShouldBeNil)
		So(sub.Err(), ShouldBeNil)
		So(serverClientSubscriptionCount(server), ShouldEqual, 1)

		sub.Unsubscribe()

		So(subscriptionUpdatesClosed(sub), ShouldBeTrue)
		So(sub.Err(), ShouldBeNil)
		So(subscriptionSocketClosed(sub), ShouldBeTrue)
		So(serverClientSubscriptionCount(server), ShouldEqual, 0)
	})

	Convey("A subscription closes with DeadlineExceeded when its context deadline passes", t, func() {
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(context.Background(), serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(context.Background(), true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-d1-deadline"})
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		So(subscriptionUpdatesClosed(sub), ShouldBeTrue)
		So(errors.Is(sub.Err(), context.DeadlineExceeded), ShouldBeTrue)
		So(serverClientSubscriptionCountBecomes(server, 0, time.Second), ShouldBeTrue)
	})

	Convey("A subscription closes with Canceled when its context is canceled", t, func() {
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(context.Background(), serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(context.Background(), true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		ctx, cancel := context.WithCancel(context.Background())
		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-d1-cancel"})
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		cancel()

		So(subscriptionUpdatesClosed(sub), ShouldBeTrue)
		So(errors.Is(sub.Err(), context.Canceled), ShouldBeTrue)
		So(serverClientSubscriptionCountBecomes(server, 0, time.Second), ShouldBeTrue)
	})

	Convey("Unsubscribe is idempotent and leaves Err nil", t, func() {
		ctx := context.Background()
		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		sub, err := jq.SubscribeToJobKeys(ctx, []string{"subscription-d1-twice"})
		So(err, ShouldBeNil)

		sub.Unsubscribe()

		So(func() {
			sub.Unsubscribe()
		}, ShouldNotPanic)
		So(subscriptionUpdatesClosed(sub), ShouldBeTrue)
		So(sub.Err(), ShouldBeNil)
		So(serverClientSubscriptionCount(server), ShouldEqual, 0)
	})
}

func TestSubscriptionPerKeyTerminalEvents(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("Subscribed keys each receive exactly one terminal update for complete or buried jobs", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionTimings(&serverConfig, subscriptionSafeItemTTR)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs("subscription-b1-terminal", standardReqs, 3), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 3)

		expected := map[string]JobState{
			ids[0]: JobStateComplete,
			ids[1]: JobStateBuried,
			ids[2]: JobStateComplete,
		}

		sub, err := jq.SubscribeToJobKeys(ctx, ids)
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		for range ids {
			job, errr := jq.Reserve(50 * time.Millisecond)
			So(errr, ShouldBeNil)
			So(job, ShouldNotBeNil)
			So(jq.Started(job, os.Getpid()), ShouldBeNil)

			expectedState, ok := expected[job.Key()]
			So(ok, ShouldBeTrue)

			switch expectedState {
			case JobStateComplete:
				errr = jq.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()})
			case JobStateBuried:
				errr = jq.Bury(job, &JobEndState{Exited: true, Exitcode: -1, EndTime: time.Now()}, "subscription test buried")
			default:
				So(expectedState == JobStateComplete || expectedState == JobStateBuried, ShouldBeTrue)
			}

			So(errr, ShouldBeNil)
		}

		updates, ok := collectSubscriptionUpdates(sub, 3)
		So(ok, ShouldBeTrue)
		So(updates, ShouldHaveLength, 3)

		seen := make(map[string]JobState)

		for _, update := range updates {
			So(update.Kind, ShouldEqual, JobUpdateTerminal)
			seen[update.Key] = update.State
		}

		So(seen, ShouldResemble, expected)
		So(receiveSubscriptionUpdate(sub, 150*time.Millisecond), ShouldBeNil)
	})

	Convey("A running subscribed job emits one lost update and no terminal update while it stays lost", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionTimings(&serverConfig, subscriptionLostItemTTR)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs("subscription-b1-lost", standardReqs, 1), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		sub, err := jq.SubscribeToJobKeys(ctx, ids)
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		job, err := jq.Reserve(50 * time.Millisecond)
		So(err, ShouldBeNil)
		So(job.Key(), ShouldEqual, ids[0])
		So(jq.Started(job, os.Getpid()), ShouldBeNil)

		update := receiveSubscriptionUpdate(sub, 2*time.Second)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateLost)
		So(update.Key, ShouldEqual, ids[0])
		So(update.State, ShouldEqual, JobStateLost)
		So(update.FailReason, ShouldEqual, FailReasonLost)
		So(receiveSubscriptionUpdate(sub, 500*time.Millisecond), ShouldBeNil)
	})

	Convey("Reserved and running states are not delivered before the final terminal update", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionTimings(&serverConfig, subscriptionSafeItemTTR)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs("subscription-b1-running", standardReqs, 1), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		sub, err := jq.SubscribeToJobKeys(ctx, ids)
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		job, err := jq.Reserve(50 * time.Millisecond)
		So(err, ShouldBeNil)
		So(job.Key(), ShouldEqual, ids[0])
		So(receiveSubscriptionUpdate(sub, 150*time.Millisecond), ShouldBeNil)

		So(jq.Started(job, os.Getpid()), ShouldBeNil)
		So(receiveSubscriptionUpdate(sub, 150*time.Millisecond), ShouldBeNil)

		So(jq.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)

		update := receiveSubscriptionUpdate(sub, 2*time.Second)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateTerminal)
		So(update.Key, ShouldEqual, ids[0])
		So(update.State, ShouldEqual, JobStateComplete)
		So(receiveSubscriptionUpdate(sub, 150*time.Millisecond), ShouldBeNil)
	})

	Convey("A lost subscribed job later emits a terminal buried update when it is confirmed dead", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionTimings(&serverConfig, subscriptionLostItemTTR)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs("subscription-b1-lost-buried", standardReqs, 1), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		sub, err := jq.SubscribeToJobKeys(ctx, ids)
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		job, err := jq.Reserve(50 * time.Millisecond)
		So(err, ShouldBeNil)
		So(job.Key(), ShouldEqual, ids[0])
		So(jq.Started(job, os.Getpid()), ShouldBeNil)

		update := receiveSubscriptionUpdate(sub, 2*time.Second)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateLost)
		So(update.Key, ShouldEqual, ids[0])
		So(update.State, ShouldEqual, JobStateLost)

		killed, err := server.killJob(ctx, ids[0])
		So(err, ShouldBeNil)
		So(killed, ShouldBeTrue)

		update = receiveSubscriptionUpdate(sub, 2*time.Second)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateTerminal)
		So(update.Key, ShouldEqual, ids[0])
		So(update.State, ShouldEqual, JobStateBuried)
	})
}

func TestSubscriptionRepGroupAggregate(t *testing.T) {
	if runnermode || servermode {
		return
	}

	Convey("A RepGroup subscription emits one aggregate when all known jobs are complete or buried", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionTimings(&serverConfig, subscriptionSafeItemTTR)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		repGroup := "subscription-b2-done"
		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs(repGroup, standardReqs, 2), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 2)

		sub, err := jq.SubscribeToRepGroup(ctx, repGroup)
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		archiveNextSubscriptionJob(jq)
		buryNextSubscriptionJob(jq)

		update := receiveSubscriptionUpdate(sub, 2*time.Second)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateRepGroupDone)
		So(update.RepGroup, ShouldEqual, repGroup)
		So(update.Complete, ShouldEqual, 1)
		So(update.Buried, ShouldEqual, 1)
		So(update.Lost, ShouldEqual, 0)
		So(update.Total, ShouldEqual, 2)
		So(update.JobKeys, ShouldHaveLength, 2)
		So(update.JobStates, ShouldHaveLength, 2)
		So(subscriptionStatesByKey(update), ShouldResemble, map[string]JobState{
			ids[0]: JobStateComplete,
			ids[1]: JobStateBuried,
		})
		So(receiveSubscriptionUpdate(sub, 150*time.Millisecond), ShouldBeNil)
	})

	Convey("A lost RepGroup job holds the aggregate back until it settles", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionTimings(&serverConfig, subscriptionLostItemTTR)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		repGroup := "subscription-b2-lost"
		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs(repGroup, standardReqs, 2), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 2)

		sub, err := jq.SubscribeToRepGroup(ctx, repGroup)
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		lostJob := startNextSubscriptionJob(jq)
		archiveNextSubscriptionJob(jq)

		So(receiveSubscriptionUpdate(sub, 2*time.Second), ShouldBeNil)

		killed, err := server.killJob(ctx, lostJob.Key())
		So(err, ShouldBeNil)
		So(killed, ShouldBeTrue)

		update := receiveSubscriptionUpdate(sub, 2*time.Second)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateRepGroupDone)
		So(update.Complete, ShouldEqual, 1)
		So(update.Buried, ShouldEqual, 1)
		So(update.Lost, ShouldEqual, 0)
		So(update.Total, ShouldEqual, 2)
		So(subscriptionStatesByKey(update), ShouldResemble, map[string]JobState{
			ids[0]: JobStateBuried,
			ids[1]: JobStateComplete,
		})
		So(receiveSubscriptionUpdate(sub, 150*time.Millisecond), ShouldBeNil)
	})

	Convey("An empty RepGroup subscription closes on context deadline without a done event", t, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()

		serverConfig, addr, _, clientConnectTime := subscriptionTestConfig(t)
		server, _, token, err := serve(context.Background(), serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(context.Background(), true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		sub, err := jq.SubscribeToRepGroup(ctx, "subscription-b2-empty")
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		var updates []*JobUpdate
		for update := range sub.Updates() {
			updates = append(updates, update)
		}

		So(updates, ShouldHaveLength, 0)
		So(errors.Is(sub.Err(), context.DeadlineExceeded), ShouldBeTrue)
	})

	Convey("A RepGroup subscription delivers only the aggregate when its jobs finish", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionTimings(&serverConfig, subscriptionSafeItemTTR)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		repGroup := "subscription-b2-only-aggregate"
		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs(repGroup, standardReqs, 2), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 2)

		sub, err := jq.SubscribeToRepGroup(ctx, repGroup)
		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		archiveNextSubscriptionJob(jq)
		archiveNextSubscriptionJob(jq)

		update := receiveSubscriptionUpdate(sub, 2*time.Second)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateRepGroupDone)
		So(receiveSubscriptionUpdate(sub, 150*time.Millisecond), ShouldBeNil)
	})

	Convey("A live rerun RepGroup suppresses archived aggregate catch-up", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionTimings(&serverConfig, subscriptionSafeItemTTR)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		repGroup := "subscription-b2-rerun-live"
		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs(repGroup, standardReqs, 1), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		archiveNextSubscriptionJob(jq)

		liveIDs, err := jq.AddAndReturnIDs(subscriptionTestJobs(repGroup, standardReqs, 1), envVars, false)
		So(err, ShouldBeNil)
		So(liveIDs, ShouldResemble, ids)

		job := startNextSubscriptionJob(jq)
		restoreLiveJob := hideLiveSubscriptionJobInDB(server, ids[0])
		sub, err := jq.SubscribeToRepGroup(ctx, repGroup)

		restoreLiveJob()

		So(err, ShouldBeNil)

		defer sub.Unsubscribe()

		So(receiveSubscriptionUpdate(sub, 150*time.Millisecond), ShouldBeNil)
		So(jq.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)

		update := receiveSubscriptionUpdate(sub, 2*time.Second)
		So(update, ShouldNotBeNil)
		So(update.Kind, ShouldEqual, JobUpdateRepGroupDone)
		So(update.RepGroup, ShouldEqual, repGroup)
		So(update.Complete, ShouldEqual, 1)
		So(update.Buried, ShouldEqual, 0)
		So(update.Lost, ShouldEqual, 0)
		So(update.Total, ShouldEqual, 1)
		So(subscriptionStatesByKey(update), ShouldResemble, map[string]JobState{
			ids[0]: JobStateComplete,
		})
		So(receiveSubscriptionUpdate(sub, 150*time.Millisecond), ShouldBeNil)
	})

	Convey("A RepGroup subscription completes when its only known live rerun job moves to another RepGroup", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionTimings(&serverConfig, subscriptionSafeItemTTR)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		depGroup := "subscription-b2-rerun-move-only-dep"
		oldRepGroup := "subscription-b2-rerun-move-only-old"
		newRepGroup := "subscription-b2-rerun-move-only-new"
		trigger := &Job{
			Cmd:          "echo " + depGroup,
			Cwd:          testCwd,
			ReqGroup:     depGroup,
			Requirements: standardReqs,
			RepGroup:     depGroup,
			DepGroups:    []string{depGroup},
		}
		oldJob := &Job{
			Cmd:          "echo " + oldRepGroup,
			Cwd:          testCwd,
			ReqGroup:     oldRepGroup,
			Requirements: standardReqs,
			RepGroup:     oldRepGroup,
			Dependencies: Dependencies{NewDepGroupDependency(depGroup)},
		}

		added, existed, err := jq.Add([]*Job{trigger, oldJob}, envVars, true)
		So(err, ShouldBeNil)
		So(added, ShouldEqual, 2)
		So(existed, ShouldEqual, 0)

		archiveNextSubscriptionJob(jq)
		archiveNextSubscriptionJob(jq)

		added, existed, err = jq.Add([]*Job{trigger}, envVars, false)
		So(err, ShouldBeNil)
		So(added, ShouldBeGreaterThanOrEqualTo, 1)
		So(existed, ShouldEqual, 0)

		liveOldJobs, err := jq.GetByRepGroup(oldRepGroup, false, 0, "", false, false)
		So(err, ShouldBeNil)
		So(liveOldJobs, ShouldHaveLength, 1)

		oldSub, err := jq.SubscribeToRepGroup(ctx, oldRepGroup)
		So(err, ShouldBeNil)

		defer oldSub.Unsubscribe()

		So(receiveSubscriptionUpdate(oldSub, 150*time.Millisecond), ShouldBeNil)
		archiveNextSubscriptionJob(jq)
		So(receiveSubscriptionUpdate(oldSub, 150*time.Millisecond), ShouldBeNil)

		replacement := &Job{
			Cmd:          oldJob.Cmd,
			Cwd:          oldJob.Cwd,
			ReqGroup:     oldJob.ReqGroup,
			Requirements: standardReqs,
			RepGroup:     newRepGroup,
			Dependencies: oldJob.Dependencies,
		}
		added, existed, err = jq.Add([]*Job{replacement}, envVars, false)
		So(err, ShouldBeNil)
		So(added, ShouldEqual, 1)
		So(existed, ShouldEqual, 0)

		oldDone := receiveSubscriptionUpdate(oldSub, 2*time.Second)
		So(oldDone, ShouldNotBeNil)
		So(oldDone.Kind, ShouldEqual, JobUpdateRepGroupDone)
		So(oldDone.RepGroup, ShouldEqual, oldRepGroup)
		So(oldDone.Complete, ShouldEqual, 0)
		So(oldDone.Buried, ShouldEqual, 0)
		So(oldDone.Lost, ShouldEqual, 0)
		So(oldDone.Total, ShouldEqual, 0)
		So(oldDone.JobKeys, ShouldHaveLength, 0)
		So(oldDone.JobStates, ShouldHaveLength, 0)

		rerunJob := startNextSubscriptionJob(jq)
		So(rerunJob.Key(), ShouldEqual, replacement.Key())
		So(rerunJob.RepGroup, ShouldEqual, newRepGroup)
		So(jq.Archive(rerunJob, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)
		So(receiveSubscriptionUpdate(oldSub, 150*time.Millisecond), ShouldBeNil)
	})

	Convey("A RepGroup subscription completes when a live rerun moves the remaining key to another RepGroup", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionTimings(&serverConfig, subscriptionSafeItemTTR)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		depGroup := "subscription-b2-rerun-move-dep"
		oldRepGroup := "subscription-b2-rerun-move-old"
		newRepGroup := "subscription-b2-rerun-move-new"
		trigger := &Job{
			Cmd:          "echo " + depGroup,
			Cwd:          testCwd,
			ReqGroup:     depGroup,
			Requirements: standardReqs,
			RepGroup:     depGroup,
			DepGroups:    []string{depGroup},
		}
		oldJobs := []*Job{
			{
				Cmd:          "echo " + oldRepGroup + "-0",
				Cwd:          testCwd,
				ReqGroup:     oldRepGroup + "-0",
				Requirements: standardReqs,
				RepGroup:     oldRepGroup,
				Dependencies: Dependencies{NewDepGroupDependency(depGroup)},
			},
			{
				Cmd:          "echo " + oldRepGroup + "-1",
				Cwd:          testCwd,
				ReqGroup:     oldRepGroup + "-1",
				Requirements: standardReqs,
				RepGroup:     oldRepGroup,
				Dependencies: Dependencies{NewDepGroupDependency(depGroup)},
			},
		}

		added, existed, err := jq.Add(append([]*Job{trigger}, oldJobs...), envVars, true)
		So(err, ShouldBeNil)
		So(added, ShouldEqual, 3)
		So(existed, ShouldEqual, 0)

		archiveNextSubscriptionJob(jq)
		archiveNextSubscriptionJob(jq)
		archiveNextSubscriptionJob(jq)

		added, existed, err = jq.Add([]*Job{trigger}, envVars, false)
		So(err, ShouldBeNil)
		So(added, ShouldBeGreaterThanOrEqualTo, 1)
		So(existed, ShouldEqual, 0)

		liveOldJobs, err := jq.GetByRepGroup(oldRepGroup, false, 0, "", false, false)
		So(err, ShouldBeNil)
		So(liveOldJobs, ShouldHaveLength, 2)

		oldSub, err := jq.SubscribeToRepGroup(ctx, oldRepGroup)
		So(err, ShouldBeNil)

		defer oldSub.Unsubscribe()

		newSub, err := jq.SubscribeToRepGroup(ctx, newRepGroup)
		So(err, ShouldBeNil)

		defer newSub.Unsubscribe()

		archiveNextSubscriptionJob(jq)

		completedOldJob := startNextSubscriptionJob(jq)
		So(jq.Archive(completedOldJob, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)
		So(receiveSubscriptionUpdate(oldSub, 150*time.Millisecond), ShouldBeNil)

		oldJobByKey := map[string]*Job{
			oldJobs[0].Key(): oldJobs[0],
			oldJobs[1].Key(): oldJobs[1],
		}
		delete(oldJobByKey, completedOldJob.Key())

		var remainingOldJob *Job
		for _, job := range oldJobByKey {
			remainingOldJob = job
		}

		So(remainingOldJob, ShouldNotBeNil)

		replacement := &Job{
			Cmd:          remainingOldJob.Cmd,
			Cwd:          remainingOldJob.Cwd,
			ReqGroup:     remainingOldJob.ReqGroup,
			Requirements: standardReqs,
			RepGroup:     newRepGroup,
			Dependencies: remainingOldJob.Dependencies,
		}
		added, existed, err = jq.Add([]*Job{replacement}, envVars, false)
		So(err, ShouldBeNil)
		So(added, ShouldEqual, 1)
		So(existed, ShouldEqual, 0)

		oldDone := receiveSubscriptionUpdate(oldSub, 2*time.Second)
		So(oldDone, ShouldNotBeNil)
		So(oldDone.Kind, ShouldEqual, JobUpdateRepGroupDone)
		So(oldDone.RepGroup, ShouldEqual, oldRepGroup)
		So(oldDone.Complete, ShouldEqual, 1)
		So(oldDone.Buried, ShouldEqual, 0)
		So(oldDone.Lost, ShouldEqual, 0)
		So(oldDone.Total, ShouldEqual, 1)
		So(subscriptionStatesByKey(oldDone), ShouldResemble, map[string]JobState{
			completedOldJob.Key(): JobStateComplete,
		})

		rerunJob := startNextSubscriptionJob(jq)
		So(rerunJob.Key(), ShouldEqual, replacement.Key())
		So(rerunJob.RepGroup, ShouldEqual, newRepGroup)
		So(jq.Archive(rerunJob, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)

		newDone := receiveSubscriptionUpdate(newSub, 2*time.Second)
		So(newDone, ShouldNotBeNil)
		So(newDone.Kind, ShouldEqual, JobUpdateRepGroupDone)
		So(newDone.RepGroup, ShouldEqual, newRepGroup)
		So(newDone.Complete, ShouldEqual, 1)
		So(newDone.Buried, ShouldEqual, 0)
		So(newDone.Lost, ShouldEqual, 0)
		So(newDone.Total, ShouldEqual, 1)
		So(subscriptionStatesByKey(newDone), ShouldResemble, map[string]JobState{
			replacement.Key(): JobStateComplete,
		})
		So(receiveSubscriptionUpdate(oldSub, 150*time.Millisecond), ShouldBeNil)
	})

	Convey("A post-registration catch-up snapshot holds back a missed live RepGroup job", t, func() {
		ctx := context.Background()
		serverConfig, addr, standardReqs, clientConnectTime := subscriptionTestConfig(t)
		applySubscriptionTimings(&serverConfig, subscriptionSafeItemTTR)
		server, _, token, err := serve(ctx, serverConfig)
		So(err, ShouldBeNil)

		defer server.Stop(ctx, true)

		jq, err := Connect(addr, serverConfig.CAFile, serverConfig.CertDomain, token, clientConnectTime)
		So(err, ShouldBeNil)

		defer disconnect(jq)

		repGroup := "subscription-b2-catch-up-race"
		ids, err := jq.AddAndReturnIDs(subscriptionTestJobs(repGroup, standardReqs, 1), envVars, true)
		So(err, ShouldBeNil)
		So(ids, ShouldHaveLength, 1)

		archiveNextSubscriptionJob(jq)

		liveJobs := subscriptionTestJobs(repGroup+"-live", standardReqs, 1)
		liveJobs[0].RepGroup = repGroup
		liveIDs, err := jq.AddAndReturnIDs(liveJobs, envVars, true)
		So(err, ShouldBeNil)
		So(liveIDs, ShouldHaveLength, 1)

		id := "sub-catch-up-race"

		server.csmutex.Lock()
		server.clientSubscriptions[id] = newServerSubscription(nil, repGroup, nil)
		server.csmutex.Unlock()

		defer server.unregisterClientSubscription(id)

		catchUp, err := server.subscriptionCatchUpForRegistered(ctx, id, nil, repGroup)
		So(err, ShouldBeNil)
		So(catchUp, ShouldBeNil)

		archiveNextSubscriptionJob(jq)

		updates, ok := collectServerSubscriptionUpdatesByID(server, id, 1, 2*time.Second)
		So(ok, ShouldBeTrue)
		So(updates, ShouldHaveLength, 1)

		update := updates[0]
		So(update.Kind, ShouldEqual, JobUpdateRepGroupDone)
		So(update.RepGroup, ShouldEqual, repGroup)
		So(update.Complete, ShouldEqual, 2)
		So(update.Buried, ShouldEqual, 0)
		So(update.Lost, ShouldEqual, 0)
		So(update.Total, ShouldEqual, 2)
		So(subscriptionStatesByKey(update), ShouldResemble, map[string]JobState{
			ids[0]:     JobStateComplete,
			liveIDs[0]: JobStateComplete,
		})
	})
}

func maxSubscriptionEnqueueGoroutines(timeout time.Duration) int {
	deadline := time.After(timeout)

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	maxCount := 0

	for {
		runtime.Gosched()

		maxCount = max(maxCount, subscriptionEnqueueGoroutines())

		select {
		case <-deadline:
			return maxCount
		case <-ticker.C:
		}
	}
}

func subscriptionEnqueueGoroutines() int {
	var buf bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&buf, 2); err != nil {
		return 0
	}

	return strings.Count(buf.String(), "jobqueue.(*serverSubscription).enqueue")
}

func buriedSubscriptionItemDefs(
	prefix string,
	standardReqs *jqs.Requirements,
	count int,
) ([]*queue.ItemDef, []string) {
	jobs := subscriptionTestJobs(prefix, standardReqs, count)
	itemdefs := make([]*queue.ItemDef, 0, count)
	ids := make([]string, 0, count)
	now := time.Now()

	for _, job := range jobs {
		job.State = JobStateBuried
		job.Exited = true
		job.Exitcode = -1
		job.FailReason = "subscription test buried"
		job.StartTime = now
		job.EndTime = now

		key := job.Key()
		ids = append(ids, key)
		itemdefs = append(itemdefs, &queue.ItemDef{
			Key:          key,
			ReserveGroup: job.getSchedulerGroup(),
			Data:         job,
			TTR:          ServerItemTTR,
			StartQueue:   queue.SubQueueBury,
		})
	}

	return itemdefs, ids
}

// hideLiveSubscriptionJobInDB deletes the job's live and run-state records, and
// returns a func that stores it live again, as it was stored.
func hideLiveSubscriptionJobInDB(server *Server, key string) func() {
	stored, found, err := server.inspector().liveJob(key)
	So(err, ShouldBeNil)
	So(found, ShouldBeTrue)

	So(server.db.deleteLiveJobs(context.Background(), []string{key}), ShouldBeNil)

	return func() {
		So(server.db.storeLiveForRerun([]*Job{stored}), ShouldBeNil)
	}
}

// unsubscribeRejectedWithin runs the unsubscribe that cleans up a rejected
// replacement subscription against a manager that will never answer it, giving
// it budget as its retry budget, and reports how long it took and whether it
// came back at all within limit. It closes the client's socket if it did not:
// an unbounded receive holds the client lock, so nothing else on that client
// (Disconnect included) could proceed while it waits.
func unsubscribeRejectedWithin(sub *Subscription, budget, limit time.Duration) (time.Duration, bool, error) {
	type outcome struct {
		took time.Duration
		err  error
	}

	done := make(chan outcome, 1)
	start := time.Now()

	go func() {
		err := sub.unsubscribeRejectedReplacement("rejected-replacement", time.Now().Add(budget))
		done <- outcome{took: time.Since(start), err: err}
	}()

	select {
	case o := <-done:
		return o.took, true, o.err
	case <-time.After(limit):
		_ = sub.client.sock.Close()

		return limit, false, nil
	}
}

func distinctSubscriptionUpdateKeys(updates []*JobUpdate) int {
	keys := make(map[string]struct{}, len(updates))

	for _, update := range updates {
		keys[update.Key] = struct{}{}
	}

	return len(keys)
}

func serverSubscriptionQueueDepthBecomes(sub *serverSubscription, expected int, timeout time.Duration) bool {
	deadline := time.After(timeout)

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		if len(sub.queue) == expected {
			return true
		}

		select {
		case <-deadline:
			return false
		case <-ticker.C:
		}
	}
}

func archiveIndependentSubscriptionJob(
	jq *Client,
	standardReqs *jqs.Requirements,
	repGroup string,
) <-chan error {
	done := make(chan error, 1)

	go func() {
		_, err := jq.AddAndReturnIDs(subscriptionTestJobs(repGroup, standardReqs, 1), envVars, true)
		if err != nil {
			done <- err

			return
		}

		job, err := jq.Reserve(50 * time.Millisecond)
		if err != nil {
			done <- err

			return
		}

		if err = jq.Started(job, os.Getpid()); err != nil {
			done <- err

			return
		}

		done <- jq.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()})
	}()

	return done
}

func restartSubscriptionTestServer(ctx context.Context, serverConfig ServerConfig) *Server {
	serverConfig.dontWipeDevDB = true
	server, _, _, err := serve(ctx, serverConfig)

	So(err, ShouldBeNil)

	return server
}

func subscriptionUpdatesStillOpen(sub *Subscription, timeout time.Duration) bool {
	select {
	case _, ok := <-sub.Updates():
		return ok
	case <-time.After(timeout):
		return true
	}
}

func completeJobsByRepGroupBecome(jq *Client, repGroup string, expected int, timeout time.Duration) bool {
	deadline := time.After(timeout)

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		jobs, err := jq.GetByRepGroup(repGroup, false, 0, JobStateComplete, false, false)
		if err == nil && len(jobs) == expected {
			return true
		}

		select {
		case <-deadline:
			return false
		case <-ticker.C:
		}
	}
}

func completionFinished(done <-chan error, timeout time.Duration) bool {
	select {
	case err := <-done:
		So(err, ShouldBeNil)

		return err == nil
	case <-time.After(timeout):
		return false
	}
}

func collectServerSubscriptionUpdatesByID(
	server *Server,
	id string,
	count int,
	perUpdateTimeout time.Duration,
) ([]*JobUpdate, bool) {
	updates := make([]*JobUpdate, 0, count)

	for len(updates) < count {
		batch, err := server.waitForSubscriptionUpdates(id, perUpdateTimeout)
		if err != nil {
			return updates, false
		}

		updates = append(updates, batch...)

		if len(batch) == 0 {
			return updates, false
		}
	}

	return updates, true
}

// applySubscriptionTimings sets timings on the given server config for
// subscription tests. The ttr should be subscriptionSafeItemTTR for tests that
// merely drive a job lifecycle, or subscriptionLostItemTTR (paired with a
// suitably scaled sleep/deadline) for tests that intentionally induce a lost
// job by letting the TTR expire. Avoid sub-second values: the TTR clock starts
// at Reserve, so a tight TTR can reclaim the job before the runner's Started
// (jstart) lands under the race detector on a loaded CI runner.
func applySubscriptionTimings(sc *ServerConfig, ttr time.Duration) {
	sc.Timings.ItemTTR = ttr
	sc.Timings.LostJobCheckTimeout = 100 * time.Millisecond
	sc.Timings.LostJobCheckRetryTime = time.Hour
}

func subscriptionTestConfig(t *testing.T) (ServerConfig, string, *jqs.Requirements, time.Duration) {
	t.Helper()

	_, serverConfig, addr, standardReqs, clientConnectTime := jobqueueTestInit(false)
	dir := t.TempDir()
	serverConfig.DBFile = filepath.Join(dir, "db")
	serverConfig.DBFileBackup = filepath.Join(dir, "db.bk")
	serverConfig.TokenFile = filepath.Join(dir, "token")
	serverConfig.CAFile = filepath.Join(dir, "ca.pem")
	serverConfig.CertFile = filepath.Join(dir, "cert.pem")
	serverConfig.KeyFile = filepath.Join(dir, "key.pem")

	return serverConfig, addr, standardReqs, clientConnectTime
}

func subscriptionTestJobs(prefix string, standardReqs *jqs.Requirements, count int) []*Job {
	jobs := make([]*Job, 0, count)

	for i := range count {
		name := fmt.Sprintf("%s-%d", prefix, i)
		jobs = append(jobs, &Job{
			Cmd:          "echo " + name,
			Cwd:          testCwd,
			ReqGroup:     name,
			Requirements: standardReqs,
			RepGroup:     prefix,
		})
	}

	return jobs
}

func collectSubscriptionUpdates(sub *Subscription, count int) ([]*JobUpdate, bool) {
	deadline := time.After(subscriptionUpdateWait)
	updates := make([]*JobUpdate, 0, count)

	for len(updates) < count {
		select {
		case update, ok := <-sub.Updates():
			if !ok {
				return updates, false
			}

			updates = append(updates, update)
		case <-deadline:
			return updates, false
		}
	}

	return updates, true
}

func archiveNextSubscriptionJob(jq *Client) {
	job := startNextSubscriptionJob(jq)
	So(jq.Archive(job, &JobEndState{Exited: true, Exitcode: 0, EndTime: time.Now()}), ShouldBeNil)
}

func buryNextSubscriptionJob(jq *Client) {
	job := startNextSubscriptionJob(jq)
	So(
		jq.Bury(job, &JobEndState{Exited: true, Exitcode: -1, EndTime: time.Now()}, "subscription test buried"),
		ShouldBeNil,
	)
}

func receiveSubscriptionUpdate(sub *Subscription, timeout time.Duration) *JobUpdate {
	select {
	case update, ok := <-sub.Updates():
		if !ok {
			return nil
		}

		return update
	case <-time.After(timeout):
		return nil
	}
}

func mismatchedToken(token []byte) []byte {
	wrong := append([]byte(nil), token...)
	wrong[0] ^= 1

	return wrong
}

func subscriptionStatesByKey(update *JobUpdate) map[string]JobState {
	states := make(map[string]JobState, len(update.JobKeys))

	for i, key := range update.JobKeys {
		states[key] = update.JobStates[i]
	}

	return states
}

func startNextSubscriptionJob(jq *Client) *Job {
	job, err := jq.Reserve(50 * time.Millisecond)
	So(err, ShouldBeNil)
	So(job, ShouldNotBeNil)
	So(jq.Started(job, os.Getpid()), ShouldBeNil)

	return job
}

func subscriptionUpdatesClosed(sub *Subscription) bool {
	select {
	case _, ok := <-sub.Updates():
		return !ok
	case <-time.After(time.Second):
		return false
	}
}

func subscriptionSocketClosed(sub *Subscription) bool {
	if err := sub.sock.SetOption(mangos.OptionRecvDeadline, 10*time.Millisecond); err != nil {
		return errors.Is(err, mangos.ErrClosed)
	}

	_, err := sub.sock.Recv()

	return errors.Is(err, mangos.ErrClosed)
}

func serverClientSubscriptionCountBecomes(server *Server, expected int, timeout time.Duration) bool {
	deadline := time.After(timeout)

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		if serverClientSubscriptionCount(server) == expected {
			return true
		}

		select {
		case <-deadline:
			return false
		case <-ticker.C:
		}
	}
}

func serverClientSubscriptionCount(server *Server) int {
	server.csmutex.RLock()
	defer server.csmutex.RUnlock()

	return len(server.clientSubscriptions)
}

func sendRawSubscriptionRequest(sock mangos.Socket, cr *clientRequest) (*serverResponse, error) {
	ch := new(codec.BincHandle)

	var encoded []byte

	enc := codec.NewEncoderBytes(&encoded, ch)

	if err := enc.Encode(cr); err != nil {
		return nil, err
	}

	if err := sock.Send(encoded); err != nil {
		return nil, err
	}

	resp, err := sock.Recv()
	if err != nil {
		return nil, err
	}

	sr := &serverResponse{}
	dec := codec.NewDecoderBytes(resp, ch)

	err = dec.Decode(sr)
	if err != nil {
		return nil, err
	}

	return sr, nil
}

func listeningTCPPortsForCurrentProcess() ([]uint32, error) {
	pid, err := strconv.ParseInt(strconv.Itoa(os.Getpid()), 10, 32)
	if err != nil {
		return nil, err
	}

	conns, err := gpnet.ConnectionsPid("tcp", int32(pid))
	if err != nil {
		return nil, err
	}

	seen := make(map[uint32]bool)

	for _, conn := range conns {
		if conn.Status == "LISTEN" {
			seen[conn.Laddr.Port] = true
		}
	}

	ports := make([]uint32, 0, len(seen))

	for port := range seen {
		ports = append(ports, port)
	}

	slices.Sort(ports)

	return ports, nil
}

func portNumber(port string) uint32 {
	parsed, err := strconv.ParseUint(port, 10, 32)
	So(err, ShouldBeNil)

	return uint32(parsed)
}

// closeSock closes the subscription's socket, as a manager going away would,
// without stopping the subscription.
func (s *Subscription) closeSock() {
	s.sockMu.RLock()
	sock := s.sock
	s.sockMu.RUnlock()

	if sock != nil {
		_ = sock.Close()
	}
}
