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
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
)

// This file reports a database conversion's progress, in the log and in the
// ".upgrade" sidecar that `wr manager start` and `wr manager status` read.

const (
	dbUpgradeProgressEntries  = 10000
	dbUpgradeProgressInterval = 2 * time.Second

	// dbUpgradeLogIntervalDefault is how often a database upgrade's progress is
	// logged where a default `wr manager start` can show it (see
	// dbUpgradeReporter). It is far coarser than dbUpgradeProgressInterval, which
	// paces the status sidecar: a rebuild of millions of entries must add tens of
	// manager log lines, not thousands, while still showing an operator that a
	// minutes-long phase is moving. A phase shorter than one interval logs no
	// progress at all, its start and completion lines being enough.
	dbUpgradeLogIntervalDefault = 30 * time.Second
)

// dbUpgradeLogInterval is the live interval. It is a var only so tests can
// shorten it; nothing user-facing changes it.
//
//nolint:gochecknoglobals // internal tuning knob; a var only so tests can vary it
var dbUpgradeLogInterval = dbUpgradeLogIntervalDefault

// setPhaseTotal records total, how many entries the current phase processes,
// once it is known, which its status then reports as its Total, with detail.
// Processed starts again from 0: what the phase reported before, counting the
// entries, is not progress through them.
func (r *dbUpgradeReporter) setPhaseTotal(detail string, total int) {
	if r == nil || !r.phaseActive {
		return
	}

	r.phaseTotal = total
	r.phaseDetail = detail
	r.phaseProcessed = 0

	r.writeStatus(r.phaseState, detail, r.phaseProcessed)
}

// dbUpgradeReporter reports a one-off database upgrade (the conversion of a
// bbolt file an older wr wrote, the first time a manager opens it) to both the
// status sidecar `wr manager start` polls and the manager log.
//
// Its milestones - the upgrade starting, each phase starting and completing, and
// the upgrade finishing - are logged at warn, not info, because the log handler
// the manager hands the server is warn-filtered unless --debug is given
// (cmd.setupManagerLogging), and the upgrade runs before the manager serves
// anything: with nothing in the log, a rebuild that takes minutes on a large
// database is indistinguishable from a hang (.docs/bugfixes/260825-3.md item 2).
// That is the same reason prior-state recovery's milestones are warns - see
// recoverPriorJobsAndNote.
//
// Per-entry progress stays at info, ie. --debug only, because a real rebuild
// processes millions of entries and this log has to stay readable (53c323f).
// Alongside it, at most one "still running" line per dbUpgradeLogInterval is
// logged at warn, so that a phase long enough to worry an operator visibly moves
// while the default log stays proportional to the phase's duration rather than
// to how many entries it processed.
type dbUpgradeReporter struct {
	dbFile string
	info   func(string, ...any)
	warn   func(string, ...any)
	// now supplies the time the "still running" rate limit measures, and nothing
	// else (the sidecar's own pacing keeps its own clock). It is time.Now in
	// production, and a test seam only so the rate limit can be pinned exactly,
	// without depending on how long a loaded host takes to run a rebuild.
	now            func() time.Time
	startedAt      time.Time
	lastWrite      time.Time
	lastLog        time.Time
	started        bool
	phaseActive    bool
	phaseStartedAt time.Time
	phaseState     string
	phaseDetail    string
	phaseProcessed int
	phaseTotal     int
}

func newDBUpgradeReporter(ctx context.Context, dbFile string) *dbUpgradeReporter {
	warn := func(msg string, args ...any) {
		clog.Warn(ctx, msg, args...)
	}
	info := func(msg string, args ...any) {
		clog.Info(ctx, msg, args...)
	}

	if err := internal.RemoveDBUpgradeStatus(dbFile); err != nil {
		warn("failed to remove stale database upgrade status", "path", internal.DBUpgradeStatusPath(dbFile), "err", err)
	}

	return &dbUpgradeReporter{
		dbFile:    dbFile,
		info:      info,
		warn:      warn,
		now:       time.Now,
		startedAt: time.Now(),
	}
}

