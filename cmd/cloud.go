/*******************************************************************************
 * Copyright (c) 2016-2022, 2024-2025 Genome Research Ltd.
 *
 * Author: Sendu Bala <sb10@sanger.ac.uk>
 * Author: David K Jackson <david.jackson@sanger.ac.uk>
 * Author: [Theo Barber-Bany] <theobarberbany@gmail.com>
 * Author: Ashwini Chhipa <ac55@sanger.ac.uk>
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
	"bufio"
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	"github.com/VertebrateResequencing/wr/cloud"
	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue"
	"github.com/fatih/color"
	"github.com/kardianos/osext"
	"github.com/spf13/cobra"
)

// cloudBinDir is where we will upload executables to our created cloud server;
// it needs to be somewhere that is likely to be writable on all OS images, and
// in particular not in the home dir since we may want to run commands on
// spawned servers that are running different OS images with different user.
const cloudBinDir = "/tmp"

// exportFileInfix follows a db file's name, and precedes a random part, in the
// name of the file uploadLocalDB exports a store directory to.
const exportFileInfix = ".export-"

// wrConfigFileName is the name of our main config file, which we need when we
// create on our created cloud server.
const wrConfigFileName = ".wr_config.yml"

// wrEnvFileName is the name of our environment variables file, which we need
// when we start the manager on our created cloud server.
const wrEnvFileName = ".wr_envvars"

const (
	// cloudReconnectTimeout is how long to wait when trying to reconnect to a
	// manager on an existing cloud server.
	cloudReconnectTimeout = 2 * time.Second

	// cloudManagerStartTimeout is how long to wait for the remote manager to
	// become reachable after starting it.
	cloudManagerStartTimeout = 40 * time.Second

	// cloudManagerListenWait is how long to wait for the remote manager to start
	// listening on its ports before downloading its token.
	cloudManagerListenWait = 3 * time.Second

	// defaultCloudDeployTimeout is the default value (in seconds) for the cloud
	// deploy command's --timeout flag.
	defaultCloudDeployTimeout = 15

	// defaultCloudServersTimeout is the default value (in seconds) for the cloud
	// servers command's --timeout flag.
	defaultCloudServersTimeout = int(jobqueue.ClientDefaultConnectTimeout / time.Second)

	// defaultDBBackupName is the db backup location configured on the remote
	// manager when no S3 backup location is in use.
	defaultDBBackupName = "db_bk"
)

// options for this cmd.
var (
	providerName                string
	cloudMaxServers             int
	serverKeepAlive             int
	osPrefix                    string
	osUsername                  string
	osRAM                       int
	osDisk                      int
	flavorRegex                 string
	managerFlavor               string
	flavorSets                  string
	postCreationScript          string
	preDestroyScript            string
	postDeploymentScript        string
	cloudSpawns                 int
	cloudGatewayIP              string
	cloudCIDR                   string
	cloudDNS                    string
	cloudConfigFiles            string
	forceTearDown               bool
	setDomainIP                 bool
	cloudDebug                  bool
	cloudManagerTimeoutSeconds  int
	cloudResourceNameUniquer    string
	maxManagerCores             int
	maxManagerRAM               int
	cloudServersAll             bool
	cloudServerID               string
	cloudServersConfirmDead     bool
	cloudServersAutoConfirmDead int
	cloudServersDestroy         string
)

var (
	connectToManager                   = connect
	cloudDeployFQDN                    = currentFQDN
	cloudManagerConnectRetryWait       = 500 * time.Millisecond
	displayRemoteManagerLogsForFailure = displayRemoteManagerLogs
	waitForManagerFailureDebugInput    = waitForManagerFailureDebugInputFromStdin
	teardownAfterManagerFailure        = teardown
	dieAfterManagerFailure             = die

	// exportStore and uploadDBFile are uploadLocalDB's steps.
	exportStore  = jobqueue.ExportStore
	uploadDBFile = func(ctx context.Context, server *cloud.Server, local, remote string) error {
		return server.UploadFile(ctx, local, remote)
	}
)

// cloudCmd represents the cloud command.
var cloudCmd = &cobra.Command{
	Use:   "cloud",
	Short: "Cloud infrastructure creation",
	Long: `Cloud infrastructure creation.

To run wr in the cloud, you need to create at least 1 cloud server with certain
ports open so that you can start running "wr manager" on it. From there the
manager will run your commands on additional servers spawned as demand dictates.

The cloud sub-commands make it easy to get started, interact with that remote
manager, and clean up afterwards.`,
}

// deploy sub-command brings up a "head" node in the cloud and starts a proxy
// daemon to interact with the manager we spawn there.
var cloudDeployCmd = &cobra.Command{
	Use:   "deploy",
	Short: "Deploy a manager to a cloud server",
	Long: `Start up 'wr manager' on a cloud server.

Deploy creates all the necessary cloud resources (networks, keys, security
profiles etc.) and starts a cloud server, on which 'wr manager' is run. In a
production deployment the remote manager will use a copy of the latest version
of the wr database, taken from your S3 db backup location, or if you don't use
S3, from your local filesystem. In that case deploy first writes the database
directory to a temporary file beside it, removed once uploaded, so it needs
write access to the directory holding it and free disk there about the size
of the database.

Deploy then sets up ssh forwarding in the background that lets you use the
normal wr command line utilities such as 'wr add' and view the wr website
locally, even though the manager is actually running remotely. Note that this
precludes starting wr manager locally as well. Also be aware that while 'wr add'
normally associates your current environment variables and working directory
with the cmds you want to run, with a remote deployment the working directory
defaults to /tmp, and commands will be run with the non-login environment
variables of the server the command is run on.

The --script option value can be, for example, the path to a bash script that
you want to run on any created cloud server before any commands run on them. You
might install some software for example. Note that the script is run as the user
defined by --username; if necessary, your bash script may have to prefix its
commands with 'sudo' if the command would only work as root user. Also, there is
a time limit of 15 mins for the script to run. If you're installing lots of
software, consider creating a new image instead, and using the --os option.

The --destroy_script option is similar to --script, but this script is run
before any created cloud server is destroyed as part of scaling or tearing down.
While all filesystems are synced and mounted read-only before a server is
destroyed, you might still need to run a special command to properly unmount
particular network filesystems, and --destroy_script can be used for that
purpose.

The --config_files option lets you specify comma separated arbitrary text file
paths that should be copied from your local system to any created cloud servers.
Absolute paths will be copied to the same absolute path on the server. For files
that should be transferred from your home directory to the cloud server's home
directory (which could be at different absolute paths), prefix your path with
"~/". If the local path of a file is unrelated to the remote path, separate the
paths with a colon to specify source and destination, eg.
"~/projectSpecific/.s3cfg:~/.s3cfg".
Local paths that don't exist are silently ignored.
This option is important if you want to be able to queue up commands that rely
on the --mounts option to 'wr add': you'd specify your s3 config file(s) which
contain your credentials for connecting to your s3 bucket(s).

The --max_local_cores and --max_local_memory options specify how much of the
cloud server that runs wr manager itself should also be used to run commands.
To have an uncontended manager, you could set --max_local_memory to 0, and wr
will run all commands on additional spawned cloud servers. If you don't set
--max_local_memory to 0, but do set --max_local_cores to 0, up to four 0-core
jobs will be allowed to run on the manager's server, but nothing else will. This
is useful if you don't want to waste resources or spend time spawning servers to
run trivial commands that complete near instantly.

The --on_success optional value is the path to some executable that you want to
run locally after the deployment is successful. The executable will be run with
the environment variables WR_MANAGERIP and WR_MANAGERCERTDOMAIN set to the IP
address of the cloud server that wr manager was started on and the domain you
configured as valid for your own TLS certificate respectively. Your executable
might be, for example, a bash script that updates your local DNS entries.

The --set_domain_ip option is an alternative to --on_success if your DNS is
managaged with infoblox. You will need the environment variables INFOBLOX_HOST,
INFOBLOX_USER and INFOBLOX_PASS set for this option to work. After a successful
deployment infoblox will be used to first delete all A records for your
configured WR_MANAGERCERTDOMAIN (which can't be localhost), and then create an
A record for WR_MANAGERCERTDOMAIN that points to the IP address of the cloud
server that wr manager was started on.

The --flavor_sets option lets you describe how flavors relate to hardware in
your cloud setup, and is probably only relevant to private clouds such as
OpenStack, where hardware is limited. If some flavors can only be created on a
subset of your hardware, and other flavors can only be created on a different
subset of your hardware, then you should describe those flavors as being in
different sets, using the form f1,f2;f3,f4 where f1 and f2 are in the same set
and f3 and f4 are in a different set (these names are treated as regular
expressions). Doing this will result in the following behaviour: a flavor in the
first set in your list (that matches your --flavor regex and is suitable for the
job) will be picked, but if a server of that flavor can't be created due to lack
of hardware, then a flavor from the next set in your list will be picked and
tried instead. If there is a lack of hardware in all sets, the first is tried
again.

The --mount_json option describes the remote file systems or object stores you
would like to be fuse mounted on each server that is created. See the help text
for 'wr mount' for an explanation of how to formulate the value. Be sure to
specify a fixed absolute path for the mountpoint (a sub-directory of /tmp is
recommended to avoid permission issues), and you should almost certainly enable
caching. Jobs you add can then access files from the mountpoint.
For example (all on one line): --mount_json '[{"Mount":"/tmp/mnt","Targets":
[{"Path":"mybucket/subdir","CacheDir":"/tmp/mnt_cache"}]}]'
NB: this has the standard limitations of 'wr mount' mounts, in particular each
mount on different servers will not see files created by other servers after
they have read a directory. This mount is only really suitable for reading
stable files, eg. a pre-populated singularity cache that all servers need
access to.

Deploy can work with any given --os OS image because it uploads wr to any server
it creates; your OS image does not have to have wr installed on it. The only
requirements of the OS image are that it support ssh and sftp on port 22, and
that it be a 64bit linux-like system with /proc/*/smaps, /tmp and some local
writeable disk space in the home directory. For --mounts to work, fuse-utils
must be installed, and /etc/fuse.conf should already have user_allow_other set
or at least be present and commented out (wr will enable it).

