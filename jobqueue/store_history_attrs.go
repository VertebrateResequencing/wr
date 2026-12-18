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

// This file is how a footer builder holds each rep group's attributions (see
// store_history_counts.go): as runs, each sorted oldest-started first, which
// the folder merges as they come, outside the open segment's lock, so that a
// selection of a rep group's oldest-started merges about the log of their
// number of runs, holding the lock only to take them, however many
// attributions the open segment holds. The 2g.3 fix's fifth review
// (2026-12-14) found a limit query of a rep group whose backlog of a million
// jobs the open segment held filtering and sorting all of them holding the
// segment's lock, so that the folder, and the adds behind it, waited seconds.

import (
	"cmp"
	"slices"
	"strings"
)

// mergeAttrRuns returns runs a and b, each sorted, merged into a new run.
func mergeAttrRuns(a, b []histBuiltAttr) []histBuiltAttr {
	merged := make([]histBuiltAttr, 0, len(a)+len(b))

	for len(a) > 0 && len(b) > 0 {
		if compareBuiltAttrs(&b[0], &a[0]) < 0 {
			merged, b = append(merged, b[0]), b[1:]
		} else {
			merged, a = append(merged, a[0]), a[1:]
		}
	}

	return append(append(merged, a...), b...)
}

// compareBuiltAttrs orders a and b as compareHistAttrs does.
func compareBuiltAttrs(a, b *histBuiltAttr) int {
	return cmp.Or(compareHistTimes(a.start, b.start), compareHistTimes(a.end, b.end), compareLogKeys(a.key, b.key))
}

// attrRunsDue reports whether runs' last run is at least half as long as the
// one before it.
func attrRunsDue(runs [][]histBuiltAttr) bool {
	n := len(runs)

	return n >= 2 && len(runs[n-2]) <= 2*len(runs[n-1])
}

// standingAttrs returns the builder's attributions of repGroup that stand
// (see attrStands), sorted oldest-started first.
func (b *histFooterBuilder) standingAttrs(repGroup string) []histAttr {
	built := b.attrs[repGroup]
	if built == nil {
		return nil
	}

	var attrs []histAttr

	for _, run := range built.runs {
		for i := range run {
			if a := &run[i]; b.attrStands(a) {
				attrs = append(attrs, a.attr(b.classes))
			}
		}
	}

	sortHistAttrs(attrs)

	return attrs
}

// attr returns a as a histAttr, its class as classes indexes it.
func (a *histBuiltAttr) attr(classes []histClass) histAttr {
	return histAttr{key: a.key, seq: a.seq, start: a.start, end: a.end, class: classes[a.class]}
}

// histAttrRuns is a rep group's attributions in a footer builder, as runs
// each sorted oldest-started first (see compareBuiltAttrs), each no more than
// about half as long as the one before (see compactAttrs), so that there are
// about the log of their number of them, and a selection merges them in time
// independent of how many there are (see histOpen.attrRuns). A run, once
// added, is never changed, and runs, once replaced, never, so that a reader
// may read them without the builder's lock, as it held it.
type histAttrRuns struct {
	runs [][]histBuiltAttr
}

// addAttrRun adds attrs, attributions to repGroup, as a run, sorting them if
// they are not.
func (b *histFooterBuilder) addAttrRun(repGroup string, attrs []histBuiltAttr) {
	if len(attrs) == 0 {
		return
	}

	// Both callers' runs are sorted already, derive's by its sort and a
	// compaction's in a sealed segment's footer order; the check keeps a
	// segment written in another order from breaking the merge of runs.
	if !slices.IsSortedFunc(attrs, func(x, y histBuiltAttr) int { return compareBuiltAttrs(&x, &y) }) {
		slices.SortFunc(attrs, func(x, y histBuiltAttr) int { return compareBuiltAttrs(&x, &y) })
	}

	runs := b.attrs[repGroup]
	if runs == nil {
		runs = &histAttrRuns{}
		b.attrs[strings.Clone(repGroup)] = runs
	}

	runs.runs = append(runs.runs, attrs)
	b.attrsAdded = append(b.attrsAdded, repGroup)
}

// compactedAttrs returns, of each rep group attributions were added to since
// the last call, its runs once each last run at least half as long as the one
// before it is merged into that one, or none if none is, which the caller
// installs (see installAttrs). It reads the builder without its lock, so only
// the one that changes the builder may call it.
func (b *histFooterBuilder) compactedAttrs() map[string][][]histBuiltAttr {
	var compacted map[string][][]histBuiltAttr

	for _, rg := range b.attrsAdded {
		runs := b.attrs[rg].runs
		if _, done := compacted[rg]; done || !attrRunsDue(runs) {
			continue
		}

		merged := slices.Clone(runs)
		for attrRunsDue(merged) {
			n := len(merged)
			merged = append(merged[:n-2], mergeAttrRuns(merged[n-2], merged[n-1]))
		}

		if compacted == nil {
			compacted = make(map[string][][]histBuiltAttr)
		}

		compacted[rg] = merged
	}

	return compacted
}

// installAttrs installs what compactedAttrs returned, as the runs of each rep
// group it names, and forgets which rep groups attributions were added to.
func (b *histFooterBuilder) installAttrs(compacted map[string][][]histBuiltAttr) {
	for rg, runs := range compacted {
		b.attrs[rg].runs = runs
	}

	b.attrsAdded = b.attrsAdded[:0]
}

// compactAttrs is compactedAttrs then installAttrs, for a builder nothing
// else reads.
func (b *histFooterBuilder) compactAttrs() {
	b.installAttrs(b.compactedAttrs())
}

// attrRuns returns o's runs of attributions of repGroup (see histAttrRuns),
// and the classes they index, as o holds them now, holding o's lock only to
// take them, whatever their length, so that a selection merging them never
// keeps the folder from committing, nor the adds that wait behind it.
func (o *histOpen) attrRuns(repGroup string) ([][]histBuiltAttr, []histClass) {
	o.mu.RLock()
	defer o.mu.RUnlock()

	runs := o.foot.attrs[repGroup]
	if runs == nil {
		return nil, nil
	}

	return slices.Clip(runs.runs), slices.Clip(o.foot.classes)
}

// attrStands is histFooterBuilder.attrStands of o's builder, under o's lock.
func (o *histOpen) attrStands(a *histBuiltAttr) bool {
	o.mu.RLock()
	defer o.mu.RUnlock()

	return o.foot.attrStands(a)
}
