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

// This file is what history has folded of the live keys with a history entry
// (jobs run again), which a count of a rep group's archived jobs takes out of
// the sum of history's count deltas, as queries skip live keys: kept up to
// date as keys go live and stop being live (by the reducer), as commits
// change what history has folded of them (by the commit, under the open
// segment's lock), and as the folder resolves keys newly live, so that a
// count takes them out by rep group and class, in time independent of how
// many there are and of how many segments history has (see
// historyRead.classCounts). The 2g.3 fix's review (2026-12-11) found a count
// that corrected for each such key, store-wide, searching every segment for
// each: 2.6s a count with 20,000 of them in 300 segments. Its second review
// (2026-12-13) found each count still did so for the keys the folder had yet
// to resolve, after a reopen or a burst of re-adds: 1.2s a count with 236,000
// of them in 300 segments, until the folder's next round; a count now
// resolves that many itself (see logStore.resolveLiveForCount).

import (
	"maps"
	"strings"
	"sync"
	"sync/atomic"
)

// histFolded is what history has folded of a key: the rep groups its
// rglookups that no modify has dropped are under, and the class of its newest
// completion, if it has one.
type histFolded struct {
	rgs   []string
	class histClass
	has   bool
}

// foldedOf returns what x holds folded of each of keys, which are sorted,
// searching each of its segments once for all of them.
func (x *histIndex) foldedOf(keys []logKey) ([]histFolded, error) {
	refs, found := x.newestRefs(keys)
	rgs := x.lookupRGsOf(keys, found)
	facets := newHistFacetReader(x)
	folded := make([]histFolded, len(keys))

	for i := range keys {
		if !found[i] {
			continue
		}

		f, err := facets.facets(refs[i])
		if err != nil {
			return nil, err
		}

		folded[i] = histFolded{rgs: rgs[i], class: histClassOfFacets(&f), has: true}
	}

	return folded, nil
}

// histKeyFolded is what a commit makes history hold folded of key (see
// histFoldDelta.derive).
type histKeyFolded struct {
	key logKey
	histFolded
}

// histCountView is what a count of a rep group takes of l, with the overlay
// copy (see historyRead.classCounts): byRG's counts of the rep group (adj),
// ver, the keys the count corrects for (keys, sorted), and those of them
// that were live then (live).
type histCountView struct {
	adj  map[histClass]int64
	ver  uint64
	keys []logKey
	live map[logKey]bool
}

// histRGName is a rep group's string as histLiveCounts holds it, and how many
// of its resolved keys' histFolded name it.
type histRGName struct {
	held string
	refs int
}

// histLiveCounts is what history has folded of the store's live keys with a
// history entry: of each it has resolved, its histFolded (folded), and their
// sum by rep group and class (byRG); the others are unresolved, until the
// folder, or a count, resolves them (see logStore.resolveLive). ver counts the
// commits applied to history, each under mu and under the open segment's
// lock, so a count that reads the same ver before and after read history
// unchanged between. names holds each rep group a resolved key's histFolded
// names, so that they share its string, until none does.
//
// mu is a leaf: its holders take no other lock.
type histLiveCounts struct {
	mu         sync.RWMutex
	folded     map[logKey]histFolded
	unresolved map[logKey]struct{}
	byRG       map[string]map[histClass]int64
	names      map[string]*histRGName
	ver        atomic.Uint64
}

// newHistLiveCounts returns a histLiveCounts of no keys.
func newHistLiveCounts() *histLiveCounts {
	return &histLiveCounts{folded: make(map[logKey]histFolded), unresolved: make(map[logKey]struct{}),
		byRG: make(map[string]map[histClass]int64), names: make(map[string]*histRGName)}
}

// reset makes keys, all of them, unresolved, as recovery finds them.
func (l *histLiveCounts) reset(keys map[logKey]struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.folded, l.byRG, l.names = make(map[logKey]histFolded), make(map[string]map[histClass]int64),
		make(map[string]*histRGName)
	l.unresolved = maps.Clone(keys)
}

// enter notes k, newly live with a history entry, as unresolved, unless l
// has resolved it.
func (l *histLiveCounts) enter(k logKey) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if _, ok := l.folded[k]; !ok {
		l.unresolved[k] = struct{}{}
	}
}

// leave forgets k, no longer live.
func (l *histLiveCounts) leave(k logKey) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if f, ok := l.folded[k]; ok {
		l.add(&f, -1)
		l.release(&f)
		delete(l.folded, k)
	}

	delete(l.unresolved, k)
}

// applyCommit counts a commit, then replaces what l holds of each resolved key
// the commit touched with what history now holds folded of it. The caller
// holds the open segment's lock, so no read of it sees the commit before l
// counts it.
func (l *histLiveCounts) applyCommit(touched []histKeyFolded) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.ver.Add(1)

	for i := range touched {
		t := &touched[i]

		old, ok := l.folded[t.key]
		if !ok {
			continue
		}

		l.add(&old, -1)
		l.put(t.key, t.histFolded)
		l.release(&old)
	}
}

