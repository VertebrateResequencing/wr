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

package cmd

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue"
	. "github.com/smartystreets/goconvey/convey"
	bolt "go.etcd.io/bbolt"
)

const (
	testDBUpgradeState  = "rebuild job lookup index"
	testDBUpgradeDetail = "rebuilding database job lookup index"

	// managerStatusTestTotal and managerStatusTestProcessed are production's own
	// figures from the 2026-08-25 restarts, so the E5 message tests read like the
	// line an operator would see.
	managerStatusTestTotal     = 150472
	managerStatusTestProcessed = 9000
)

// managerStartHelperEnv, when set, makes TestManagerStartHelperProcess run
// RootCmd with the arguments after "--".
const managerStartHelperEnv = "WR_STARTTEST_HELPER"

// managerStartHelperName is the helper test, as it appears in the argv of every
// process the start tests run.
const managerStartHelperName = "TestManagerStartHelperProcess"

// managerStartTestDBs are the bbolt databases a manager must refuse to start
// on, as its conversion to the log store refuses them (spec E1): one whose
// schema stamp is malformed, and one stamped newer than this wr supports. want
// is what the refusal says. An unversioned database holding a jobslive bucket,
// which the bbolt store refuses until compacted, is not among them: the
// conversion accepts schema 0, dropping the std of complete jobs itself.
var managerStartTestDBs = []struct {
	name  string
	stamp []byte
	want  string
}{
	{name: "a database with a malformed schema stamp", stamp: []byte{0, 0, 0, 3},
		want: "malformed database schema version"},
	{name: "a database stamped 3", stamp: binary.BigEndian.AppendUint64(nil, 3), want: "schema version 3"},
}

// TestManagerDBUpgradeStatusLogMessage covers every state the startup sidecar
// can hold, because the manager now writes that sidecar on every start and not
// only after a database upgrade (spec E4). A state that is not recognised must
// take the plain starting wording, so a phase added later and left unclassified
// degrades to something honest rather than telling an operator their database is
// being upgraded for the whole of a twenty-minute startup.
func TestManagerDBUpgradeStatusLogMessage(t *testing.T) {
	for _, phase := range []struct {
		state    string
		detail   string
		expected string
	}{
		{
			state:    internal.DBUpgradeDepGroupIndexState,
			detail:   "rebuilding database dependency-group index",
			expected: "wr manager is upgrading its database: rebuilding database dependency-group index",
		},
		{
			state:    testDBUpgradeState,
			detail:   testDBUpgradeDetail,
			expected: "wr manager is upgrading its database: rebuilding database job lookup index",
		},
		{
			state:    internal.DBUpgradeCommitState,
			detail:   "committing database upgrade",
			expected: "wr manager is upgrading its database: committing database upgrade",
		},
		{
			state:    internal.DBUpgradePostStartupState,
			detail:   internal.DBUpgradePostStartupDetail,
			expected: "wr manager is starting after database upgrade: starting manager after database upgrade",
		},
		{
			state:    internal.DBStartupPrepareState,
			detail:   "preparing sockets, certificates and the scheduler",
			expected: "wr manager is starting: preparing sockets, certificates and the scheduler",
		},
		{
			state:    internal.DBStartupDecodeState,
			detail:   "reading prior incomplete jobs from the database",
			expected: "wr manager is starting: reading prior incomplete jobs from the database",
		},
		{
			state:    internal.DBStartupDepGroupState,
			detail:   "building dependency-group state from the prior jobs",
			expected: "wr manager is starting: building dependency-group state from the prior jobs",
		},
		{
			state:    internal.DBStartupRecoveryState,
			detail:   "recovering prior state, 21m0s elapsed",
			expected: "wr manager is starting: recovering prior state, 21m0s elapsed",
		},
		{
			state:    "a phase a later wr adds",
			detail:   "doing something this wr has never heard of",
			expected: "wr manager is starting: doing something this wr has never heard of",
		},
	} {
		Convey("manager startup logging describes the "+phase.state+" phase honestly", t, func() {
			So(managerDBUpgradeStatusLogMessage(internal.DBUpgradeStatus{
				State:  phase.state,
				Detail: phase.detail,
			}), ShouldEqual, phase.expected)
		})
	}
}

func TestGetBadLogLinesScansRotatedManagerLogs(t *testing.T) {
	Convey("getBadLogLines finds bad lines since the latest manager start across rotated logs", t, func() {
		oldConfig := config

		t.Cleanup(func() {
			config = oldConfig
		})

		dir := t.TempDir()
		logPath := filepath.Join(dir, "manager.log")
		config = &internal.Config{ManagerLogFile: logPath}

		err := os.WriteFile(filepath.Join(dir, "manager-2026-01-01T00-00-00.000.log"), []byte(
			"lvl=eror msg=\"old error\"\n",
		), 0o600)
		So(err, ShouldBeNil)

		compressedLog, err := os.Create(filepath.Join(dir, "manager-2026-01-01T00-01-00.000.log.gz"))
		So(err, ShouldBeNil)

		gzipWriter := gzip.NewWriter(compressedLog)
		_, err = gzipWriter.Write([]byte(
			"lvl=info msg=\"wr manager 1.0.0 started on host:1234\"\n" +
				"lvl=eror msg=\"rotated error\"\n",
		))
		So(err, ShouldBeNil)
		So(gzipWriter.Close(), ShouldBeNil)
		So(compressedLog.Close(), ShouldBeNil)

		err = os.WriteFile(filepath.Join(dir, "manager-2026-01-01T00-02-00.000.log"), []byte(
			"lvl=eror msg=\"newer rotated error\"\n",
		), 0o600)
		So(err, ShouldBeNil)

		err = os.WriteFile(logPath, []byte(
			"lvl=info msg=\"ordinary info\"\n"+
				"lvl=crit msg=\"active critical\"\n",
		), 0o600)
		So(err, ShouldBeNil)

		So(getBadLogLines(), ShouldResemble, []string{
			"lvl=eror msg=\"rotated error\"",
			"lvl=eror msg=\"newer rotated error\"",
			"lvl=crit msg=\"active critical\"",
		})
	})
}

func TestGetBadLogLinesHandlesLongLogLines(t *testing.T) {
	Convey("getBadLogLines keeps scanning after a long non-matching log line", t, func() {
		oldConfig := config

		t.Cleanup(func() {
			config = oldConfig
		})

		dir := t.TempDir()
		logPath := filepath.Join(dir, "manager.log")
		config = &internal.Config{ManagerLogFile: logPath}

		err := os.WriteFile(logPath, []byte(
			"lvl=info msg=\""+strings.Repeat("x", 70*1024)+"\"\n"+
				"lvl=eror msg=\"later error\"\n"+
				"lvl=crit msg=\"later critical\"\n",
		), 0o600)
		So(err, ShouldBeNil)

		So(getBadLogLines(), ShouldResemble, []string{
			"lvl=eror msg=\"later error\"",
			"lvl=crit msg=\"later critical\"",
		})
	})
}

