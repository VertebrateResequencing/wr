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
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/cloud"
	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue"
	"github.com/fatih/color"
	. "github.com/smartystreets/goconvey/convey"
)

const (
	// cloudTestExportPayload is what a test's exportStore writes.
	cloudTestExportPayload = "exported store"

	// cloudTestStoreMarker is a file in a test's store directory, so a test
	// can tell where that directory went.
	cloudTestStoreMarker = "marker"

	// cloudTestBackupPayload is what a test's teardown sync backup writes.
	cloudTestBackupPayload = "remote backup"

	// cloudTestS3BackupLocation is a test's S3 db backup location.
	cloudTestS3BackupLocation = "s3://bucket/path/db_bk"

	// cloudTestE7Jobs jobs in cloudTestE7RepGroup are added to the store E7
	// test 6 deploys, and cloudTestE7Complete of them are archived.
	cloudTestE7Jobs     = 6
	cloudTestE7Complete = 3
	cloudTestE7RepGroup = "e7"

	// ownerReadWriteExecute is the mode of a test's directories, and
	// ownerReadExecute that of one a test cannot write.
	ownerReadWriteExecute = 0o700
	ownerReadExecute      = 0o500
)

// errCloudTestExport is the error a test's exportStore fails with.
var errCloudTestExport = errors.New("export failed")

// errCloudTestBackup is the error a test's teardown sync backup fails with.
var errCloudTestBackup = errors.New("backup failed")

func TestCloudDeployDebugManagerStartFlags(t *testing.T) {
	oldCloudDebug := cloudDebug

	t.Cleanup(func() {
		cloudDebug = oldCloudDebug
	})

	Convey("cloud deploy debug uses supported manager start flags", t, func() {
		cloudDebug = true

		So(buildDebugArg(), ShouldEqual, " --debug --runner_syslog")
		So(buildDebugArg(), ShouldNotContainSubstring, "--runner_debug")
	})
}

func TestBuildManagerStartCmdDebugFlags(t *testing.T) {
	oldConfig := config
	oldProviderName := providerName
	oldCloudMaxServers := cloudMaxServers
	oldServerKeepAlive := serverKeepAlive
	oldOSPrefix := osPrefix
	oldOSUsername := osUsername
	oldOSRAM := osRAM
	oldOSDisk := osDisk
	oldFlavorRegex := flavorRegex
	oldFlavorSets := flavorSets
	oldPostCreationScript := postCreationScript
	oldPreDestroyScript := preDestroyScript
	oldCloudSpawns := cloudSpawns
	oldCloudCIDR := cloudCIDR
	oldCloudConfigFiles := cloudConfigFiles
	oldCloudDebug := cloudDebug
	oldCloudManagerTimeoutSeconds := cloudManagerTimeoutSeconds
	oldCloudResourceNameUniquer := cloudResourceNameUniquer
	oldMaxManagerCores := maxManagerCores
	oldMaxManagerRAM := maxManagerRAM
	oldCloudServersAutoConfirmDead := cloudServersAutoConfirmDead
	oldMountJSON := mountJSON

	t.Cleanup(func() {
		config = oldConfig
		providerName = oldProviderName
		cloudMaxServers = oldCloudMaxServers
		serverKeepAlive = oldServerKeepAlive
		osPrefix = oldOSPrefix
		osUsername = oldOSUsername
		osRAM = oldOSRAM
		osDisk = oldOSDisk
		flavorRegex = oldFlavorRegex
		flavorSets = oldFlavorSets
		postCreationScript = oldPostCreationScript
		preDestroyScript = oldPreDestroyScript
		cloudSpawns = oldCloudSpawns
		cloudCIDR = oldCloudCIDR
		cloudConfigFiles = oldCloudConfigFiles
		cloudDebug = oldCloudDebug
		cloudManagerTimeoutSeconds = oldCloudManagerTimeoutSeconds
		cloudResourceNameUniquer = oldCloudResourceNameUniquer
		maxManagerCores = oldMaxManagerCores
		maxManagerRAM = oldMaxManagerRAM
		cloudServersAutoConfirmDead = oldCloudServersAutoConfirmDead
		mountJSON = oldMountJSON
	})

	Convey("wr cloud deploy --debug builds a valid remote manager start command", t, func() {
		config = &internal.Config{Deployment: "debug-test"}
		providerName = "openstack"
		cloudMaxServers = 3
		serverKeepAlive = 7
		osPrefix = "Ubuntu 24"
		osUsername = "ubuntu"
		osRAM = 2048
		osDisk = 0
		flavorRegex = ""
		flavorSets = ""
		postCreationScript = ""
		preDestroyScript = ""
		cloudSpawns = 2
		cloudCIDR = "192.168.64.0/18"
		cloudConfigFiles = ""
		cloudDebug = true
		cloudManagerTimeoutSeconds = 60
		cloudResourceNameUniquer = "testuser"
		maxManagerCores = -1
		maxManagerRAM = -1
		cloudServersAutoConfirmDead = 0
		mountJSON = ""

		cmd := buildManagerStartCmd(&cloud.Provider{}, cloud.NewServer("ubuntu", "192.0.2.1", ""), "/tmp/wr", false, false)

		So(cmd, ShouldContainSubstring, "/tmp/wr manager start")
		So(cmd, ShouldContainSubstring, " --debug")
		So(cmd, ShouldContainSubstring, " --runner_syslog")
		So(cmd, ShouldNotContainSubstring, "--runner_debug")
	})
}

func TestConnectToStartedCloudManager(t *testing.T) {
	oldConnect := connectToManager
	oldRetryWait := cloudManagerConnectRetryWait

	t.Cleanup(func() {
		connectToManager = oldConnect
		cloudManagerConnectRetryWait = oldRetryWait
	})

	Convey("cloud deploy retries transient manager connection failures until the start deadline", t, func() {
		cloudManagerConnectRetryWait = time.Nanosecond

		attempts := 0
		connectToManager = func(time.Duration, ...bool) *jobqueue.Client {
			attempts++

			if attempts == 1 {
				return nil
			}

			return &jobqueue.Client{ServerInfo: &jobqueue.ServerInfo{
				Addr: "127.0.0.1:46407",
				Host: statusTestHost,
				Port: "46407",
			}}
		}

		jq := connectToStartedCloudManager(50 * time.Millisecond)

		So(jq, ShouldNotBeNil)
		So(attempts, ShouldEqual, 2)
	})
}

func TestCloudDeployWebsiteURL(t *testing.T) {
	oldDeployFQDN := cloudDeployFQDN

	t.Cleanup(func() {
		cloudDeployFQDN = oldDeployFQDN
	})

	Convey("cloud deploy web URL uses the deploy host with manager-start formatting", t, func() {
		cloudDeployFQDN = func(context.Context) string {
			return "deploy-host.example.org"
		}
		remoteManager := &jobqueue.ServerInfo{
			Host:    statusTestHost,
			FQDN:    "remote-openstack-manager.example.org",
			WebPort: "46408",
		}
		token := []byte("test-token")

		expected := websiteURL(&jobqueue.ServerInfo{
			FQDN:    "deploy-host.example.org",
			WebPort: "46408",
		}, token)

		So(cloudDeployWebsiteURL(context.Background(), remoteManager, token), ShouldEqual, expected)
		So(cloudDeployWebsiteURL(context.Background(), remoteManager, token), ShouldNotContainSubstring, statusTestHost)
		So(cloudDeployWebsiteURL(context.Background(), remoteManager, token), ShouldNotContainSubstring,
			"remote-openstack-manager")
	})
}

func TestRemoveUnlocked(t *testing.T) {
	Convey("removeUnlocked of an export file already gone, as another deploy removed it after this one "+
		"listed it, succeeds", t, func() {
		So(removeUnlocked(filepath.Join(t.TempDir(), "db"+exportFileInfix+"123")), ShouldBeNil)
	})
}

// failingCloudTestBackup is a teardown sync's backup that fails.
func failingCloudTestBackup(string) error {
	return errCloudTestBackup
}

// cloudUpload is what a test's uploadDBFile was given: the remote path, the
// local path and the local file's content at the time.
type cloudUpload struct {
	local, remote string
	content       []byte
}

// recordCloudUploads replaces uploadDBFile, for the rest of the test, with one
// that uploads nothing but appends what it was given to the returned slice.
func recordCloudUploads(t *testing.T) *[]cloudUpload {
	t.Helper()

	oldUpload := uploadDBFile

	t.Cleanup(func() { uploadDBFile = oldUpload })

	var uploads []cloudUpload

	uploadDBFile = func(_ context.Context, _ *cloud.Server, local, remote string) error {
		content, err := os.ReadFile(local)
		uploads = append(uploads, cloudUpload{local: local, remote: remote, content: content})

		return err
	}

	return &uploads
}