// unresolvedKeys returns l's unresolved keys, sorted.
func (l *histLiveCounts) unresolvedKeys() []logKey {
	l.mu.RLock()
	defer l.mu.RUnlock()

	return keysOfSet(l.unresolved)
}

// keysOfSet returns the keys of set, sorted.
func keysOfSet[V any](set map[logKey]V) []logKey {
	keys := make([]logKey, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}

	sortByLogKey(keys, func(k logKey) logKey { return k })

	return keys
}

// unresolvedCount returns how many keys l holds unresolved.
func (l *histLiveCounts) unresolvedCount() int {
	l.mu.RLock()
	defer l.mu.RUnlock()

	return len(l.unresolved)
}

// install resolves each of keys still unresolved, as history holds folded of
// it, folded, at the same index.
func (l *histLiveCounts) install(keys []logKey, folded []histFolded) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for i, k := range keys {
		if _, ok := l.unresolved[k]; ok {
			delete(l.unresolved, k)
			l.put(k, folded[i])
		}
	}
}

// put notes f of k, its strings its own, and counts it.
func (l *histLiveCounts) put(k logKey, f histFolded) {
	rgs := make([]string, len(f.rgs))
	for i, rg := range f.rgs {
		rgs[i] = l.name(rg)
	}

	f.rgs, f.class = rgs, f.class.owned()
	l.folded[k] = f
	l.add(&f, 1)
}

// name returns rg as l holds it, adding it if it holds none, for a histFolded
// that names it until it is released (see release).
func (l *histLiveCounts) name(rg string) string {
	n, ok := l.names[rg]
	if !ok {
		held := strings.Clone(rg)
		n = &histRGName{held: held}
		l.names[held] = n
	}

	n.refs++

	return n.held
}

// release forgets the rep groups f, no longer held, names, once no histFolded
// l holds names them.
func (l *histLiveCounts) release(f *histFolded) {
	for _, rg := range f.rgs {
		if n := l.names[rg]; n != nil {
			if n.refs--; n.refs == 0 {
				delete(l.names, rg)
			}
		}
	}
}

// add adds delta to byRG of each rep group f, which l holds, counts its key
// in.
func (l *histLiveCounts) add(f *histFolded, delta int64) {
	if !f.has {
		return
	}

	for _, rg := range f.rgs {
		counts := l.byRG[rg]
		if counts == nil {
			counts = make(map[histClass]int64)
			l.byRG[rg] = counts
		}

		if counts[f.class] += delta; counts[f.class] == 0 {
			delete(counts, f.class)
		}

		if len(counts) == 0 {
			delete(l.byRG, rg)
		}
	}
}

// view returns l's histCountView of repGroup and deltaKeys, of which isLive
// says whether each is live. Its keys are the unresolved keys and deltaKeys
// but those resolved: as the caller holds the store's lock, l's keys are
// live, and isLive's answers, as of one moment, so a resolved key is live,
// and a count, which skips it as live, takes out of history's sums what l
// holds folded of it, as it does of each resolved key. So a count after a
// burst of re-adds of complete jobs, once they are resolved, searches the
// segments for none of them.
func (l *histLiveCounts) view(repGroup string, deltaKeys map[logKey]struct{}, isLive func(logKey) bool) *histCountView {
	l.mu.RLock()
	defer l.mu.RUnlock()

	v := &histCountView{adj: maps.Clone(l.byRG[repGroup]), ver: l.ver.Load(), live: make(map[logKey]bool)}
	keys := make(map[logKey]struct{}, len(l.unresolved))

	for k := range l.unresolved {
		keys[k] = struct{}{}
	}

	for k := range deltaKeys {
		if _, resolved := l.folded[k]; resolved {
			continue
		}

		keys[k] = struct{}{}

		if isLive(k) {
			v.live[k] = true
		}
	}

	v.keys = keysOfSet(keys)

	return v
}

// resolveLiveForCount resolves the live keys with a history entry the store's
// histLiveCounts holds unresolved, as the folder does each round (see
// resolveLive), if it holds at least histCountResolveMin: after a reopen or a
// burst of re-adds, before the folder's next round, every count would
// otherwise search the segments for each of them (see historyRead.classCounts).
// So the first count pays for one search, holding foldMu, as the folder
// would, and those that come meanwhile wait for it, then find them resolved.
// Below histCountResolveMin, a count's search for them costs less than
// waiting for a fold the folder is making.
func (s *logStore) resolveLiveForCount() error {
	if s.state.liveCounts.unresolvedCount() < histCountResolveMin {
		return nil
	}

	s.foldMu.Lock()
	defer s.foldMu.Unlock()

	if s.foldClosed {
		return nil
	}

	return s.resolveLive()
}

// resolveLive resolves the live keys with a history entry the store's
// histLiveCounts holds unresolved, as history holds them folded: only the
// folder changes that, holding foldMu, as the caller does, so it is the same
// when they are resolved as when they were read.
func (s *logStore) resolveLive() error {
	keys := s.state.liveCounts.unresolvedKeys()
	if len(keys) == 0 {
		return nil
	}

	folded, err := s.segs().foldedOf(keys)
	if err != nil {
		return s.underName(err)
	}

	s.state.liveCounts.install(keys, folded)

	return nil
}