// TestManagerCompactRefusesWhileRunning covers D2 acceptance test 2: the
// `wr manager compact` subcommand must refuse (exit non-zero) and leave the
// database untouched while a manager is running. It mirrors
// TestManagerRecomputeCountsRefusesWhileRunning: it drives the real Run func
// against a real in-process manager reachable via connect(), swapping the
// managerCompactExit seam so the non-zero exit is observable without terminating
// the test process, and asserts the compaction call (the only thing that would
// modify the db) is never invoked, so the db is provably untouched.
func TestManagerCompactRefusesWhileRunning(t *testing.T) {
	ctx := context.Background()

	Convey("compact refuses while a manager runs and leaves the db untouched", t, func() {
		oldConfig := config
		oldCAFile := caFile
		oldExit := managerCompactExit
		oldCompact := compactDBFile

		t.Cleanup(func() {
			config = oldConfig
			caFile = oldCAFile
			managerCompactExit = oldExit
			compactDBFile = oldCompact
		})

		testConfig, _, _, _, server, _ := startStatusTestServer(ctx, t)
		defer server.Stop(ctx, true)

		config = testConfig
		caFile = testConfig.ManagerCAFile

		exitCode := -1
		managerCompactExit = func(code int) { exitCode = code }

		compactCalled := false
		compactDBFile = func(string) (jobqueue.CompactStats, error) {
			compactCalled = true

			return jobqueue.CompactStats{}, nil
		}

		managerCompactCmd.Run(managerCompactCmd, nil)

		Convey("D2.2: it exits non-zero and never touches (compacts) the database", func() {
			So(exitCode, ShouldEqual, 1)
			So(compactCalled, ShouldBeFalse)
		})
	})
}

func TestManagerCompactReportsStrippedOutput(t *testing.T) {
	Convey("With no manager running, compact reports what it did", t, func() {
		oldConfig := config
		oldCAFile := caFile
		oldExit := managerCompactExit
		oldCompact := compactDBFile

		t.Cleanup(func() {
			config = oldConfig
			caFile = oldCAFile
			managerCompactExit = oldExit
			compactDBFile = oldCompact

			clog.ToDefault()
		})

		dir := t.TempDir()
		config = &internal.Config{
			ManagerDBFile:    filepath.Join(dir, "db"),
			ManagerTokenFile: filepath.Join(dir, "client.token"),
		}
		caFile = filepath.Join(dir, "ca.pem")

		exitCode := -1
		managerCompactExit = func(code int) { exitCode = code }

		stats := jobqueue.CompactStats{BeforeSize: 2500000, AfterSize: 1200000}
		compactDBFile = func(string) (jobqueue.CompactStats, error) { return stats, nil }

		Convey("including how many jobs it removed stored output from", func() {
			stats.OutputStripped = true
			stats.JobsStripped = 42

			logged := clog.ToBufferAtLevel("info")

			managerCompactCmd.Run(managerCompactCmd, nil)

			So(exitCode, ShouldEqual, -1)
			So(logged.String(), ShouldContainSubstring, "compacted "+config.ManagerDBFile+
				": 2.5 MB -> 1.2 MB; removed output stored by older wr versions from 42 completed jobs")
		})

		Convey("warning about the completed jobs it could not read", func() {
			stats.OutputStripped = true
			stats.JobsUnreadable = 3
			stats.UnreadableKeys = []string{"k1", "k2"}

			logged := clog.ToBufferAtLevel("info")

			managerCompactCmd.Run(managerCompactCmd, nil)

			So(exitCode, ShouldEqual, -1)
			So(logged.String(), ShouldContainSubstring, "compacted "+config.ManagerDBFile+": 2.5 MB -> 1.2 MB")
			So(logged.String(), ShouldContainSubstring, "could not read 3 completed jobs while removing their "+
				"stored output, so copied them unchanged: k1, k2 (and 1 more)")
			So(logged.String(), ShouldNotContainSubstring, "removed output")
		})

		Convey("with only the sizes when it removed no stored output", func() {
			stats.OutputStripped = true

			logged := clog.ToBufferAtLevel("info")

			managerCompactCmd.Run(managerCompactCmd, nil)

			So(exitCode, ShouldEqual, -1)
			So(logged.String(), ShouldContainSubstring, "compacted "+config.ManagerDBFile+": 2.5 MB -> 1.2 MB")
			So(logged.String(), ShouldNotContainSubstring, "removed output")
			So(logged.String(), ShouldNotContainSubstring, "could not read")
		})
	})
}

func TestManagerCompactHelpSaysAnOldDatabaseIsConverted(t *testing.T) {
	Convey("compact's help ends by saying an old database is converted first, without its output", t, func() {
		lastParagraph := `A database made by an older wr, a single BoltDB file, is first converted to
a directory, as starting the manager would, keeping the BoltDB file beside
it as <db>.bolt-pre-<version> for rollback (needing free disk about its
size). Completed commands' output, which wr versions 0.37.0 to 0.37.2 kept
in the database, is not converted. compact refuses (exiting non-zero,
leaving the database untouched) a BoltDB file with a newer schema version
than this wr supports, or with a malformed schema stamp.`

		So(managerCompactCmd.Long, ShouldEndWith, "\n\n"+lastParagraph)
	})
}

// TestManagerStartHelperProcess is not a test: it is the body of the `wr`
// process the start tests run, and of the daemon that process forks, since
// daemonArgs clones os.Args. It does nothing unless managerStartHelperEnv is
// set.
func TestManagerStartHelperProcess(t *testing.T) {
	if os.Getenv(managerStartHelperEnv) == "" {
		return
	}

	sep := slices.Index(os.Args, "--")
	if sep < 0 {
		os.Exit(2)
	}

	RootCmd.SetArgs(os.Args[sep+1:])

	if err := RootCmd.Execute(); err != nil {
		os.Exit(2)
	}

	os.Exit(0)
}

// managerStartTestEnv is an isolated production config for a `wr manager start`
// subprocess: its own HOME, working directory, manager directory and free
// ports, so neither the user's config nor their manager is involved.
type managerStartTestEnv struct {
	dir, port, managerDir, dbFile, logFile, pidFile string
	env                                             []string
}