func (r *dbUpgradeReporter) active() bool {
	return r != nil && r.started
}

func (r *dbUpgradeReporter) startPhase(state, detail string) {
	if r == nil {
		return
	}

	if !r.started {
		r.started = true
		r.warn("database upgrade started", "db", r.dbFile)
	}

	r.phaseActive = true
	r.phaseStartedAt = time.Now()
	r.phaseState = state
	r.phaseDetail = detail
	r.phaseProcessed = 0
	r.phaseTotal = 0
	// the phase's own start line is the first thing an operator sees of it, so
	// the rate limit's interval runs from here: a phase shorter than one interval
	// says nothing more.
	r.lastLog = r.now()

	r.writeStatus(state, detail, 0)
	r.warn("database upgrade step started", "state", state, "detail", detail, "processed", 0)
}

func (r *dbUpgradeReporter) writeProgress(state, detail string, processed int) {
	if r == nil {
		return
	}

	r.phaseDetail = detail
	r.phaseProcessed = processed

	r.writeStatus(state, detail, processed)
	r.logProgress(state, detail, processed)
}

// logProgress logs every progress point at info, which only --debug records, and
// additionally reports at warn, at most once per dbUpgradeLogInterval, that the
// phase is still running and how far it has got. The warn line is what a default
// `wr manager start` shows, and it carries its own message so that a default-level
// log makes plain it is a sample taken every dbUpgradeLogInterval and not one
// line per progress point (the same reason recovery's heartbeat has its own
// message - see startRecoveryHeartbeat).
func (r *dbUpgradeReporter) logProgress(state, detail string, processed int) {
	r.info("database upgrade progress", "state", state, "detail", detail, "processed", processed)

	now := r.now()
	if now.Sub(r.lastLog) < dbUpgradeLogInterval {
		return
	}

	r.lastLog = now

	r.warn("database upgrade step still running", "state", state, "detail", detail, "processed", processed,
		"took", time.Since(r.phaseStartedAt))
}

func (r *dbUpgradeReporter) progressDue(processed int) bool {
	return r != nil && r.started &&
		(processed%dbUpgradeProgressEntries == 0 || time.Since(r.lastWrite) >= dbUpgradeProgressInterval)
}

func (r *dbUpgradeReporter) completePhase(state, detail string, processed int) {
	if r == nil || !r.phaseActive {
		return
	}

	if state == "" {
		state = r.phaseState
	}

	if detail == "" {
		detail = r.phaseDetail
	}

	r.phaseActive = false
	r.phaseState = state
	r.phaseDetail = detail
	r.phaseProcessed = processed

	r.writeStatus(state, detail, processed)
	r.warn("database upgrade step complete", "state", state, "detail", detail,
		"processed", processed, "took", time.Since(r.phaseStartedAt))
}

func (r *dbUpgradeReporter) writeStatus(state, detail string, processed int) {
	status := internal.DBUpgradeStatus{
		State:     state,
		Detail:    detail,
		Processed: processed,
		Total:     r.phaseTotal,
		StartedAt: r.startedAt,
	}

	if err := internal.WriteDBUpgradeStatus(r.dbFile, status); err != nil {
		r.warn("failed to write database upgrade status", "path", internal.DBUpgradeStatusPath(r.dbFile), "err", err)
	}

	r.lastWrite = time.Now()
}

func (r *dbUpgradeReporter) finish(upgradeErr error) {
	if !r.active() {
		return
	}

	if upgradeErr != nil {
		r.warn("database upgrade failed", "db", r.dbFile, "state", r.phaseState, "err", upgradeErr,
			"took", time.Since(r.startedAt))
	} else {
		r.completePhase(r.phaseState, r.phaseDetail, r.phaseProcessed)
		r.warn("database upgrade complete", "db", r.dbFile, "took", time.Since(r.startedAt))
	}

	if err := internal.RemoveDBUpgradeStatus(r.dbFile); err != nil {
		r.warn("failed to remove database upgrade status", "path", internal.DBUpgradeStatusPath(r.dbFile), "err", err)
	}
}