// cloudTestStoredJobsSet are the commands of a manager's live and complete
// jobs in cloudTestE7RepGroup, sorted.
type cloudTestStoredJobsSet struct {
	live, complete []string
}

// cloudTestStoredJobs returns the commands of jq's manager's live and complete
// jobs in cloudTestE7RepGroup.
func cloudTestStoredJobs(jq *jobqueue.Client) cloudTestStoredJobsSet {
	all, err := jq.GetByRepGroup(cloudTestE7RepGroup, false, 0, "", false, false)
	So(err, ShouldBeNil)

	var set cloudTestStoredJobsSet

	for _, job := range all {
		if job.State == jobqueue.JobStateComplete {
			set.complete = append(set.complete, job.Cmd)
		} else {
			set.live = append(set.live, job.Cmd)
		}
	}

	slices.Sort(set.live)
	slices.Sort(set.complete)

	return set
}

// TestCloudDeployCarriesStoreToRemote covers spec E7 acceptance test 6 end to
// end: the file the upload step makes, with the real ExportStore, of the store
// a manager made, placed at a fresh production deployment's db, is restored by
// that deployment's first manager start with all the source's jobs.
func TestCloudDeployCarriesStoreToRemote(t *testing.T) {
	ctx := context.Background()
	oldConfig := config

	t.Cleanup(func() { config = oldConfig })

	Convey("Given a stopped manager's store with live and complete jobs", t, func() {
		_, sourceConfig, addr, reqs, source, token := startTestServer(ctx, t, func(*jobqueue.ServerConfig) {})

		stopped := false

		Reset(func() {
			if !stopped {
				source.Stop(ctx, true)
			}
		})

		jq, err := jobqueue.Connect(addr, sourceConfig.CAFile, sourceConfig.CertDomain, token, testConnectTimeout)
		So(err, ShouldBeNil)

		jobs := make([]*jobqueue.Job, 0, cloudTestE7Jobs)
		for i := range cloudTestE7Jobs {
			jobs = append(jobs, &jobqueue.Job{
				Cmd: fmt.Sprintf("echo e7 %d", i), Cwd: t.TempDir(), ReqGroup: "e7", Requirements: reqs,
				RepGroup: cloudTestE7RepGroup,
			})
		}

		added, _, err := jq.Add(jobs, os.Environ(), true)
		So(err, ShouldBeNil)
		So(added, ShouldEqual, cloudTestE7Jobs)

		for range cloudTestE7Complete {
			archiveNextStatusJob(jq, time.Now())
		}

		want := cloudTestStoredJobs(jq)
		So(want.live, ShouldHaveLength, cloudTestE7Jobs-cloudTestE7Complete)
		So(want.complete, ShouldHaveLength, cloudTestE7Complete)

		So(jq.Disconnect(), ShouldBeNil)
		source.Stop(ctx, true)

		stopped = true

		Convey("the file the upload step sends, placed at a fresh production deployment's db, is restored "+
			"there by its first manager start with the same jobs", func() {
			config = &internal.Config{
				Deployment:      internal.Production,
				ManagerDBFile:   sourceConfig.DBFile,
				ManagerDBBkFile: sourceConfig.DBFileBackup,
			}
			uploads := recordCloudUploads(t)

			So(bootstrapDBBackupLocation(&cloud.Provider{}, cloud.NewServer("ubuntu", "192.0.2.10", ""), false),
				ShouldEqual, defaultDBBackupName)
			So(*uploads, ShouldHaveLength, 1)

			remoteHome := t.TempDir()
			remoteDB := filepath.Join(remoteHome, (*uploads)[0].remote)
			So(os.MkdirAll(filepath.Dir(remoteDB), ownerReadWriteExecute), ShouldBeNil)
			So(os.WriteFile(remoteDB, (*uploads)[0].content, ownerReadWrite), ShouldBeNil)

			_, remoteConfig, remoteAddr, _ := statusTestServerConfig(t)
			remoteConfig.DBFile = remoteDB
			remoteConfig.DBFileBackup = remoteDB + "_bk"
			remoteConfig.Deployment = internal.Production

			remote, msg, remoteToken, err := jobqueue.Serve(ctx, remoteConfig)
			So(err, ShouldBeNil)

			Reset(func() { remote.Stop(ctx, true) })

			So(msg, ShouldEqual, "restored db directory "+remoteDB+" from self-contained backup file")

			select {
			case <-remote.Serving():
			case <-time.After(testServerPublishTimeout):
				So("the remote manager did not start serving", ShouldBeEmpty)
			}

			info, err := os.Stat(remoteDB)
			So(err, ShouldBeNil)
			So(info.IsDir(), ShouldBeTrue)

			rjq, err := jobqueue.Connect(remoteAddr, remoteConfig.CAFile, remoteConfig.CertDomain, remoteToken,
				testConnectTimeout)
			So(err, ShouldBeNil)

			Reset(func() { _ = rjq.Disconnect() }) //nolint:errcheck

			So(cloudTestStoredJobs(rjq), ShouldResemble, want)
		})
	})
}

// TestCloudTeardownKilledWithSymlinkedLocalDB covers a teardown killed
// between its renames with a ManagerDBFile that is a symbolic link: the next
// local manager start puts the remote's backup back at the link's target and
// restores it there, keeping the link (spec E2 order, step 2, and E7).
func TestCloudTeardownKilledWithSymlinkedLocalDB(t *testing.T) {
	ctx := context.Background()

	Convey("Given a remote manager with jobs and a local db file that is a symbolic link to a store "+
		"directory", t, func() {
		_, sourceConfig, addr, reqs, source, token := startTestServer(ctx, t, func(*jobqueue.ServerConfig) {})

		Reset(func() { source.Stop(ctx, true) })

		jq, err := jobqueue.Connect(addr, sourceConfig.CAFile, sourceConfig.CertDomain, token, testConnectTimeout)
		So(err, ShouldBeNil)

		Reset(func() { _ = jq.Disconnect() }) //nolint:errcheck

		added, _, err := jq.Add([]*jobqueue.Job{{
			Cmd: "echo symlinked", Cwd: t.TempDir(), ReqGroup: "e7", Requirements: reqs,
			RepGroup: cloudTestE7RepGroup,
		}}, os.Environ(), true)
		So(err, ShouldBeNil)
		So(added, ShouldEqual, 1)

		want := cloudTestStoredJobs(jq)

		dir, targetDir := t.TempDir(), t.TempDir()
		link, target := filepath.Join(dir, "db"), filepath.Join(targetDir, "target.db")

		So(os.Mkdir(target, ownerReadWriteExecute), ShouldBeNil)
		So(os.WriteFile(filepath.Join(target, cloudTestStoreMarker), []byte("store"), ownerReadWrite), ShouldBeNil)
		So(os.Symlink(target, link), ShouldBeNil)

		Convey("a teardown killed before renaming the remote's backup into place leaves it beside the "+
			"target, and the next local manager start restores it at the target, keeping the link", func() {
			So(syncLocalDB(link, jq.BackupDB), ShouldBeNil)

			// undo the sync's last rename, as a kill before it leaves things
			So(os.Rename(target, target+jobqueue.SyncedDBSuffix), ShouldBeNil)

			_, localConfig, localAddr, _ := statusTestServerConfig(t)
			localConfig.DBFile = link
			localConfig.DBFileBackup = filepath.Join(dir, "db_bk")
			localConfig.Deployment = internal.Production

			local, msg, localToken, err := jobqueue.Serve(ctx, localConfig)
			So(err, ShouldBeNil)

			Reset(func() { local.Stop(ctx, true) })

			So(msg, ShouldEqual, "restored db directory "+link+" from self-contained backup file")

			select {
			case <-local.Serving():
			case <-time.After(testServerPublishTimeout):
				So("the local manager did not start serving", ShouldBeEmpty)
			}

			soLinkTo(link, target)

			info, err := os.Stat(target)
			So(err, ShouldBeNil)
			So(info.IsDir(), ShouldBeTrue)
			So(fileIsMissing(target+jobqueue.SyncedDBSuffix), ShouldBeTrue)
			soStoreDirAt(target + ".old")

			ljq, err := jobqueue.Connect(localAddr, localConfig.CAFile, localConfig.CertDomain, localToken,
				testConnectTimeout)
			So(err, ShouldBeNil)

			Reset(func() { _ = ljq.Disconnect() }) //nolint:errcheck

			So(cloudTestStoredJobs(ljq), ShouldResemble, want)
		})
	})
}

// soLinkTo asserts that link is a symbolic link holding target.
func soLinkTo(link, target string) {
	got, err := os.Readlink(link)
	So(err, ShouldBeNil)
	So(got, ShouldEqual, target)
}