The openstack provider needs these environment variables to be set:
OS_AUTH_URL, OS_USERNAME, OS_PASSWORD and OS_REGION_NAME.
You will need additional environment variables, but these depend on the version
of OpenStack you're using. Older installs may need:
OS_TENANT_ID, OS_TENANT_NAME
Newer installs may need:
OS_PROJECT_ID or OS_PROJECT_NAME, and one of OS_DOMAIN_ID (aka
OS_PROJECT_DOMAIN_ID) or OS_DOMAIN_NAME (aka OS_USER_DOMAIN_NAME)
Depending on the install, one of OS_TENANT_ID and OS_PROJECT_ID may be required.
You might also need OS_USERID.
You can get the necessary values by logging in to your OpenStack dashboard web
interface and looking for the 'Download Openstack RC File' button. For older
installs this is in the Compute -> Access & Security, 'API Access' tab. For
newer installs it is under Project -> API Access.
Finally, you may need to add to that RC file OS_POOL_NAME to define the name
of the network to get floating IPs from (for older installs this defaults to
"nova", for newer ones it defaults to "public").
If you're concerned about security, you can immediately 'unset OS_PASSWORD'
after doing a deploy. (You'll need to set it again before doing a teardown.)

Note that when specifying the OpenStack environment variable 'OS_AUTH_URL', it
must work from within an OpenStack server running your chosen OS image. For
http:// urls, this is most likely to succeed if you use an IP address instead of
a domain name. For https:// urls you'll need a domain name, and will have to
ask your administrator for the appropriate --network_dns settings (or clouddns
config option) to use; the DNS must be able to resolve the domain name from
within OpenStack.`,
	Run: func(_ *cobra.Command, _ []string) {
		ctx := context.Background()

		if providerName == "" {
			die("--provider is required")
		}

		if osPrefix == "" {
			die("--os is required")
		}

		if osUsername == "" {
			die("--username is required")
		}

		var postCreation []byte

		if postCreationScript != "" {
			var err error

			postCreation, err = os.ReadFile(postCreationScript)
			if err != nil {
				die("--script %s could not be read: %s", postCreationScript, err)
			}
		}

		if mountJSON != "" {
			mountParseJSON(mountJSON) // just to check the sytax and fail early
		}

		if len(cloudResourceNameUniquer) > maxCloudResourceUsernameLength {
			die("--resource_name must be %d characters or less", maxCloudResourceUsernameLength)
		}

		// first we need our working directory to exist
		createWorkingDir()

		// check to see if the manager is already running (regardless of the
		// state of the pid file); we can't proxy if a manager is already up
		jq := connect(1*time.Second, true)
		if jq != nil {
			die("wr manager on port %s is already running (pid %d); please stop it before trying again.",
				config.ManagerPort, jq.ServerInfo.PID)
		}

		// we will spawn wr on the remote server we will create, which means we
		// need to know the path to ourselves in case we're not in the user's
		// $PATH
		exe, err := osext.Executable()
		if err != nil {
			die("could not get the path to wr: %s", err)
		}

		// later we will copy our server cert and key to the cloud "head node";
		// if we don't have any, generate them now
		err = internal.CheckCerts(config.ManagerCertFile, config.ManagerKeyFile)
		if err != nil {
			err = internal.GenerateCerts(config.ManagerCAFile, config.ManagerCertFile, config.ManagerKeyFile,
				config.ManagerCertDomain, internal.DefaultBitsForRootRSAKey, internal.DefualtBitsForServerRSAKey,
				crand.Reader, internal.DefaultCertFileFlags)
			if err != nil {
				die("could not generate certs: %s", err)
			}

			info("created a new key and certificate for TLS")
		}

		// get all necessary cloud resources in place
		mp, err := strconv.Atoi(config.ManagerPort)
		if err != nil {
			die("bad manager_port [%s]: %s", config.ManagerPort, err)
		}

		wp, err := strconv.Atoi(config.ManagerWeb)
		if err != nil {
			die("bad manager_web [%s]: %s", config.ManagerWeb, err)
		}

		provider, err := cloud.New(ctx, providerName, cloudResourceName(cloudResourceNameUniquer),
			filepath.Join(config.ManagerDir, "cloud_resources."+providerName))
		if err != nil {
			die("failed to connect to %s: %s", providerName, err)
		}

		info("please wait while %s resources are created...", providerName)

		err = provider.Deploy(ctx, &cloud.DeployConfig{
			RequiredPorts:  []int{22, mp, wp},
			GatewayIP:      cloudGatewayIP,
			CIDR:           cloudCIDR,
			DNSNameServers: strings.Split(cloudDNS, ","),
		})
		if err != nil {
			die("failed to create resources in %s: %s", providerName, err)
		}

		// get/spawn a "head node" server
		keyPath := filepath.Join(config.ManagerDir, "cloud_resources."+providerName+".key")
		fmPidPath := filepath.Join(config.ManagerDir, "cloud_resources."+providerName+".fm.pid")
		fwPidPath := filepath.Join(config.ManagerDir, "cloud_resources."+providerName+".fw.pid")

		var server *cloud.Server

		usingExistingServer := false
		alreadyUp := false

		servers := provider.Servers()
		for _, thisServer := range servers {
			if thisServer.Alive(ctx) {
				usingExistingServer = true
				server = thisServer
				info("using existing %s server at %s", providerName, server.IP)

				// see if this server is already running wr manager by trying
				// to re-establish our port forwarding, which may have failed
				// due to temporary networking issues
				err = startForwarding(server.IP, osUsername, keyPath, mp, fmPidPath)
				if err != nil {
					warn("could not reestablish port forwarding to server %s, port %d", server.IP, mp)
				}

				err = startForwarding(server.IP, osUsername, keyPath, wp, fwPidPath)
				if err != nil {
					warn("could not reestablish port forwarding to server %s, port %d", server.IP, wp)
				}

				jq = connect(cloudReconnectTimeout, true)
				if jq != nil {
					info("reconnected to existing wr manager on %s", sAddr(jq.ServerInfo))

					alreadyUp = true
				} else {
					cleanupDeployForwardingProcesses(fmPidPath, fwPidPath)
				}

				break
			}
		}

		if server == nil {
			info("please wait while a server is spawned on %s...", providerName)

			if managerFlavor == "" {
				managerFlavor = flavorRegex
			}

			flavor, errf := provider.CheapestServerFlavor(ctx, 1, osRAM, managerFlavor)
			if errf != nil {
				teardown(ctx, provider)
				die("failed to launch a server in %s: %s", providerName, errf)
			}

			server, errf = provider.Spawn(ctx, osPrefix, osUsername, flavor.ID, osDisk, 0*time.Second, true)
			if errf != nil {
				teardown(ctx, provider)
				die("failed to launch a server in %s: %s", providerName, errf)
			}

			errf = server.WaitUntilReady(ctx, cloudConfigFiles, postCreation)
			if errf != nil {
				teardown(ctx, provider)
				die("failed to launch a server in %s: %s", providerName, errf)
			}
		}

		if setDomainIP {
			err = internal.InfobloxSetDomainIP(config.ManagerCertDomain, server.IP)
			if err != nil {
				warn("failed to set domain IP: %s", err)

				setDomainIP = false
			} else {
				info("set IP of %s to %s", config.ManagerCertDomain, server.IP)
			}
		}

		// ssh to the server, copy over our exe, and start running wr manager
		// there
		if !alreadyUp {
			info("please wait while I start 'wr manager' on the %s server at %s...", providerName, server.IP)
			managerStartCmd := bootstrapOnRemote(provider, server, exe, mp, wp, keyPath, usingExistingServer, setDomainIP)

			// rather than daemonize and use a go ssh forwarding library or
			// implement myself using the net package, since I couldn't get them
			// to work reliably and completely, we'll just spawn ssh -L in the
			// background and keep note of the pids so we can kill them during
			// teardown
			err = startForwarding(server.IP, osUsername, keyPath, mp, fmPidPath)
			if err != nil {
				cleanupDeployForwardingProcesses(fmPidPath)
				teardown(ctx, provider)
				die("failed to set up port forwarding to %s:%d: %s", server.IP, mp, err)
			}

			err = startForwarding(server.IP, osUsername, keyPath, wp, fwPidPath)
			if err != nil {
				cleanupDeployForwardingProcesses(fmPidPath, fwPidPath)
				teardown(ctx, provider)
				die("failed to set up port forwarding to %s:%d: %s", server.IP, wp, err)
			}

			// check that we can now connect to the remote manager
			jq = connectToStartedCloudManager(cloudManagerStartTimeout)
			if jq == nil {
				handleManagerConnectFailure(provider, server, keyPath, managerStartCmd, fmPidPath, fwPidPath)
			}

			info("wr manager remotely started on %s", sAddr(jq.ServerInfo))
		}

		info("should you need to, you can ssh to this server using `ssh -i %s %s@%s`", keyPath, osUsername, server.IP)

		token, err := token()
		if err != nil {
			warn("token could not be read! [%s]", err)
		}

		info("wr's web interface can be reached locally at %s", cloudDeployWebsiteURL(ctx, jq.ServerInfo, token))

		if postDeploymentScript != "" {
			cmd := exec.Command(postDeploymentScript) // #nosec

			cmd.Env = append(os.Environ(), "WR_MANAGERIP="+server.IP, "WR_MANAGERCERTDOMAIN="+jq.ServerInfo.Host)

			err = cmd.Run()
			if err != nil {
				warn("--on_success executable [%s] failed: %s", postDeploymentScript, err)
			}
		}
	},
}

// teardown sub-command deletes all cloud resources we created and then stops
// the daemon by sending it a term signal.
var cloudTearDownCmd = &cobra.Command{
	Use:   "teardown",
	Short: "Delete all cloud resources that deploy created",
	Long: `Immediately stop the remote workflow manager, saving its state.

Deletes all cloud resources that wr created (servers, networks, keys, security
profiles etc.). (Except for any files that were saved to persistent cloud
storage.)

Note that any runners that are currently running will die, along with any
commands they were running. It is more graceful to issue 'wr manager drain'
first, and regularly rerun drain until it reports the manager is stopped, and
only then request a teardown (you'll need to add the --force option). But this
is only a good idea if you have configured wr to back up its database to S3, as
otherwise your database going forward will not reflect anything you did during
that cloud deployment.

If you don't back up to S3, the teardown command tries to copy the remote
database locally, which is only possible while the remote server is still up
and accessible. Before putting the copy in place, it moves a local database
directory at your managerdbfile to managerdbfile.old, replacing what an earlier
teardown left there. That is the local database as it was before the deploy,
so it needs free disk about the size of the database; you can delete it once
the manager has started locally on the copy.`,
	Run: func(_ *cobra.Command, _ []string) {
		ctx := context.Background()

		if providerName == "" {
			die("--provider is required")
		}

		provider, err := cloud.New(ctx, providerName, cloudResourceName(cloudResourceNameUniquer),
			filepath.Join(config.ManagerDir, "cloud_resources."+providerName))
		if err != nil {
			die("failed to connect to %s: %s", providerName, err)
		}

		headNode := provider.HeadNode()

		var headNodeKnown bool
		if headNode != nil {
			headNodeKnown = headNode.Known(ctx)
		}

		// now check if the ssh forwarding is up
		fmPidFile := filepath.Join(config.ManagerDir, "cloud_resources."+providerName+".fm.pid")
		fmPid, fmRunning := checkProcess(fmPidFile)

		// try and stop the remote manager
		noManagerMsg := "; deploy first or use --force option"
		noManagerForcedMsg := "; tearing down anyway - you may lose changes if not backing up the database to S3!"
		serverHadProblems := false

		if fmRunning {
			jq := connect(1*time.Second, true)
			if jq != nil {
				if !headNodeKnown {
					die("was able to connect to the manager, but the deployed node is reported as " +
						"non-existent; are you using the same credentials you deployed this manager with?")
				}

				syncMsg, errf := teardownLocalDB(jq.BackupDB)
				if errf != nil {
					msg := "there was an error trying to sync the remote database: " + errf.Error()
					if forceTearDown {
						warn("%s", msg+noManagerForcedMsg)
					} else {
						die("%s", msg)
					}
				}

				ok := jq.ShutdownServer()
				if ok {
					info("%s", "the remote wr manager was shut down"+syncMsg)
				} else {
					msg := "there was an error trying to shut down the remote wr manager"
					if forceTearDown {
						warn("%s", msg+noManagerForcedMsg)

						serverHadProblems = true
					} else {
						die("%s", msg)
					}
				}
			} else {
				msg := "the remote wr manager could not be connected to in order to shut it down"
				if forceTearDown {
					warn("%s", msg+noManagerForcedMsg)

					serverHadProblems = true
				} else {
					die("%s", msg+noManagerMsg)
				}
			}
		} else {
			if forceTearDown {
				warn("%s", "the deploy port forwarding is not running, so the remote manager could not be stopped"+
					noManagerForcedMsg)

				serverHadProblems = true
			} else {
				die("%s", "the deploy port forwarding is not running, so can't safely teardown"+noManagerMsg)
			}
		}

		// copy over any manager logs that got created locally (ignore errors,
		// and overwrite any existing file) *** currently missing the final
		// shutdown message doing things this way, but ok?...
		if headNodeKnown && headNode.Alive(ctx) {
			cloudLogFilePath := config.ManagerLogFile + "." + providerName

			errf := headNode.DownloadFile(context.Background(),
				filepath.Join("./.wr_"+config.Deployment, "log"), cloudLogFilePath)
			if errf != nil {
				warn("could not download the remote log file: %s", errf)
			} else {
				// display any crit lines in that log file
				if errf == nil {
					f, errf := os.Open(cloudLogFilePath)
					if errf == nil {
						explained := false

						scanner := bufio.NewScanner(f)
						for scanner.Scan() {
							line := scanner.Text()
							if strings.Contains(line, "lvl=crit") {
								if !explained {
									warn("looks like the manager on the remote server suffered critical errors:")

									explained = true
								}

								fmt.Println(line)
							}
						}

						if serverHadProblems {
							info("the remote manager log has been saved to %s", cloudLogFilePath)
						}
					}
				}
			}
		}

		// teardown cloud resources we created
		err = provider.TearDown(ctx)
		if err != nil {
			die("failed to delete the cloud resources previously created: %s", err)
		}

		err = os.Remove(filepath.Join(config.ManagerDir, "cloud_resources."+providerName+".key"))
		if err != nil {
			warn("failed to delete the cloud resources file: %s", err)
		}

		info("deleted all cloud resources previously created")

		err = os.Remove(config.ManagerTokenFile)
		if err != nil {
			warn("failed to delete the token file: %s", err)
		}

		// kill the ssh forwarders
		if fmRunning {
			err = killProcess(fmPid)
			if err == nil {
				err = os.Remove(fmPidFile)
				if err != nil && !os.IsNotExist(err) {
					warn("failed to remove the forwarder pid file %s: %s", fmPidFile, err)
				}
			}
		}

		fwPidFile := filepath.Join(config.ManagerDir, "cloud_resources."+providerName+".fw.pid")
		if fwPid, fwRunning := checkProcess(fwPidFile); fwRunning {
			err = killProcess(fwPid)
			if err == nil {
				err = os.Remove(fwPidFile)
				if err != nil && !os.IsNotExist(err) {
					warn("failed to remove the forwarder pid file %s: %s", fwPidFile, err)
				}
			}
		}
	},
}

// servers sub-command currently lets you view "server might be dead" warnings,
// and to confirm that they're dead.
var cloudServersCmd = &cobra.Command{
	Use:   "servers",
	Short: "View cloud servers that might be dead and confirm if they're dead",
	Long: `View cloud servers that might be dead and confirm if they're dead.

When running your workflow jobs, the manager may spawn cloud servers on which
the jobs can be run. If these become unresponsive, this command can be used to
see which have issues.

After investigating the servers with the appropriate tools you have that can
interegate your cloud, if the servers are definitely never going to be useable
(eg. they have been destroyed and no longer exist, or have had kernel panics),
you can use this command to confirm they are dead with --confirmdead, which
means the manager will no longer think those server resources are in use. If the
servers still exist, confirming they are dead will result in the manager trying
to destroy them.

If --confirmdead results in wr successfully destroying servers or confirming
they no longer exist, any jobs that were running on those servers (which most
likely would have reached "lost contact" status) will be killed or confirmed
dead, so that they will either become buried or retry according to their
configured number of retries. If jobs hadn't yet reached  "lost contact" status,
they will have a status of running until the time they would normally become
lost, at which point they will automatically be confirmed dead.

For situations where wr does not think a server is dead, but you know it has
issues and you wish it be destroyed, --destroy (NB: this takes a host name, not
the id of -i) will result in --confirmdead behaviour as if the host was in the
list of dead servers.`,
	Run: func(_ *cobra.Command, _ []string) {
		if cloudServersConfirmDead && (!cloudServersAll && cloudServerID == "") {
			die("in --confirmdead mode, either --all or --identifier must be specified")
		}

		if cloudServersDestroy != "" && cloudServerID != "" {
			die("in --destroy mode, you can't specify an --identifier")
		}

		if cloudServersDestroy != "" && cloudServersAll {
			die("in --destroy mode, you can't use --all")
		}

		jq := connect(time.Duration(timeoutint)*time.Second, false)
		defer func() {
			err := jq.Disconnect()
			if err != nil {
				warn("failed to disconnect: %s", err)
			}
		}()

		var (
			badServers []*jobqueue.BadServer
			killedJobs []*jobqueue.Job
			err        error
		)

		if cloudServersConfirmDead || cloudServersDestroy != "" {
			if cloudServersDestroy != "" {
				badServers, killedJobs, err = jq.DestroyCloudHost(cloudServersDestroy)
			} else {
				badServers, killedJobs, err = jq.ConfirmCloudServersDead(cloudServerID)
			}

			if err != nil {
				die("%s", err)
			}

			if len(badServers) == 0 {
				info("no cloud servers were eligible to be confirmed dead")

				return
			}

			info("these cloud servers were confirmed dead:")
		} else {
			badServers, err = jq.GetBadCloudServers()
			if err != nil {
				die("%s", err)
			}

			if len(badServers) == 0 {
				info("no cloud servers might be dead right now")

				return
			}

			info("these cloud servers might be dead:")
		}

		for _, server := range badServers {
			if !server.IsBad {
				continue
			}

			var problem string
			if server.Problem != "" {
				problem = "; " + server.Problem
			}

			fmt.Printf(" ID: %s; IP: %s; Name: %s%s\n", server.ID, server.IP, server.Name, problem)
		}

		if cloudServersConfirmDead || cloudServersDestroy != "" {
			if len(killedJobs) > 0 {
				info("confirmed that %d running or lost commands on the dead server(s) were lost:", len(killedJobs))

				for _, job := range killedJobs {
					state := string(job.State)
					if state == string(jobqueue.JobStateRunning) {
						var action string
						if job.UntilBuried <= 0 {
							action = "buried"
						} else {
							action = "retried"
						}

						state = fmt.Sprintf("%s - will be %s", state, action)
					}

					fmt.Printf(" Cmd: %s\n  (from server %s, state is now %s)\n", job.Cmd, job.HostID, state)
				}
			} else {
				info("there were no running or lost commands on the dead server(s)")
			}
		}
	},
}

func waitForManagerFailureDebugInputFromStdin() {
	var response string

	_, errs := fmt.Scanln(&response)
	if errs != nil && !strings.Contains(errs.Error(), "unexpected newline") {
		warn("failed to read your response: %s", errs)
	}
}

func cloudDeployWebsiteURL(ctx context.Context, s *jobqueue.ServerInfo, token []byte) string {
	localServer := *s
	localServer.FQDN = cloudDeployFQDN(ctx)

	return websiteURL(&localServer, token)
}

// currentFQDN returns the fully qualified domain name of the current host, or
// "localhost" or just the hostname on error.
func currentFQDN(ctx context.Context) string {
	hostname, err := os.Hostname()
	if err != nil {
		return "localhost"
	}

	fqdn, err := net.DefaultResolver.LookupCNAME(ctx, hostname)
	if err != nil {
		fqdn = hostname
	}

	return strings.TrimSuffix(fqdn, ".")
}

func connectToStartedCloudManager(wait time.Duration) *jobqueue.Client {
	deadline := time.Now().Add(wait)

	for remaining := time.Until(deadline); remaining > 0; remaining = time.Until(deadline) {
		if jq := connectToManager(remaining, true); jq != nil {
			return jq
		}

		if !sleepBeforeNextManagerConnectAttempt(deadline) {
			return nil
		}
	}

	return nil
}

func sleepBeforeNextManagerConnectAttempt(deadline time.Time) bool {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return false
	}

	sleep := cloudManagerConnectRetryWait
	if sleep <= 0 {
		sleep = time.Millisecond
	}

	if sleep > remaining {
		sleep = remaining
	}

	time.Sleep(sleep)

	return true
}

func init() {
	RootCmd.AddCommand(cloudCmd)
	cloudCmd.AddCommand(cloudDeployCmd)
	cloudCmd.AddCommand(cloudTearDownCmd)
	cloudCmd.AddCommand(cloudServersCmd)

	// flags specific to these sub-commands
	defaultConfig := internal.DefaultConfig(context.Background())

	addCloudDeployFlags(defaultConfig)
	addCloudTearDownFlags()
	addCloudServersFlags()
}

// addCloudDeployFlags registers the flags for the cloud deploy sub-command.
func addCloudDeployFlags(defaultConfig *internal.Config) {
	addCloudDeployServerFlags(defaultConfig)
	addCloudDeployNetworkFlags(defaultConfig)
}

// addCloudDeployServerFlags registers the server/OS/flavor flags for the cloud
// deploy sub-command.
func addCloudDeployServerFlags(defaultConfig *internal.Config) {
	flags := cloudDeployCmd.Flags()

	flags.StringVarP(&providerName, "provider", "p", "openstack", "['openstack'] cloud provider")
	flags.StringVar(&cloudResourceNameUniquer, "resource_name", realUsername(),
		fmt.Sprintf("name to be included when naming cloud resources (should be unique to you, max length %d)",
			maxCloudResourceUsernameLength))
	flags.StringVarP(&osPrefix, "os", "o", defaultConfig.CloudOS,
		"prefix of name, or ID, of the OS image your servers should use")
	flags.StringVarP(&osUsername, "username", "u", defaultConfig.CloudUser,
		"username needed to log in to the OS image specified by --os")
	flags.IntVarP(&osRAM, "os_ram", "r", defaultConfig.CloudRAM,
		"ram (MB) needed by the OS image specified by --os")
	flags.IntVarP(&osDisk, "os_disk", "d", defaultConfig.CloudDisk, "minimum disk (GB) for servers")
	flags.StringVarP(&flavorRegex, "flavor", "f", defaultConfig.CloudFlavor,
		"a regular expression to limit server flavors that can be automatically picked")

	defaultNote := ""
	if defaultConfig.CloudFlavorManager == "" {
		defaultNote = " (defaults to --flavor if blank)"
	}

	flags.StringVar(&managerFlavor, "manager_flavor", defaultConfig.CloudFlavorManager,
		"like --flavor, but specific to the first server created to run the manager"+defaultNote)
	flags.StringVar(&flavorSets, "flavor_sets", defaultConfig.CloudFlavorSets,
		"sets of flavors assigned to different hardware, in the form f1,f2;f3,f4")
	flags.StringVarP(&postCreationScript, "script", "s", defaultConfig.CloudScript,
		"path to a start-up script that will be run on each server created")
	flags.StringVarP(&preDestroyScript, "destroy_script", "y", defaultConfig.CloudDestroyScript,
		"path to a script that will be run on each server before destruction")
}

// addCloudDeployNetworkFlags registers the network/scaling/behaviour flags for
// the cloud deploy sub-command.
func addCloudDeployNetworkFlags(defaultConfig *internal.Config) {
	addCloudDeployScalingFlags(defaultConfig)
	addCloudDeployNetworkOnlyFlags(defaultConfig)
}

// addCloudDeployScalingFlags registers the scaling/manager-resource flags for
// the cloud deploy sub-command.
func addCloudDeployScalingFlags(defaultConfig *internal.Config) {
	flags := cloudDeployCmd.Flags()

	flags.IntVar(&cloudSpawns, "max_spawns", defaultConfig.CloudSpawns,
		"maximum number of simultaneous server spawns during scale-up")
	flags.IntVar(&maxManagerCores, "max_local_cores", -1,
		"maximum number of manager cores to use to run cmds; -1 means unlimited")
	flags.IntVar(&maxManagerRAM, "max_local_ram", -1,
		"maximum MB of manager memory to use to run cmds; -1 means unlimited")
	flags.StringVarP(&postDeploymentScript, "on_success", "x", defaultConfig.DeploySuccessScript,
		"path to a script to run locally after a successful deployment")
	flags.IntVarP(&serverKeepAlive, "keepalive", "k", defaultConfig.CloudKeepAlive,
		"how long in seconds to keep idle spawned servers alive for; 0 means forever")
	flags.IntVarP(&cloudMaxServers, "max_servers", "m", defaultConfig.CloudServers+1,
		"maximum number of servers to spawn; 0 means unlimited (default 0)")
	flags.IntVar(&cloudServersAutoConfirmDead, "auto_confirm_dead", defaultConfig.CloudAutoConfirmDead,
		"how long to wait in minutes before destroying bad servers; 0 means forever")
}

// addCloudDeployNetworkOnlyFlags registers the network/behaviour flags for the
// cloud deploy sub-command.
func addCloudDeployNetworkOnlyFlags(defaultConfig *internal.Config) {
	flags := cloudDeployCmd.Flags()

	flags.StringVar(&cloudGatewayIP, "network_gateway_ip", defaultConfig.CloudGateway,
		"gateway IP for the created subnet")
	flags.StringVar(&cloudCIDR, "network_cidr", defaultConfig.CloudCIDR, "CIDR of the created subnet")
	flags.StringVar(&cloudDNS, "network_dns", defaultConfig.CloudDNS,
		"comma separated DNS name server IPs to use in the created subnet")
	flags.StringVarP(&cloudConfigFiles, "config_files", "c", defaultConfig.CloudConfigFiles,
		"comma separated paths of config files to copy to spawned servers")
	flags.IntVarP(&cloudManagerTimeoutSeconds, "timeout", "t", defaultCloudDeployTimeout,
		"how long to wait in seconds for the manager to start up")
	flags.BoolVar(&setDomainIP, "set_domain_ip", defaultConfig.ManagerSetDomainIP,
		"on success, use infoblox to set your domain's IP")
	flags.BoolVar(&cloudDebug, "debug", false,
		"include extra debugging information in the logs, and have runners log to syslog on their machines")
	flags.StringVarP(&mountJSON, "mount_json", "j", "",
		"remote file systems to mount on all servers at bootup, in JSON format; see 'wr mount -h'")
}

// addCloudTearDownFlags registers the flags for the cloud teardown sub-command.
func addCloudTearDownFlags() {
	flags := cloudTearDownCmd.Flags()

	flags.StringVarP(&providerName, "provider", "p", "openstack", "['openstack'] cloud provider")
	flags.StringVar(&cloudResourceNameUniquer, "resource_name", realUsername(), "name you set during deploy")
	flags.BoolVarP(&forceTearDown, "force", "f", false,
		"force teardown even when the remote manager cannot be accessed")
	flags.BoolVar(&cloudDebug, "debug", false, "show details of the teardown process")
}

// addCloudServersFlags registers the flags for the cloud servers sub-command.
func addCloudServersFlags() {
	flags := cloudServersCmd.Flags()

	flags.BoolVarP(&cloudServersAll, "all", "a", false, "confirm all maybe dead servers as dead")
	flags.StringVarP(&cloudServerID, "identifier", "i", "", "identifier of a server to confirm as dead")
	flags.BoolVarP(&cloudServersConfirmDead, "confirmdead", "d", false,
		"confirm that 1 (-i) or all (-a) servers are dead [default: just list possibly dead servers]")
	flags.StringVar(&cloudServersDestroy, "destroy", "", "destroy the server with this host name")
	flags.IntVar(&timeoutint, "timeout", defaultCloudServersTimeout,
		"how long (seconds) to wait to get a reply from 'wr manager'")
}

func bootstrapOnRemote(provider *cloud.Provider, server *cloud.Server, exe string, mp int, wp int,
	keyPath string, wrMayHaveStarted bool, domainMatchesIP bool) string {
	ctx := context.Background()

	// upload ourselves to /tmp
	remoteExe := filepath.Join(cloudBinDir, "wr")

	if err := server.UploadFile(ctx, exe, remoteExe); err != nil && !wrMayHaveStarted {
		teardown(ctx, provider)
		die("failed to upload wr to the server at %s: %s", server.IP, err)
	}

	bootstrapWriteRemoteConfig(provider, server, mp, wp, wrMayHaveStarted)
	bootstrapUploadCredentials(provider, server, remoteExe, wrMayHaveStarted)
	bootstrapMountRemote(server, remoteExe)

	managerStartCmd := ""
	if !bootstrapManagerAlreadyStarted(server, remoteExe, wrMayHaveStarted) {
		managerStartCmd = startRemoteManager(provider, server, remoteExe, keyPath, wrMayHaveStarted, domainMatchesIP)
	}

	remoteTokenFile := filepath.Join("./.wr_"+config.Deployment, "client.token")

	if err := server.DownloadFile(ctx, remoteTokenFile, config.ManagerTokenFile); err != nil {
		teardown(ctx, provider)
		die("could not make a local copy of the authentication token: %s", err)
	}

	return managerStartCmd
}

func handleManagerConnectFailure(provider *cloud.Provider, server *cloud.Server,
	keyPath, mCmd string, forwarderPidPaths ...string) {
	const failureMsg = "could not talk to wr manager on server at %s after 40s"

	handleManagerFailureDebug(fmt.Sprintf(failureMsg, server.IP), server, keyPath, mCmd, "")
	cleanupDeployForwardingProcesses(forwarderPidPaths...)
	teardownAfterManagerFailure(context.Background(), provider)
	dieAfterManagerFailure(failureMsg, server.IP)
}

// isExportFileName says if name is prefix followed by the run of decimal digits
// os.CreateTemp puts in place of the "*" createExportFile gives it, and nothing
// else.
func isExportFileName(name, prefix string) bool {
	random, found := strings.CutPrefix(name, prefix)
	if !found || random == "" {
		return false
	}

	return strings.Trim(random, "0123456789") == ""
}

// bootstrapLocalDBFailure handles a problem, described by msg and a, that
// stops the local database being uploaded. A server wr may already have
// started on holds its own database and backup, so it is left running, with a
// warning; a freshly spawned one is torn down before dying.
func bootstrapLocalDBFailure(provider *cloud.Provider, wrMayHaveStarted bool, msg string, a ...any) {
	if wrMayHaveStarted {
		warn(msg+"; the server keeps its own database", a...)

		return
	}

	teardown(context.Background(), provider)
	die(msg, a...)
}

// uploadExportedStore uploads to remote on server the self-contained file
// exportStore makes of the store directory at dbFile, which is at path, making
// that file beside path (see uploadLocalDB).
func uploadExportedStore(ctx context.Context, server *cloud.Server, dbFile, path, remote string) error {
	removeStaleExports(ctx, path)

	f, err := createExportFile(path)
	if err != nil {
		return err
	}

	// f stays open, so locked, until it has been uploaded and removed. Its
	// Close error is ignored: the Sync below has already reported any write
	// error, and f is only read after that.
	defer f.Close()
	defer os.Remove(f.Name())

	// A file system such as NFS may report a write error only on Sync or
	// Close, so f is synced here, before it is uploaded, as it is not closed
	// until afterwards.
	if err = exportStore(dbFile, f); err == nil {
		err = f.Sync()
	}

	if err != nil {
		return fmt.Errorf("failed to export the local database %s: %w", dbFile, err)
	}

	return uploadDBFile(ctx, server, f.Name(), remote)
}

// bootstrapWriteRemoteConfig creates the remote wr config file, optionally
// uploading the local database first so the remote manager works on the same
// ports/domain and uses the right db backup location.
func bootstrapWriteRemoteConfig(provider *cloud.Provider, server *cloud.Server,
	mp, wp int, wrMayHaveStarted bool) {
	ctx := context.Background()

	// create a config file on the remote to have the remote wr work on the same
	// ports that we'd use locally, use the right domain, and have it use an S3
	// db backup location if configured
	dbBk := bootstrapDBBackupLocation(provider, server, wrMayHaveStarted)

	configYAML := fmt.Sprintf("managerport: \"%d\"\nmanagerweb: \"%d\"\nmanagerdbbkfile: \"%s\""+
		"\nmanagercertdomain: \"%s\"\nmanagerumask: %d\n",
		mp, wp, dbBk, config.ManagerCertDomain, config.ManagerUmask)
	if err := server.CreateFile(ctx, configYAML, wrConfigFileName); err != nil {
		teardown(ctx, provider)
		die("failed to create our config file on the server at %s: %s", server.IP, err)
	}
}

// bootstrapDBBackupLocation returns the db backup location to configure on the
// remote, uploading the local production database if needed.
func bootstrapDBBackupLocation(provider *cloud.Provider, server *cloud.Server,
	wrMayHaveStarted bool) string {
	if internal.IsRemote(config.ManagerDBBkFile) {
		return config.ManagerDBBkFile
	}

	if !config.IsProduction() {
		return defaultDBBackupName
	}

	ctx := context.Background()

	// a teardown killed between syncLocalDB's renames left the remote's
	// database at <db>.sync and no db; uploading nothing would deploy an empty
	// remote whose next teardown replaces that file
	if err := jobqueue.PutBackSetAsideDB(ctx, config.ManagerDBFile); err != nil {
		bootstrapLocalDBFailure(provider, wrMayHaveStarted,
			"failed to recover the local database set aside beside %s: %s", config.ManagerDBFile, err)

		return defaultDBBackupName
	}

	// copy over our database
	_, errf := os.Stat(config.ManagerDBFile)
	if errf != nil {
		if !os.IsNotExist(errf) {
			bootstrapLocalDBFailure(provider, wrMayHaveStarted, "failed to access the local database: %s", errf)
		}

		return defaultDBBackupName
	}

	if errf = uploadLocalDB(ctx, server, config.ManagerDBFile,
		filepath.Join("./.wr_"+config.Deployment, "db")); errf != nil {
		bootstrapLocalDBFailure(provider, wrMayHaveStarted,
			"failed to upload local database to the server at %s: %s", server.IP, errf)

		return defaultDBBackupName
	}

	info("copied local database to remote server")

	return defaultDBBackupName
}

// bootstrapUploadCredentials uploads our token (if recovering), cloud resource
// file, ssh key, and TLS cert/key/CA files to the remote server, making the
// remote wr executable along the way.
func bootstrapUploadCredentials(provider *cloud.Provider, server *cloud.Server,
	remoteExe string, wrMayHaveStarted bool) {
	ctx := context.Background()

	// copy over our token file, if we're in a recovery situation
	if _, errf := os.Stat(config.ManagerTokenFile); errf == nil {
		if errf = server.UploadFile(ctx, config.ManagerTokenFile,
			filepath.Join("./.wr_"+config.Deployment, "client.token")); errf == nil {
			info("copied existing client.token to remote server")
		}
	}

	if _, _, err := server.RunCmd(ctx, "chmod u+x "+remoteExe, false); err != nil && !wrMayHaveStarted {
		teardown(ctx, provider)
		die("failed to make remote wr executable: %s", err)
	}

	bootstrapUploadResourceFiles(provider, server, wrMayHaveStarted)
	bootstrapUploadCertFiles(provider, server, wrMayHaveStarted)
}

// bootstrapUploadResourceFiles uploads our cloud resource details and ssh key.
func bootstrapUploadResourceFiles(provider *cloud.Provider, server *cloud.Server,
	wrMayHaveStarted bool) {
	ctx := context.Background()

	// copy over our cloud resource details, including our ssh key
	cRN := cloudResourceName(cloudResourceNameUniquer)
	localResourceFile := filepath.Join(config.ManagerDir, "cloud_resources."+providerName+"."+cRN)

	remoteResourceFile := filepath.Join("./.wr_"+config.Deployment, "cloud_resources."+providerName+"."+cRN)
	if err := server.UploadFile(ctx, localResourceFile, remoteResourceFile); err != nil && !wrMayHaveStarted {
		teardown(ctx, provider)
		die("failed to upload wr cloud resources file to the server at %s: %s", server.IP, err)
	}

	chmod600OrWarn(server, remoteResourceFile)

	bootstrapUploadKeyFile(provider, server, provider.PrivateKey(), wrMayHaveStarted)
}

// bootstrapUploadCertFiles uploads our TLS cert, key and (if present) CA files.
func bootstrapUploadCertFiles(provider *cloud.Provider, server *cloud.Server, wrMayHaveStarted bool) {
	ctx := context.Background()

	// copy over our ca, cert and key files
	remoteCertFile := filepath.Join("./.wr_"+config.Deployment, "cert.pem")
	if err := server.UploadFile(ctx, config.ManagerCertFile, remoteCertFile); err != nil && !wrMayHaveStarted {
		teardown(ctx, provider)
		die("failed to upload wr manager certificate file to the server at %s: %s", server.IP, err)
	}

	remoteKeyFile := filepath.Join("./.wr_"+config.Deployment, "key.pem")
	if err := server.UploadFile(ctx, config.ManagerKeyFile, remoteKeyFile); err != nil && !wrMayHaveStarted {
		teardown(ctx, provider)
		die("failed to upload wr manager key file to the server at %s: %s", server.IP, err)
	}

	chmod600OrWarn(server, remoteCertFile)
	chmod600OrWarn(server, remoteKeyFile)

	bootstrapUploadCAFile(provider, server, wrMayHaveStarted)
}

// bootstrapUploadCAFile uploads our CA file to the server, if we have one.
func bootstrapUploadCAFile(provider *cloud.Provider, server *cloud.Server, wrMayHaveStarted bool) {
	if _, err := os.Stat(config.ManagerCAFile); err != nil {
		return
	}

	ctx := context.Background()

	remoteCAFile := filepath.Join("./.wr_"+config.Deployment, "ca.pem")
	if err := server.UploadFile(ctx, config.ManagerCAFile, remoteCAFile); err != nil && !wrMayHaveStarted {
		teardown(ctx, provider)
		die("failed to upload wr manager CA file to the server at %s: %s", server.IP, err)
	}

	chmod600OrWarn(server, remoteCAFile)
}

// bootstrapUploadKeyFile writes our ssh private key to the local key file and
// uploads that file to the server.
func bootstrapUploadKeyFile(provider *cloud.Provider, server *cloud.Server, key string,
	wrMayHaveStarted bool) {
	ctx := context.Background()
	localKeyFile := filepath.Join(config.ManagerDir, "cloud_resources."+providerName+".key")

	// this deploy's ssh port forwarding uses the local key file, and a failed
	// write can leave it truncated, so the deploy cannot carry on; a server wr
	// may already have started on is kept, as it holds its own database
	if err := os.WriteFile(localKeyFile, []byte(key), ownerReadWrite); err != nil {
		if !wrMayHaveStarted {
			teardown(ctx, provider)
		}

		die("failed to create key file %s: %s", localKeyFile, err)
	}

	remoteKeyFile := filepath.Join("./.wr_"+config.Deployment, "cloud_resources."+providerName+".key")
	if err := server.UploadFile(ctx, localKeyFile, remoteKeyFile); err != nil && !wrMayHaveStarted {
		teardown(ctx, provider)
		die("failed to upload wr cloud key file to the server at %s: %s", server.IP, err)
	}

	chmod600OrWarn(server, remoteKeyFile)
}

// chmod600OrWarn runs chmod 600 on the given remote path, warning on failure.
func chmod600OrWarn(server *cloud.Server, remotePath string) {
	ctx := context.Background()

	if _, _, err := server.RunCmd(ctx, "chmod 600 "+remotePath, false); err != nil {
		warn("failed to chmod 600 %s: %s", remotePath, err)
	}
}

// uploadLocalDB uploads the local database at dbFile to remote on server: any
// file that is not a directory unchanged, such as a bbolt file, which the
// remote manager converts on its first start, or a self-contained backup (as
// a teardown leaves), which it restores; and a store directory as the
// self-contained file exportStore makes of it, which the remote manager
// restores on its first start. That file is made
// beside dbFile, or beside the path a dbFile that is a symbolic link leads to
// (see jobqueue.ResolveDBFile), and removed once uploaded; those a killed
// deploy left there are removed first (see removeStaleExports). The store is
// exported as dbFile, as configured, so under the lock a manager on it takes.
func uploadLocalDB(ctx context.Context, server *cloud.Server, dbFile, remote string) error {
	path, err := jobqueue.ResolveDBFile(dbFile)
	if err != nil {
		return err
	}

	info, err := os.Stat(path)
	if err != nil {
		return err
	}

	if !info.IsDir() {
		return uploadDBFile(ctx, server, path, remote)
	}

	return uploadExportedStore(ctx, server, dbFile, path, remote)
}

// removeStaleExports removes each export file beside dbFile (see
// createExportFile) that no deploy holds, as a deploy killed while uploading
// leaves it. One a running deploy is making is locked, so is left, as is any
// other file whose name only starts like an export file's. It warns of any it
// cannot remove, as they waste space but stop nothing.
func removeStaleExports(ctx context.Context, dbFile string) {
	dir, prefix := filepath.Dir(dbFile), filepath.Base(dbFile)+exportFileInfix

	entries, err := os.ReadDir(dir)
	if err != nil {
		clog.Warn(ctx, "could not look for old export files", "db", dbFile, "err", err)

		return
	}

	for _, entry := range entries {
		if !isExportFileName(entry.Name(), prefix) || !entry.Type().IsRegular() {
			continue
		}

		if errr := removeUnlocked(filepath.Join(dir, entry.Name())); errr != nil {
			clog.Warn(ctx, "could not remove old export file", "err", errr)
		}
	}
}

// removeUnlocked removes the file at path if no one holds a flock on it.
func removeUnlocked(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	defer f.Close()

	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil
	}

	if err != nil {
		return err
	}

	return os.Remove(path)
}

// createExportFile creates the file uploadLocalDB exports the store directory
// at dbFile to, beside it, holding an exclusive flock on it until it is closed,
// even by the process ending, so that removeStaleExports leaves it alone. A
// file removed between being created and locked is made again.
func createExportFile(dbFile string) (*os.File, error) {
	for {
		f, err := os.CreateTemp(filepath.Dir(dbFile), filepath.Base(dbFile)+exportFileInfix+"*")
		if err != nil {
			return nil, err
		}

		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			return nil, errors.Join(err, f.Close(), os.Remove(f.Name()))
		}

		if stillNamed(f) {
			return f, nil
		}

		if err = f.Close(); err != nil {
			return nil, err
		}
	}
}

// stillNamed reports whether f's name still names f.
func stillNamed(f *os.File) bool {
	open, err := f.Stat()
	if err != nil {
		return false
	}

	named, err := os.Stat(f.Name())

	return err == nil && os.SameFile(open, named)
}

// bootstrapMountRemote fuse-mounts any configured remote filesystem on the
// server.
func bootstrapMountRemote(server *cloud.Server, remoteExe string) {
	if mountJSON == "" {
		return
	}

	ctx := context.Background()

	if _, stde, err := server.RunCmd(ctx, fmt.Sprintf("%s mount -j '%s'", remoteExe, mountJSON), false); err != nil {
		warn("failed to mount: %s\nstderr: %s\n", err, stde)
	}
}

// bootstrapManagerAlreadyStarted reports whether the remote manager is already
// running (only checked when wr may have started previously).
func bootstrapManagerAlreadyStarted(server *cloud.Server, remoteExe string, wrMayHaveStarted bool) bool {
	if !wrMayHaveStarted {
		return false
	}

	response, _, errf := server.RunCmd(context.Background(),
		fmt.Sprintf("%s manager status --deployment %s", remoteExe, config.Deployment), false)

	return errf == nil && response == "started\n"
}

// startRemoteManager writes the env vars file and starts wr manager on the
// remote server, handling and reporting any startup failure.
func startRemoteManager(provider *cloud.Provider, server *cloud.Server,
	remoteExe, keyPath string, wrMayHaveStarted, domainMatchesIP bool) string {
	bootstrapWriteEnvVars(provider, server)

	mCmd := buildManagerStartCmd(provider, server, remoteExe, wrMayHaveStarted, domainMatchesIP)

	if _, e, err := server.RunCmd(context.Background(), mCmd, false); err != nil {
		handleManagerStartFailure(provider, server, keyPath, mCmd, e)

		return mCmd
	}

	// wait a few seconds for the manager to start listening on its ports
	<-time.After(cloudManagerListenWait)

	return mCmd
}

// bootstrapWriteEnvVars creates a file on the server containing the cloud
// provider environment variables, so it can be sourced when starting wr.
func bootstrapWriteEnvVars(provider *cloud.Provider, server *cloud.Server) {
	// create a file containing all the env vars for this provider, so that
	// we can source it later
	envvars, erra := cloud.AllEnv(providerName)
	if erra != nil {
		die("failed to get needed environment variables: %s", erra)
	}

	var envvarExports strings.Builder

	for _, env := range envvars {
		val := os.Getenv(env)
		if val == "" {
			continue
		}
		// *** this is bash-like only; is that a problem?
		fmt.Fprintf(&envvarExports, "export %s=\"%s\"\n", env, val)
	}

	if err := server.CreateFile(context.Background(), envvarExports.String(), wrEnvFileName); err != nil {
		teardown(context.Background(), provider)
		die("failed to create our environment variables file on the server at %s: %s", server.IP, err)
	}

	chmod600OrWarn(server, wrEnvFileName)
}

// buildManagerStartCmd uploads the post-creation and pre-destroy scripts (if
// any) and builds the shell command used to start wr manager on the remote
// server.
func buildManagerStartCmd(provider *cloud.Provider, server *cloud.Server,
	remoteExe string, wrMayHaveStarted, domainMatchesIP bool) string {
	postCreationArg := bootstrapUploadStartScript(provider, server, postCreationScript,
		".script", " -p ", "failed to upload wr cloud script file to the server at %s: %s", wrMayHaveStarted)
	preDestroyArg := bootstrapUploadStartScript(provider, server, preDestroyScript,
		".destroy_script", " -y ", "failed to upload wr cloud destroy script file to the server at %s: %s",
		wrMayHaveStarted)

	configFilesArg := buildConfigFilesArg()
	flavorArg := buildFlavorArg()
	osDiskArg := buildOSDiskArg()
	mountsArg := buildCloudMountArg()
	debugStr := buildDebugArg()
	useCertDomainStr := buildUseCertDomainArg(domainMatchesIP)

	// get the manager running
	m := cloudMaxServers - 1

	return fmt.Sprintf("source %s && %s manager start --deployment %s -s %s -k %d -o '%s' -r %d -m %d -u %s"+
		"%s%s%s%s%s%s  --cloud_cidr '%s' --local_username '%s' --cloud_spawns %d --max_cores %d --max_ram %d "+
		"--timeout %d --cloud_auto_confirm_dead %d%s%s && rm %s",
		wrEnvFileName, remoteExe, config.Deployment, providerName, serverKeepAlive, osPrefix, osRAM, m, osUsername,
		postCreationArg, preDestroyArg, flavorArg, osDiskArg, mountsArg, configFilesArg, cloudCIDR,
		cloudResourceNameUniquer, cloudSpawns, maxManagerCores, maxManagerRAM, cloudManagerTimeoutSeconds,
		cloudServersAutoConfirmDead, useCertDomainStr, debugStr, wrEnvFileName)
}

// buildOSDiskArg builds the optional -d (os disk) manager argument.
func buildOSDiskArg() string {
	if osDisk > 0 {
		return " -d " + strconv.Itoa(osDisk)
	}

	return ""
}

// buildCloudMountArg builds the optional --cloud_mount_json manager argument.
func buildCloudMountArg() string {
	if mountJSON != "" {
		return " --cloud_mount_json '" + mountJSON + "'"
	}

	return ""
}

// buildDebugArg builds the optional debug manager arguments.
func buildDebugArg() string {
	if cloudDebug {
		return " --debug --runner_syslog"
	}

	return ""
}

// buildUseCertDomainArg builds the optional --use_cert_domain manager argument.
func buildUseCertDomainArg(domainMatchesIP bool) string {
	if domainMatchesIP {
		return " --use_cert_domain"
	}

	return ""
}

// bootstrapUploadStartScript uploads a start-up/destroy script to the server
// (if its path is set) and returns the manager command-line argument to
// reference it (empty if no script).
func bootstrapUploadStartScript(provider *cloud.Provider, server *cloud.Server,
	scriptPath, suffix, argFlag, dieMsg string, wrMayHaveStarted bool) string {
	if scriptPath == "" {
		return ""
	}

	ctx := context.Background()

	// copy over the script to the server so remote manager can use it
	remoteScriptFile := filepath.Join("./.wr_"+config.Deployment, "cloud_resources."+providerName+suffix)

	if err := server.UploadFile(ctx, scriptPath, remoteScriptFile); err != nil && !wrMayHaveStarted {
		teardown(ctx, provider)
		die(dieMsg, server.IP, err)
	}

	return argFlag + remoteScriptFile
}

// buildConfigFilesArg builds the --cloud_config_files argument, stripping any
// local file locations from the configured config file specs.
func buildConfigFilesArg() string {
	if cloudConfigFiles == "" {
		return ""
	}

	// strip any local file locations
	var remoteConfigFiles []string

	for cf := range strings.SplitSeq(cloudConfigFiles, ",") {
		parts := strings.Split(cf, ":")
		if len(parts) == configFilePathParts {
			remoteConfigFiles = append(remoteConfigFiles, parts[1])
		} else {
			remoteConfigFiles = append(remoteConfigFiles, cf)
		}
	}

	return " --cloud_config_files '" + strings.Join(remoteConfigFiles, ",") + "'"
}

// buildFlavorArg builds the flavor-related manager command-line arguments.
func buildFlavorArg() string {
	var flavorArg string
	if flavorRegex != "" {
		flavorArg = " -l '" + flavorRegex + "'"
	}

	if flavorSets != "" {
		flavorArg += " --cloud_flavor_sets '" + flavorSets + "'"
	}

	return flavorArg
}

// handleManagerStartFailure reports a failed remote manager start, displays the
// remote logs, waits for the user, then tears down and dies.
func handleManagerStartFailure(provider *cloud.Provider, server *cloud.Server,
	keyPath, mCmd, stderr string) {
	handleManagerFailureDebug("failed to start wr manager on the remote server", server, keyPath, mCmd, stderr)
	teardownAfterManagerFailure(context.Background(), provider)
	dieAfterManagerFailure("tore down following failure to start the manager remotely")
}

func handleManagerFailureDebug(reason string, server *cloud.Server, keyPath, mCmd, stderr string) {
	warn("%s", reason)

	if len(stderr) > 0 {
		color.Red(stderr)
	}

	displayRemoteManagerLogsForFailure(server)

	warn("To debug further you can try to ssh to this server using:")
	color.Magenta("ssh -i %s %s@%s", keyPath, osUsername, server.IP)

	if mCmd != "" {
		fmt.Printf("and see if you can run (checking %s afterwards):\n", "~/.wr_"+config.Deployment+"/log")
		color.Magenta(mCmd)
	}

	// now teardown and die, once the user confirms
	warn("Once you're done debugging, hit return to teardown")
	waitForManagerFailureDebugInput()
}

// teardownLocalDB is cloud teardown's step for the local database, before it
// shuts the remote manager down. With an S3 ManagerDBBkFile it moves the local
// database aside (see moveLocalDBAsideForS3), so that a local manager start
// restores the cloud's history from S3. Otherwise it copies the remote
// database, through backup (the client's BackupDB), to the local
// ManagerDBFile (see syncLocalDB), so that a local manager start has the
// history of what was run in the cloud. The gap between backing up and
// shutting down is "fine"; though some db writes may occur, the user
// obviously doesn't care about them. On recovery we won't break any
// pipelines. It returns the message to add to the teardown's and the sync's
// error; the message is the same whether or not the sync failed, as a forced
// teardown carries on past a failed sync.
func teardownLocalDB(backup func(path string) error) (string, error) {
	if internal.IsRemote(config.ManagerDBBkFile) {
		return moveLocalDBAsideForS3(), nil
	}

	return " and local database updated", syncLocalDB(config.ManagerDBFile, backup)
}

// moveLocalDBAsideForS3 moves the local database aside, at
// ManagerDBFile + ".old", so that if the manager is started locally, the
// database will be restored from S3 and have the history of what was run in the
// cloud. A ManagerDBFile that is a symbolic link is kept, and the path it leads
// to (see jobqueue.ResolveDBFile) is moved aside instead, where a manager start
// would restore. One that leads through a missing directory leads to no
// database, so there is nothing to move. It returns the message to add to the
// teardown's, or warns and returns nothing if the database could not be moved.
func moveLocalDBAsideForS3() string {
	dbFile, err := jobqueue.ResolveDBFile(config.ManagerDBFile)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}

	if err == nil {
		if _, errs := os.Stat(dbFile); os.IsNotExist(errs) {
			return ""
		}

		err = setLocalDBAside(dbFile)
	}

	if err != nil {
		warn("could not rename the local database; if the manager is started locally, it "+
			"will not be updated with the latest changes in S3! %s", err)

		return ""
	}

	return "; the local database will be updated from S3 if manager started locally"
}

// syncLocalDB makes the local database at dbFile the file backup writes, as
// the client's BackupDB does, of the remote manager's database. backup writes
// to dbFile + ".sync" first, so a failed sync leaves dbFile as it was; only
// then is a store directory at dbFile set aside (see freeLocalDBForBackup) and
// the file renamed into place, putting the directory back if that fails. A
// kill between those two renames leaves no dbFile, but loses nothing: the
// store directory is at dbFile + ".old" and the remote's at dbFile + ".sync",
// which the next local manager start opens as dbFile (spec E2 order, step 2).
// A dbFile that is a symbolic link is kept, and all of this is done at the
// path it leads to (see jobqueue.ResolveDBFile), where a manager start opens
// the store and looks for the ".sync" file. If that path cannot be found, it
// warns and syncs at dbFile as configured, as wr always did, so that a
// teardown never destroys the remote without a local copy of its database.
func syncLocalDB(dbFile string, backup func(path string) error) error {
	target, err := jobqueue.ResolveDBFile(dbFile)
	if err != nil {
		warn("could not follow the local database's symbolic link, so syncing at %s itself: %s", dbFile, err)

		target = dbFile
	}

	synced := target + jobqueue.SyncedDBSuffix

	if err = backup(synced); err != nil {
		return err
	}

	setAside, err := freeLocalDBForBackup(target)
	if err != nil {
		return fmt.Errorf("%w; the remote database is at %s", err, synced)
	}

	err = os.Rename(synced, target)
	if err == nil {
		return nil
	}

	err = fmt.Errorf("%w; the remote database is at %s", err, synced)
	if setAside {
		err = errors.Join(err, os.Rename(target+".old", target))
	}

	return err
}

// freeLocalDBForBackup moves a store directory at dbFile aside, at
// dbFile + ".old", so that a backup file can be written at dbFile, and says
// whether it did. A bbolt file there is left for the backup file to replace,
// as it always was.
func freeLocalDBForBackup(dbFile string) (bool, error) {
	info, err := os.Stat(dbFile)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	case !info.IsDir():
		return false, nil
	}

	return true, setLocalDBAside(dbFile)
}

// setLocalDBAside renames dbFile to dbFile + ".old", first removing whatever an
// earlier teardown left there, since a rename cannot replace a non-empty
// directory, nor a file with a directory.
func setLocalDBAside(dbFile string) error {
	old := dbFile + ".old"

	if err := os.RemoveAll(old); err != nil {
		return err
	}

	return os.Rename(dbFile, old)
}

// displayRemoteManagerLogs downloads the remote manager log and prints any
// non-info lines.
func displayRemoteManagerLogs(server *cloud.Server) {
	ctx := context.Background()

	// copy over any manager logs that got created locally (ignore
	// errors, and overwrite any existing file)
	cloudLogFilePath := config.ManagerLogFile + "." + providerName
	if err := server.DownloadFile(ctx, filepath.Join("./.wr_"+config.Deployment, "log"),
		cloudLogFilePath); err != nil {
		return
	}

	// display any non-info lines in that log file
	f, errf := os.Open(cloudLogFilePath)
	if errf != nil {
		return
	}
	defer internal.LogClose(ctx, f, "remote manager log", "path", cloudLogFilePath)

	printNonInfoLogLines(f)
}

// printNonInfoLogLines prints any non-info lines read from the given log
// reader, in red, with surrounding context.
func printNonInfoLogLines(f io.Reader) {
	explained := false

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, "lvl=info") {
			continue
		}

		if !explained {
			fmt.Println("")
			warn("remote manager logs:")

			explained = true
		}

		color.Red(line)
	}

	if explained {
		fmt.Println("")
	}
}

func startForwarding(serverIP, serverUser, keyFile string, port int, pidPath string) error {
	// first check if pidPath already has a pid and if that pid is alive
	if _, running := checkProcess(pidPath); running {
		// info("assuming the process with id %d is already forwarding port %d to %s:%d", pid, port, serverIP, port)
		return nil
	}

	// start ssh -L running
	sshArgs := []string{
		"-i", keyFile,
		"-o", "ExitOnForwardFailure yes",
		"-o", "UserKnownHostsFile /dev/null",
		"-o", "StrictHostKeyChecking no",
		sshForwarderFlags, fmt.Sprintf("%d:0.0.0.0:%d", port, port),
		fmt.Sprintf("%s@%s", serverUser, serverIP),
	}

	// the ssh forwarder must outlive this function, so it is intentionally not
	// tied to a context; args come from validated config.
	cmd := exec.Command("/usr/bin/ssh", sshArgs...) //nolint:noctx // detached forwarder, must outlive this call

	err := cmd.Start()
	if err != nil {
		return err
	}

	// store ssh's pid to file
	err = os.WriteFile(pidPath, []byte(strconv.Itoa(cmd.Process.Pid)), ownerReadWrite)
	if err != nil {
		return cleanupStartedForwarderAfterPidWriteError(cmd, pidPath, err)
	}

	// don't cmd.Wait(); ssh will continue running in the background after we
	// exit

	return nil
}

func cleanupDeployForwardingProcesses(pidPaths ...string) {
	for _, pidPath := range pidPaths {
		pid, running := checkProcess(pidPath)
		if running {
			errk := killProcess(pid)
			if errk != nil {
				warn("failed to kill ssh forwarder pid %d", pid)
			}
		}

		err := os.Remove(pidPath)
		if err != nil && !os.IsNotExist(err) {
			warn("failed to remove forwarder pid file %s: %s", pidPath, err)
		}
	}
}

// checkProcess reads the pid of an ssh forwarder started by startForwarding()
// from pidPath, and reports whether it is still running. A pid that is alive but
// is not such a forwarder (the kernel reused it after the forwarder died) is not
// running, so callers never kill an unrelated process.
func checkProcess(pidPath string) (pid int, running bool) {
	// read file (treat errors such as file not existing as no process)
	pidBytes, err := os.ReadFile(pidPath)
	if err != nil {
		return pid, running
	}

	// convert file contents to pid (also treating errors as no process)
	pid, err = strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		return pid, running
	}

	// see if the pid is running
	err = internal.SignalPid(pid, syscall.Signal(0))
	running = err == nil && isForwarderProcess(pid)

	return pid, running
}

// killProcess SIGKILLs pid, refusing a pid that would signal a process group.
func killProcess(pid int) error {
	return internal.SignalPid(pid, syscall.SIGKILL)
}

func teardown(ctx context.Context, p *cloud.Provider) {
	if err := p.TearDown(ctx); err != nil {
		//nolint:contextcheck // warn is an intentionally detached CLI logger
		warn("teardown failed: %s", err)
	}
}

func cleanupStartedForwarderAfterPidWriteError(cmd *exec.Cmd, pidPath string, writeErr error) error {
	killErr := cmd.Process.Kill()
	waitErr := cmd.Wait()

	if killErr == nil {
		return fmt.Errorf("write forwarder pid file %s: %w", pidPath, writeErr)
	}

	if waitErr != nil {
		return fmt.Errorf("write pid file %s: %w; kill ssh forwarder pid %d: %w; wait: %w",
			pidPath, writeErr, cmd.Process.Pid, killErr, waitErr)
	}

	return fmt.Errorf("write pid file %s: %w; kill ssh forwarder pid %d: %w",
		pidPath, writeErr, cmd.Process.Pid, killErr)
}
