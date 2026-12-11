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

package main

import (
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
)

const (
	longHeader  = "JOBID   USER    STAT  QUEUE      FROM_HOST   EXEC_HOST   JOB_NAME   SUBMIT_TIME"
	submitFmt   = "Jan 2 15:04"
	noValue     = "-"
	pendReason  = "Waiting for a bsubpack pack slot"
	optNoHeader = "-noheader"
)

var (
	errBjobsOption = errors.New("bsubpack bjobs: unsupported option")
	errBjobsField  = errors.New("bsubpack bjobs: unsupported -o field")
)

// bjobsArgs is what bsubpack understands of a bjobs command line: the options
// wr and the soak tooling use.
type bjobsArgs struct {
	all      bool
	running  bool
	pending  bool
	noHeader bool
	pattern  string
	queue    string
	fields   []string
	ids      []string
}

func parseBjobs(args []string) (*bjobsArgs, error) {
	b := &bjobsArgs{}

	for i := 0; i < len(args); i++ {
		switch {
		case !strings.HasPrefix(args[i], "-"):
			b.ids = append(b.ids, args[i])
		case b.flag(args[i]):
		case !b.valued(args[i], args[i+1:]):
			return nil, fmt.Errorf("%w %s", errBjobsOption, args[i])
		default:
			i++
		}
	}

	return b, b.checkFields()
}

// flag applies a valueless option, returning false if it is not one.
func (b *bjobsArgs) flag(opt string) bool {
	switch opt {
	case "-w":
	case "-a":
		b.all = true
	case "-r":
		b.running = true
	case "-p":
		b.pending = true
	case optNoHeader:
		b.noHeader = true
	default:
		return false
	}

	return true
}

// valued applies an option that takes a value, the first of rest, returning
// false if it is not one or rest is empty.
func (b *bjobsArgs) valued(opt string, rest []string) bool {
	if len(rest) == 0 {
		return false
	}

	val := rest[0]

	switch opt {
	case "-J":
		b.pattern = val
	case "-q":
		b.queue = val
	case "-u":
	case "-o":
		for f := range strings.FieldsSeq(val) {
			name, _, _ := strings.Cut(f, ":")
			b.fields = append(b.fields, strings.ToLower(name))
		}
	default:
		return false
	}

	return true
}

func (b *bjobsArgs) checkFields() error {
	for _, f := range b.fields {
		if _, ok := fieldValue(f, &element{}, &array{}); !ok {
			return fmt.Errorf("%w %s", errBjobsField, f)
		}
	}

	return nil
}