func TestCleanupDeployForwardingProcesses(t *testing.T) {
	Convey("deploy forwarder cleanup kills process and removes pid files when manager connection fails", t, func() {
		dir := t.TempDir()
		managerForwarder, managerDone := startTestForwarder(t)
		webForwarder, webDone := startTestForwarder(t)
		unrelatedForwarder, unrelatedDone := startTestForwarder(t)
		managerPidPath := filepath.Join(dir, "manager-forwarder.pid")
		webPidPath := filepath.Join(dir, "web-forwarder.pid")
		unrelatedPidPath := filepath.Join(dir, "unrelated-forwarder.pid")

		So(os.WriteFile(managerPidPath, []byte(strconv.Itoa(managerForwarder.Process.Pid)), ownerReadWrite), ShouldBeNil)
		So(os.WriteFile(webPidPath, []byte(strconv.Itoa(webForwarder.Process.Pid)), ownerReadWrite), ShouldBeNil)
		So(os.WriteFile(unrelatedPidPath, []byte(strconv.Itoa(unrelatedForwarder.Process.Pid)), ownerReadWrite), ShouldBeNil)

		cleanupDeployForwardingProcesses(managerPidPath, webPidPath)

		So(fileIsMissing(managerPidPath), ShouldBeTrue)
		So(fileIsMissing(webPidPath), ShouldBeTrue)
		So(fileIsMissing(unrelatedPidPath), ShouldBeFalse)
		So(processExited(managerDone), ShouldBeTrue)
		So(processExited(webDone), ShouldBeTrue)
		So(processIsRunning(unrelatedDone), ShouldBeTrue)
	})
}

func TestStartTestForwarderArgv(t *testing.T) {
	Convey("a started test forwarder already reads as a forwarder", t, func() {
		// before the fix up to 1 in 100 starts read an empty argv
		const starts = 1000

		notForwarders := 0

		for range starts {
			forwarder, done := startTestForwarder(t)
			if !isForwarderProcess(forwarder.Process.Pid) {
				notForwarders++
			}

			_ = syscall.Kill(-forwarder.Process.Pid, syscall.SIGKILL) //nolint:errcheck

			<-done
		}

		So(notForwarders, ShouldEqual, 0)
	})
}

func TestCheckProcessStalePid(t *testing.T) {
	Convey("a forwarder pid file naming an unrelated live process is not running, and cleanup spares it", t, func() {
		dir := t.TempDir()
		unrelated, unrelatedDone := startTestProcess(t, "sleep", "30")
		pidPath := filepath.Join(dir, "forwarder.pid")

		So(os.WriteFile(pidPath, []byte(strconv.Itoa(unrelated.Process.Pid)), ownerReadWrite), ShouldBeNil)

		pid, running := checkProcess(pidPath)
		So(pid, ShouldEqual, unrelated.Process.Pid)
		So(running, ShouldBeFalse)

		cleanupDeployForwardingProcesses(pidPath)

		So(fileIsMissing(pidPath), ShouldBeTrue)
		So(processExited(unrelatedDone), ShouldBeFalse)
	})
}

func TestHandleManagerConnectFailure(t *testing.T) {
	const (
		managerConnectFailureEventLogs     = "logs"
		managerConnectFailureEventPause    = "pause"
		managerConnectFailureEventResume   = "resume"
		managerConnectFailureEventTeardown = "teardown"
	)

	oldConfig := config
	oldOSUsername := osUsername
	oldDisplayLogs := displayRemoteManagerLogsForFailure
	oldWaitForInput := waitForManagerFailureDebugInput
	oldTeardown := teardownAfterManagerFailure
	oldDie := dieAfterManagerFailure
	oldColorOutput := color.Output
	oldNoColor := color.NoColor

	t.Cleanup(func() {
		config = oldConfig
		osUsername = oldOSUsername
		displayRemoteManagerLogsForFailure = oldDisplayLogs
		waitForManagerFailureDebugInput = oldWaitForInput
		teardownAfterManagerFailure = oldTeardown
		dieAfterManagerFailure = oldDie
		color.Output = oldColorOutput
		color.NoColor = oldNoColor
	})

	Convey("manager connect failure pauses for SSH debug before cleanup and teardown", t, func() {
		dir := t.TempDir()
		managerForwarder, managerDone := startTestForwarder(t)
		webForwarder, webDone := startTestForwarder(t)
		managerPidPath := filepath.Join(dir, "manager-forwarder.pid")
		webPidPath := filepath.Join(dir, "web-forwarder.pid")
		server := cloud.NewServer("ubuntu", "192.0.2.10", "")
		managerStartCmd := "source .wr_envvars && /tmp/wr manager start"

		So(os.WriteFile(managerPidPath, []byte(strconv.Itoa(managerForwarder.Process.Pid)), ownerReadWrite),
			ShouldBeNil)
		So(os.WriteFile(webPidPath, []byte(strconv.Itoa(webForwarder.Process.Pid)), ownerReadWrite), ShouldBeNil)

		config = &internal.Config{Deployment: "connect-failure"}
		osUsername = "ubuntu"
		color.NoColor = true

		var debugOutput bytes.Buffer

		color.Output = &debugOutput

		promptStarted := make(chan struct{})
		releasePrompt := make(chan struct{})
		handlerDone := make(chan struct{})
		teardownState := make(chan bool, 1)

		var (
			mu     sync.Mutex
			events []string
		)

		record := func(event string) {
			mu.Lock()
			defer mu.Unlock()

			events = append(events, event)
		}
		eventsSnapshot := func() []string {
			mu.Lock()
			defer mu.Unlock()

			return append([]string(nil), events...)
		}

		displayRemoteManagerLogsForFailure = func(_ *cloud.Server) {
			record(managerConnectFailureEventLogs)
		}
		waitForManagerFailureDebugInput = func() {
			record(managerConnectFailureEventPause)
			close(promptStarted)
			<-releasePrompt
			record(managerConnectFailureEventResume)
		}
		teardownAfterManagerFailure = func(_ context.Context, _ *cloud.Provider) {
			record(managerConnectFailureEventTeardown)

			teardownState <- processExited(managerDone) &&
				processExited(webDone) &&
				fileIsMissing(managerPidPath) &&
				fileIsMissing(webPidPath)
		}
		dieAfterManagerFailure = func(msg string, _ ...any) {
			record("die:" + msg)
		}

		go func() {
			defer close(handlerDone)

			handleManagerConnectFailure(&cloud.Provider{}, server, "/tmp/test-key", managerStartCmd,
				managerPidPath, webPidPath)
		}()

		select {
		case <-promptStarted:
		case <-handlerDone:
			t.Fatal("manager connect failure handler returned before debug prompt")
		case <-time.After(2 * time.Second):
			t.Fatal("manager connect failure handler did not reach debug prompt")
		}

		So(processIsRunning(managerDone), ShouldBeTrue)
		So(processIsRunning(webDone), ShouldBeTrue)
		So(fileIsMissing(managerPidPath), ShouldBeFalse)
		So(fileIsMissing(webPidPath), ShouldBeFalse)
		So(debugOutput.String(), ShouldContainSubstring, "ssh -i /tmp/test-key ubuntu@192.0.2.10")
		So(debugOutput.String(), ShouldContainSubstring, managerStartCmd)

		close(releasePrompt)

		select {
		case <-handlerDone:
		case <-time.After(2 * time.Second):
			t.Fatal("manager connect failure handler did not finish after debug prompt was released")
		}

		So(<-teardownState, ShouldBeTrue)
		So(eventsSnapshot(), ShouldResemble, []string{
			managerConnectFailureEventLogs,
			managerConnectFailureEventPause,
			managerConnectFailureEventResume,
			managerConnectFailureEventTeardown,
			"die:could not talk to wr manager on server at %s after 40s",
		})
	})
}

// startTestForwarder starts a process whose argv has the shape of an ssh
// forwarder that startForwarding() runs (sh keeps its own argv, so the extra
// arguments are visible in its cmdline), so checkProcess recognises it.
func startTestForwarder(t *testing.T) (*exec.Cmd, <-chan error) {
	t.Helper()

	return startTestProcess(t, "sh", "-c", "sleep 30 & wait", sshForwarderFlags, "1234:0.0.0.0:1234", "user@host")
}

// startTestProcess starts name with args in its own process group, returning a
// channel that receives its Wait() result. The whole group is killed when the
// test ends. It returns only once the child's argv reads as name and args.
func startTestProcess(t *testing.T, name string, args ...string) (*exec.Cmd, <-chan error) {
	t.Helper()

	cmd := exec.Command(name, args...) //nolint:noctx // test process killed by cleanup under test
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err := cmd.Start()
	So(err, ShouldBeNil)

	if err != nil {
		return cmd, nil
	}

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) //nolint:errcheck
	})

	waitForTestProcessArgv(cmd)

	return cmd, done
}