// newManagerStartTestEnv makes a managerStartTestEnv whose database is
// writeManagerStartTestDB(stamp), and arranges for any manager daemon it
// leaves running to be killed when the test ends.
func newManagerStartTestEnv(t *testing.T, stamp []byte) *managerStartTestEnv {
	t.Helper()

	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	So(os.Mkdir(home, 0o700), ShouldBeNil)

	port, webPort := freeStatusTestPorts(t)
	managerDir := filepath.Join(dir, "wr_"+internal.Production)

	e := &managerStartTestEnv{
		dir: dir, port: port, managerDir: managerDir,
		dbFile:  filepath.Join(managerDir, "db"),
		logFile: filepath.Join(managerDir, "log"),
		pidFile: filepath.Join(managerDir, "pid"),
	}

	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "WR_") && !strings.HasPrefix(kv, "HOME=") {
			e.env = append(e.env, kv)
		}
	}

	e.env = append(e.env, "HOME="+home, managerStartHelperEnv+"=1", "WR_MANAGERDIR="+filepath.Join(dir, "wr"),
		"WR_MANAGERPORT="+port, "WR_MANAGERWEB="+webPort)

	writeManagerStartTestDB(e.dbFile, stamp)

	t.Cleanup(e.killDaemon)

	return e
}

// run runs `wr` with args in the helper process, from e.dir, and returns its
// exit code and its stdout and stderr. A process still running after a minute
// is killed.
func (e *managerStartTestEnv) run(args ...string) (int, string, string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], //nolint:gosec // re-executes this test binary
		append([]string{"-test.run=^" + managerStartHelperName + "$", "--"}, args...)...)
	cmd.Dir = e.dir
	cmd.Env = e.env

	var stdout, stderr strings.Builder

	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()

	So(ctx.Err(), ShouldBeNil)

	if err != nil {
		var exitErr *exec.ExitError
		So(errors.As(err, &exitErr), ShouldBeTrue)

		return exitErr.ExitCode(), stdout.String(), stderr.String()
	}

	return 0, stdout.String(), stderr.String()
}

// killDaemon kills the manager daemon in e's pid file, if it is still running
// and its argv shows it is this test's helper.
func (e *managerStartTestEnv) killDaemon() {
	content, err := os.ReadFile(e.pidFile)
	if err != nil {
		return
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(content)))
	if err != nil || !internal.ValidPid(pid) {
		return
	}

	if !slices.Contains(processArgs(pid), "-test.run=^"+managerStartHelperName+"$") {
		return
	}

	_ = syscall.Kill(pid, syscall.SIGKILL) //nolint:errcheck
}

// badLogLines returns the error and critical lines in e's manager log since
// the manager last started.
func (e *managerStartTestEnv) badLogLines() []string {
	return getBadLogLinesFromFile(e.logFile, false, nil)
}

func TestManagerStartRefusesUnsupportedDB(t *testing.T) {
	for _, db := range managerStartTestDBs {
		Convey("wr manager start --foreground on "+db.name+" shows the refusal", t, func() {
			e := newManagerStartTestEnv(t, db.stamp)

			code, _, stderr := e.run(managerWord, startWord, "--foreground", deploymentFlag, internal.Production)

			So(code, ShouldNotEqual, 0)
			So(stderr, ShouldContainSubstring, db.want)
			So(anyContains(e.badLogLines(), db.want), ShouldBeTrue)
		})
	}
}

func TestManagerStartDaemonShowsRefusal(t *testing.T) {
	for _, db := range managerStartTestDBs {
		Convey("wr manager start daemonised on "+db.name+" shows the refusal", t, func() {
			e := newManagerStartTestEnv(t, db.stamp)

			code, stdout, stderr := e.run(managerWord, startWord, deploymentFlag, internal.Production)
			output := stdout + stderr

			So(code, ShouldNotEqual, 0)

			badLines := e.badLogLines()
			So(badLines, ShouldNotBeEmpty)

			for _, line := range badLines {
				So(output, ShouldContainSubstring, line)
			}

			So(output, ShouldContainSubstring,
				"wr manager failed to start on port "+e.port+": manager process exited before becoming ready")
			So(output, ShouldContainSubstring, db.want)
		})
	}
}

