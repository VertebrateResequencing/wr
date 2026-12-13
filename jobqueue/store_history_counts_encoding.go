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

// This file is how history's count deltas, attributions and rglookups by key
// (see store_history_counts.go) are encoded in fold frames and sealed
// footers, and parsed from them.

import (
	"cmp"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"time"
)

const (
	// histRecAttrs is the first byte of a rep group's attributions frame.
	histRecAttrs byte = 6

	// histMinAttrBytes, histMinLookupKeyBytes, histMinCountBytes and
	// histMinAttrDirBytes are the fewest bytes an attribution, an rglookup by
	// key, a count delta and an attributions directory entry take.
	histMinAttrBytes      = logKeyLen + 6
	histMinLookupKeyBytes = logKeyLen + 1
	histMinCountBytes     = 1 + histMinClassBytes + 1
	histMinAttrDirBytes   = 3

	// histMinBoundBytes is the fewest bytes an attributions directory
	// entry's bound of a class takes: its class and two times.
	histMinBoundBytes = histMinClassBytes + 4
)

// errHistAttrsMalformed is the error of parsing bytes that are not an
// attributions frame a segment writer writes.
var errHistAttrsMalformed = errors.New("malformed history segment attributions frame")

// histTime is an exact time as Unix seconds and nanoseconds, which orders as
// time.Time's Before and Equal do, whatever its zone.
type histTime struct {
	sec  int64
	nsec int32
}

// histTimeOf returns t as a histTime.
func histTimeOf(t time.Time) histTime {
	return histTime{sec: t.Unix(), nsec: int32(t.Nanosecond())} //nolint:gosec // below a second
}

// parseHistTime reads a time appendHistTime wrote, marking r bad for
// nanoseconds of a second or more.
func parseHistTime(r *flatReader) histTime {
	sec, nsec := r.varint(), r.uvarint()
	if nsec >= uint64(time.Second) {
		r.bad = true

		return histTime{}
	}

	return histTime{sec: sec, nsec: int32(nsec)}
}

// time returns t as a time.Time, in the local zone.
func (t histTime) time() time.Time {
	return time.Unix(t.sec, int64(t.nsec))
}

// compareHistTimes orders a and b as instants.
func compareHistTimes(a, b histTime) int {
	return cmp.Or(cmp.Compare(a.sec, b.sec), cmp.Compare(a.nsec, b.nsec))
}

// appendHistTime appends t to dst: varint seconds, uvarint nanoseconds.
func appendHistTime(dst []byte, t histTime) []byte {
	return binary.AppendUvarint(binary.AppendVarint(dst, t.sec), uint64(t.nsec)) //nolint:gosec // not negative
}

// parseHistAttrDir reads the attributions directory section; its strings
// alias r.
func parseHistAttrDir(r *flatReader) []histAttrDir {
	n := histCount(r, histMinAttrDirBytes)
	if n == 0 {
		return nil
	}

	dir := make([]histAttrDir, n)

	for i := range dir {
		dir[i] = histAttrDir{name: r.str(), off: r.uvarint()}
		dir[i].bounds = make([]histAttrBound, histCount(r, histMinBoundBytes))

		for j := range dir[i].bounds {
			dir[i].bounds[j] = histAttrBound{class: parseHistClass(r), start: parseHistTime(r), end: parseHistTime(r)}
		}
	}

	return dir
}

// parseHistClass reads a class appendHistClass wrote; its strings alias r.
func parseHistClass(r *flatReader) histClass {
	return histClass{state: JobState(r.str()), exitcode: int(r.varint()), failReason: r.str(), lost: r.u8() != 0}
}

// parseHistAttrs returns the attributions of the frame rec, their strings
// their own, or errHistAttrsMalformed if rec is not an attributions frame whose
// attributions are sorted and index its classes.
func parseHistAttrs(rec []byte) ([]histAttr, error) {
	if len(rec) == 0 || rec[0] != histRecAttrs {
		return nil, errHistAttrsMalformed
	}

	r := flatReader{b: rec, off: 1}
	classes := parseOwnedHistClasses(&r)
	attrs := make([]histAttr, histCount(&r, histMinAttrBytes))

	for i := range attrs {
		attrs[i] = histAttr{key: histKey(&r), seq: r.uvarint(), start: parseHistTime(&r), end: parseHistTime(&r)}
		attrs[i].class = indexedHistClass(&r, classes)
	}

	if r.end() != nil || !slices.IsSortedFunc(attrs, func(a, b histAttr) int { return compareHistAttrs(&a, &b) }) {
		return nil, errHistAttrsMalformed
	}

	return attrs, nil
}