func TestCloudDeployUploadsLocalDB(t *testing.T) {
	oldConfig := config

	t.Cleanup(func() { config = oldConfig })

	Convey("Given a production deployment with a local db backup location", t, func() {
		dir := t.TempDir()
		config = &internal.Config{
			Deployment:      internal.Production,
			ManagerDBFile:   filepath.Join(dir, "db"),
			ManagerDBBkFile: filepath.Join(dir, "db_bk"),
		}
		server := cloud.NewServer("ubuntu", "192.0.2.10", "")
		remote := filepath.Join(".wr_"+internal.Production, "db")
		uploads := recordCloudUploads(t)

		Convey("with a bbolt file as its db file, the upload step sends that file unchanged, without "+
			"ExportStore", func() {
			exports := recordExportStoreCalls(t, "", errCloudTestExport)

			copyBoltFixture(boltFixtureSchema3, config.ManagerDBFile)

			want, err := os.ReadFile(config.ManagerDBFile)
			So(err, ShouldBeNil)

			So(bootstrapDBBackupLocation(&cloud.Provider{}, server, false), ShouldEqual, defaultDBBackupName)
			So(*uploads, ShouldHaveLength, 1)
			So((*uploads)[0].remote, ShouldEqual, remote)
			So(sha256.Sum256((*uploads)[0].content), ShouldEqual, sha256.Sum256(want))
			So(*exports, ShouldBeEmpty)
		})

		Convey("with no db file, but the store directory at db.old and the remote's backup file at db.sync "+
			"that a teardown killed between its renames left, the upload step puts db.sync back as db and "+
			"sends it unchanged", func() {
			exports := recordExportStoreCalls(t, "", errCloudTestExport)

			old := config.ManagerDBFile + ".old"
			So(os.Mkdir(old, ownerReadWriteExecute), ShouldBeNil)
			So(os.WriteFile(filepath.Join(old, "VERSION"), []byte("1"), ownerReadWrite), ShouldBeNil)
			So(os.WriteFile(config.ManagerDBFile+jobqueue.SyncedDBSuffix, []byte(cloudTestExportPayload),
				ownerReadWrite), ShouldBeNil)

			So(bootstrapDBBackupLocation(&cloud.Provider{}, server, false), ShouldEqual, defaultDBBackupName)
			So(*uploads, ShouldHaveLength, 1)
			So((*uploads)[0].remote, ShouldEqual, remote)
			So(string((*uploads)[0].content), ShouldEqual, cloudTestExportPayload)
			So(*exports, ShouldBeEmpty)

			content, err := os.ReadFile(config.ManagerDBFile)
			So(err, ShouldBeNil)
			So(string(content), ShouldEqual, cloudTestExportPayload)
			soDirHoldsOnly(dir, "db", "db.old")
			soDirHoldsOnly(old, "VERSION")
		})

		Convey("with a store directory as its db file, the upload step sends the file ExportStore made of "+
			"it to .wr_<deployment>/db, removing it afterwards", func() {
			So(os.Mkdir(config.ManagerDBFile, ownerReadWriteExecute), ShouldBeNil)

			exports := recordExportStoreCalls(t, cloudTestExportPayload, nil)

			So(bootstrapDBBackupLocation(&cloud.Provider{}, server, false), ShouldEqual, defaultDBBackupName)
			So(*exports, ShouldResemble, []string{config.ManagerDBFile})
			So(*uploads, ShouldHaveLength, 1)
			So((*uploads)[0].remote, ShouldEqual, remote)
			So(string((*uploads)[0].content), ShouldEqual, cloudTestExportPayload)
			So(filepath.Dir((*uploads)[0].local), ShouldEqual, dir)
			So(fileIsMissing((*uploads)[0].local), ShouldBeTrue)
			soDirHoldsOnly(dir, "db")
		})

		Convey("with a store directory as its db file, the export file a killed deploy left beside it and "+
			"the one a running deploy is making, the upload step removes only the killed deploy's", func() {
			So(os.Mkdir(config.ManagerDBFile, ownerReadWriteExecute), ShouldBeNil)

			stale := config.ManagerDBFile + ".export-1234"
			So(os.WriteFile(stale, []byte(cloudTestExportPayload), ownerReadWrite), ShouldBeNil)

			running, err := createExportFile(config.ManagerDBFile)
			So(err, ShouldBeNil)

			Reset(func() { _ = running.Close() })

			recordExportStoreCalls(t, cloudTestExportPayload, nil)

			So(uploadLocalDB(context.Background(), server, config.ManagerDBFile, remote), ShouldBeNil)
			So(*uploads, ShouldHaveLength, 1)
			So(fileIsMissing(stale), ShouldBeTrue)
			soDirHoldsOnly(dir, "db", filepath.Base(running.Name()))

			Convey("and once that deploy is killed, the next upload removes its file", func() {
				So(running.Close(), ShouldBeNil)

				So(uploadLocalDB(context.Background(), server, config.ManagerDBFile, remote), ShouldBeNil)
				soDirHoldsOnly(dir, "db")
			})
		})

		Convey("with a store directory as its db file and a user's file beside it whose name starts like an "+
			"export file's but is not one wr makes, removing stale exports and the upload step leave it", func() {
			So(os.Mkdir(config.ManagerDBFile, ownerReadWriteExecute), ShouldBeNil)

			names := []string{"db" + exportFileInfix, "db" + exportFileInfix + "1234.bak",
				"db" + exportFileInfix + "mine-2026-12-07.tar"}
			for _, name := range names {
				So(os.WriteFile(filepath.Join(dir, name), []byte("mine"), ownerReadWrite), ShouldBeNil)
			}

			soAllMine := func() {
				for _, name := range names {
					soFileHolds(filepath.Join(dir, name), "mine")
				}
			}

			removeStaleExports(context.Background(), config.ManagerDBFile)
			soAllMine()

			recordExportStoreCalls(t, cloudTestExportPayload, nil)

			So(uploadLocalDB(context.Background(), server, config.ManagerDBFile, remote), ShouldBeNil)
			So(*uploads, ShouldHaveLength, 1)
			soAllMine()
			soDirHoldsOnly(dir, append([]string{"db"}, names...)...)
		})

		Convey("with a store directory as its db file and a user's empty directory beside it named as an export "+
			"file wr makes, removing stale exports leaves it, as wr makes only files there", func() {
			So(os.Mkdir(config.ManagerDBFile, ownerReadWriteExecute), ShouldBeNil)

			mine := filepath.Join(dir, "db"+exportFileInfix+"1234")
			So(os.Mkdir(mine, ownerReadWriteExecute), ShouldBeNil)

			removeStaleExports(context.Background(), config.ManagerDBFile)

			info, err := os.Stat(mine)
			So(err, ShouldBeNil)
			So(info.IsDir(), ShouldBeTrue)
		})

		Convey("with a store directory as its db file, another deploy's upload step while this one uploads "+
			"leaves this one's export file", func() {
			So(os.Mkdir(config.ManagerDBFile, ownerReadWriteExecute), ShouldBeNil)

			recordExportStoreCalls(t, cloudTestExportPayload, nil)

			uploadDBFile = func(_ context.Context, _ *cloud.Server, local, _ string) error {
				removeStaleExports(context.Background(), config.ManagerDBFile)

				content, err := os.ReadFile(local)
				if err != nil {
					return err
				}

				*uploads = append(*uploads, cloudUpload{local: local, content: content})

				return nil
			}

			So(uploadLocalDB(context.Background(), server, config.ManagerDBFile, remote), ShouldBeNil)
			So(*uploads, ShouldHaveLength, 1)
			So(string((*uploads)[0].content), ShouldEqual, cloudTestExportPayload)
			soDirHoldsOnly(dir, "db")
		})

		Convey("with a store directory as its db file that ExportStore fails on, the upload step returns "+
			"its error, uploading nothing and leaving no file behind", func() {
			So(os.Mkdir(config.ManagerDBFile, ownerReadWriteExecute), ShouldBeNil)

			recordExportStoreCalls(t, "", errCloudTestExport)

			So(uploadLocalDB(context.Background(), server, config.ManagerDBFile, remote), ShouldWrap,
				errCloudTestExport)
			So(*uploads, ShouldBeEmpty)
			soDirHoldsOnly(dir, "db")
		})

		Convey("with a store directory as its db file whose export file cannot be synced once written, "+
			"the upload step returns an export error, uploading nothing and leaving no file behind", func() {
			So(os.Mkdir(config.ManagerDBFile, ownerReadWriteExecute), ShouldBeNil)

			recordExportStoreCalls(t, "", nil)

			// Closing the file the export wrote makes its sync fail, as a
			// write error the file system only reports on sync would.
			exportStore = func(_ string, w io.Writer) error {
				if _, err := io.WriteString(w, cloudTestExportPayload); err != nil {
					return err
				}

				f, ok := w.(*os.File)
				So(ok, ShouldBeTrue)

				return f.Close()
			}

			err := uploadLocalDB(context.Background(), server, config.ManagerDBFile, remote)
			So(err, ShouldWrap, os.ErrClosed)
			So(err.Error(), ShouldContainSubstring, "failed to export the local database")
			So(*uploads, ShouldBeEmpty)
			soDirHoldsOnly(dir, "db")
		})
	})
}