func TestWaitForManagerStartupDuringDBUpgrade(t *testing.T) {
	Convey("manager startup waits past the initial timeout while a DB upgrade is active", t, func() {
		oldConfig := config
		oldPoll := managerStartupPollInterval
		oldConnect := managerStartupConnectAttempt
		oldFresh := managerDBUpgradeStatusFresh

		t.Cleanup(func() {
			config = oldConfig
			managerStartupPollInterval = oldPoll
			managerStartupConnectAttempt = oldConnect
			managerDBUpgradeStatusFresh = oldFresh
		})

		managerStartupPollInterval = 5 * time.Millisecond
		managerStartupConnectAttempt = time.Millisecond
		managerDBUpgradeStatusFresh = 200 * time.Millisecond

		dir := t.TempDir()
		config = &internal.Config{
			ManagerDBFile:    filepath.Join(dir, "db"),
			ManagerTokenFile: filepath.Join(dir, "client.token"),
		}

		preStart := time.Now().Add(-time.Second)

		So(os.WriteFile(config.ManagerTokenFile, []byte("token"), 0o600), ShouldBeNil)

		started := time.Now()
		statusUntil := started.Add(90 * time.Millisecond)
		statusDone := make(chan struct{})
		statusErr := make(chan error, 1)

		So(internal.WriteDBUpgradeStatus(config.ManagerDBFile, internal.DBUpgradeStatus{
			State:     testDBUpgradeState,
			Detail:    testDBUpgradeDetail,
			StartedAt: preStart,
		}), ShouldBeNil)

		go func() {
			defer close(statusDone)

			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()

			for range ticker.C {
				if time.Now().After(statusUntil) {
					return
				}

				err := internal.WriteDBUpgradeStatus(config.ManagerDBFile, internal.DBUpgradeStatus{
					State:     testDBUpgradeState,
					Detail:    testDBUpgradeDetail,
					StartedAt: preStart,
				})
				if err != nil {
					statusErr <- err

					return
				}
			}
		}()

		// The connector reports "not ready" for a fixed number of polls rather
		// than until a wall-clock instant, so how long the setup above took
		// cannot shorten the wait. Each poll costs at least
		// managerStartupPollInterval, so the wait lasts at least
		// startupNilPolls*managerStartupPollInterval.
		const startupNilPolls = 18

		var reports []string

		attempts := 0

		jq := waitForManagerStartupWith(preStart, 20*time.Millisecond, func(time.Duration) *jobqueue.Client {
			attempts++

			if attempts > startupNilPolls {
				return &jobqueue.Client{}
			}

			return nil
		}, func(status internal.DBUpgradeStatus) {
			reports = append(reports, managerDBUpgradeStatusText(status))
		})

		<-statusDone

		select {
		case err := <-statusErr:
			So(err, ShouldBeNil)
		default:
		}

		So(jq, ShouldNotBeNil)
		So(time.Since(started), ShouldBeGreaterThanOrEqualTo, startupNilPolls*managerStartupPollInterval)
		So(reports, ShouldContain, "rebuilding database job lookup index")
	})

	Convey("manager startup still times out normally without a fresh DB upgrade", t, func() {
		oldConfig := config
		oldPoll := managerStartupPollInterval
		oldConnect := managerStartupConnectAttempt
		oldFresh := managerDBUpgradeStatusFresh

		t.Cleanup(func() {
			config = oldConfig
			managerStartupPollInterval = oldPoll
			managerStartupConnectAttempt = oldConnect
			managerDBUpgradeStatusFresh = oldFresh
		})

		managerStartupPollInterval = 5 * time.Millisecond
		managerStartupConnectAttempt = time.Millisecond
		managerDBUpgradeStatusFresh = 40 * time.Millisecond

		dir := t.TempDir()
		config = &internal.Config{
			ManagerDBFile:    filepath.Join(dir, "db"),
			ManagerTokenFile: filepath.Join(dir, "client.token"),
		}

		preStart := time.Now().Add(-time.Second)

		So(os.WriteFile(config.ManagerTokenFile, []byte("token"), 0o600), ShouldBeNil)

		stale := preStart.Add(-time.Second)
		writeDBUpgradeStatusForTest(t, config.ManagerDBFile, internal.DBUpgradeStatus{
			State:     testDBUpgradeState,
			Detail:    "stale upgrade",
			PID:       os.Getpid(),
			StartedAt: stale,
			UpdatedAt: stale,
		}, stale)

		started := time.Now()
		jq := waitForManagerStartupWith(preStart, 20*time.Millisecond, func(time.Duration) *jobqueue.Client {
			return nil
		}, func(internal.DBUpgradeStatus) {
			So("stale upgrade should not be reported", ShouldBeBlank)
		})

		So(jq, ShouldBeNil)
		So(time.Since(started), ShouldBeLessThan, 150*time.Millisecond)
	})

	Convey("manager startup connects when a new token has coarse filesystem mtime", t, func() {
		oldConfig := config
		oldPoll := managerStartupPollInterval
		oldConnect := managerStartupConnectAttempt
		oldFresh := managerDBUpgradeStatusFresh

		t.Cleanup(func() {
			config = oldConfig
			managerStartupPollInterval = oldPoll
			managerStartupConnectAttempt = oldConnect
			managerDBUpgradeStatusFresh = oldFresh
		})

		managerStartupPollInterval = 5 * time.Millisecond
		managerStartupConnectAttempt = time.Millisecond
		managerDBUpgradeStatusFresh = 40 * time.Millisecond

		managerDir := filepath.Join(t.TempDir(), "manager")
		config = &internal.Config{
			ManagerDBFile:    filepath.Join(managerDir, "db"),
			ManagerTokenFile: filepath.Join(managerDir, "client.token"),
		}

		_, err := os.Stat(managerDir)
		So(os.IsNotExist(err), ShouldBeTrue)

		preStart := time.Now()

		So(os.MkdirAll(managerDir, 0o700), ShouldBeNil)
		So(os.WriteFile(config.ManagerTokenFile, []byte("token"), 0o600), ShouldBeNil)
		So(os.Chtimes(config.ManagerTokenFile, preStart.Truncate(time.Second), preStart.Truncate(time.Second)),
			ShouldBeNil)

		// The token's coarse mtime, older than the wait's own start, is the
		// whole fixture; nothing here needs a delay before the manager is
		// ready. Starting the timeout at the wait keeps slow setup from
		// consuming it, and the first attempt connecting proves the coarse
		// mtime did not hold the connect back.
		attempts := 0

		jq := waitForManagerStartupWith(time.Now(), 80*time.Millisecond, func(time.Duration) *jobqueue.Client {
			attempts++

			return &jobqueue.Client{}
		}, func(internal.DBUpgradeStatus) {
			So("new-token startup should not report an upgrade", ShouldBeBlank)
		})

		So(jq, ShouldNotBeNil)
		So(attempts, ShouldEqual, 1)
	})

	Convey("manager startup waits when a new token is empty", t, func() {
		oldConfig := config
		oldPoll := managerStartupPollInterval
		oldConnect := managerStartupConnectAttempt
		oldFresh := managerDBUpgradeStatusFresh

		t.Cleanup(func() {
			config = oldConfig
			managerStartupPollInterval = oldPoll
			managerStartupConnectAttempt = oldConnect
			managerDBUpgradeStatusFresh = oldFresh
		})

		managerStartupPollInterval = 5 * time.Millisecond
		managerStartupConnectAttempt = time.Millisecond
		managerDBUpgradeStatusFresh = 40 * time.Millisecond

		dir := t.TempDir()
		config = &internal.Config{
			ManagerDBFile:    filepath.Join(dir, "db"),
			ManagerTokenFile: filepath.Join(dir, "client.token"),
		}

		preStart := time.Now()

		So(os.WriteFile(config.ManagerTokenFile, nil, 0o600), ShouldBeNil)

		tokenTime := preStart.Add(time.Second)
		So(os.Chtimes(config.ManagerTokenFile, tokenTime, tokenTime), ShouldBeNil)

		attempts := 0
		started := time.Now()

		jq := waitForManagerStartupWith(preStart, 20*time.Millisecond, func(time.Duration) *jobqueue.Client {
			attempts++

			return &jobqueue.Client{}
		}, func(internal.DBUpgradeStatus) {
			So("empty-token startup should not report an upgrade", ShouldBeBlank)
		})

		So(jq, ShouldBeNil)
		So(attempts, ShouldEqual, 0)
		So(time.Since(started), ShouldBeLessThan, 150*time.Millisecond)
	})

	Convey("manager startup keeps a longer timeout while a DB upgrade status is fresh", t, func() {
		oldConfig := config
		oldPoll := managerStartupPollInterval
		oldConnect := managerStartupConnectAttempt
		oldFresh := managerDBUpgradeStatusFresh

		t.Cleanup(func() {
			config = oldConfig
			managerStartupPollInterval = oldPoll
			managerStartupConnectAttempt = oldConnect
			managerDBUpgradeStatusFresh = oldFresh
		})

		managerStartupPollInterval = 5 * time.Millisecond
		managerStartupConnectAttempt = time.Millisecond
		managerDBUpgradeStatusFresh = 25 * time.Millisecond

		dir := t.TempDir()
		config = &internal.Config{
			ManagerDBFile:    filepath.Join(dir, "db"),
			ManagerTokenFile: filepath.Join(dir, "client.token"),
		}

		startupTimeout := 300 * time.Millisecond
		preStart := time.Now().Add(-10 * time.Millisecond)

		So(os.WriteFile(config.ManagerTokenFile, []byte("token"), 0o600), ShouldBeNil)

		statusTime := time.Now()
		writeDBUpgradeStatusForTest(t, config.ManagerDBFile, internal.DBUpgradeStatus{
			State:     testDBUpgradeState,
			Detail:    "single fresh upgrade status",
			PID:       os.Getpid(),
			StartedAt: preStart,
			UpdatedAt: statusTime,
		}, statusTime)

		// A fixed number of "not ready" polls bounds the wait by construction,
		// so the fixture needs no wall-clock check that the manager becomes
		// ready before the startup timeout would expire.
		const startupNilPolls = 20

		So(startupNilPolls*managerStartupPollInterval, ShouldBeLessThan, startupTimeout)

		started := time.Now()
		attempts := 0

		var reports []string

		jq := waitForManagerStartupWith(preStart, startupTimeout, func(time.Duration) *jobqueue.Client {
			attempts++

			if attempts > startupNilPolls {
				return &jobqueue.Client{}
			}

			return nil
		}, func(status internal.DBUpgradeStatus) {
			reports = append(reports, managerDBUpgradeStatusText(status))
		})

		So(jq, ShouldNotBeNil)
		So(time.Since(started), ShouldBeGreaterThanOrEqualTo, startupNilPolls*managerStartupPollInterval)
		So(reports, ShouldContain, "single fresh upgrade status")
	})

	Convey("manager startup trusts the DB upgrade status timestamp when filesystem mtime is coarse", t, func() {
		oldConfig := config
		oldPoll := managerStartupPollInterval
		oldConnect := managerStartupConnectAttempt
		oldFresh := managerDBUpgradeStatusFresh

		t.Cleanup(func() {
			config = oldConfig
			managerStartupPollInterval = oldPoll
			managerStartupConnectAttempt = oldConnect
			managerDBUpgradeStatusFresh = oldFresh
		})

		managerStartupPollInterval = 5 * time.Millisecond
		managerStartupConnectAttempt = time.Millisecond
		managerDBUpgradeStatusFresh = 200 * time.Millisecond

		dir := t.TempDir()
		config = &internal.Config{
			ManagerDBFile:    filepath.Join(dir, "db"),
			ManagerTokenFile: filepath.Join(dir, "client.token"),
		}

		preStart := time.Now().Add(-time.Second)

		So(os.WriteFile(config.ManagerTokenFile, []byte("token"), 0o600), ShouldBeNil)

		statusTime := time.Now()
		writeDBUpgradeStatusForTest(t, config.ManagerDBFile, internal.DBUpgradeStatus{
			State:     testDBUpgradeState,
			Detail:    "fresh upgrade with coarse status mtime",
			PID:       os.Getpid(),
			StartedAt: preStart,
			UpdatedAt: statusTime,
		}, preStart.Truncate(time.Second))

		const startupNilPolls = 12

		started := time.Now()
		attempts := 0

		var reports []string

		jq := waitForManagerStartupWith(preStart, 20*time.Millisecond, func(time.Duration) *jobqueue.Client {
			attempts++

			if attempts > startupNilPolls {
				return &jobqueue.Client{}
			}

			return nil
		}, func(status internal.DBUpgradeStatus) {
			reports = append(reports, managerDBUpgradeStatusText(status))
		})

		So(jq, ShouldNotBeNil)
		So(time.Since(started), ShouldBeGreaterThanOrEqualTo, startupNilPolls*managerStartupPollInterval)
		So(reports, ShouldContain, "fresh upgrade with coarse status mtime")
	})

	Convey("manager startup keeps waiting during a quiet commit phase while the upgrade process is alive", t, func() {
		oldConfig := config
		oldPoll := managerStartupPollInterval
		oldConnect := managerStartupConnectAttempt
		oldFresh := managerDBUpgradeStatusFresh

		t.Cleanup(func() {
			config = oldConfig
			managerStartupPollInterval = oldPoll
			managerStartupConnectAttempt = oldConnect
			managerDBUpgradeStatusFresh = oldFresh
		})

		managerStartupPollInterval = 5 * time.Millisecond
		managerStartupConnectAttempt = time.Millisecond
		managerDBUpgradeStatusFresh = 25 * time.Millisecond

		dir := t.TempDir()
		config = &internal.Config{
			ManagerDBFile:    filepath.Join(dir, "db"),
			ManagerTokenFile: filepath.Join(dir, "client.token"),
		}

		preStart := time.Now().Add(-10 * time.Millisecond)
		statusTime := time.Now()

		writeDBUpgradeStatusForTest(t, config.ManagerDBFile, internal.DBUpgradeStatus{
			State:     "commit database upgrade",
			Detail:    "committing database upgrade",
			PID:       os.Getpid(),
			StartedAt: preStart,
			UpdatedAt: statusTime,
		}, statusTime)

		started := time.Now()
		tokenAt := started.Add(100 * time.Millisecond)

		tokenErr := make(chan error, 1)

		go func() {
			time.Sleep(time.Until(tokenAt))

			tokenErr <- os.WriteFile(config.ManagerTokenFile, []byte("token"), 0o600)
		}()

		var reports []string

		attempts := 0

		// The connector is only reached once the token exists, so it can
		// succeed unconditionally: the single attempt proves the wait polled
		// through the quiet commit phase and connected as soon as the late
		// token appeared.
		jq := waitForManagerStartupWith(preStart, 20*time.Millisecond, func(time.Duration) *jobqueue.Client {
			attempts++

			return &jobqueue.Client{}
		}, func(status internal.DBUpgradeStatus) {
			reports = append(reports, managerDBUpgradeStatusText(status))
		})

		So(<-tokenErr, ShouldBeNil)
		So(jq, ShouldNotBeNil)
		So(attempts, ShouldEqual, 1)
		So(time.Since(started), ShouldBeGreaterThanOrEqualTo, 90*time.Millisecond)
		So(reports, ShouldContain, "committing database upgrade")
	})

	Convey("manager startup ignores a fresh DB upgrade status with an invalid PID", t, func() {
		oldConfig := config
		oldPoll := managerStartupPollInterval
		oldConnect := managerStartupConnectAttempt
		oldFresh := managerDBUpgradeStatusFresh

		t.Cleanup(func() {
			config = oldConfig
			managerStartupPollInterval = oldPoll
			managerStartupConnectAttempt = oldConnect
			managerDBUpgradeStatusFresh = oldFresh
		})

		managerStartupPollInterval = 5 * time.Millisecond
		managerStartupConnectAttempt = time.Millisecond
		managerDBUpgradeStatusFresh = 200 * time.Millisecond

		dir := t.TempDir()
		config = &internal.Config{
			ManagerDBFile:    filepath.Join(dir, "db"),
			ManagerTokenFile: filepath.Join(dir, "client.token"),
		}

		preStart := time.Now().Add(-time.Second)

		So(os.WriteFile(config.ManagerTokenFile, []byte("token"), 0o600), ShouldBeNil)

		statusTime := time.Now()
		writeDBUpgradeStatusForTest(t, config.ManagerDBFile, internal.DBUpgradeStatus{
			State:     testDBUpgradeState,
			Detail:    "fresh upgrade with invalid pid",
			PID:       0,
			StartedAt: statusTime,
			UpdatedAt: statusTime,
		}, statusTime)

		attempts := 0
		reports := 0

		// An always-ready connector makes the nil result non-vacuous: the
		// invalid PID must stop the already-expired timeout being extended, so
		// the wait has to give up before it ever tries to connect.
		jq := waitForManagerStartupWith(preStart, 20*time.Millisecond, func(time.Duration) *jobqueue.Client {
			attempts++

			return &jobqueue.Client{}
		}, func(internal.DBUpgradeStatus) {
			reports++
		})

		So(jq, ShouldBeNil)
		So(attempts, ShouldEqual, 0)
		So(reports, ShouldEqual, 0)
	})
}