// parseOwnedHistClasses reads a count of classes and the classes, their
// strings their own.
func parseOwnedHistClasses(r *flatReader) []histClass {
	classes := make([]histClass, histCount(r, histMinClassBytes))

	for i := range classes {
		classes[i] = parseHistClass(r).owned()
	}

	return classes
}

// indexedHistClass reads a class's index in classes and returns it, marking r
// bad for one classes does not hold.
func indexedHistClass(r *flatReader, classes []histClass) histClass {
	c := r.uvarint()
	if c >= uint64(len(classes)) {
		r.bad = true

		return histClass{}
	}

	return classes[c]
}

// compareHistAttrs orders attributions oldest-started first, then by end
// time, then by key, the order a limited query takes them in (see
// startedBefore, which leaves ties in key order).
func compareHistAttrs(a, b *histAttr) int {
	return cmp.Or(compareHistTimes(a.start, b.start), compareHistTimes(a.end, b.end), compareLogKeys(a.key, b.key))
}

// histAttr attributes a key's completion to a rep group: its key, its seq,
// its start and end times and its class.
type histAttr struct {
	key        logKey
	seq        uint64
	start, end histTime
	class      histClass
}

// histAttrBounds returns the bound of each class of attrs, sorted oldest-started
// first, in the order their classes first come.
func histAttrBounds(attrs []histAttr) []histAttrBound {
	var bounds []histAttrBound

	for i := range attrs {
		a := &attrs[i]
		if !slices.ContainsFunc(bounds, func(b histAttrBound) bool { return b.class == a.class }) {
			bounds = append(bounds, histAttrBound{class: a.class, start: a.start, end: a.end})
		}
	}

	return bounds
}

// encodeHistAttrs returns the attributions frame of attrs: [histRecAttrs]
// [class count][each class][attribution count][each one's key, uvarint seq,
// start and end (see appendHistTime) and uvarint class index].
func encodeHistAttrs(attrs []histAttr) []byte {
	var classes []histClass

	idx := make(map[histClass]uint64)

	for i := range attrs {
		if _, ok := idx[attrs[i].class]; !ok {
			idx[attrs[i].class] = uint64(len(classes))
			classes = append(classes, attrs[i].class)
		}
	}

	dst := binary.AppendUvarint([]byte{histRecAttrs}, uint64(len(classes)))
	for _, cl := range classes {
		dst = appendHistClass(dst, cl)
	}

	dst = binary.AppendUvarint(dst, uint64(len(attrs)))

	for i := range attrs {
		a := &attrs[i]
		dst = binary.AppendUvarint(append(dst, a.key[:]...), a.seq)
		dst = binary.AppendUvarint(appendHistTime(appendHistTime(dst, a.start), a.end), idx[a.class])
	}

	return dst
}

// appendHistClass appends cl to dst: its state, varint exit code, fail
// reason and lost byte.
func appendHistClass(dst []byte, cl histClass) []byte {
	dst = appendFlatStrings(dst, string(cl.state))
	dst = binary.AppendVarint(dst, int64(cl.exitcode))
	dst = appendFlatStrings(dst, cl.failReason)

	return append(dst, flatFlags(cl.lost))
}

// histCountDelta is how many more of repGroup's keys are of class, or fewer if
// delta is negative.
type histCountDelta struct {
	repGroup string
	class    histClass
	delta    int64
}

// appendHistCountDeltas appends a count deltas section to dst.
func appendHistCountDeltas(dst []byte, counts []histCountDelta) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(counts)))

	for _, c := range counts {
		dst = binary.AppendVarint(appendHistClass(appendFlatStrings(dst, c.repGroup), c.class), c.delta)
	}

	return dst
}

// parseHistCountDeltas reads a count deltas section; its strings alias r.
func parseHistCountDeltas(r *flatReader) []histCountDelta {
	n := histCount(r, histMinCountBytes)
	if n == 0 {
		return nil
	}

	counts := make([]histCountDelta, n)

	for i := range counts {
		counts[i] = histCountDelta{repGroup: r.str(), class: parseHistClass(r), delta: r.varint()}
	}

	return counts
}

// compareHistCountDeltas orders count deltas by rep group, then class.
func compareHistCountDeltas(a, b histCountDelta) int {
	return cmp.Or(strings.Compare(a.repGroup, b.repGroup), compareHistClasses(a.class, b.class))
}

// compareHistClasses orders classes by state, exit code, fail reason, then
// lost.
func compareHistClasses(a, b histClass) int {
	return cmp.Or(strings.Compare(string(a.state), string(b.state)), cmp.Compare(a.exitcode, b.exitcode),
		strings.Compare(a.failReason, b.failReason), compareBools(a.lost, b.lost))
}

// compareBools orders false before true.
func compareBools(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	default:
		return 1
	}
}

// histLookupKey is an rglookup in a segment, by its key: rg is the index of
// its rep group in the segment's rep group postings, which are sorted by name.
type histLookupKey struct {
	key logKey
	rg  uint32
}