// recordExportStoreCalls replaces exportStore, for the rest of the test, with
// one that writes payload, or returns err if it is not nil, and appends the
// db dir it was given to the returned slice.
func recordExportStoreCalls(t *testing.T, payload string, err error) *[]string {
	t.Helper()

	oldExport := exportStore

	t.Cleanup(func() { exportStore = oldExport })

	var calls []string

	exportStore = func(dbDir string, w io.Writer) error {
		calls = append(calls, dbDir)

		if err != nil {
			return err
		}

		_, errw := io.WriteString(w, payload)

		return errw
	}

	return &calls
}

func TestCloudDeployLocalDBFailure(t *testing.T) {
	oldConfig := config
	oldCmdExit := cmdExit

	t.Cleanup(func() {
		config = oldConfig
		cmdExit = oldCmdExit

		clog.ToDefault()
	})

	cmdExit = func(code int) { panic(commandExitPanic{code: code}) }

	Convey("Given a production deployment with a local db backup location and no db file", t, func() {
		dir := t.TempDir()
		config = &internal.Config{
			Deployment:      internal.Production,
			ManagerDBFile:   filepath.Join(dir, "db"),
			ManagerDBBkFile: filepath.Join(dir, "db_bk"),
		}
		uploads := recordCloudUploads(t)
		logged := clog.ToBufferAtLevel("warn")

		Convey("and a FIFO at db.corrupt, which cannot be put back", func() {
			corrupt := config.ManagerDBFile + ".corrupt"
			So(syscall.Mkfifo(corrupt, ownerReadWrite), ShouldBeNil)

			Convey("deploying onto a server wr may have started on warns once, naming the FIFO, and uploads "+
				"nothing, without tearing the deployment down", func() {
				dbBk, toreDown, exitCode := bootstrapDBBackupLocationOnZeroProvider(true)
				So(toreDown, ShouldBeFalse)
				So(exitCode, ShouldEqual, 0)
				So(dbBk, ShouldEqual, defaultDBBackupName)
				So(*uploads, ShouldBeEmpty)
				So(logLines(logged.String()), ShouldHaveLength, 1)
				So(logged.String(), ShouldContainSubstring, corrupt)
				So(logged.String(), ShouldContainSubstring, "move it aside")
			})

			Convey("deploying onto a freshly spawned server tears the deployment down", func() {
				_, toreDown, _ := bootstrapDBBackupLocationOnZeroProvider(false)
				So(toreDown, ShouldBeTrue)
				So(*uploads, ShouldBeEmpty)
			})
		})

		Convey("and a regular file as the db file's directory, so neither the put-back nor the stat can "+
			"look in it", func() {
			parent := filepath.Join(dir, "notadir")
			So(os.WriteFile(parent, nil, ownerReadWrite), ShouldBeNil)

			config.ManagerDBFile = filepath.Join(parent, "db")

			Convey("deploying onto a server wr may have started on warns once, about the put-back, and "+
				"uploads nothing, without tearing the deployment down", func() {
				dbBk, toreDown, exitCode := bootstrapDBBackupLocationOnZeroProvider(true)
				So(toreDown, ShouldBeFalse)
				So(exitCode, ShouldEqual, 0)
				So(dbBk, ShouldEqual, defaultDBBackupName)
				So(*uploads, ShouldBeEmpty)
				So(logLines(logged.String()), ShouldHaveLength, 1)
				So(logged.String(), ShouldContainSubstring, "failed to recover the local database set aside")
				So(logged.String(), ShouldContainSubstring, syscall.ENOTDIR.Error())
			})
		})

		Convey("and a db file that is a symlink to itself, which cannot be accessed", func() {
			So(os.Symlink("db", config.ManagerDBFile), ShouldBeNil)

			Convey("deploying onto a server wr may have started on warns, naming the db file and the error, "+
				"and uploads nothing, without tearing the deployment down", func() {
				dbBk, toreDown, exitCode := bootstrapDBBackupLocationOnZeroProvider(true)
				So(toreDown, ShouldBeFalse)
				So(exitCode, ShouldEqual, 0)
				So(dbBk, ShouldEqual, defaultDBBackupName)
				So(*uploads, ShouldBeEmpty)
				So(logged.String(), ShouldContainSubstring, config.ManagerDBFile)
				So(logged.String(), ShouldContainSubstring, syscall.ELOOP.Error())
			})

			Convey("deploying onto a freshly spawned server tears the deployment down", func() {
				_, toreDown, _ := bootstrapDBBackupLocationOnZeroProvider(false)
				So(toreDown, ShouldBeTrue)
				So(*uploads, ShouldBeEmpty)
			})
		})

		Convey("and a store directory as its db file that ExportStore fails on", func() {
			So(os.Mkdir(config.ManagerDBFile, ownerReadWriteExecute), ShouldBeNil)

			recordExportStoreCalls(t, "", errCloudTestExport)

			Convey("deploying onto a server wr may have started on warns, naming the error, and uploads "+
				"nothing, without tearing the deployment down or saying it copied the database", func() {
				logged = clog.ToBufferAtLevel("info")

				dbBk, toreDown, exitCode := bootstrapDBBackupLocationOnZeroProvider(true)
				So(toreDown, ShouldBeFalse)
				So(exitCode, ShouldEqual, 0)
				So(dbBk, ShouldEqual, defaultDBBackupName)
				So(*uploads, ShouldBeEmpty)
				So(logLines(logged.String()), ShouldHaveLength, 1)
				So(logged.String(), ShouldContainSubstring, "failed to upload local database")
				So(logged.String(), ShouldContainSubstring, errCloudTestExport.Error())
			})

			Convey("deploying onto a freshly spawned server tears the deployment down", func() {
				_, toreDown, _ := bootstrapDBBackupLocationOnZeroProvider(false)
				So(toreDown, ShouldBeTrue)
				So(*uploads, ShouldBeEmpty)
			})
		})
	})
}

// bootstrapDBBackupLocationOnZeroProvider calls bootstrapDBBackupLocation
// with a zero Provider, whose TearDown panics, returning what it returned and
// what callOnZeroProvider says.
func bootstrapDBBackupLocationOnZeroProvider(wrMayHaveStarted bool) (dbBk string, toreDown bool, exitCode int) {
	toreDown, exitCode = callOnZeroProvider(func() {
		dbBk = bootstrapDBBackupLocation(&cloud.Provider{}, cloud.NewServer("ubuntu", "192.0.2.10", ""),
			wrMayHaveStarted)
	})

	return dbBk, toreDown, exitCode
}

// logLines returns the non-empty lines of logged.
func logLines(logged string) []string {
	return slices.DeleteFunc(strings.Split(logged, "\n"), func(line string) bool { return line == "" })
}

func TestCloudDeployLocalKeyFileFailure(t *testing.T) {
	oldConfig := config
	oldCmdExit := cmdExit
	oldProviderName := providerName

	t.Cleanup(func() {
		config = oldConfig
		cmdExit = oldCmdExit
		providerName = oldProviderName

		clog.ToDefault()
	})

	cmdExit = func(code int) { panic(commandExitPanic{code: code}) }
	providerName = "openstack"

	Convey("Given a local cloud key file that cannot be written, as a directory is at its path", t, func() {
		dir := t.TempDir()
		config = &internal.Config{Deployment: internal.Production, ManagerDir: dir}
		keyFile := filepath.Join(dir, "cloud_resources."+providerName+".key")
		So(os.Mkdir(keyFile, ownerReadWriteExecute), ShouldBeNil)

		logged := clog.ToBufferAtLevel("error")

		upload := func(wrMayHaveStarted bool) func() {
			return func() {
				bootstrapUploadKeyFile(&cloud.Provider{}, cloud.NewServer("ubuntu", "192.0.2.10", ""), "key",
					wrMayHaveStarted)
			}
		}

		Convey("deploying onto a server wr may have started on dies, naming the key file, without tearing "+
			"the deployment down", func() {
			toreDown, exitCode := callOnZeroProvider(upload(true))
			So(toreDown, ShouldBeFalse)
			So(exitCode, ShouldEqual, 1)
			So(logged.String(), ShouldContainSubstring, "failed to create key file "+keyFile)
		})

		Convey("deploying onto a freshly spawned server tears the deployment down", func() {
			toreDown, _ := callOnZeroProvider(upload(false))
			So(toreDown, ShouldBeTrue)
		})
	})

	Convey("Given a writable key file dir and a server whose upload fails, as it has no ssh key, so no "+
		"connection is tried", t, func() {
		config = &internal.Config{Deployment: internal.Production, ManagerDir: t.TempDir()}

		clog.ToBufferAtLevel("error")

		upload := func(wrMayHaveStarted bool) func() {
			return func() {
				bootstrapUploadKeyFile(&cloud.Provider{}, cloud.NewServer("ubuntu", "192.0.2.10", ""), "key",
					wrMayHaveStarted)
			}
		}

		Convey("deploying onto a server wr may have started on does not tear the deployment down", func() {
			toreDown, _ := callOnZeroProvider(upload(true))
			So(toreDown, ShouldBeFalse)
		})

		Convey("deploying onto a freshly spawned server tears the deployment down", func() {
			toreDown, _ := callOnZeroProvider(upload(false))
			So(toreDown, ShouldBeTrue)
		})
	})
}