func TestWaitForLiveManagerStartup(t *testing.T) {
	// each Convey restores the globals it lowers with Reset, not t.Cleanup: a
	// Cleanup only runs when the whole test ends, so later sibling Conveys would
	// run under this one's millisecond intervals instead of the shipped ones.
	Convey("manager start keeps waiting for its live daemon and reports delayed startup", t, func() {
		oldConfig := config
		oldPoll := managerStartupPollInterval
		oldConnect := managerStartupConnectAttempt
		oldReport := managerStartupReportInterval

		Reset(func() {
			config = oldConfig
			managerStartupPollInterval = oldPoll
			managerStartupConnectAttempt = oldConnect
			managerStartupReportInterval = oldReport
		})

		managerStartupPollInterval = 5 * time.Millisecond
		managerStartupConnectAttempt = time.Millisecond
		managerStartupReportInterval = 15 * time.Millisecond

		dir := t.TempDir()
		config = &internal.Config{
			ManagerDBFile:    filepath.Join(dir, "db"),
			ManagerTokenFile: filepath.Join(dir, "client.token"),
		}

		So(os.WriteFile(config.ManagerTokenFile, []byte("token"), 0o600), ShouldBeNil)

		child := exec.Command("sleep", "30") //nolint:noctx // the test owns and terminates this process
		So(child.Start(), ShouldBeNil)

		processDone := monitorManagerStartupProcess(child.Process)

		t.Cleanup(func() {
			if child.ProcessState != nil {
				return
			}

			if err := child.Process.Kill(); err == nil {
				<-processDone
			}
		})

		preStart := time.Now()
		statusTime := preStart.Add(time.Millisecond)
		writeDBUpgradeStatusForTest(t, config.ManagerDBFile, internal.DBUpgradeStatus{
			State:     testDBUpgradeState,
			Detail:    "progress from another process",
			PID:       os.Getpid(),
			StartedAt: preStart,
			UpdatedAt: statusTime,
		}, statusTime)
		_, active := currentManagerDBUpgradeStatus(preStart, child.Process.Pid)
		So(active, ShouldBeFalse)

		statusTime = statusTime.Add(time.Millisecond)
		writeDBUpgradeStatusForTest(t, config.ManagerDBFile, internal.DBUpgradeStatus{
			State:     testDBUpgradeState,
			Detail:    "startup phase from exact manager process",
			PID:       child.Process.Pid,
			StartedAt: preStart,
			UpdatedAt: statusTime,
		}, statusTime)

		// The connector reports "not ready" for a fixed number of polls rather
		// than until a wall-clock instant. Setup above (spawning the child and
		// writing status files) can stall for far longer than any such
		// instant, and did: the wait then found the manager ready on its first
		// poll and logged nothing. A poll count cannot be consumed by setup,
		// and since each poll costs at least managerStartupPollInterval the
		// wait spans at least startupNilPolls*managerStartupPollInterval,
		// which is several managerStartupReportInterval periods.
		const startupNilPolls = 12

		var reports []string

		upgradeReports := 0
		attempts := 0

		jq, err := waitForLiveManagerStartupWith(preStart, 20*time.Millisecond, child.Process.Pid, processDone,
			func(time.Duration) *jobqueue.Client {
				attempts++

				if attempts > startupNilPolls {
					return &jobqueue.Client{}
				}

				return nil
			}, func(internal.DBUpgradeStatus) {
				upgradeReports++
			}, func(elapsed time.Duration, phase string) {
				reports = append(reports, managerStartupWaitingLogMessage(elapsed, phase))
			})

		So(err, ShouldBeNil)
		So(jq, ShouldNotBeNil)
		So(time.Since(preStart), ShouldBeGreaterThanOrEqualTo, startupNilPolls*managerStartupPollInterval)
		So(upgradeReports, ShouldBeGreaterThan, 0)
		So(len(reports), ShouldBeGreaterThan, 1)
		So(reports[0], ShouldContainSubstring, "wr manager is still starting")
		So(reports[0], ShouldContainSubstring, "waiting for it to become ready")
		So(reports[0], ShouldContainSubstring, "startup phase from exact manager process")
		So(reports[0], ShouldNotContainSubstring, "progress from another process")
	})

	Convey("manager start reports when its daemon exits before becoming ready", t, func() {
		oldConfig := config
		oldPoll := managerStartupPollInterval

		Reset(func() {
			config = oldConfig
			managerStartupPollInterval = oldPoll
		})

		managerStartupPollInterval = 5 * time.Millisecond
		config = &internal.Config{
			ManagerDBFile:    filepath.Join(t.TempDir(), "db"),
			ManagerTokenFile: filepath.Join(t.TempDir(), "client.token"),
		}

		child := exec.Command("sh", "-c", "exit 7") //nolint:noctx // short-lived test subprocess
		So(child.Start(), ShouldBeNil)

		processDone := monitorManagerStartupProcess(child.Process)
		started := time.Now()

		jq, err := waitForLiveManagerStartupWith(started, 2*time.Second, child.Process.Pid, processDone,
			func(time.Duration) *jobqueue.Client {
				return nil
			}, func(internal.DBUpgradeStatus) {}, func(time.Duration, string) {})

		So(jq, ShouldBeNil)
		So(err, ShouldNotBeNil)
		So(err.Error(), ShouldContainSubstring, "manager process")
		So(err.Error(), ShouldContainSubstring, "exited before becoming ready")
		So(err.Error(), ShouldContainSubstring, "exit status 7")
		So(time.Since(started), ShouldBeLessThan, 500*time.Millisecond)
	})

	Convey("quick manager startup remains quiet", t, func() {
		oldConfig := config

		Reset(func() {
			config = oldConfig
		})

		dir := t.TempDir()
		config = &internal.Config{
			ManagerDBFile:    filepath.Join(dir, "db"),
			ManagerTokenFile: filepath.Join(dir, "client.token"),
		}
		So(os.WriteFile(config.ManagerTokenFile, []byte("token"), 0o600), ShouldBeNil)

		processDone := make(chan error)
		reports := 0

		// the connector is a manager that is already up but, like a real one,
		// needs a few milliseconds to answer, so it only connects when given at
		// least that long. Once a delayed-startup report has fired the wait has
		// already failed to stay quiet, so it answers then to end the wait.
		const managerAnswerTime = 10 * time.Millisecond

		jq, err := waitForLiveManagerStartupWith(time.Now(), time.Second, 123, processDone,
			func(wait time.Duration) *jobqueue.Client {
				if wait < managerAnswerTime && reports == 0 {
					return nil
				}

				return &jobqueue.Client{}
			}, func(internal.DBUpgradeStatus) {}, func(time.Duration, string) {
				reports++
			})

		So(err, ShouldBeNil)
		So(jq, ShouldNotBeNil)
		So(reports, ShouldEqual, 0)
	})
}

