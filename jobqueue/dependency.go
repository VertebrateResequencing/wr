/*******************************************************************************
 * Copyright (c) 2017-2018, 2026 Genome Research Ltd.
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

// This file contains the dependency related code.

import (
	"encoding/json"
	"slices"
)

// depReader provides the reads that dependency resolution needs. The log store
// implements it from its in-memory dep group sets and live jobs.
type depReader interface {
	depGroupEverSeen(depGroup string) (bool, error)
	depGroupsEverSeen(depGroups []string) (map[string]bool, error)
	checkIfLive(jobKey string) (bool, error)
}

// resolvedJob is a job together with the dependency keys resolved for it. They
// travel as one value rather than as index-parallel slices so that no later
// filtering or reordering step can hand a job another job's dependencies, which
// would run jobs in the wrong order with no error to say so.
type resolvedJob struct {
	job  *Job
	deps []string
}

// depGroupState answers, without a database read, whether a dep group has a
// live member job, and which jobs with a command key (see Job.commandKey) have a
// key of their own because they have mounts or a container image.
type depGroupState interface {
	hasMembers(depGroup string) bool
	liveCommandVariants(commandKey string) []string
}

// collectDepGroupKey applies the dep-group half of the resolution rule: a group
// with a live member blocks; a group with none that has been seen is satisfied
// and contributes nothing; a group with none that has never been seen blocks and
// is reported as waited for.
func (d *Dependency) collectDepGroupKey(
	liveMembers, seen, jobKeys, waitingForDepGroups map[string]bool,
) {
	if !liveMembers[d.DepGroup] && seen[d.DepGroup] {
		return
	}

	jobKeys[depGroupDependencyKey(d.DepGroup)] = true

	if !liveMembers[d.DepGroup] {
		waitingForDepGroups[d.DepGroup] = true
	}
}

func collectStrings(values []string, set map[string]bool) {
	for _, value := range values {
		set[value] = true
	}
}

// collectEssenceJobKeys adds the key of each still live job this essence
// dependency names to jobKeys; a job that is not live has nothing left to wait
// for.
func (d *Dependency) collectEssenceJobKeys(
	reader depReader, groups depGroupState, jobKeys map[string]bool,
) error {
	if d.Essence == nil {
		return nil
	}

	for _, jobKey := range d.essenceCandidateKeys(groups) {
		live, err := reader.checkIfLive(jobKey)
		if err != nil {
			return err
		}

		if live {
			jobKeys[jobKey] = true
		}
	}

	return nil
}

// essenceCandidateKeys returns the keys of the jobs this essence dependency
// might name. An essence giving only a Cmd and Cwd, as a command dependency
// does, names every job with that Cmd (and Cwd, if the job's CwdMatters),
// whatever mounts or container image the job has: the user named a command, so
// the dependent must not start while any job running it is incomplete.
func (d *Dependency) essenceCandidateKeys(groups depGroupState) []string {
	key := d.Essence.Key()

	if !d.Essence.namesOnlyCommand() {
		return []string{key}
	}

	return append(groups.liveCommandVariants(key), key)
}

// Dependencies is a slice of *Dependency, for use in Job.Dependencies. It
// describes the jobs that must be complete before the Job you associate this
// with will start.
type Dependencies []*Dependency

// UnmarshalJSON accepts the public REST command dependency shape
// [{"cmd":"...","cwd":"..."}] as well as the historical struct-shaped JSON.
func (d *Dependencies) UnmarshalJSON(data []byte) error {
	var deps []dependencyViaJSON
	if err := json.Unmarshal(data, &deps); err != nil {
		return err
	}

	converted := make(Dependencies, 0, len(deps))
	for _, dep := range deps {
		converted = appendDependencyViaJSON(converted, dep)
	}

	*d = converted

	return nil
}

type dependencyViaJSON struct {
	Essence       *JobEssence `json:"essence"`
	LegacyEssence *JobEssence `json:"Essence"`
	Cmd           string      `json:"cmd"`
	Cwd           string      `json:"cwd"`
	DepGroup      string      `json:"dep_group"`
	LegacyDepGrp  string      `json:"DepGroup"`
}

func appendDependencyViaJSON(deps Dependencies, dep dependencyViaJSON) Dependencies {
	if dep.DepGroup != "" {
		return append(deps, NewDepGroupDependency(dep.DepGroup))
	}

	if dep.LegacyDepGrp != "" {
		return append(deps, NewDepGroupDependency(dep.LegacyDepGrp))
	}

	if dep.Cmd != "" || dep.Cwd != "" {
		return append(deps, NewEssenceDependency(dep.Cmd, dep.Cwd))
	}

	if dep.Essence != nil {
		return append(deps, &Dependency{Essence: dep.Essence})
	}

	if dep.LegacyEssence != nil {
		return append(deps, &Dependency{Essence: dep.LegacyEssence})
	}

	return deps
}

// dependencyKeys returns the queue dependency keys for these Dependencies - one
// depgroup:G key per unsatisfied declared group, and the key of each live job an
// essence dependency names - plus the declared groups that have never been seen.
//
// A dep group edge stays at the granularity the user declared it: one opaque key
// for the whole group, never one key per member job. Whether the group still has
// a live member is answered from groups, in memory. Only a group with no live
// member needs the database, to tell "seen, so all its jobs are done and the
// edge is satisfied" from "never seen, so the edge blocks and is reported as
// waited for"; a job whose groups all have live members therefore opens no read
// transaction for the seen check.
//
// The returned slice is built fresh for every call, and must be: Item's
// Dependencies() returns the live backing slice and ChangedKey() mutates it in
// place, so two items may never share one.
func (d Dependencies) dependencyKeys(
	reader depReader, groups depGroupState,
) ([]string, []string, error) {
	liveMembers, memberless := d.depGroupMembership(groups)

	seen, err := reader.depGroupsEverSeen(memberless)
	if err != nil {
		return []string{}, []string{}, err
	}

	jobKeys := make(map[string]bool)
	waitingForDepGroups := make(map[string]bool)

	for _, dep := range d {
		if dep.DepGroup != "" {
			dep.collectDepGroupKey(liveMembers, seen, jobKeys, waitingForDepGroups)

			continue
		}

		if errd := dep.collectEssenceJobKeys(reader, groups, jobKeys); errd != nil {
			return []string{}, []string{}, errd
		}
	}

	return sortedStringSet(jobKeys), sortedStringSet(waitingForDepGroups), nil
}

func sortedStringSet(set map[string]bool) []string {
	values := make([]string, 0, len(set))
	for value := range set {
		values = append(values, value)
	}

	slices.Sort(values)

	return values
}

// depGroupMembership answers, for each declared dep group, whether it has a live
// member job, and also lists the ones that do not - the only groups whose "was
// it ever seen" answer matters. Each group is asked about exactly once, so a
// membership that changes part way through a resolution cannot make one group
// look both blocked and never seen.
func (d Dependencies) depGroupMembership(groups depGroupState) (map[string]bool, []string) {
	liveMembers := make(map[string]bool)

	var memberless []string

	for _, dep := range d {
		if dep.DepGroup == "" {
			continue
		}

		if _, asked := liveMembers[dep.DepGroup]; asked {
			continue
		}

		liveMembers[dep.DepGroup] = groups.hasMembers(dep.DepGroup)

		if !liveMembers[dep.DepGroup] {
			memberless = append(memberless, dep.DepGroup)
		}
	}

	return liveMembers, memberless
}

// DepGroups returns all the DepGroups of our constituent Dependency structs.
func (d Dependencies) DepGroups() []string {
	var depGroups []string

	for _, dep := range d {
		if dep.DepGroup != "" {
			depGroups = append(depGroups, dep.DepGroup)
		}
	}

	return depGroups
}

// Stringify converts our constituent Dependency structs in to a slice of
// strings, each of which could be JobEssence or DepGroup based.
func (d Dependencies) Stringify() []string {
	var strings []string

	for _, dep := range d {
		if dep.DepGroup != "" {
			strings = append(strings, dep.DepGroup)
		} else if dep.Essence != nil {
			strings = append(strings, dep.Essence.Stringify())
		}
	}

	return strings
}

// Dependency is a struct that describes a Job purely in terms of a JobEssence,
// or in terms of a Job's DepGroup, for use in Dependencies. If DepGroup is
// specified, then Essence is ignored.
type Dependency struct {
	Essence  *JobEssence
	DepGroup string
}

// NewEssenceDependency makes it a little easier to make a new *Dependency based
// on Cmd+Cwd, for use in NewDependencies(). Leave cwd as an empty string if the
// job you are describing does not have CwdMatters true.
func NewEssenceDependency(cmd string, cwd string) *Dependency {
	return &Dependency{
		Essence: &JobEssence{Cmd: cmd, Cwd: cwd},
	}
}

// NewDepGroupDependency makes it a little easier to make a new *Dependency
// based on a dep group, for use in NewDependencies().
func NewDepGroupDependency(depgroup string) *Dependency {
	return &Dependency{
		DepGroup: depgroup,
	}
}