// callOnZeroProvider calls run, which is given a zero Provider, whose
// TearDown panics, returning whether it tried to tear the deployment down,
// and the code it died with (0 if it did not). cmdExit must panic with a
// commandExitPanic.
func callOnZeroProvider(run func()) (toreDown bool, exitCode int) {
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}

		if exitPanic, ok := recovered.(commandExitPanic); ok {
			exitCode = exitPanic.code

			return
		}

		if !bytes.Contains(debug.Stack(), []byte("cloud.(*Provider).TearDown")) {
			panic(recovered)
		}

		toreDown = true
	}()

	run()

	return false, 0
}

func TestCloudTeardownSetsLocalDBAside(t *testing.T) {
	oldConfig := config

	t.Cleanup(func() { config = oldConfig })

	Convey("Given a local store directory db holding a file", t, func() {
		dir := t.TempDir()
		dbFile := filepath.Join(dir, "db")
		old := dbFile + ".old"
		config = &internal.Config{ManagerDBFile: dbFile, ManagerDBBkFile: cloudTestS3BackupLocation}

		So(os.Mkdir(dbFile, ownerReadWriteExecute), ShouldBeNil)
		So(os.WriteFile(filepath.Join(dbFile, cloudTestStoreMarker), []byte("store"), ownerReadWrite), ShouldBeNil)

		staleDir := func() {
			So(os.Mkdir(old, ownerReadWriteExecute), ShouldBeNil)
			So(os.WriteFile(filepath.Join(old, "stale"), []byte("stale"), ownerReadWrite), ShouldBeNil)
		}

		soSetAside := func() {
			content, err := os.ReadFile(filepath.Join(old, cloudTestStoreMarker))
			So(err, ShouldBeNil)
			So(string(content), ShouldEqual, "store")
			So(fileIsMissing(filepath.Join(old, "stale")), ShouldBeTrue)
			So(fileIsMissing(dbFile), ShouldBeTrue)
		}

		Convey("and a stale db.old directory, teardown's rename step for a local backup location makes "+
			"db.old the store directory, leaving db free for the backup file", func() {
			staleDir()

			setAside, err := freeLocalDBForBackup(dbFile)
			So(err, ShouldBeNil)
			So(setAside, ShouldBeTrue)
			soSetAside()
		})

		Convey("and a stale db.old directory holding files, teardown's rename step for an S3 backup location "+
			"makes db.old the store directory, leaving no db and logging no warning", func() {
			staleDir()

			logged := clog.ToBufferAtLevel("warn")

			defer clog.ToDefault()

			So(moveLocalDBAsideForS3(), ShouldNotBeEmpty)
			soSetAside()
			So(logged.String(), ShouldBeEmpty)
		})

		Convey("and a stale bbolt file at db.old, teardown's rename step for an S3 backup location makes "+
			"db.old the store directory, leaving no db and logging no warning", func() {
			copyBoltFixture(boltFixtureSchema3, old)

			logged := clog.ToBufferAtLevel("warn")

			defer clog.ToDefault()

			So(moveLocalDBAsideForS3(), ShouldNotBeEmpty)
			soSetAside()
			So(logged.String(), ShouldBeEmpty)
		})

		Convey("in a directory that cannot be written, teardown's rename step for an S3 backup location "+
			"warns that it could not rename the local database, adds nothing to teardown's message and "+
			"leaves db as it was", func() {
			So(os.Chmod(dir, ownerReadExecute), ShouldBeNil)

			Reset(func() { So(os.Chmod(dir, ownerReadWriteExecute), ShouldBeNil) })

			logged := clog.ToBufferAtLevel("warn")

			defer clog.ToDefault()

			So(moveLocalDBAsideForS3(), ShouldBeEmpty)
			So(logged.String(), ShouldContainSubstring, "could not rename the local database")
			soStoreDirAt(dbFile)
		})

		Convey("in a directory that cannot be searched, teardown's rename step for a local backup location "+
			"fails with the error of looking at db", func() {
			So(os.Chmod(dir, 0), ShouldBeNil)

			Reset(func() { So(os.Chmod(dir, ownerReadWriteExecute), ShouldBeNil) })

			_, err := freeLocalDBForBackup(dbFile)
			So(err, ShouldWrap, fs.ErrPermission)
		})
	})

	Convey("Given no local db and a stale db.old directory, teardown's rename step for an S3 backup "+
		"location adds nothing to teardown's message, logs no warning and leaves db.old alone", t, func() {
		dir := t.TempDir()
		dbFile := filepath.Join(dir, "db")
		config = &internal.Config{ManagerDBFile: dbFile, ManagerDBBkFile: cloudTestS3BackupLocation}

		So(os.Mkdir(dbFile+".old", ownerReadWriteExecute), ShouldBeNil)
		So(os.WriteFile(filepath.Join(dbFile+".old", "stale"), []byte("stale"), ownerReadWrite), ShouldBeNil)

		logged := clog.ToBufferAtLevel("warn")

		defer clog.ToDefault()

		So(moveLocalDBAsideForS3(), ShouldBeEmpty)
		So(logged.String(), ShouldBeEmpty)
		soDirHoldsOnly(dir, "db.old")
		soDirHoldsOnly(dbFile+".old", "stale")
	})

	Convey("Given a local bbolt file db and a stale db.old, teardown's rename step for a local backup "+
		"location leaves both alone, since the backup file replaces db as before", t, func() {
		dir := t.TempDir()
		dbFile := filepath.Join(dir, "db")

		So(os.WriteFile(dbFile, []byte("bbolt"), ownerReadWrite), ShouldBeNil)
		So(os.WriteFile(dbFile+".old", []byte("old"), ownerReadWrite), ShouldBeNil)

		setAside, err := freeLocalDBForBackup(dbFile)
		So(err, ShouldBeNil)
		So(setAside, ShouldBeFalse)

		content, err := os.ReadFile(dbFile)
		So(err, ShouldBeNil)
		So(string(content), ShouldEqual, "bbolt")

		content, err = os.ReadFile(dbFile + ".old")
		So(err, ShouldBeNil)
		So(string(content), ShouldEqual, "old")
	})
}

func TestCloudTeardownLocalDBStep(t *testing.T) {
	oldConfig := config

	t.Cleanup(func() { config = oldConfig })

	Convey("Given a local store directory db and a teardown's backup of the remote database", t, func() {
		dir := t.TempDir()
		dbFile := filepath.Join(dir, "db")

		So(os.Mkdir(dbFile, ownerReadWriteExecute), ShouldBeNil)
		So(os.WriteFile(filepath.Join(dbFile, cloudTestStoreMarker), []byte("store"), ownerReadWrite), ShouldBeNil)

		var backedUp []string

		backup := func(path string) error {
			backedUp = append(backedUp, path)

			return writingCloudTestBackup(path)
		}

		Convey("with a local backup location, the step copies the remote database through backup to db, "+
			"setting the store directory aside, and says the local database was updated", func() {
			config = &internal.Config{ManagerDBFile: dbFile, ManagerDBBkFile: filepath.Join(dir, "db_bk")}

			msg, err := teardownLocalDB(backup)
			So(err, ShouldBeNil)
			So(msg, ShouldEqual, " and local database updated")
			So(backedUp, ShouldResemble, []string{dbFile + jobqueue.SyncedDBSuffix})
			soFileHolds(dbFile, cloudTestBackupPayload)
			soStoreDirAt(dbFile + ".old")
		})

		Convey("with a local backup location and a backup that fails, the step returns its error, leaving "+
			"db the store directory", func() {
			config = &internal.Config{ManagerDBFile: dbFile, ManagerDBBkFile: filepath.Join(dir, "db_bk")}

			msg, err := teardownLocalDB(failingCloudTestBackup)
			So(err, ShouldWrap, errCloudTestBackup)
			So(msg, ShouldEqual, " and local database updated")
			soStoreDirAt(dbFile)
			soDirHoldsOnly(dir, "db")
		})

		Convey("with an S3 backup location, the step backs nothing up and moves db aside, so a local start "+
			"restores from S3, and says so", func() {
			config = &internal.Config{ManagerDBFile: dbFile, ManagerDBBkFile: cloudTestS3BackupLocation}

			msg, err := teardownLocalDB(backup)
			So(err, ShouldBeNil)
			So(msg, ShouldEqual, "; the local database will be updated from S3 if manager started locally")
			So(backedUp, ShouldBeEmpty)
			soStoreDirAt(dbFile + ".old")
			soDirHoldsOnly(dir, "db.old")
		})
	})
}