// TestManagerRecomputeCountsSubcommandRemoved covers E1 acceptance test 1: the
// `wr manager recompute-counts` subcommand no longer exists, so cobra treats it
// as an unknown command (a non-zero "unknown command" error at execution). We
// assert this structurally: the manager command tree registers no such
// subcommand, and cobra's Find does not resolve "recompute-counts" to a real
// subcommand (it falls back to the parent, so an execution would error).
func TestManagerRecomputeCountsSubcommandRemoved(t *testing.T) {
	Convey("the manager command tree has no recompute-counts subcommand", t, func() {
		found := false

		for _, sub := range managerCmd.Commands() {
			if sub.Name() == "recompute-counts" {
				found = true
			}
		}

		Convey("E1.1: recompute-counts is an unknown subcommand", func() {
			So(found, ShouldBeFalse)

			resolved, _, err := managerCmd.Find([]string{"recompute-counts"})
			So(err, ShouldBeNil)
			So(resolved, ShouldNotBeNil)
			So(resolved.Name(), ShouldNotEqual, "recompute-counts")
		})
	})
}

// TestManagerStatusDuringStartup covers all four E5 acceptance tests. The
// manager deliberately does not listen until prior-state recovery ends, so
// during that window a connect says nothing and the sidecar is the only channel:
// without reading it, wr manager status reports "non-responsive" (non-zero exit)
// when there is a pid file and "stopped" when there is not, which are both wrong
// and inconsistent with each other.
//
// managerStatusCmd itself die()s and has no in-process harness, so these drive
// the helpers it calls, in the pattern this file already uses: swap the package
// config for a t.TempDir() one, write a sidecar, and call the helper directly.
// The one-line wiring in managerStatusCmd is not reachable that way, so spec F3
// step 5 is its only automated exercise.
func TestManagerStatusDuringStartup(t *testing.T) {
	Convey("wr manager status reads a live startup sidecar", t, func() {
		restoreManagerStatusConfig(t)

		// the zero time and 0 are what the command passes: it has neither a
		// preStart nor a child process handle, and time.Now() would reject every
		// sidecar since the file always predates the call.
		writeDBUpgradeStatusForTest(t, config.ManagerDBFile, internal.DBUpgradeStatus{
			State:     internal.DBStartupRecoveryState,
			Detail:    "recovering prior state, 1m2s elapsed",
			Total:     managerStatusTestTotal,
			PID:       os.Getpid(),
			StartedAt: time.Now(),
			UpdatedAt: time.Now(),
		}, time.Now())

		// reportManagerStartupStatus is what owns the zero-time/zero-PID decision,
		// so it is driven here rather than currentManagerDBUpgradeStatus directly:
		// a call passing time.Now() would reject this sidecar, since the file
		// always predates the call.
		So(reportManagerStartupStatus(), ShouldBeTrue)

		status, starting := currentManagerDBUpgradeStatus(time.Time{}, 0)
		So(starting, ShouldBeTrue)

		message := managerStartupStatusMessage(status)
		So(message, ShouldContainSubstring, "starting")
		So(message, ShouldNotContainSubstring, "stopped")
		So(message, ShouldNotContainSubstring, "non-responsive")
		So(message, ShouldContainSubstring, internal.DBStartupRecoveryState)
		So(message, ShouldContainSubstring, "150472")
		So(message, ShouldContainSubstring, "1m2s elapsed")
	})

	Convey("wr manager status reports a real upgrade count when there is one", t, func() {
		restoreManagerStatusConfig(t)

		writeDBUpgradeStatusForTest(t, config.ManagerDBFile, internal.DBUpgradeStatus{
			State:     testDBUpgradeState,
			Detail:    "rebuilding database job lookup index",
			Processed: managerStatusTestProcessed,
			Total:     managerStatusTestTotal,
			PID:       os.Getpid(),
			StartedAt: time.Now(),
			UpdatedAt: time.Now(),
		}, time.Now())

		So(reportManagerStartupStatus(), ShouldBeTrue)

		status, starting := currentManagerDBUpgradeStatus(time.Time{}, 0)
		So(starting, ShouldBeTrue)
		So(managerStartupStatusMessage(status), ShouldContainSubstring, "9000/150472")
	})

	// what a real database upgrade writes: dbUpgradeReporter.writeStatus fills in
	// Processed but not Total, because the rebuild is a bolt ForEach and knowing
	// the total would cost a second full pass over a multi-GB bucket. The count
	// must survive that, or the one phase with a genuine count reports none.
	Convey("wr manager status keeps the upgrade count when there is no total", t, func() {
		restoreManagerStatusConfig(t)

		writeDBUpgradeStatusForTest(t, config.ManagerDBFile, internal.DBUpgradeStatus{
			State:     testDBUpgradeState,
			Detail:    testDBUpgradeDetail,
			Processed: managerStatusTestProcessed,
			PID:       os.Getpid(),
			StartedAt: time.Now(),
			UpdatedAt: time.Now(),
		}, time.Now())

		status, starting := currentManagerDBUpgradeStatus(time.Time{}, 0)
		So(starting, ShouldBeTrue)

		message := managerStartupStatusMessage(status)
		So(message, ShouldContainSubstring, "9000")
		So(message, ShouldContainSubstring, testDBUpgradeState)
		So(message, ShouldContainSubstring, testDBUpgradeDetail)
	})

	Convey("wr manager status ignores a sidecar whose process is gone", t, func() {
		restoreManagerStatusConfig(t)

		writeDBUpgradeStatusForTest(t, config.ManagerDBFile, internal.DBUpgradeStatus{
			State:     internal.DBStartupRecoveryState,
			Detail:    "recovering prior state, 1m2s elapsed",
			Total:     managerStatusTestTotal,
			PID:       deadPIDForTest(t),
			StartedAt: time.Now(),
			UpdatedAt: time.Now(),
		}, time.Now())

		So(reportManagerStartupStatus(), ShouldBeFalse)

		_, starting := currentManagerDBUpgradeStatus(time.Time{}, 0)
		So(starting, ShouldBeFalse)
	})

	Convey("wr manager status ignores an absent sidecar", t, func() {
		restoreManagerStatusConfig(t)

		So(reportManagerStartupStatus(), ShouldBeFalse)

		_, starting := currentManagerDBUpgradeStatus(time.Time{}, 0)
		So(starting, ShouldBeFalse)
	})
}