// bjobs reports fake elements as LSF's bjobs would.
func (d *daemon) bjobs(req *cmdReq) cmdResp {
	b, err := parseBjobs(req.Args)
	if err != nil {
		return lsfError(err)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	els, missing := d.selectForBjobs(b)

	var resp cmdResp
	for _, id := range missing {
		resp.Stderr += fmt.Sprintf("Job <%s> is not found\n", id)
	}

	if len(els) == 0 {
		resp.Stderr += b.nothingFound(len(b.ids) > 0)

		return resp
	}

	resp.Stdout = d.formatBjobs(b, els)

	return resp
}

// nothingFound is bjobs' message when no job matched, as LSF words it.
func (b *bjobsArgs) nothingFound(gaveIDs bool) string {
	switch {
	case gaveIDs:
		return ""
	case b.pattern != "":
		return fmt.Sprintf("Job <%s> is not found\n", b.pattern)
	case b.running:
		return "No running job found\n"
	case b.pending:
		return "No pending job found\n"
	case b.all:
		return "No job found\n"
	}

	return "No unfinished job found\n"
}

// selectForBjobs returns the elements bjobs should report, and the given ids
// that matched none.
func (d *daemon) selectForBjobs(b *bjobsArgs) ([]*element, []string) {
	sorted := d.st.sortedElements()

	if len(b.ids) > 0 {
		els, missing := matchIDs(sorted, b.ids)

		return d.filterBjobs(b, els), missing
	}

	var els []*element

	for _, e := range sorted {
		if b.all || e.live() {
			els = append(els, e)
		}
	}

	return d.filterBjobs(b, els), nil
}

// matchIDs returns the elements the given ids name, and the ids that named
// none.
func matchIDs(sorted []*element, ids []string) ([]*element, []string) {
	var (
		els     []*element
		missing []string
	)

	for _, id := range ids {
		matched := matchID(sorted, id)
		if len(matched) == 0 {
			missing = append(missing, id)
		}

		els = append(els, matched...)
	}

	return els, missing
}

// matchID returns the elements an LSF id names: id[index] one element, a
// bare id all of its elements, and 0 every element.
func matchID(sorted []*element, id string) []*element {
	var els []*element

	for _, e := range sorted {
		if id == "0" || e.key() == id || strconv.FormatInt(e.ID, 10) == id {
			els = append(els, e)
		}
	}

	return els
}

func (d *daemon) filterBjobs(b *bjobsArgs, els []*element) []*element {
	kept := els[:0]

	for _, e := range els {
		a := d.st.Arrays[e.ID]
		if a == nil || !b.keeps(e, a) {
			continue
		}

		kept = append(kept, e)
	}

	return kept
}

func (b *bjobsArgs) keeps(e *element, a *array) bool {
	if b.running && !e.onPack() || b.pending && e.State != statePend {
		return false
	}

	return (b.queue == "" || a.Queue == b.queue) && nameMatches(b.pattern, a.Name)
}

// nameMatches is true if name matches the bjobs or bkill -J pattern, or there
// is none.
func nameMatches(pattern, name string) bool {
	if pattern == "" {
		return true
	}

	ok, err := path.Match(pattern, name)

	return ok && err == nil
}

func (d *daemon) formatBjobs(b *bjobsArgs, els []*element) string {
	var sb strings.Builder

	if len(b.fields) == 0 {
		if !b.noHeader {
			sb.WriteString(longHeader + "\n")
		}

		for _, e := range els {
			sb.WriteString(longLine(e, d.st.Arrays[e.ID]) + "\n")
		}

		return sb.String()
	}

	if !b.noHeader {
		sb.WriteString(strings.ToUpper(strings.Join(b.fields, " ")) + "\n")
	}

	for _, e := range els {
		sb.WriteString(fieldsLine(b.fields, e, d.st.Arrays[e.ID]) + "\n")
	}

	return sb.String()
}

// longLine is the element's bjobs -w line. Its JOBID is id[index] for an array
// element, as farm22's bjobs -w gives.
func longLine(e *element, a *array) string {
	return fmt.Sprintf("%-7s %-7s %-5s %-10s %-11s %-11s %s %s", e.key(), a.User, displayState(e),
		a.Queue, a.FromHost, orNone(e.Host), jobName(e, a), a.Submit.Format(submitFmt))
}

func fieldsLine(fields []string, e *element, a *array) string {
	vals := make([]string, 0, len(fields))

	for _, f := range fields {
		v, _ := fieldValue(f, e, a)
		vals = append(vals, v)
	}

	return strings.Join(vals, " ")
}

// fieldValue returns a bjobs -o field's value for the element, and false for a
// field bsubpack does not know.
func fieldValue(field string, e *element, a *array) (string, bool) {
	vals := map[string]func() string{
		"jobid":       func() string { return strconv.FormatInt(e.ID, 10) },
		"jobindex":    func() string { return strconv.Itoa(e.Index) },
		"stat":        func() string { return displayState(e) },
		"job_name":    func() string { return jobName(e, a) },
		"user":        func() string { return a.User },
		"queue":       func() string { return a.Queue },
		"from_host":   func() string { return a.FromHost },
		"exec_host":   func() string { return orNone(e.Host) },
		"submit_time": func() string { return a.Submit.Format(submitFmt) },
		"pend_reason": func() string { return pendingReason(e) },
	}

	fn, ok := vals[field]
	if !ok {
		return "", false
	}

	return fn(), true
}

// displayState is the element's state as bjobs shows it: an element handed to
// a pack is RUN, as a dispatched LSF job is.
func displayState(e *element) string {
	if e.State == stateAssigned {
		return stateRun
	}

	return e.State
}

func jobName(e *element, a *array) string {
	if e.Array {
		return a.Name + "[" + strconv.Itoa(e.Index) + "]"
	}

	return a.Name
}

func orNone(s string) string {
	if s == "" {
		return noValue
	}

	return s
}

func pendingReason(e *element) string {
	if e.State == statePend {
		return pendReason
	}

	return noValue
}
