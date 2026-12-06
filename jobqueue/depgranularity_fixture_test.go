//go:build reliability_repro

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
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

// This file holds TestDepGranularityFixture (spec F3, phase 6), the generator
// of the dep-granularity scale gate's fixture. Until F5 retired bbolt it wrote
// a bbolt file, with the pre-change lookup layout a pre-fix binary resolved
// dep groups through; it now writes a log store directory through the store's
// own add path.

const (
	// the default shape of the F3 gate's fixture: one dep group with
	// dgfDefaultMembers live members, dgfDefaultWaiters live jobs waiting on it,
	// and dgfDefaultGroups distinct dep groups in total. It is production's shape
	// scaled down (150,472 live jobs, >=250,000 dep-group memberships over 6,299
	// groups) so the pre-fix run fails without exhausting the dev host: the
	// pre-fix code retained one dependency key per (waiter, live member) pair, so
	// this shape retained 90,000,000 of them.
	dgfDefaultWaiters = 30000
	dgfDefaultMembers = 3000
	dgfDefaultGroups  = 6300

	// dgfBigGroup is the dep group the waiters wait on and the members belong to.
	dgfBigGroup = "depgran-big"

	// dgfBlockerGroup is a dep group no job is ever added WITH, so it has never
	// been seen and every dependency on it blocks for ever. Every fixture job
	// carries one, which is what stops the manager under test scheduling any of
	// them: the gate measures a recovery and an add on a shared host, and must
	// never run a job or launch a runner to do it.
	dgfBlockerGroup = "depgran-blocker"

	dgfOtherGroupPrefix = "depgran-other-"
	dgfMemberRepGroup   = "depgran-members"
	dgfOtherRepGroup    = "depgran-others"
	dgfWaiterRepGroup   = "depgran-waiters"

	// dgfStoreBatch is how many jobs are stored per add, so a 30,000-waiter
	// fixture does not encode the whole batch before writing any of it.
	dgfStoreBatch = 5000
)

// dgfShape is the fixture's dimensions and the names it uses, which the gate
// passes in so that the shell and this generator cannot disagree about them.
type dgfShape struct {
	waiters  int
	members  int
	groups   int
	bigGroup string
	blocker  string
}

func dgfShapeFromEnv() dgfShape {
	return dgfShape{
		waiters:  dgfEnvInt("WR_DEPGRAN_WAITERS", dgfDefaultWaiters),
		members:  dgfEnvInt("WR_DEPGRAN_MEMBERS", dgfDefaultMembers),
		groups:   dgfEnvInt("WR_DEPGRAN_GROUPS", dgfDefaultGroups),
		bigGroup: dgfEnvString("WR_DEPGRAN_GROUP", dgfBigGroup),
		blocker:  dgfEnvString("WR_DEPGRAN_BLOCKER", dgfBlockerGroup),
	}
}

// liveJobs is how many live jobs the shape holds: the big group's members, one
// member for each of the other groups, and the waiters.
func (s dgfShape) liveJobs() int {
	return s.members + s.groups - 1 + s.waiters
}

// TestDepGranularityFixture is the DB GENERATOR for the F3 scale gate
// (developers/wrdev.sh dep-granularity-check), and asserts the produced store
// has the shape that gate depends on (F3 acceptance test 4).
//
// It builds the fixture through the store's add path rather than writing
// records directly, so the store holds the dep group and reverse dep group
// postings the real add path makes, which are what the manager resolves a
// dep-group dependency through when it recovers the fixture and when the gate
// adds one more member.
func TestDepGranularityFixture(t *testing.T) {
	if runnermode || servermode {
		return
	}

	dir := os.Getenv("WR_DEPGRAN_DB")
	if dir == "" {
		t.Skip("set WR_DEPGRAN_DB to the store directory to create (see wrdev.sh dep-granularity-check)")
	}

	shape := dgfShapeFromEnv()
	ctx := context.Background()

	Convey("The generated store has the shape the gate depends on", t, func() {
		_, err := os.Stat(dir)
		So(os.IsNotExist(err), ShouldBeTrue)

		started := time.Now()
		counts := dgfBuild(ctx, dir, shape)

		// F3 acceptance test 4: every fixture job is live, the waiters are
		// the big group's dependents, and the big group has been seen but the
		// blocker never has, so nothing can run.
		So(counts.live, ShouldEqual, shape.liveJobs())
		So(counts.bigGroupDependents, ShouldEqual, shape.waiters)
		So(counts.bigGroupSeen, ShouldBeTrue)
		So(counts.blockerSeen, ShouldBeFalse)

		size, err := storeBytes(dir)
		So(err, ShouldBeNil)

		//nolint:forbidigo // wrdev.sh dep-granularity-check reads this line
		fmt.Printf("DEPGRAN-FIXTURE waiters=%d members=%d groups=%d liveJobs=%d bigGroupDependents=%d "+
			"bytes=%d seconds=%.1f db=%s\n",
			shape.waiters, shape.members, shape.groups, counts.live, counts.bigGroupDependents,
			size, time.Since(started).Seconds(), dir)
	})
}