// restoreManagerStatusConfig points the package config at a fresh t.TempDir()
// for the duration of the test, restoring it afterwards.
func restoreManagerStatusConfig(t *testing.T) {
	t.Helper()

	oldConfig := config

	t.Cleanup(func() { config = oldConfig })

	dir := t.TempDir()
	config = &internal.Config{
		ManagerDBFile:    filepath.Join(dir, "db"),
		ManagerTokenFile: filepath.Join(dir, "client.token"),
		ManagerPort:      "0",
	}
}

func writeDBUpgradeStatusForTest(t *testing.T, dbFile string, status internal.DBUpgradeStatus, modTime time.Time) {
	t.Helper()

	payload, err := json.Marshal(status)
	So(err, ShouldBeNil)

	path := internal.DBUpgradeStatusPath(dbFile)
	So(os.WriteFile(path, payload, 0o600), ShouldBeNil)
	So(os.Chtimes(path, modTime, modTime), ShouldBeNil)
}

// deadPIDForTest returns the pid of a process that has certainly exited, so the
// sidecar's liveness check must reject it.
func deadPIDForTest(t *testing.T) int {
	t.Helper()

	child := exec.Command("sh", "-c", "exit 0") //nolint:noctx // short-lived test subprocess
	So(child.Start(), ShouldBeNil)

	pid := child.Process.Pid
	So(child.Wait(), ShouldBeNil)

	return pid
}