func TestCloudTeardownSyncsLocalDB(t *testing.T) {
	Convey("Given a local store directory db holding a file and a stale db.old", t, func() {
		dir := t.TempDir()
		dbFile := filepath.Join(dir, "db")
		old := dbFile + ".old"

		So(os.Mkdir(dbFile, ownerReadWriteExecute), ShouldBeNil)
		So(os.WriteFile(filepath.Join(dbFile, cloudTestStoreMarker), []byte("store"), ownerReadWrite), ShouldBeNil)
		So(os.WriteFile(old, []byte("stale"), ownerReadWrite), ShouldBeNil)

		Convey("a teardown sync whose backup fails returns its error, leaving db the store directory and "+
			"db.old as they were", func() {
			So(syncLocalDB(dbFile, failingCloudTestBackup), ShouldWrap, errCloudTestBackup)
			soStoreDirAt(dbFile)
			soFileHolds(old, "stale")
			soDirHoldsOnly(dir, "db", "db.old")
		})

		Convey("a teardown sync makes db the remote's backup file and db.old the store directory", func() {
			So(syncLocalDB(dbFile, writingCloudTestBackup), ShouldBeNil)
			soFileHolds(dbFile, cloudTestBackupPayload)
			soStoreDirAt(old)
			soDirHoldsOnly(dir, "db", "db.old")
		})

		Convey("a teardown sync whose backup file cannot be moved to db returns that error, leaving db the "+
			"store directory", func() {
			err := syncLocalDB(dbFile, func(string) error { return nil })
			So(err, ShouldWrap, fs.ErrNotExist)
			So(err.Error(), ShouldContainSubstring, "the remote database is at "+dbFile+".sync")
			soStoreDirAt(dbFile)
			soDirHoldsOnly(dir, "db")
		})

		Convey("a teardown sync that cannot set the store directory aside returns that error, naming "+
			"db.sync as where the remote database is, and leaving db and db.old as they were", func() {
			Reset(func() { So(os.Chmod(dir, ownerReadWriteExecute), ShouldBeNil) })

			err := syncLocalDB(dbFile, func(path string) error {
				if errw := writingCloudTestBackup(path); errw != nil {
					return errw
				}

				return os.Chmod(dir, ownerReadExecute)
			})
			So(err, ShouldWrap, fs.ErrPermission)
			So(err.Error(), ShouldContainSubstring, "the remote database is at "+dbFile+".sync")
			soStoreDirAt(dbFile)
			soFileHolds(old, "stale")
			soFileHolds(dbFile+".sync", cloudTestBackupPayload)
			soDirHoldsOnly(dir, "db", "db.old", "db.sync")
		})
	})

	Convey("Given no local db", t, func() {
		dir := t.TempDir()
		dbFile := filepath.Join(dir, "db")

		Convey("a teardown sync makes db the remote's backup file, leaving nothing else", func() {
			So(syncLocalDB(dbFile, writingCloudTestBackup), ShouldBeNil)
			soFileHolds(dbFile, cloudTestBackupPayload)
			soDirHoldsOnly(dir, "db")
		})
	})

	Convey("Given a local bbolt file db and a stale db.old", t, func() {
		dir := t.TempDir()
		dbFile := filepath.Join(dir, "db")

		copyBoltFixture(boltFixtureSchema3, dbFile)

		want, err := os.ReadFile(dbFile)
		So(err, ShouldBeNil)
		So(os.WriteFile(dbFile+".old", []byte("old"), ownerReadWrite), ShouldBeNil)

		Convey("a teardown sync whose backup fails returns its error, leaving db unchanged", func() {
			So(syncLocalDB(dbFile, failingCloudTestBackup), ShouldWrap, errCloudTestBackup)

			got, errr := os.ReadFile(dbFile)
			So(errr, ShouldBeNil)
			So(sha256.Sum256(got), ShouldEqual, sha256.Sum256(want))
			soFileHolds(dbFile+".old", "old")
			soDirHoldsOnly(dir, "db", "db.old")
		})

		Convey("a teardown sync replaces db with the remote's backup file, leaving db.old alone", func() {
			So(syncLocalDB(dbFile, writingCloudTestBackup), ShouldBeNil)
			soFileHolds(dbFile, cloudTestBackupPayload)
			soFileHolds(dbFile+".old", "old")
			soDirHoldsOnly(dir, "db", "db.old")
		})
	})
}

func fileIsMissing(path string) bool {
	_, err := os.Stat(path)

	return os.IsNotExist(err)
}

func processExited(done <-chan error) bool {
	if done == nil {
		return false
	}

	select {
	case <-done:
		return true
	case <-time.After(2 * time.Second):
		return false
	}
}

// soStoreDirAt asserts that path is a test's store directory, holding its
// marker.
func soStoreDirAt(path string) {
	soFileHolds(filepath.Join(path, cloudTestStoreMarker), "store")
}

// soFileHolds asserts that the file at path holds content.
func soFileHolds(path, content string) {
	got, err := os.ReadFile(path)
	So(err, ShouldBeNil)
	So(string(got), ShouldEqual, content)
}

// soDirHoldsOnly asserts that dir holds exactly the entries names.
func soDirHoldsOnly(dir string, names ...string) {
	entries, err := os.ReadDir(dir)
	So(err, ShouldBeNil)

	got := make([]string, 0, len(entries))
	for _, entry := range entries {
		got = append(got, entry.Name())
	}

	So(got, ShouldResemble, names)
}