// compareHistLookupKeys orders rglookups by key, then rep group.
func compareHistLookupKeys(a, b histLookupKey) int {
	return cmp.Or(compareLogKeys(a.key, b.key), cmp.Compare(a.rg, b.rg))
}

// appendHistLookupKeys appends the rglookups by key section to dst.
func appendHistLookupKeys(dst []byte, keys []histLookupKey) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(keys)))

	for _, k := range keys {
		dst = binary.AppendUvarint(append(dst, k.key[:]...), uint64(k.rg))
	}

	return dst
}

// parseHistLookupKeys reads the rglookups by key section.
func parseHistLookupKeys(r *flatReader) []histLookupKey {
	n := histCount(r, histMinLookupKeyBytes)
	if n == 0 {
		return nil
	}

	keys := make([]histLookupKey, n)

	for i := range keys {
		keys[i] = histLookupKey{key: histKey(r), rg: r.u32()}
	}

	return keys
}

// countsWellFormed reports whether f's rglookups by key, count deltas and
// attributions directory are each in strictly ascending order, and each
// rglookup names one of its rep groups.
func (f *histFooter) countsWellFormed() bool {
	nrgs := uint32(len(f.repGroups)) //nolint:gosec // at most the footer's length

	return strictlySorted(f.lookupKeys, compareHistLookupKeys) &&
		!slices.ContainsFunc(f.lookupKeys, func(l histLookupKey) bool { return l.rg >= nrgs }) &&
		strictlySorted(f.counts, compareHistCountDeltas) &&
		strictlySorted(f.attrDir, func(a, b histAttrDir) int { return strings.Compare(a.name, b.name) })
}

// histAttrBound is the earliest start and end time of a class's attributions
// in a frame, which no attribution of the class there comes before.
type histAttrBound struct {
	class      histClass
	start, end histTime
}

// histAttrDir is a footer's entry of a rep group's attributions frame: the
// rep group, the frame's offset and each of its classes' bounds.
type histAttrDir struct {
	name   string
	off    uint64
	bounds []histAttrBound
}

// cloned returns d with its strings its own, named name.
func (d histAttrDir) cloned(name string) *histAttrDir {
	c := &histAttrDir{name: name, off: d.off, bounds: make([]histAttrBound, len(d.bounds))}

	for i, b := range d.bounds {
		b.class = b.class.owned()
		c.bounds[i] = b
	}

	return c
}

// appendHistAttrDir appends the attributions directory section to dst.
func appendHistAttrDir(dst []byte, dir []histAttrDir) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(dir)))

	for _, d := range dir {
		dst = binary.AppendUvarint(appendFlatStrings(dst, d.name), d.off)
		dst = binary.AppendUvarint(dst, uint64(len(d.bounds)))

		for _, b := range d.bounds {
			dst = appendHistTime(appendHistTime(appendHistClass(dst, b.class), b.start), b.end)
		}
	}

	return dst
}

// parseCountSections reads a footer's rglookups by key, count deltas and
// attributions directory sections into f; their strings alias r.
func (f *histFooter) parseCountSections(r *flatReader) {
	f.lookupKeys = parseHistLookupKeys(r)
	f.counts = parseHistCountDeltas(r)
	f.attrDir = parseHistAttrDir(r)
	f.mergedFrom = r.u32()
}

// appendCountsAndAttrs appends d's count deltas and attributions sections to
// dst: the latter each one's rep group, key, uvarint seq, start and end,
// class and uvarint ev.
func (d *histFoldDelta) appendCountsAndAttrs(dst []byte) []byte {
	dst = binary.AppendUvarint(appendHistCountDeltas(dst, d.counts), uint64(len(d.attrs)))

	for i := range d.attrs {
		a := &d.attrs[i]
		dst = binary.AppendUvarint(append(appendFlatStrings(dst, a.repGroup), a.key[:]...), a.seq)
		dst = binary.AppendUvarint(appendHistClass(appendHistTime(appendHistTime(dst, a.start), a.end), a.class),
			a.ev)
	}

	return dst
}

// parseCountsAndAttrs reads a fold frame's count deltas and attributions
// sections into d; their strings alias r.
func (d *histFoldDelta) parseCountsAndAttrs(r *flatReader) {
	d.counts = parseHistCountDeltas(r)
	d.attrs = make([]histRGAttr, histCount(r, histMinAttrBytes+1))

	for i := range d.attrs {
		a := histRGAttr{repGroup: r.str()}
		a.key, a.seq = histKey(r), r.uvarint()
		a.start, a.end = parseHistTime(r), parseHistTime(r)
		a.class, a.ev = parseHistClass(r), r.uvarint()
		d.attrs[i] = a
	}
}