func TestManagerStartLocalLimitHelp(t *testing.T) {
	Convey("manager start's --max_cores and --max_ram help matches what each scheduler does with 0", t, func() {
		for _, name := range []string{"max_cores", "max_ram"} {
			flag := managerStartCmd.Flags().Lookup(name)
			So(flag, ShouldNotBeNil)

			// the local scheduler treats 0 (like -1) as "use the whole
			// machine"; only openstack gives 0 a restricting meaning
			So(flag.Usage, ShouldContainSubstring, "local scheduler, 0 or -1 mean")
			So(flag.Usage, ShouldContainSubstring, "openstack")
		}

		So(managerStartCmd.Flags().Lookup("max_ram").Usage, ShouldNotContainSubstring,
			"0 prevents jobs running locally")
	})
}

func TestManagerCompactRefusesNewerDB(t *testing.T) {
	Convey("compact refuses a database stamped newer than this wr supports, leaving it unchanged", t, func() {
		oldConfig := config
		oldCAFile := caFile
		oldExit := managerCompactExit

		t.Cleanup(func() {
			config = oldConfig
			caFile = oldCAFile
			managerCompactExit = oldExit

			clog.ToDefault()
		})

		dir := t.TempDir()
		config = &internal.Config{
			ManagerDBFile:    filepath.Join(dir, "db"),
			ManagerTokenFile: filepath.Join(dir, "client.token"),
		}
		caFile = filepath.Join(dir, "ca.pem")

		writeManagerStartTestDB(config.ManagerDBFile, binary.BigEndian.AppendUint64(nil, 3))

		before := fileSHA256(config.ManagerDBFile)

		exitCode := -1
		managerCompactExit = func(code int) { exitCode = code }

		logged := clog.ToBufferAtLevel("info")

		managerCompactCmd.Run(managerCompactCmd, nil)

		So(exitCode, ShouldEqual, 1)
		So(logged.String(), ShouldContainSubstring, "lvl=eror")
		So(logged.String(), ShouldContainSubstring, "schema version 3")
		So(fileSHA256(config.ManagerDBFile), ShouldEqual, before)
	})
}

// writeManagerStartTestDB creates a bolt database at path whose schema version
// stamp is stamp.
func writeManagerStartTestDB(path string, stamp []byte) {
	So(os.MkdirAll(filepath.Dir(path), 0o700), ShouldBeNil)

	bdb, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 5 * time.Second})
	So(err, ShouldBeNil)

	err = bdb.Update(func(tx *bolt.Tx) error {
		b, errc := tx.CreateBucket([]byte("meta"))
		if errc != nil {
			return errc
		}

		return b.Put([]byte("schemaVersion"), stamp)
	})
	So(err, ShouldBeNil)
	So(bdb.Close(), ShouldBeNil)
}

// fileSHA256 returns the hex SHA-256 of the file at path.
func fileSHA256(path string) string {
	content, err := os.ReadFile(path)
	So(err, ShouldBeNil)

	sum := sha256.Sum256(content)

	return hex.EncodeToString(sum[:])
}

// anyContains reports whether any of lines contains substr.
func anyContains(lines []string, substr string) bool {
	return slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, substr) })
}