// TestCloudSymlinkedLocalDB covers spec E7's 2026-12-07 amendment: with a
// ManagerDBFile that is a symbolic link, teardown and deploy work at the path
// it leads to, as a manager start does (spec E2), keeping the link.
func TestCloudSymlinkedLocalDB(t *testing.T) {
	oldConfig := config

	t.Cleanup(func() { config = oldConfig })

	Convey("Given a db file that is a symbolic link to a store directory in another directory", t, func() {
		dir, targetDir := t.TempDir(), t.TempDir()
		link, target := filepath.Join(dir, "db"), filepath.Join(targetDir, "target.db")

		So(os.Mkdir(target, ownerReadWriteExecute), ShouldBeNil)
		So(os.WriteFile(filepath.Join(target, cloudTestStoreMarker), []byte("store"), ownerReadWrite), ShouldBeNil)
		So(os.Symlink(target, link), ShouldBeNil)

		config = &internal.Config{
			Deployment:      internal.Production,
			ManagerDBFile:   link,
			ManagerDBBkFile: filepath.Join(dir, "db_bk"),
		}

		Convey("a teardown sync writes the remote's backup file beside the target, sets the store directory "+
			"aside there and makes the target that file, keeping the link", func() {
			var backedUp []string

			So(syncLocalDB(link, func(path string) error {
				backedUp = append(backedUp, path)

				return writingCloudTestBackup(path)
			}), ShouldBeNil)
			So(backedUp, ShouldResemble, []string{target + jobqueue.SyncedDBSuffix})
			soLinkTo(link, target)
			soFileHolds(target, cloudTestBackupPayload)
			soStoreDirAt(target + ".old")
			soDirHoldsOnly(dir, "db")
			soDirHoldsOnly(targetDir, "target.db", "target.db.old")
		})

		Convey("with a .corrupt beside the link, which teardown never touches, a teardown sync still makes the "+
			"target the remote's backup file, keeping the link and the .corrupt", func() {
			So(os.WriteFile(link+".corrupt", []byte("corrupt"), ownerReadWrite), ShouldBeNil)

			So(syncLocalDB(link, writingCloudTestBackup), ShouldBeNil)
			soLinkTo(link, target)
			soFileHolds(target, cloudTestBackupPayload)
			soStoreDirAt(target + ".old")
			soFileHolds(link+".corrupt", "corrupt")
			soDirHoldsOnly(dir, "db", "db.corrupt")
			soDirHoldsOnly(targetDir, "target.db", "target.db.old")
		})

		Convey("a teardown sync whose backup file cannot be moved to the target returns that error, putting "+
			"the store directory back at the target, keeping the link", func() {
			err := syncLocalDB(link, func(string) error { return nil })
			So(err, ShouldWrap, fs.ErrNotExist)
			So(err.Error(), ShouldContainSubstring, "the remote database is at "+target+jobqueue.SyncedDBSuffix)
			soLinkTo(link, target)
			soStoreDirAt(target)
			soDirHoldsOnly(dir, "db")
			soDirHoldsOnly(targetDir, "target.db")
		})

		Convey("teardown's rename step for an S3 backup location sets the store directory aside beside the "+
			"target, keeping the link", func() {
			config.ManagerDBBkFile = cloudTestS3BackupLocation

			So(moveLocalDBAsideForS3(), ShouldNotBeEmpty)
			soLinkTo(link, target)
			soStoreDirAt(target + ".old")
			soDirHoldsOnly(dir, "db")
			soDirHoldsOnly(targetDir, "target.db.old")
		})

		Convey("the deploy's upload step exports the store as configured, so under the lock beside the link, "+
			"making the export file beside the target, and removing one a killed deploy left there, keeping "+
			"the link", func() {
			uploads := recordCloudUploads(t)
			exports := recordExportStoreCalls(t, cloudTestExportPayload, nil)

			So(os.WriteFile(target+exportFileInfix+"3141592653", []byte("stale"), ownerReadWrite), ShouldBeNil)

			So(bootstrapDBBackupLocation(&cloud.Provider{}, cloud.NewServer("ubuntu", "192.0.2.10", ""), false),
				ShouldEqual, defaultDBBackupName)
			So(*exports, ShouldResemble, []string{link})
			So(*uploads, ShouldHaveLength, 1)
			So(string((*uploads)[0].content), ShouldEqual, cloudTestExportPayload)
			So(filepath.Dir((*uploads)[0].local), ShouldEqual, targetDir)
			soLinkTo(link, target)
			soDirHoldsOnly(dir, "db")
			soDirHoldsOnly(targetDir, "target.db")
		})

		Convey("with no store at the target, but the store directory beside it at .old and the remote's "+
			"backup file at .sync, as a teardown killed between its renames leaves, the deploy's upload step "+
			"puts the .sync file back at the target and sends it, keeping the link", func() {
			So(os.Rename(target, target+".old"), ShouldBeNil)
			So(writingCloudTestBackup(target+jobqueue.SyncedDBSuffix), ShouldBeNil)

			uploads := recordCloudUploads(t)
			exports := recordExportStoreCalls(t, "", errCloudTestExport)

			So(bootstrapDBBackupLocation(&cloud.Provider{}, cloud.NewServer("ubuntu", "192.0.2.10", ""), false),
				ShouldEqual, defaultDBBackupName)
			So(*uploads, ShouldHaveLength, 1)
			So(string((*uploads)[0].content), ShouldEqual, cloudTestBackupPayload)
			So(*exports, ShouldBeEmpty)
			soLinkTo(link, target)
			soFileHolds(target, cloudTestBackupPayload)
			soStoreDirAt(target + ".old")
			soDirHoldsOnly(dir, "db")
			soDirHoldsOnly(targetDir, "target.db", "target.db.old")
		})
	})

	Convey("Given a db file that is a symbolic link to itself, which cannot be followed", t, func() {
		dir := t.TempDir()
		link := filepath.Join(dir, "db")
		So(os.Symlink("db", link), ShouldBeNil)

		logged := clog.ToBufferAtLevel("warn")

		defer clog.ToDefault()

		Convey("a teardown sync warns, naming the error, and still writes the remote's backup file beside the "+
			"db file as configured, so a forced teardown keeps a local copy", func() {
			var backedUp []string

			err := syncLocalDB(link, func(path string) error {
				backedUp = append(backedUp, path)

				return writingCloudTestBackup(path)
			})
			So(err, ShouldWrap, syscall.ELOOP)
			So(err.Error(), ShouldContainSubstring, "the remote database is at "+link+jobqueue.SyncedDBSuffix)
			So(backedUp, ShouldResemble, []string{link + jobqueue.SyncedDBSuffix})
			So(logged.String(), ShouldContainSubstring, "could not follow the local database's symbolic link")
			So(logged.String(), ShouldContainSubstring, syscall.ELOOP.Error())
			soFileHolds(link+jobqueue.SyncedDBSuffix, cloudTestBackupPayload)
			soLinkTo(link, "db")
		})
	})

	Convey("Given a db file that is a symbolic link to a path through a regular file, which cannot be followed",
		t, func() {
			dir := t.TempDir()
			link := filepath.Join(dir, "db")
			afile := filepath.Join(t.TempDir(), "afile")
			target := filepath.Join(afile, "sub", "target.db")
			So(os.WriteFile(afile, nil, ownerReadWrite), ShouldBeNil)
			So(os.Symlink(target, link), ShouldBeNil)

			logged := clog.ToBufferAtLevel("warn")

			defer clog.ToDefault()

			Convey("a teardown sync warns, naming the db file as configured and the error, and still writes "+
				"the remote's backup file beside the db file as configured", func() {
				var backedUp []string

				err := syncLocalDB(link, func(path string) error {
					backedUp = append(backedUp, path)

					return writingCloudTestBackup(path)
				})
				So(err, ShouldWrap, syscall.ENOTDIR)
				So(err.Error(), ShouldContainSubstring, "the remote database is at "+link+jobqueue.SyncedDBSuffix)
				So(backedUp, ShouldResemble, []string{link + jobqueue.SyncedDBSuffix})
				So(logged.String(), ShouldContainSubstring, "could not follow the local database's symbolic link")
				So(logged.String(), ShouldContainSubstring, "open "+link+": "+syscall.ENOTDIR.Error())
				soFileHolds(link+jobqueue.SyncedDBSuffix, cloudTestBackupPayload)
				soLinkTo(link, target)
			})
		})

	Convey("Given a db file that is a symbolic link to a bbolt file in another directory", t, func() {
		dir, targetDir := t.TempDir(), t.TempDir()
		link, target := filepath.Join(dir, "db"), filepath.Join(targetDir, "target.db")

		copyBoltFixture(boltFixtureSchema3, target)
		So(os.Symlink(target, link), ShouldBeNil)

		Convey("a teardown sync replaces the target with the remote's backup file, keeping the link", func() {
			So(syncLocalDB(link, writingCloudTestBackup), ShouldBeNil)
			soLinkTo(link, target)
			soFileHolds(target, cloudTestBackupPayload)
			soDirHoldsOnly(dir, "db")
			soDirHoldsOnly(targetDir, "target.db")
		})
	})

	Convey("Given a db file that is a symbolic link to nothing", t, func() {
		dir, targetDir := t.TempDir(), t.TempDir()
		link, target := filepath.Join(dir, "db"), filepath.Join(targetDir, "target.db")

		So(os.Symlink(target, link), ShouldBeNil)

		Convey("a teardown sync makes the target the remote's backup file, keeping the link", func() {
			So(syncLocalDB(link, writingCloudTestBackup), ShouldBeNil)
			soLinkTo(link, target)
			soFileHolds(target, cloudTestBackupPayload)
			soDirHoldsOnly(dir, "db")
			soDirHoldsOnly(targetDir, "target.db")
		})

		Convey("teardown's rename step for an S3 backup location adds nothing to teardown's message, "+
			"keeping the link", func() {
			config = &internal.Config{ManagerDBFile: link, ManagerDBBkFile: cloudTestS3BackupLocation}

			So(moveLocalDBAsideForS3(), ShouldBeEmpty)
			soLinkTo(link, target)
			soDirHoldsOnly(dir, "db")

			entries, err := os.ReadDir(targetDir)
			So(err, ShouldBeNil)
			So(entries, ShouldBeEmpty)
		})
	})

	Convey("Given a db file that is a symbolic link whose \"..\" goes up through a missing directory, which "+
		"leads nowhere, beside a store directory its target cleans to", t, func() {
		dir := t.TempDir()
		link, store := filepath.Join(dir, "db"), filepath.Join(dir, "store")

		So(os.Mkdir(store, ownerReadWriteExecute), ShouldBeNil)
		So(os.WriteFile(filepath.Join(store, "VERSION"), []byte("1"), ownerReadWrite), ShouldBeNil)
		So(os.Symlink("missing/../store", link), ShouldBeNil)

		Convey("teardown's rename step for an S3 backup location adds nothing to teardown's message, logs no "+
			"warning, and leaves the link and the store directory", func() {
			config = &internal.Config{ManagerDBFile: link, ManagerDBBkFile: cloudTestS3BackupLocation}

			logged := clog.ToBufferAtLevel("warn")

			defer clog.ToDefault()

			So(moveLocalDBAsideForS3(), ShouldBeEmpty)
			So(logged.String(), ShouldBeEmpty)
			soLinkTo(link, "missing/../store")
			soDirHoldsOnly(dir, "db", "store")
			soDirHoldsOnly(store, "VERSION")
		})
	})
}

// writingCloudTestBackup is a teardown sync's backup that writes
// cloudTestBackupPayload to path.
func writingCloudTestBackup(path string) error {
	return os.WriteFile(path, []byte(cloudTestBackupPayload), ownerReadWrite)
}

func processIsRunning(done <-chan error) bool {
	if done == nil {
		return false
	}

	select {
	case <-done:
		return false
	default:
		return true
	}
}