// dgfBuild creates the fixture store in dir and returns what it holds.
//
// The big group's members go in before the waiters, and the waiters last of all:
// an add looks up the earlier dependents of every dep group a new job belongs
// to, so waiters added last (belonging to no group of their own) trigger no
// lookup, whereas members added last would each find every waiter.
func dgfBuild(ctx context.Context, dir string, shape dgfShape) dgfCounts {
	s, err := openLogStore(ctx, dir)
	So(err, ShouldBeNil)

	dgfStore(ctx, s, dgfMemberJobs(shape))
	dgfStore(ctx, s, dgfOtherGroupJobs(shape))
	dgfStore(ctx, s, dgfWaiterJobs(shape))

	var counts dgfCounts

	counts.live, err = s.count(kindLive)
	So(err, ShouldBeNil)

	dependents, err := s.reverseDepKeys(shape.bigGroup)
	So(err, ShouldBeNil)

	counts.bigGroupDependents = len(dependents)

	counts.bigGroupSeen, err = s.depGroupEverSeen(shape.bigGroup)
	So(err, ShouldBeNil)

	counts.blockerSeen, err = s.depGroupEverSeen(shape.blocker)
	So(err, ShouldBeNil)

	So(s.close(ctx), ShouldBeNil)

	return counts
}

// dgfStore adds the jobs to s in batches, asserting each is queued.
func dgfStore(ctx context.Context, s *logStore, jobs []*Job) {
	stored := 0

	for batch := range slices.Chunk(jobs, dgfStoreBatch) {
		added, err := s.storeNewJobsGuarded(ctx, batch, false, nil)
		So(err, ShouldBeNil)

		stored += len(added.jobsToQueue)
	}

	So(stored, ShouldEqual, len(jobs))
}

// dgfMemberJobs returns the big group's live member jobs.
func dgfMemberJobs(shape dgfShape) []*Job {
	jobs := make([]*Job, 0, shape.members)

	for i := range shape.members {
		job := dgfJob("echo depgran member "+strconv.Itoa(i), dgfMemberRepGroup, shape)
		job.DepGroups = []string{shape.bigGroup}
		jobs = append(jobs, job)
	}

	return jobs
}

// dgfOtherGroupJobs returns one live member for each dep group other than the
// big one, so the database holds shape.groups distinct groups the way
// production's held 6,299.
func dgfOtherGroupJobs(shape dgfShape) []*Job {
	jobs := make([]*Job, 0, shape.groups-1)

	for i := range shape.groups - 1 {
		job := dgfJob("echo depgran other "+strconv.Itoa(i), dgfOtherRepGroup, shape)
		job.DepGroups = []string{dgfOtherGroupPrefix + strconv.Itoa(i)}
		jobs = append(jobs, job)
	}

	return jobs
}

// dgfWaiterJobs returns the live jobs waiting on the big group. They belong to
// no dep group of their own, so the whole fixture's membership is the members.
func dgfWaiterJobs(shape dgfShape) []*Job {
	jobs := make([]*Job, 0, shape.waiters)

	for i := range shape.waiters {
		job := dgfJob("echo depgran waiter "+strconv.Itoa(i), dgfWaiterRepGroup, shape)
		job.Dependencies = append(job.Dependencies, NewDepGroupDependency(shape.bigGroup))
		jobs = append(jobs, job)
	}

	return jobs
}

// dgfJob returns a fixture job that can never be scheduled, because it waits on
// a dep group no job is ever added with.
func dgfJob(cmd, repGroup string, shape dgfShape) *Job {
	job := testDBJob(cmd, repGroup)
	job.Dependencies = Dependencies{NewDepGroupDependency(shape.blocker)}

	return job
}

// dgfCounts is what the generated store ended up holding.
type dgfCounts struct {
	live               int
	bigGroupDependents int
	bigGroupSeen       bool
	blockerSeen        bool
}

func dgfEnvInt(name string, fallback int) int {
	value, err := strconv.Atoi(os.Getenv(name))
	if err != nil || value <= 0 {
		return fallback
	}

	return value
}

func dgfEnvString(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}

	return fallback
}
