# Change Log
All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](http://keepachangelog.com/) and this
project adheres to [Semantic Versioning](http://semver.org/).


## [Unreleased]
### Added
- Go API: `queue.Queue.SetReadyHook` (with `queue.ReadyHook`),
  `ReleaseWith`, `RequeueWith`, `BuryWith`, `HasReady`,
  `ReadyAddedCallbackRunning`, `RegroupReady`, `GetMany` and
  `GetRunningDataAndLeftReady`, and
  `jobqueue.Job.FailBumpsCleared` with its `jobqueue.FailBump*` bits,
  `jobqueue.Job.ModifiedReqs`, `jobqueue.Job.FailedRunReqs`,
  `jobqueue.Job.ReleasedBy` and
  `jobqueue.ServerTimings.ReqStatRefreshInterval`, and
  `jobqueue.ExportStore`, `jobqueue.ReadStore`, `jobqueue.PutBackSetAsideDB`,
  `jobqueue.ResolveDBFile` and `jobqueue.SyncedDBSuffix`.
- Go API: the package `jobqueue/wal`, which reads and writes the log format
  of the manager's database.
- Job details in JSON output (`wr status -o json` and the REST API; Go
  `jobqueue.JStatus`): `RunRAM`, `RunTime` and `RunDisk`, the memory, time
  and disk of the command's current or last run, or of its first run if it
  has not run yet, in the units of `ExpectedRAM`, `ExpectedTime` and
  `RequestedDisk`. They differ from those only between a failure and the
  next run, when those already hold the next run's size.

### Changed
- The manager keeps its database in a new format: `managerdbfile` (default `db`)
  is now a directory, and `managerdbbkfile` (default `db_bk`) a directory or an
  S3 prefix. The first `wr manager start` (or `wr manager compact`) converts an
  existing database file, and `wr manager start` and `wr manager status` show
  the conversion's progress. The conversion is one-way. It needs free disk about
  the size of the old file, which it keeps as `db.bolt-pre-<version>`,
  `<version>` being what `wr version` prints. Before the first backup, the
  manager likewise keeps an old backup file as `db_bk.bolt-pre-<version>` (on
  S3, it moves the old object to that name). Backups now copy only the files
  that changed, at most every 30 seconds. Completed commands' output, which wr
  0.37.0 to 0.37.2 kept in the database, is not converted, so a database from
  those versions no longer needs `wr manager compact` before the manager starts.
- To go back to an older wr after the conversion: stop the manager, remove
  the `db` and `db_bk` directories, rename `db.bolt-pre-<version>` to `db`
  and, if present, `db_bk.bolt-pre-<version>` to `db_bk` (for an S3 backup,
  delete the objects under the `db_bk` prefix and copy the
  `.bolt-pre-<version>` object, if present, back to the prefix's name), then
  start the older wr. You lose everything done since the conversion:
  commands added, run or completed since then are not in those files.
- The manager creates the lock file `db.lock` beside its database directory,
  so the directory holding `managerdbfile` must be writable. Give every config
  that uses one database the same `managerdbfile` path: managers reaching it by
  different paths, such as a symbolic link and its target, no longer lock each
  other out, as the lock was on the database file itself. A trailing slash
  does not make a different path: `db/` is `db`, locked by `db.lock`.
- The manager deletes or overwrites only files it wrote. `wr manager start`
  refuses a `managerdbfile` directory that holds files wr did not write and none
  of its own, naming one of them, or whose `IDENTITY` file wr did not write. It
  also refuses to restore a damaged database directory from backup while the
  directory holds a file wr did not write. In each case it leaves everything in
  place: move the file out and start the manager again. A directory or link
  under the name of one of wr's database files, in `managerdbfile` or its
  backup, likewise makes the start, every backup or a restore fail, naming it
  and leaving it in place. A restore leaves out the files in the backup that wr
  did not write, and the development wipe deletes only the files wr wrote; each
  names the rest in a warning. Recovery and backups keep `.tmp` files wr did not
  write, and name them in a warning. While a backup directory or S3 prefix holds
  a `VERSION` or `IDENTITY` that wr did not write, or holds files or directories
  wr did not write and none of its own, every backup fails, with an error logged
  at most once a minute, until those files are moved. An empty directory and
  `lost+found` hold nothing, so a backup directory holding only those, such as a
  new mount point, is a new backup. `lost+found` in the `managerdbfile`
  directory also holds nothing, so `managerdbfile` can be a new mount point, but
  wr cannot replace one: restoring it from backup, or putting back the
  `managerdbfile.sync` a cloud teardown saved, fails saying wr could not remove
  it, and leaves it in place. A start that resumes an interrupted conversion
  refuses, changing nothing, when the kept `db.bolt-pre-<version>` file is gone
  or something else is at `managerdbfile`, and says what to move or put back.
- `wr manager backup -p` now writes a tar of the database's files, which this wr
  restores when started with that file as its `managerdbfile`. An older wr
  cannot open it, so go back to an older wr with the `.bolt-pre-<version>`
  files, not with such a backup. Such a backup at `managerdbbkfile` also
  restores a missing or corrupt database, but the manager does not back up into
  it: each backup fails, saying to move it aside, and the database directory
  keeps the files those backups need until you do. `wr manager backup -p` and
  the manager must both be this version: with an older `wr` or an older
  manager, it fails with "unknown command". At most 4 backups can be fetched
  from a manager at once; another fails with "too many backups are being
  fetched from the manager; try again once one has finished".
- `wr cloud deploy` without an S3 backup location now uploads the database
  directory by first writing it to a temporary file beside it, removed once
  uploaded, so it needs write access to the directory holding `managerdbfile`
  and free disk there about the size of the database. `wr cloud teardown`
  without one now moves a local database directory to `<managerdbfile>.old`
  before putting the copy of the cloud manager's database in its place (an
  old-format database file is replaced, as before). That is the local database
  as it was before the deployment. It takes free disk about the size of the
  database, the next such teardown replaces it, and you can delete it once the
  manager has started locally on the copy.
- The `managerdbbatchdelay` and `managerdbbatchsize` config options are
  removed, as the new database format has no batched writes to tune. Config
  files that set them still load.
- The resources of a command waiting to run again after a failure are now
  worked out afresh from the failed run each time, rather than only ever
  raised. With `--override 1`, a later, lower learned value can now lower
  an earlier increase. `wr mod --override 2` on such a command now always
  returns it to the failed run's size, even if the manager had already
  raised it.
- The manager log's periodic "archive fold" line is replaced by "db writer"
  lines, one with `writer=log` for writes to the log and one with `writer=fold`
  for moving completed commands into history, and by "add wait" and "reservation
  wait" lines saying how long adds and reservations waited to be recorded on
  disk. A job is now handed out only once its reservation is recorded: the
  "reservation wait" line's `notDurable` count, which should always be 0, would
  show one handed out before that. A reservation not recorded within 10 seconds
  (less if the Go API's `jobqueue.ClientMinRequestTimeout` is under 40 seconds)
  is put back and its runner gets no job, counted as `abandoned` on that line
  and logged as "reservation not recorded on disk in time; the job was not
  handed out and is ready again", or "... and was buried as killed" for a job
  killed meanwhile.
- Some manager log warnings and errors are removed or renamed. The "reservation
  not yet recorded on disk" and "reservation handed out before it was recorded
  on disk" warnings and the "could not record a reservation on disk" error are
  gone, as a job is now handed out only once its reservation is recorded. The
  three "recovering: ... job run-state record(s)" warnings are gone, as the
  manager no longer drops run-state records. The "Database backup failed" error
  is replaced by "incremental backup failed", logged at most once a minute while
  backups keep failing. The "prefetched database" warning, logged by a start on
  NFS or after an unclean stop, is gone, as the manager no longer reads the
  whole database file when it starts.
- Backwards incompatible changes to the Go API: removed
  `jobqueue.ServerTimings.DBBatchDelay`, `DBBatchSize` and
  `ReserveWriteWait`, `jobqueue.ServerDBBatchDelay`,
  `jobqueue.ServerDBBatchSize` and `jobqueue.CompactDBFile`, and
  `jobqueue.CompactStats`'s `OutputStripped`, `JobsStripped`,
  `JobsUnreadable` and `UnreadableKeys` fields; `jobqueue.CompactDBFileStats`
  now takes the backup location (`managerdbbkfile`, "" for none) as a second
  argument.

### Fixed
Grouped by when each bug could affect you, most likely first.

#### Everyone
- `wr kick` of a command buried for using too much RAM now reruns it with
  more memory, instead of sometimes at the old size, which could bury it
  again. Kicking a command buried for any other failure after it used more
  memory than it reserved, or resuming such a command after suspending it
  while it waited to retry, now also reruns it with more memory, as a retry
  already did.
- A retry after a memory, disk or time failure no longer sometimes runs at the
  old size. `wr status` now shows the increased size while the command is
  delayed or buried.
- A memory, disk or time set with `wr mod` on a command that failed is now
  used when it next runs, instead of being raised again for that failure,
  wherever wr uses your size: with `--override` 1 or 2 for a resource you
  gave when adding the command, or when nothing has been learned for it. As
  before, a learned value still replaces your size under `--override` 0,
  and for a resource you did not give when adding the command.
- A command that failed and was taken by a runner again straight away no
  longer leaves each of its limit groups (`--limit_grps`) one command short
  until the manager restarts.
- The memory, disk and time learned for a requirements group (`--req_grp`)
  no longer include the usage of other groups whose names start with its
  name, such as `rg` and `rgz`. Learned reservations for such groups may
  change.
- A newly started runner no longer sometimes exits at once without running
  anything when commands were ready for it.
- Commands waiting behind a full limit group now pick up the memory, disk and
  time learned for their requirements group while they wait, instead of often
  running at the size known when they became ready.
- `wr status`'s note that a command which failed for another reason used
  too much RAM, and the web status page's highlight of memory, time or disk
  use beyond the reservation, now compare with what the command's latest
  run reserved. For a command waiting to run again after a failure, they
  could appear when it stayed within that reservation, or be missing when it
  did not.
- Two `wr mod` changes (or status web page edits) to the same command at
  once, each changing something that identifies it, such as its command line,
  working directory, mounts or container, no longer sometimes leave the
  command missing from `wr status -i` of its report group, and back as two
  commands after the manager restarts.

#### With large queues or many runners
Performance only.
- Adding commands, and runners taking, starting and finishing them, are
  faster, most of all on network filesystems such as NFS and with a long
  history of completed commands. The manager now appends each change to a
  log instead of rewriting parts of one large database file, and moves
  completed commands to compressed files in the background.
- Backing up the database no longer stalls the manager: each backup copies
  only the files that changed, without holding up the manager's own writes.
- `wr manager backup -p` no longer holds the whole database in memory, in
  the manager or in `wr`: the backup is now sent in pieces of at most 4MB.
- `wr manager compact` now merges the files holding completed commands and
  deletes log files whose changes it has folded in, instead of copying the
  whole database, so it no longer needs twice the database's size in free
  disk. With `managerdbbkfile` set, those log files stay until the next
  start's backup has copied them, so the backup carries on rather than being
  made again from scratch.
- Runners no longer wait for the manager's scheduling pass before they can
  take newly added, kicked or resumed commands.
- Runners asking for a command no longer wait while the manager lists every
  ready command for its scheduler, a wait that grew with the number of ready
  commands (about 2ms per 20,000).

#### If `wr status` has shown "lost contact with runner"
- A runner's late report that a command failed (a release or bury), sent
  after the manager buried the command as lost, now gets "bad job", as the
  command stays buried as lost. The manager used to acknowledge it as if it
  had been applied.

#### If the manager crashed
- A database left empty by a manager killed during its first start is now
  restored from the backup, or started new if there is none, instead of
  being started as an empty database whose next backup replaced the good
  backup.
- A runner is no longer given a command before the manager has saved that it
  gave it out. If saving took over 10 seconds, the manager gave it out
  anyway, so after a crash another runner could run the same command again
  while the first still ran it. Now it puts the command back as ready
  instead.
- A runner whose report of a failed command was saved just before a crash, but
  which never had the reply, no longer fails with "bad job" when it sends the
  report again after the restart, if another runner has taken the command on
  meanwhile.

#### If the database file was damaged
- A database file cut short, which made every `wr manager start` crash, is
  now taken as damaged and restored from the backup when this wr first
  converts it; with no backup, the start fails, leaving the file in place. A
  page of the old database file that cannot be read while converting now
  fails the start, instead of crashing, with an error saying the old file and
  the conversion are kept, and that the conversion resumes when wr is started
  again once the read problem is resolved, or how to put the old file back to
  keep using it.

#### If the manager could not be reached
- A request to the manager (from `wr` commands, runners or the Go client)
  made while the manager could not be reached, just as the same client's
  previous request would have timed out, no longer sometimes hangs for good,
  even after the manager is back, instead of failing at its own timeout.
- `wr cloud deploy` onto an existing server whose manager did not answer no
  longer destroys that server, and the database on it, when the local
  database cannot be accessed or the local copy of the cloud ssh key cannot
  be written. For the database it now warns, as it now also does when the
  local database cannot be uploaded, and leaves the server's own database in
  place; for the key it stops, leaving the server as it was.
- Cancelling the Go client's `AddAndWait` (or `client.Scheduler`'s
  `SubmitJobsAndWait`) after its wait had given up on the manager being
  unreachable now returns within about the client's timeout, with the jobs
  that finished, instead of retrying for up to the manager's retry time (24h
  by default).

#### If `managerdbfile` is a symbolic link
- `wr cloud teardown` now updates the database the link points to and keeps
  the link, instead of replacing the link with a new database file and
  leaving the one it pointed to out of date.


## [0.39.0] - 2026-10-12
### Added
- Go client API: `Context` variants of the `client.Scheduler` and
  `jobqueue.Client` request methods (such as `SubmitJobsContext`);
  `jobqueue.Client.RetryWhileManagerUnreachable`; `AddDuplicates.Resent`;
  `jobqueue.ErrResentAddSkippedComplete`;
  `jobqueue.ClientDefaultConnectTimeout`.

### Changed
- The manager now refuses to start on a database created by wr 0.37.2 or
  earlier that has never been compacted. Stop the manager, run
  `wr manager compact` once, then start it again.
- Once this version's manager has opened a database, going back to an earlier
  wr is not supported: it may re-run commands that were reserved or running
  when this version stopped.
- The Go client's `Scheduler` now rides out the manager being down, as
  runners do: calls retry, logging warnings, for up to the manager's retry
  time (24h by default) instead of failing after `Timeout`. Cancel the context
  of a `Context` variant to give up sooner. wr's own commands still fail
  fast.
- Backwards incompatible change to the Go API: `queue.ChangedCallback` takes a
  new `seq` argument.

### Fixed
Grouped by when each bug could affect you, most likely first.

#### Everyone
- A command's peak RAM no longer counts the runner's memory twice, which made
  small commands appear to use hundreds of MB. Their learned memory and
  scheduler reservations will drop.
- Cleanup no longer reports "Behaviour problems" when another run of the same
  command re-creates its directories, as happened routinely on shared
  filesystems.
- The manager drops subscriptions of exited waiting clients (`wr add --sync`,
  Go `WaitForJobs` and similar) once unpolled for 30 minutes, instead of
  keeping them until it restarts.
- The web UI's status counts could count a command twice until reloaded.
- Logged internal panics now include their stack (`panic_stack`).

#### With large queues or many runners
Performance only.
- Asking for incomplete commands by report group prefix or substring, by
  state (such as `wr status -b`), or with a limit no longer copies every
  queued command. With 570k queued, these took up to 2 minutes and several
  GB.
- `wr status -i <group> -o summary` is several times faster, using 1% of the
  memory, for a group with a long history.
- With a slow database, "not yet recorded on disk" and "slow request"
  warnings are logged at most once a minute as one "(repeated)" line, instead
  of per request.
- The manager uses less CPU scheduling many queued or limited commands, and
  allocates less memory saving commands and running cleanup (as in v0.37.2).

#### If you use the LSF scheduler
- When LSF refuses every `bsub` for some commands, the manager stops retrying
  once those commands are removed, instead of logging errors until restarted.
- A long-running manager no longer keeps memory for every runner it has used.
- Each `bsub` returns about 100ms sooner.

#### If `wr status` has shown "lost contact with runner"
- Rare: the lost runner's late report could act on another runner's new run
  of the command, leaving it running twice or marked complete while it ran.
- The command shows the exit code and memory the runner later reported.
- `wr status` shows the delayed command's real ready time (also `Ready` in
  `-o json`), not -2562047h47m16.854775808s, and its walltime stops growing.
- The manager no longer under-counts the runners it needs when the command's
  late success arrives.

#### If you stop or restart the manager
- A command that finished just before `wr manager stop` could run again after
  the restart if its runner, on a busy node, was slow to report the end.
- The manager no longer logs "unknown subscription" or "jtouch ... bad job"
  errors for clients and runners catching up after a restart.

#### If you use limit groups
- Setting a limit on a group with commands already running (`wr limit` or
  `--limit_grps name:n`) now counts them, instead of letting up to the limit
  more start.
- Rare: removing a limit as a command in the group was scheduled, or two
  simultaneous limit changes, could leave a limit enforced other than the one
  saved.

#### If you use the Go client, or a connection drops during an add
- An add that re-adds completed commands (such as `wr add --rerun`) no longer
  risks running one twice if resent after a dropped connection; it returns
  `jobqueue.ErrResentAddSkippedComplete` if any had completed.
- A resent add no longer fails as duplicate (`wr lsf bsub`'s "Duplicate
  command specified", or `ErrDuplicateJobs`).
- A `Timeout` over 60s no longer sends a request twice to a slow manager.
- A zero `Timeout` now means 2 minutes, not blocking for ever on an
  unreachable manager. After waiting through a restart, requests no longer
  fail after 1s, and `Ping` with a timeout and `Unsubscribe` no longer wait
  out their whole timeout once the manager has gone.

#### If the manager crashed
Each needed a crash (such as `kill -9`) at a bad moment.
- With thousands of runners, fewer commands are handed out before their
  reservation is on disk, so fewer run twice. Any still handed out early are
  logged at info.
- A command whose report was lost while its runner moved on is now re-run when
  that runner next contacts the manager, instead of staying running for ever,
  or having the runner and its current command killed after an hour.

#### If you use dep groups
Rare: needed an add as a dependent completed, or a crash or error mid-add.
- Adding a command to a dep group (`--dep_grps`) could fail to re-run its
  dependents (`--deps`), or hide one from `wr status -i` while its own
  dependents started.
- A runner's bury of a command sent back to wait on a new dependency is no
  longer refused.

#### If you kick, suspend or resume commands
Rare: needed another change to the same command at the same moment.
- A command a runner picked up as `wr kick` made it ready could run twice
  after a crash.
- `wr resume` during `wr suspend` could be lost after a crash.
- `wr kick` or `wr suspend` during a `wr add` re-adding the command could
  leave it with no state in `wr status`.
- `wr resume` as a runner started a command could show it as reserved.

#### Uncommon setups
- On a host with an IPv6-only listener (such as rpc.statd's), wr no longer
  suggests a manager port range including its port, and a manager given that
  port fails to start at once instead of exiting seconds later.
- With a TTR under 10s and a slow database, a command could be declared lost
  before its runner was given it. Its TTR now starts at hand-out.


## [0.38.0] - 2026-09-30
### Added
- New `--queue` and `--queues_avoid` options for `wr manager start` (and the
  `managerqueue` and `managerqueuesavoid` config options, or `WR_MANAGERQUEUE`
  and `WR_MANAGERQUEUESAVOID`) set the default queue (or queues to pick
  amongst) and the queues to avoid for commands added without their own
  `--queue` or `--queues_avoid`, with schedulers that have queues (currently
  only LSF). A command's own `--queues_avoid` replaces the default list rather
  than adding to it.
- Commands that wr runs in a directory of its own below their `--cwd` now get
  that `--cwd` in `WR_JOB_CWD`, and `wr add` run from inside such a command
  defaults `--cwd` to it. Commands added by a command therefore get a workspace
  beside their parent's rather than inside it, so the parent's cleanup can no
  longer delete their work.
- New `--container_image_user` option for `wr add` and `wr mod` (and
  `container_image_user` in JSON and REST jobs; unset it with
  `wr mod --unset_container_image_user`), to run a `--with_docker` command as
  the user the image specifies, as wr did before this release. Use it if your
  command writes to root-owned paths inside the image; files it creates in your
  working directory will then be owned by that user.
- New Go client API: `jobqueue.ConnectWithTokenFile` (and `ErrNoTokenFile`),
  for a client that reloads the manager's token file after the manager
  restarts; `jobqueue.Client.AddWithDuplicates`, which explains duplicates; and
  `WithDocker`, `WithSingularity`, `ContainerMounts` and `ContainerImageUser`
  fields on `jobqueue.JobEssence`, so it can name containerised jobs. Also
  `Queue` and `QueuesAvoid` fields on `scheduler.ConfigLSF`, for the manager's
  default queues, and `jobqueue.ServerTimings.ShutdownRunnerWait`.

### Changed
- The stdout and stderr of commands that complete successfully are no longer
  stored, so they are now empty wherever a completed command is shown: the
  status web page, `wr status -o json`, the REST API, `wr add --sync` and the
  Go APIs. Failed and buried commands keep theirs. This stops the database
  growing by up to 16KB for each successful command that prints something. Run
  `wr manager compact` once, with the manager stopped, to reclaim the space
  used by commands that completed before you upgraded.
- `--with_docker` commands now run as you instead of as the user the image
  specifies (normally root), so files they create in your working directory are
  yours, and wr's cleanup can remove them. Use `--container_image_user` for the
  old behaviour. Singularity already ran commands as you.
- `wr add` no longer gives each command `--queues_avoid interactive` itself.
  A command added without `--queues_avoid` now uses the manager's new
  `--queues_avoid` default, which is "interactive", so commands added through
  the REST API or Go client without a `queues_avoid` now avoid interactive
  queues too. `wr add --queues_avoid ''` no longer lets a command use
  interactive queues; name the queue with `--queue` instead. Commands queued
  before you upgrade keep the list they were given.
- `--container_mounts` now refuses a mount with more than one colon, such as
  `/data/opt:/opt:ro`; the supported forms are `/outside` and
  `/outside:/inside`. Docker silently mis-mounted such a spec, mounting
  `/data/opt` at `/data/opt` and dropping the target and the option. With
  `--with_singularity`, `:ro` did make the mount read-only, so if you relied on
  it you will need to drop it. Queued commands keep the mounts they were added
  with.
- `--env` (for `wr add`, `wr mod`, and JSON and REST jobs) now refuses an
  element that defines no variable: a bare name such as `--env PATH` (write
  `--env PATH=$PATH`), an element with no name such as `--env =value`, and an
  empty element, so a trailing or doubled comma (`--env "A=1,"`) is now an
  error. Check any script that builds an `--env` list by joining. Commands
  already queued with such an entry still run, with the entry ignored.
- `wr manager stop` now waits longer for a manager with a large database, to
  allow for its final backup (2 minutes plus a second for every 50MiB). If the
  manager is still running when it gives up, it now exits 1 and keeps the
  token, saying how to keep waiting or kill a hung manager, so check any script
  that stops the manager. A stopping manager now ignores (and logs) further
  SIGTERMs, so running `wr manager stop` again is safe, while a second Ctrl-C
  makes a foreground manager exit at once.
- `wr add --bsub` now implies `--cwd_matters`, so a `--bsub` command's outputs
  stay in your working directory, it gets no wr-managed TMPDIR, and
  `--change_home` has no effect on it. Give `--cwd_matters=false` to override.
- Backwards incompatible changes to the Go API:
  - `jobqueue.Job.CmdLine` and `container.PrepareCmdFile` now take the dir to
    make the command file in.
  - `container.DockerRunCmd` takes a new `imageUser` argument.
  - The `jobqueue/scheduler.Host` interface has a new `Close` method, and
    `scheduler.Scheduler.Reserved` is replaced by `ClaimForReserve`.
  - Go APIs that return a completed job, such as
    `jobqueue.Client.GetByEssence` and the `client` package's `WaitForJobs`,
    no longer return a successful job's stdout and stderr, even if you ask for
    them (see above).
- A `--with_docker` command that docker could not start (for example, because
  its image could not be pulled) is now reported with the fail reason
  "container failed to start" instead of "command exited non-zero", and
  likewise for `--with_singularity`. wr decides this from the runtime's own
  start-failure exit code, 125 for docker and 255 for singularity, so a command
  that itself exits with that code inside the container is reported the same
  way. Retry and bury behaviour is unchanged.
- Commands that can never execute are now buried instead of retried forever.
- wr no longer creates a `.hold` file in your working directory for every
  command. It could also occasionally make a command fail to start.
- `wr add` now explains its duplicate count: how many of your commands were
  already in the queue and how many had already completed, and of those, how
  many completed under the identifier you gave and how many under others (named,
  with when they last completed).
- Updated dependencies and the Go toolchain (to 1.27.1) to address potential
  security vulnerabilities.
- The manager log now reports recovery and database-upgrade progress, warns
  about slow requests, abbreviates long commands, and includes bsub and bjobs
  stderr when they fail. Normal empty adds, closed `--sync` subscriptions and
  a long-lived client's first request after a restart are no longer logged as
  errors; requests refused for a wrong token are logged as warnings.
- The help for `wr manager start --max_cores` and `--max_ram` now correctly
  says that, with the local scheduler, 0 means the whole machine, the same as
  -1.

### Fixed
- Cleanup (the default `--on_exit` behaviour) could delete data it should not
  have:
  - A command's cleanup deleted the work of commands it had added, and data
    behind live mounts in its working directory, including mounts the command
    made itself (eg. with sshfs).
  - A mount or its un-uploaded cache was deleted when named via a symlink, in a
    different case or Unicode spelling, or with a `CacheDir` resolving to the
    command's workspace.
  - A command could redirect wr's removal of its TMPDIR outside its working
    directory with a symlink.
  - A lost command's cleanup could delete the working directory of its live
    retry, which the manager could also kill.
  - A lost command's cleanup could leave empty directories behind.
- `wr manager start` could delete your database and restore an older backup
  just because it failed to open the file (for example, it was read-only, on a
  stale NFS handle, or there were too few file descriptors), losing every job
  since the backup. wr now refuses to start and reports the error, and only
  restores a backup for a database that is really damaged.
- A command whose output failed to upload to its writable mount was reported as
  a success and its output lost. It is now released for retry with an upload
  fail reason (and updating muxfys to v5.1.x means the cache is no longer
  deleted before the upload is known to have worked). Mount logs and failing
  `cleanup` or `run` behaviours are now reported in the command's stderr.
- A command no longer runs twice when the manager crashes just after starting
  it or handing it to a runner, when it exits 0 while a crashed manager is
  still down and its start report was never answered, or when the manager's
  database is slow to save its completion (as when the database's filesystem
  fills up), or when the manager crashes after it was added again with
  `wr add --rerun` (or a Go client that adds without skipping completed
  commands) while still queued or running; adding a command that is already
  queued now changes nothing about it. Runners from an older release still
  running during an upgrade can still run such a command again.
- A running command whose dep group (`--deps`) gains a new command is now left
  to finish, then run again once the new command completes, as a completed one
  would be. Before, the manager refused its runner's reports, so its success
  was never recorded and it ran again. A retry of it, if it fails, now waits
  for the new command too, this holds across a manager restart, and a runner
  repeating its success report because the database was slow no longer drops
  the command from the queue.
- A command that failed, or was buried, just before a manager crash no longer
  comes back after the restart as "running" with nothing running it, never to
  be retried. And a runner's bury of a command the manager had already given
  up on as lost (for example after `wr kill`, even if you then resumed or
  kicked it) now buries it, instead of being re-sent for a day.
- A buried command whose dep group (`--deps`) gained a command that has not
  yet completed now stays buried across a manager restart, instead of coming
  back dependent and later running by itself. It waits for the dep group only
  after you `wr retry` it.
- Stopping the manager fixes:
  - `wr manager stop` could kill a manager part-way through its shutdown,
    before it had saved its database, then report a graceful stop and delete
    its token (see Changed).
  - At LSF scale, a stopping manager could wait forever for a runner LSF still
    listed as running, so it never saved its database. It now waits at most 60
    seconds, then has LSF kill any runners that are left.
  - On a busy node, the kill sent by a clean stop (or `wr kill`) could fail to
    reach the command, which ran on and, if it exited 0, could be run again
    after the manager restarted. It is now killed promptly.
  - A manager could crash while stopping, and a manager stopped while still
    recovering could never exit.
  - `wr manager stop` could SIGTERM an unrelated process that had reused a dead
    manager's pid, and `wr cloud teardown` could SIGKILL one named by a stale
    ssh forwarder pid file. `wr manager status` now reports such a manager as
    stopped.
- `wr kill` fixes: a kill of a command that had not yet started was reported
  done but the command ran anyway; a kill could signal unrelated processes that
  had reused the command's pid; and a command whose runner took over a minute
  to finish up after a kill could be retried or buried as lost instead of
  killed.
- `~/.wr_<deployment>`, and the directories the manager makes for uploaded
  files (such as the cloud credentials `wr add --cloud_config_files` copies to
  your servers), could be made writable by other users, who could then replace
  your database, token, keys or credentials. New directories are now 0700 and
  uploaded files 0600. On start, wr takes group and other write permission off
  an existing `~/.wr_<deployment>`, and makes its `uploads` tree 0700, logging
  what it changed; check any upload directory you configured elsewhere
  yourself.
- `--monitor_docker` fixes: with a container name, and with `?` when more than
  one container appeared, wr could adopt (and so kill with your job, and charge
  its RAM to your job) a container it did not start. With `?` it now monitors
  none of them and warns. A cidfile path no longer inflates the command's peak
  RAM by reading large matching files, and a cidfile with more after the id is
  now recognised.
- `wr manager backup -p <path>` destroyed any file of yours at `<path>.tmp`.
- An upload to a named path (the Go client's `UploadFile`, or REST
  `PUT /rest/v1/upload?path=`) over a longer file left the end of the old file
  in place.
- Lost commands whose runner died could sit lost for 30 minutes or more when
  several died on one host, because the manager confirmed them dead one ssh at
  a time; it now checks all of a host's commands in one ssh. The manager also
  no longer declares a command dead, and reruns it while it is still running,
  when `ps` on its host fails. NB: the command run over ssh is now
  `echo wr-ps-batch $$; ps -o pid=,stat= -p <pid>,$$,<pid>,... 2>/dev/null || test $? -eq 1`,
  so if your `privatekeypath` key has a forced command that only allows the
  old `ps -o stat= -p <pid> 2>/dev/null || test $? -eq 1`, update it, or no
  lost command on that host will ever be confirmed dead. The example forced
  commands in the config file are unaffected.
- The manager is much faster at LSF scale and with large databases:
  - Scheduling no longer slows as a backlog of limit-blocked commands grows,
    which could stall completions and make the web UI and `wr status` time out.
  - Memory use and startup time no longer grow with the size of the dependency
    groups your commands depend on.
  - Database backups no longer stall the manager.
  - Writes to a large database no longer slow down as its free space grows. The
    list of free space is now saved only when the manager stops cleanly, so
    after a crash or a restore from backup the next start takes a few seconds
    longer to work it out again. NB: once this version has opened your manager
    database, only wr v0.11.0 or later can open it.
  - The manager starts much faster when its database is on NFS (for example, a
    7.4GB database with 120k jobs went from 24-30s to 10-14s), and
    `wr manager compact` is similarly faster.
  - Opening the status web page no longer reads every completed command in
    report groups that still have commands to run.
  - Archived jobs, and groups with no jobs left, are now freed from memory,
    where before memory grew without limit for workloads that use a new limit
    group on every run.
- A lost command that had been reserved but never started was never
  reconfirmed, and a command whose runner never reconnected after a manager
  restart was never reclaimed.
- A runner still running a command when the manager was cleanly stopped and
  started again was rejected for its old token for up to a day, holding its
  LSF slot. It now reports the command to the new manager, as after a crash, so
  a command that exited 0 is recorded as complete, not run again.
- A command's start time, as shown by `wr status` and used for its walltime
  and for learning how long commands take, is now when the runner really
  started it, not when the manager heard about it, which after a manager crash
  could be minutes later.
- A transient timeout while a runner reported that a command had started no
  longer kills the healthy command.
- At LSF scale, wr's trimming of excess runners could kill a runner that had
  just picked up a command.
- A command could run with a different command's `PATH`, a `--with_docker`
  command's `PATH` (and any other overridden value with a colon) was cut off at
  the first colon, and some of wr's own environment settings failed to apply
  when a variable was named twice. An `--env` entry with no `=` could crash
  runners over and over, blocking every command in its scheduler group.
- `--cmd_deps` did not wait for commands added with `--with_docker`,
  `--with_singularity` or `--mounts`.
- Container fixes:
  - `--with_docker` and `--with_singularity` commands broke if your working
    directory, a mount path or the TMPDIR contained a space or shell
    metacharacter, as these were not quoted.
  - `--with_singularity` now mounts your working directory in the container and
    runs your command there, as documented.
  - A `--with_docker` command whose container outlived its run (eg. the runner
    was killed) could never be retried, failing with "container name already in
    use". wr now removes its own leftover container first.
  - A wedged docker daemon could hang a finished `--with_docker` command
    forever, holding its scheduler slot.
- A runner could hang forever when a command's working directory was one of its
  own mounts, or spin at 100% CPU forever when it could not create the
  command's working directory (for example on a full disk); the latter now
  buries the command with a useful reason.
- A restarted manager could fail with `bind: address already in use` on its own
  port, or come up without its web interface, because a reconnecting local
  client could take the port. On Linux, the manager now holds its ports from
  the moment it starts.
- A manager could stall every request while writing a backup if its database
  outgrew its memory map.
- `wr` commands and runners no longer hang forever connecting to a frozen
  manager, and the manager drops connections that never complete their
  handshake.
- An empty element in `--queues_avoid` (such as a trailing comma) made wr avoid
  every LSF queue. Empty elements are now dropped from `--queues_avoid`,
  `--limit_grps` and `--modules`.
- `wr add --sync` and Go clients waiting on jobs could occasionally get back a
  buried command without its output.
- `wr mod -p` on a ready command could crash the manager or misorder its
  queue.
- `run` behaviours now get the command's own environment (including `--env`,
  its TMPDIR and the HOME from `--change_home`) instead of the runner's or
  manager's.
- A command that exited non-zero could be reported as killed by a signal, or
  as out of disk space, if the runner got a signal or found the disk full just
  as it exited.
- A long-lived Go client had every request rejected with "bad token" after the
  manager was stopped and started again; it now reloads the token file.
- In the Go client, reconnecting subscriptions (`wr add --sync`, `WaitForJobs`)
  left a copy behind on the manager each time, and `Unsubscribe` could block for
  minutes against an unresponsive manager.
- `wr status -f` (and the `-f` mode of `wr kill`, `remove`, `retry`, `suspend`
  and `resume`) now finds commands added with `--cwd_matters`.
- `wr kill -l <cmd> -c <dir>` (and other `-l` selections) now find commands
  added without `--cwd_matters`, and can match containerised commands.
- A reserved retry no longer shows the previous attempt's host, CPU time, fail
  reason and output.
- On a busy manager, the status web page could miss a command changing state
  when it opened, and a command that finished very quickly could be shown as
  running forever.
- `wr mount` now reports errors instead of exiting 0 silently when run as a
  daemon, resolves relative paths against your directory instead of `/`, and
  unmounts earlier mounts if a later one fails.
- A command added with `--change_home` can now run `wr` itself.
- The command file for a `--with_docker` or `--with_singularity` command is
  now made in the command's own TMPDIR, so a killed runner no longer leaves it
  in `/tmp`.
- A path such as `~/~wr` now means that path in your home directory, and `~`
  alone means your home directory.
- `wr limit -g <group>` now reports -1 for a group with no limit, as documented,
  instead of 9223372036854775807.
- The manager no longer falsely warns that bkill did not reclaim all excess
  runners when LSF reports a range of array elements on one line, or that the
  runners had already finished.


## [0.37.2] - 2026-09-01
### Added
- New `wr manager compact` command, which rewrites wr's database into a
  compacted copy to reclaim the free space it accumulates over its lifetime. The
  manager must be stopped, and it refuses to run if one is up.
- `wr conf` now documents the ssh check the manager makes when an LSF job loses
  contact, including how to safely restrict `privatekeypath`'s key to just that
  check with a forced command.

### Changed
- The manager now answers clients as soon as it starts, recovering its prior
  state in the background instead of before serving, so a restart with millions
  of completed commands is no longer stuck for minutes. Commands for a job that
  hasn't been recovered yet get a retryable error, and runners keep retrying.
- Manager startup and `wr add` no longer scan your completed job history, which
  could stall both for minutes.
- The manager now logs when it confirms a lost job is really dead, and when it
  fails to load your private key for that check.

### Fixed
- The default `cleanup_all` on_exit behaviour could recursively delete the
  parent of your working directory for `--cwd_matters` commands, losing your own
  files (a regression in v0.37.0). Cleanup and `run` behaviours now go through
  one place that proves the directory is one wr itself created for that command
  before anything is deleted or run there, and `--cwd_matters` commands no
  longer store cleanup behaviours they could never carry out (so they no longer
  appear in their status). Jobs already stored by v0.37.x are sanitised on read.
- Cleanup no longer deletes through a live mount into your remote storage when
  the mount point or cache is reached via a symlink.
- Commands are no longer falsely reported as having lost contact with the
  manager when it is busy at LSF scale.
- At LSF scale, wr no longer launches more runners than your limit groups allow
  when sibling groups share a group's budget, nor over-counts them.
- Complete commands no longer rerun when another command is added to a
  dependency group they depended on.
- A running command no longer loses its scheduler group when the manager
  recovers from a crash.
- The manager no longer crashes on submissions containing nil jobs, dependencies
  or behaviours, on jobs with no scheduler requirements, or on invalid nested
  job modifiers; the go client `Scheduler` now rejects or defaults these itself.
- `wr mod --on_exit` (and `--on_success`, `--on_failure`) kept only the last
  behaviour you gave per trigger and silently dropped the rest; the CLI and REST
  API also disagreed on what an empty array meant. Both now follow the same
  rule.
- `wr` could falsely report that it had no free ports, because the port checker
  held a quarter of the ephemeral range open to find a few free ones.
- Client waits that could each overrun their own timeout are now bounded:
  reconnecting to a stopping manager, `Ping`, and unsubscribing after a rejected
  replacement. A subscription arriving during shutdown could also be stranded
  for the rest of the manager's life.
- `wr status -o details` no longer reports the wrong working directory for a
  `--cwd_matters` command.


## [0.37.1] - 2026-07-09
### Fixed
- v0.37.0 needed to update existing databases, but this could timeout. Now
  upgrades with feedback and runs to completion.
- Update docker dependency to address potential security vulnerabilities.


## [0.37.0] - 2026-07-08
### Added
- New `wr suspend` and `wr resume` commands, and a "suspended" job state, to
  stop and restart scheduling of non-running commands (replacing the
  limit-group-to-0 workaround). Suspended commands are shown and filterable
  (`wr status --suspended`) in both the CLI and the web UI, and the web UI has a
  "Resume" action for suspended commands.
- You can now modify non-running incomplete commands from the status web page
  and REST API.
- The status web page and `wr status -o details` now show live peak RAM, disk
  and CPU plus the latest STDOUT/STDERR for running commands. The web page also
  shows an ssh command to reach the host a command is running on.
- The status web page now has a "Rerun" button on completed commands.
- New `wr status -o table` (`-o t`) output mode, with columns configurable via
  the `WR_STATUS_FORMAT` environment variable.
- New `wr status --recent <duration>` mode to show successful jobs that finished
  within the last duration, across all report groups.
- Log rotation for the manager and runner logs, configurable with the
  `WR_LOGSMAXSIZEMB`, `WR_LOGSMAXBACKUPS`, `WR_LOGSMAXAGEDAYS` and
  `WR_LOGSCOMPRESS` options.
- `wr status` now reports scheduler issues and bad servers (the same problems
  the web UI surfaces) as a footer.
- New `wr add --head N` option to add only the first N commands from your input,
  for quickly testing a command file.
- New `--remote_same_as_local` option for `wr add` (also settable via the
  `managerremotesameaslocal` config option / `WR_MANAGERREMOTESAMEASLOCAL`) to
  make adds to a remote manager default to your current working directory and
  environment, the same as adds to a local manager.
- The manager can expose an opt-in Go profiling endpoint by setting
  `WR_PPROF_ADDR`, useful when diagnosing production performance issues.
- The manager database batch window and size are now configurable with
  `managerdbbatchdelay` / `WR_MANAGERDBBATCHDELAY` and
  `managerdbbatchsize` / `WR_MANAGERDBBATCHSIZE`, for sites that need to tune
  throughput on high-latency storage.
- Improved non-polling method of waiting for jobs to exit, used by
  `wr add --sync` and available via the client pkg for go clients.

### Changed
- `wr status -o c` and `-o summary` are now much faster on managers with very
  many completed commands, as the counts are computed without retrieving every
  matching job.
- `wr add --deps` now waits for never-seen dep-groups and warns that typos can
  block indefinitely.
- `wr mod` is now much faster when modifying large numbers of commands.
- `make test` and `make race` now use a Go test-suite runner that keeps passing
  output concise, shows clearer failure context, reports package-level
  pass/skip summaries, and shows live progress in an interactive terminal.

### Fixed
- A command added with `--rerun` that has incomplete dependencies now waits for
  them, instead of running immediately or being skipped as a duplicate.
- A command that failed for some other reason but happened to exceed its memory
  estimate is no longer misreported as having been killed for using too much
  RAM; the real failure reason is now given (with the high memory use noted),
  and the expected memory is still raised for later retries when automatic
  resource learning is allowed.
- Bulk adds of many dependent commands no longer miscount persisted live
  commands as duplicates; the missing commands are requeued and counted as newly
  added, and status details show which dependency group they are waiting for.
- Quick, sub-second commands no longer report identical start and end times.
- The status web page now reconnects and resynchronises automatically if it
  loses contact with the manager, instead of needing a manual refresh.
- The status web page now keeps live counts authoritative during high update
  rates.
- Fixed a reserved-quota leak in cloud/OpenStack mode when the configured OS
  image was unavailable, which could exhaust quota and eventually lock up the
  manager.
- Updated all dependencies to address potential security vulnerabilities.


## [0.36.5] - 2026-03-04
### Added
- New go client `Scheduler` method
  `GetLastCompletionTimeByRepGroup(repgroup, match)`

## [0.36.4] - 2026-03-03
### Added
- New go client `Scheduler` methods:
  - `FindIncompleteJobsByRepGroup(repgroup, match)`
  - `FindIncompleteJobsByRepGroupAndState(repgroup, match, state)`
- New rep-group match modes for go API consumers via `jobqueue.RepGroupMatch`
  (`exact`, `substr`, `prefix`, `suffix`).
- New `jobqueue.Client` methods:
  - `GetByRepGroupMatch(repgroup, match, limit, state, getStd, getEnv)`
  - `GetIncompleteByRepGroupMatch(repgroup, match, limit, state, getStd, getEnv)`

### Changed
- Rep-group filtering for go-client lookup helpers is now done server-side,
  including prefix/suffix/incomplete queries, instead of client-side
  post-filtering, for increased performance.


## [0.36.3] - 2026-01-22
### Added
- New `--group` option for `wr add` that lets you run commands as particular
  unix groups.

### Fixed
- The `--queues_avoid` option for `wr add` default value of 'interactive' now
  applies.


## [0.36.2] - 2025-12-10
### Changed
- The `--queue` option for `wr add` can now be a comma separated list of queues
  that wr is allowed to pick from.


## [0.36.1] - 2025-08-21
### Added
- New `--modules` option for `wr add` to load environment modules prior to
  running the command

### Changed
- The `--override` option for `wr add` can now take friendly text values:
  "no" instead of 0, "higher" instead of 1, "always" instead of 2
- Improvements when testing from external packages; the default job status for
  the mock queue is now "delayed".


## [0.36.0] - 2025-04-07
### Added
- `wr manager start` now records the host and port it starts on in a file next
  to the token file, so wrmanagerhost doesn't need to be set as a config option
  to connect to the manager from other machines anymore.

### Changed
- STDOUT/ERR is now always shown in `wr status` if any was produced.
- Overhauled the web UI:
  - Improved organisation of information
  - Show stdout/err if available, without a click
  - Allow loading more commands
  - Allow searching for repgroups (including completed jobs)
  - Show summary statistics for searched jobs, with plots
  - Live update open details if their state changes
- There is now a warning if you add commands with relative paths in them but
  aren't using --cwd_matters (disable the warning with --disable_relative_check)

### Fixed
- Reverted the v0.35.2 change to go back to using localhost as the default for
  generated certs. Fixes issues connecting to manager on different host. If you
  used v0.35.2, you may need to delete your generated certificates and have
  wr manager re-create them.
- Fixed edge cases where STDOUT/ERR wasn't be stored properly, and gave an error
  when trying to display it with `wr status`.
- Updated some dependencies to address potential security vulnerabilities.


## [0.35.3] - 2025-04-07
### Added
- New client.FindJobsByRepGroupPrefixAndState() function for eg. finding
  incomplete jobs when interacting with a manager using the go client API.


## [0.35.2] - 2025-03-05
### Changed
- When `wr manager start` tells you the URL of the status website, it now uses
  the FQDN of your host if you haven't configured this. NB: FQDN is also used by
  clients to connect to the manager, which means existing certificates where the
  host is set to "localhost" will need to be deleted so the manager can create
  new ones with the FQDN.
- `wr managager status` now tells you more than just 'started'; it tells you the
  scheduler used, the website URL and other useful information.
- The client package introduced in v0.35.0 gains a KillJobs() method.


## [0.35.1] - 2025-02-20
### Fixed
- Fixed bsub --misc arg validation to include the queue when testing to see if
  the args are valid.


## [0.35.0] - 2025-02-19
### Added
- client package to make connecting to a manager and testing interaction with
  wr easier for 3rd party code.

### Changed
- When the manager is using the LSF scheduler, the `wr add --misc` option now
  supports and validates any valid bsub arguments, allowing for complex
  specifications for things like gpu requirements. Errors in the specification
  now prevent the add occuring, so users know what the problem is right away,
  instead of having to look at the manger's logs to see the bsubs are failing.

### Fixed
- Updated some dependencies to address potential security vulnerabilities.


## [0.34.0] - 2025-01-27
### Changed
- Limit group "names" can now represent date/times that jobs will be scheduled
  to run before/after/between.


## [0.33.0] - 2024-12-04
### Added
- New --queues_avoid option for `wr add` to not submit to certain scheduler
  queues.
- New --runner_filelog option for `wr manager start` to have runner clients log
  to unique files in the given folder.
- Extra logging during runner client job execution, including LSF job ids when
  using the LSF scheduler.

### Changed
- Needs to be compiled with Go 1.23 or greater due to subtle behaviour changes.

### Fixed
- Allow termination signal to propogate to child processes to ensure sudo
  commands get killed properly.
- False deadlock warnings filling up log file.
- Updated some dependencies to address potential security vulnerabilities.


## [0.32.4] - 2024-08-16
### Fixed
- Now buildable on ARM64.


## [0.32.3] - 2024-07-03
### Fixed
- Updated some dependencies to address potential security vulnerabilities.


## [0.32.2] - 2023-05-31
### Fixed
- Updated some dependencies to address potential security vulnerabilities.


## [0.32.1] - 2023-01-06
### Fixed
- The LSF scheduler can now cope with very long jobs names being present in LSF.


## [0.32.0] - 2022-07-28
### Added
- `wr cloud servers` has new `--destroy` option to kill servers that wr does not
  think are bad.

### Fixed
- Jobs with expected time exactly matching an LSF queue runtime limit will no
  longer be scheduled to that queue, where they could never run before.
- Updated some dependencies to address a potential security vulnerability.


## [0.31.2] - 2022-03-28
### Fixed
- `wr status -o json --std` now includes stdout/err in the JSON output.
- Possible fix for rare cases of negative delay times.
- Updated some dependencies to address a potential security vulnerability.


## [0.31.1] - 2022-01-31
### Fixed
- Updated some dependencies to address a potential security vulnerability.


## [0.31.0] - 2021-12-18
### Changed
- If you set override 2 on a resource requirement and your job fails because it
  ran out of that resource, the manager no longer increases that resource
  automatically, obeying your override.

### Fixed
- The most appropriate LSF queues are automatically picked more reliably,
  taking in to account the correct number of hosts in each queue.


## [0.30.0] - 2021-11-30
### Added
- Built-in container support for docker and singularity. See
  https://workflow-runner.readthedocs.io/en/latest/basics/add.html#containers
  for details.


## [0.29.0] - 2021-10-29
### Added
- New --sync mode for `wr add`, to do syncronous adds of single commands: wait
  for the command you add to finish running before `wr add` exits with the exit
  code of the command you added.
- You can now add bash auto-completion for wr's sub-commands, using
  `wr completion bash > ~/.wr_autocomplete.sh; source ~/.wr_autocomplete.sh`.
- The status website now displays the internal id of commands when you click on
  them, which you can then use with the wr command line tools, eg.
  `wr mod -y -i <id>`.
- You can now `wr mod` the `--queue` of a job.
- New documentation website at https://workflow-runner.readthedocs.io/. This
  replaces most of the README.md and the wiki.

### Fixed
- Updated some dependencies to address a security vulnerability.


## [0.28.0] - 2021-09-30
### Added
- New `--destroy_script` option added to `wr cloud deploy` (and corresponding
  `--cloud_destroy_script` option added to `wr manager start`, along with a
  clouddestroyscript config option) that lets you define a bash script that will
  be run prior to destoying OpenStack worker instances during scaledown or
  teardown.

### Fixed
- Avoided a case where the queue could get locked up while checking if servers
  were dead.


## [0.27.0] - 2021-08-31
### Added
- `wr add` has new --no_retry_over_walltime option which prevents retries if the
  job takes longer than the given walltime before failing. This lets you only
  retry jobs if they fail quickly, eg. during initialization.
- New `--mount_json` option added to `wr cloud deploy` (and corresponding
  `--cloud_mount_json` added to `wr manager start`), which lets you mount an s3
  bucket on all servers that get created when using the OpenStack scheduler.
  This is useful for eg. a pre-populated singularity cache that all jobs need
  access to.

### Changed
- Jobs with remaining retries used to enter the delay state for a fixed 30s
  after failing. Now the time they are delayed has a jittered backoff,
  increasing by a factor of 2 each attempt to a maximum delay of 1hr.
  `wr status` will tell you when a delayed job will become ready for scheduling
  again.
- Logging and certifacte code refactored; no significant change in behaviour
  except for slightly different log output.

### Fixed
- `wr manager start` previously resulted in the manager ignoring config options
  specified in .wr_config* files placed in the current working directory.
- Web interface job removal and retrying is now as fast as the CLI.


## [0.26.0] - 2021-07-30
### Changed
- Lost jobs are regularly rechecked to confirm if they are dead, if checks are
  initially not possible. For example, this helps in the situation where a) a
  worker node locks up, becoming non-responsive to ssh, such that we can't check
  if the job process is still running or not; then b) the worker node gets
  rebooted many hours later, such that we can ssh to it and now confirm the
  process no longer exists, and can therefore mark it buried.
- If you configure your database backups to go to S3, S3 access is now direct
  (with temp files on the local filesystem), instead of via a fuse filesystem
  mount. This lets it work on systems where fuse is not enabled, and avoids
  problems if the fuse mount fails. It temporarily doubles local disk usage
  during backups though.

### Fixed
- The REST API now returns JSON with null values for Started and Ended times
  that are not set, instead of large negative values.


## [0.25.0] - 2021-06-30
### Added
- New ConnectUsingConfig() client method to make it easier for external go
  packages to connect to a wr manager using the go API.
- `wr status` now outputs dependency groups and dependencies of jobs.

### Changed
- When using the OpenStack scheduler, if you set the OS_PROJECT_NAME environment
  variable, you no longer also need to set OS_PROJECT_ID. This makes it easier
  to switch between projects by just exporting a different OS_PROJECT_NAME.
- For scheduling purposes, the time jobs take are now rounded up to the nearest
  half hour, while for completion estimates during drain, the reported time to
  completion is to the nearest second.

### Fixed
- Time to completion estimates during drain can no longer become negative (when
  jobs are running longer than expected).


## [0.24.0] - 2021-05-31
### Added
- A new "Remove" behaviour has been added that will result in jobs that get
  buried to be fully removed from the queue, as if they had never been added.
  This is useful when using wr as a Cromwell backend, where Cromwell may wish
  to retry a failed job by adding it back to the queue, but that wouldn't be
  possible if the job was buried. See updated guidance on the wiki for Cromwell
  usage: https://github.com/VertebrateResequencing/wr/wiki/Cromwell
- `wr kill` has a new --age option to only kill jobs that have been running
  longer than the given age, or in --confirmdead mode, that have been lost at
  least that long.

### Changed
- Lost jobs are now automatically checked to see if the process is still running
  on the host; if not, the jobs are "killed" (to enter the buried state). If
  it's not possible to access the host to check, jobs remain lost as before.
  To enable this to work with the LSF scheduler, there is a new PrivateKeyPath
  config option where you can specify a key that the manager can use to ssh to
  hosts where jobs are lost.
- For the OpenStack scheduler, the default CIDR and Gateway have been changed
  from 192.168.0.0/18 & 192.168.0.1 to 192.168.64.0/18 & 192.168.64.1. This is
  to make it more likely that there will not be issues using images on which
  docker is installed.

### Fixed
- Critical performance and accuracy fix when using S3 mounts mounted in nested
  subdirs (eg. when using Nextflow). Now jobs will no longer stat every file in
  the S3 bucket for vastly increased speed and corrected peak disk usage
  reporting.
- Picking the "best" queue automatically when using the LSF scheduler has been
  fixed to properly parse bqueues output to understand queue configuration
  correctly.


## [0.23.4] - 2021-04-30
### Added
- `wr limit` with no argurments now lists all currently set limit groups and
  their current limits.

### Changed
- If your user id is high, wr used to not be able to give you default ports to
  use. Now it suggets ports you can use and writes them to your config files if
  desired.

### Fixed
- Timestamps of files copied to cloud servers now match regardless of local and
  remote timezones and across daylight savings transitions.


## [0.23.3] - 2021-02-26
### Added
- `wr status` now has a `--hosts` option to filter for jobs that ran on the
  given host.
- `wr status` now has a --running` option to only show jobs that are currently
  running.
- `wr remove` now has a `--buried` flag, to only remove buried jobs.

### Changed
- Container interaction code refactored. No change in behaviour, but will allow
  for possible future features such as native container support and singularity
  support.


## [0.23.2] - 2020-10-29
### Changed
- OpenStack worker instances that are spawned now attach all the networks
  that were attached to the manager's instance, not just the one that matches
  the configured CIDR (but that is still the only one with wr's security groups
  applied).

### Fixed
- Major performance reversion when using LSF fixed.
- Increased TCP timeout for ssh to newly spawned OpenStack instances, to allow
  slower systems to work.


## [0.23.1] - 2020-10-05
### Fixed
- If a cloud deploy fails, you are asked to hit return after investigating,
  before it tears down. An extraneous warning message is no longer displayed
  when you do this.
- When checking for reminaing disk space, if the filesystem returns 0, it is
  now re-checked a few times before killing the job.


## [0.23.0] - 2020-07-14
### Changed
- When using the OpenStack scheduler, `wr manager start --max_cores 0` (or
  `wr cloud deploy --max_local_cores 0`) now allows 0-cpu jobs to run on the
  manager's instance. To fully disable all jobs from running on the manager's
  instance, use `--max_ram 0`.
- When using the OpenStack scheduler, if servers fail to spawn, the error
  backoff now results in a maximum wait time of 1min between spawn attempts,
  intead of 20mins. These waits are now also logged.
- Improved logging when an OpenStack server fails to spawn, to include the
  flavor attempted.

### Fixed
- It was possible in some rare cases where jobs wrote to a distributed
  filesystem in OpenStack, that writes of the last job before the server was
  scaled down would not persist to disk. Now wr will attempt to sync all
  filysystems and remount them read-only before destroying servers.


## [0.22.0] - 2020-06-02
### Added
- New `wr conf` command that shows current configuration.

### Changed
- Additional and improved logging or normal operation and errors.
- API change: jobqueue.Scheduler has new method Scheduled().

### Fixed
- Critical fix for database lockups resulting in state not being saved or backed
  up.
- Critical fix for jobs getting stuck pending.
- LSF queue picking heuristics fixed for systems with nested and duplicated
  host definitions.
- OpenStack resources file getting corrupt.
- No longer crashes when trying to terminate many OpenStack servers at once, and
  OpenStack is non-responsive.
- Fixed various edge-case concurrency bugs.
- Jobs were failing when they detect / has run out disk space; now they check
  the correct volume the working directory is mounted to instead.


## [0.21.0] - 2020-03-20
### Added
- The OpenStack scheduler can now spawn multiple servers at once, increasing the
  rate of scale up. New cloudspawns config option (defaults to 10).
- `wr add` now has an -s option which will make it output the internal id of the
  added job(s).
- `wr status` now has a "plain" output mode (-o p) that reports just the current
  state of each job, listed by internal id.

### Changed
- When OpenStack flavors are picked for you, they are now picked from your
  --flavor_sets in the order you specify them, meaning you can prefer certain
  hardware is used and filled up before other hardware.
- To avoid overloading machines in local or OpenStack mode, there is now a limit
  of how many zero core jobs will run at once: 2 x physical cores. This is in
  addition to whatever non-zero core jobs are using. (As before, zero core jobs
  are also limited by the other requirements such as RAM, so zero core jobs were
  never unlimited.)
- Improved logging for certain kinds of errors that result in jobs getting stuck
  pending
- Improved logging for OpenStack servers that fail to become ACTIVE.

### Fixed
- A number of cases of the OpenStack scheduler failing to schedule jobs
  correctly.


## [0.20.0] - 2019-11-07
### Added
- New `--misc` option for `wr add` to pass options to LSF scheduler.
- New `--queue` option for `wr add` to specify a queue to submit to when using
  the LSF scheduler (it used to be picked for you, and still will if not
  specified).

### Changed
- Always try scheduling again in the case that something went wrong with
  scheduling.
- Runners wait not just for new jobs to be added to the queue before exiting,
  but also for limited jobs to become available.
- Runners under the local and cloud schedulers now exit after running for at
  least 15mins, after a job ends, allowing better scheduling.
- The resource-requirments based bin packing used by the local and cloud
  scheduler now considers user-specified job priority, which combined with the
  prior change should mean high priority jobs run as soon as possible, even if
  they are small and all hardware is in use. Small higher priority jobs will run
  before the next larger lower priority job. However large high priority jobs
  still have to wait for all smaller jobs to complete and free up enough space.
- Requires go >v1.13 to build.

### Fixed
- `wr mod` no longer resumes a paused manager.
- `wr mod` no longer allows you to change the command line of 1 job to match
  that of another, which would violate job uniqueness.
- Critical fix for OpenStack scheduler to avoid edge-case where servers could
  endlessly be spawned but then deleted before use.
- If S3 mounting takes a long time, this no longer causes a problem with jobs
  getting stuck in an endless cycle of retrying without ever starting.
- Retrieval of complete jobs with `wr status` that completed very quickly and
  had hundreds running in parallel.
- No more limit exhaustion if jobs get reserved but don't start, or if they get
  buried without exiting.
- No more delay when handling jobs with different resource requirements but the
  same limit group.
- Fixed various data races.


## [0.19.0] - 2019-08-01
### Added
- New --cloud_auto_confirm_dead option to `wr manager start` (and similar
  option for `wr cloud deploy`, and new config option) that allows dead
  OpenStack servers to be automatically confirmed dead (destroying them, and
  confirming the jobs running on them as dead as well) after, by default,
  30mins. NB: for the old behaviour where dead servers were left alone until
  you manually investigated, set this option to 0.

### Changed
- OpenStack scheduler reimplemented for new fixes and behaviour:
  1. Avoids a lock-up issue where jobs would stop getting scheduled under
     certain circumstances.
  2. Quota warnings no longer appear until quota is physically used up.
  3. The flavor of server to spawn and the jobs to run on them are reassessed
     after every spawn, job completion and schedule, allowing bin-packing to do
     the expected thing as new jobs are scheduled over time.
  4. Spawned servers that are no longer needed are abandoned right away,
     allowing any other still-desired server to come up straight away.
  5. Servers for different kinds of job (according to having different resource
     requirements) are now spawned fully simultaneously, while servers for the
     same kind of job are now spawned fully sequentially. (The old behaviour was
     servers for all kinds of jobs were spawned sequentially, but with some
     overlap.)
- Cloud scripts (being the scripts that run after an OpenStack server boots up)
  now have a time limit of 15 mins, so that scripts that fail to exit do not
  cause servers to be created that are never used and never destroyed.
- For developers of wr, the linting method has changed to golangci-lint. See
  comment in Makefile for installation instructions.

### Fixed
- Theoretical edge-case bugs fixed, alongside potential general stability
  improvements.
- Memory leak associated with running jobs that write empty files to uncached S3
  mounts.
- Runners now wait the appropriate time for new jobs to run, and start running
  them the moment they're added.
- Edge-case where an OpenStack server could scale down while running a command.


## [0.18.1] - 2019-05-23
### Added
- New `--manager_flavor` option to `wr cloud deploy` (defaulting to new
  cloudflavormanager config option), to be able to set a different flavor for
  the deployed manager compared to workers created by the manager.

### Changed
- At least go v1.12 is needed to compile wr.
- cloudos config option (and --os option to `wr cloud deploy` or --cloud_os
  option to `wr manager start`) has always picked a random image that had a
  matching prefix; now an image with an exactly matching name will be picked in
  preference.
- Default cloudos changed from "Ubuntu Xenial" to "bionic-server".

### Fixed
- Fixed a situation where OpenStack servers failed to scale down and became
  unused when adding lots of quickly completing jobs.


## [0.18.0] - 2019-04-08
### Added
- New limit group property on Jobs, to allow you to limit the number of jobs
  that run at once in a group.
- New `wr limit` command to set and change limits on limit groups.
- New `wr mod` command to modify most aspects of incomplete jobs added to the
  queue.
- REST API now supports DELETE of jobs to cancel them.

### Changed
- REST API GET on jobs can now also filter on "deletable" state.
- Backwards-incompatible internal API changes.

### Fixed
- Can now build on latest versions of go, and requires at least 1.11.5. You may
  have to `go clean -modcache` if you encounter problems.
- managerumask config opion now applies to jobs run on remote OpenStack servers
  when using the OpenStack scheduler.
- Fixed a case where it was possible for a job with dependencies to start
  running immediately if its dependencies were re-added to the queue, before
  they finished running.
- The managerdir (~/.wr_production by default) is no longer created until you
  try to start the manager; other commands like `wr version` do not create it.


## [0.17.0] - 2019-01-14
### Added
- New `wr manager pause` and `wr manager resume` commands, allowing you to
  temporarily pause the running of further commands, while letting existing
  commands continue to run and queuing newly added commands.
- New cloudflavorsets config option and related manager and cloud arguments.
  This allows you to define which cloud flavors are backed by different
  hardware, which results in the cloud scheduler retrying a flavor in a
  different set when the hardware backing one set is full.
- When you start the manager, it now logs its version to the log file.
- New --runner_debug option to `wr manager start` that makes runners log
  warnings and errors to syslog on the machine they find themselves on.
  `wr cloud deploy --debug` turns this on.

### Changed
- Cloud resources have been renamed from having a wr-[production|development]
  prefix, to having a wr-[prod|dev] prefix, increasing `wr cloud deploy
  --resource_name` length limit from 11 to 18. `wr manager start
  --local_username` now also shares this length restriction, to avoid
  hostname truncation issues as intended. Be sure to teardown existing clouds
  _before_ updating to this version.
- `wr cloud servers --confirmdead`, in addition to deleting dead servers, now
  also confirms dead any jobs that were running on those servers.
- `wr add --monitor_docker` now takes wildcards, to specify variable filenames.

### Fixed
- Adding jobs with an override of 2 now works with the disk resource when you
  specify 0 GB, using both the CLI and the REST API. (Not specifying it
  continues to use learned values, since override only applies to specified
  resources.)
- If a cloud server has a hostname that is a truncation of its name in the
  cloud, `wr status` is still able to look up and report its ID.
- If a manager crashes or is killed, and then is restarted, it now ignores old
  client messages still cached in the socket.
- If authentication with OpenStack fails, re-authentication no longer gets
  disabled.
- Fix for 1 case of jobs pending for a long time when using the OpenStack
  scheduler in certain circumstances.


## [0.16.0] - 2018-11-15
### Added
- New `wr k8s` commands to self-deploy to kubernetes clusters. See:
  https://github.com/VertebrateResequencing/wr/wiki/Kubernetes
- Complete recovery of state is now possible following the loss of the manager,
  even when jobs are still running. See the wiki for details:
  https://github.com/VertebrateResequencing/wr/wiki/Recovery
- New /info/ and /rest/version endpoints for the REST API, to get manager status
  and REST API version respectively.
- New `--max_local_cores` option to `wr cloud deploy`, and `--max_cores` option
  to `wr manager start` (and likewise for ram), lets you control how much of the
  machine that the manager is running on is also used for running jobs.
- The --cloud_cidr option to `wr manager start` now not only determines which
  network to get an IP address from, but also which network to spawn new servers
  in.
- New --cloud_disable_security_groups option to `wr manager start` allows new
  cloud servers to be spawned in networks that do not allow security groups.
- For the dismissible scheduler warnings that can appear on the web interface,
  there is now a "Dismiss all" button.
- New `--confirmdead` option to `wr kill` to provide a way of confirming jobs
  in "lost contact" state are dead, using the CLI.
- New `wr cloud servers` command to view and confirm dead cloud servers that
  have become unresponsive, using the CLI.

### Changed
- Switched to using go modules for dependency management, so requiring go
  v1.11+. See the README.md for new build instructions. If not working on any
  other go projects, recommend deleting all existing go-related files, unsetting
  go environment variables, and starting from scratch.
- Manager's token file is now only automatically deleted on graceful stop. If
  the token file is present on manager start, it will be reused, allowing
  existing runners to reconnect to the new manager. See the wiki for notes on
  this: https://github.com/VertebrateResequencing/wr/wiki/Security
- If a keypair was created by a manager instance in the cloud, then it will be
  deleted on manager stop. (Previously keys would remain on the assumption they
  might be necessary to access the manager's cloud instance.)
- Various breaking API changes in most sub-packages.

### Fixed
- Buried jobs stay buried after a manager restart.
- Deleting jobs properly clears out the scheduler in all cases, so that
  schedulers don't endlessly try and schedule runners when there are no jobs to
  run.
- Fixed a case of the local scheduler overcommiting on resources, running too
  many jobs at once.
- Adding very long commands used to silently fail. Now commands longer than
  typical shells can cope with can be added, and incredibly long commands result
  in a failure to add.
- Starting many jobs at once on cloud servers should no longer result in that
  server being considered "dead".
- OpenStack scheduler no longer fails to start up if there are existing servers
  in OpenStack with flavors that no longer exist.


## [0.15.0] - 2018-09-03
### Added
- New rerun option when adding jobs using the REST API.

### Changed
- You can now add jobs with fractional and 0 CPU requirements. NB: this makes
  the default CPU requirement when using the REST API 0!
- When adding jobs using the REST API, rep_grp now defaults to 'manually_added'.
- The manager now fails to start if your db backup location is in S3 and your
  credentials are incorrect.

### Fixed
- Critical fix for potential read errors when using the built-in S3 mounting on
  overloaded Ceph.
- `wr status` crash when given non-existant internal IDs.
- You can no longer add jobs with less than 0 CPU requirements.
- PATH environment variable is no longer ignored when adding new jobs.


## [0.14.0] - 2018-08-07
### Added
- Added commands will now be killed if the disk fills up.
- Certain kinds of jobs (non --cwd_matters, no or uniquely-cached mounts) now
  have their disk usage tracked and reported.
- The local scheduler can now be limited in its CPU and memory usage.

### Changed
- `wr add --report_grp` renamed `--rep_grp` for consistency with the JSON arg.
- `wr add -o 1|2` now only override the supplied resource types, using learned
  values for other types.
- `wr status -o summary` now adds a line summarising all displayed rep groups
  along with an overall start and end time. It also now shows disk usage.
- `wr manager` help text related to start moved to the `start` sub-command.

### Fixed
- OpenStack servers are no longer failed as bad if more than MaxSessions SSH
  sessions are opened on them.
- `wr cloud deploy --resource_name` limited to 11 characters, since hostnames
  have a maximum length.
- Fix a case of a manager panic leading to unexpected death.


## [0.13.1] - 2018-05-30
### Added
- `wr cloud deploy` has new --resource_name option, allowing for a single user
  to have multiple named deployments. See the
  [wiki](https://github.com/VertebrateResequencing/wr/wiki/Multiple-Cloud-Deployments)
  for details.


## [0.13.0] - 2018-05-21
### Added
- Minimual LSF client (bsub, bjobs, bkill) emulation, for using wr as the
  backend scheduler and runner for legacy or alternate workflow systems, such as
  Nextflow or Martian.
- `wr add` has new --monitor_docker option to get accurate memory and cpu usage
  stats for jobs that run docker, and to kill those dockers when you kill the
  job.
- `wr add` has new --cloud_shared option, for turning on a simple NFS shared
  disk when using the OpenStack scheduler with Ubuntu.
- `wr status`, `retry`, `kill` and `remove` take new -z and -y modifiers to
  treat -i as a repgroup substr (show status of jobs in multiple repgroups) or
  as an internal job identifier (which are now displayed by `status`).
- `wr status` has new -o option to define the output format, including new json
  and summary formats (shows mean resource usage across a repgroup).

### Changed
- Jobs are now only killed if they both use more than expected memory and more
  than 90% of total physical memory.
- Local scheduler (and by extension some behaviour of the OpenStack scheduler)
  now does bin packing, trying to run as many jobs as possible in parallel by
  filling in "gaps" in resource usage. Commands that use more resources will be
  scheduled to run before other commands. Job priority only decides the order
  that jobs of equal resource usage run in.
- Trying to start the manager in OpenStack mode outside of OpenStack now
  immediately returns an error.
- `wr manager start` now shows error/crit lines from the log, on failure to
  start.
- Backwards incompatible changes to cloud API.

### Fixed
- `wr manager start` no longer logs its authentication token.
- Race condition where an OpenStack server could be destroyed yet be considered
  usable.
- `wr` client commands now obey managerhost config option when not running on
  the same host as the manager.
- OpenStack scheduler no longer ignores requested job memory when non-default
  OS disk set.
- Reported peak memory usage of jobs fixed to consider usage of all child
  processes of the initial command (even if they change their process group and
  fork).
- Reported CPU time of jobs fixed to include user time, not just system time.


## [0.12.0] - 2018-04-27
### Added
- All communications to the manager are now via TLS, and authentication is
  required using a token. See notes on the
  [wiki](https://github.com/VertebrateResequencing/wr/wiki/Security).
- You can now add jobs with a chosen cloud flavor, instead of having wr pick a
  a flavor for you.
- New wr sub-commands `retry`, `kill` and `remove`, so that you can do
  everything you can do with the web interface on the command line. `wr remove`
  can also remove whole dependency trees in one go.
- `wr cloud teardown` now has a --debug option to see teardown details.
- `wr cloud deploy` can now run an arbitrary script --on_success, and
  --set_domain_ip, when using your own TLS certificate and infoblox.
- `wr add` can now take a --cloud_config_files option, for per-job config files.
- New upload endpoint for REST API, allowing you to add jobs with job-specific
  cloud_scripts or cloud_config_files.

### Changed
- The -f option of `wr status` and the new `retry`, `kill` and `remove` commands
  now takes the same format file as does `wr add`, so you easily get the status
  of, kill, retry or remove jobs you just added.
- `wr cloud teardown` now attempts subnet removal from a router multiple times
  on failure, before giving up.
- Web interface and REST API now tell you about the "other" resource reqs of
  jobs.
- Web interface and REST API can once again show environment variables of jobs.
- Backwards incompatible changes to jobqueue and cloud APIs.

### Fixed
- `wr add --cwd` now has an effect.
- Scheduler no longer tries to run jobs that were deleted using the web
  interface, or that can never start.
- Openstack scheduler now correctly estimates how many jobs can be run, when you
  are running jobs with particular script, config file and flavor requirements.
- Deleted jobs no longer reappear when restoring from a backed up database.
- Backups include the latest transactions.
- S3 mounts can cope with large (>1000 files) directories.
- S3 mounts work correctly when multiplexing in non-existent directories.
- Runners no longer hang when their job is killed.


## [0.11.0] - 2018-03-19
### Added
- OpenStack scheduler now supports recent versions of OpenStack ("Pike").
- Significant performance increases when working on 1000s of ~instant complete
  jobs. See new "Performance considerations" section of README.md.
- Both cloud and LSF jobs can successfully call `wr add` to add more jobs to the
  queue in dynamic workflows.
- `wr status` shows the status of jobs in dependent state.
- `wr manager start` now takes a --timeout option (also passed through from `wr
  cloud deploy`) so that you can start when eg. your OpenStack system is being
  very slow to authenticate.

### Changed
- `wr cloud deploy` and `teardown` now display errors that occur with the
  manager. Manager problems during deploy now wait for you to debug before
  tearing everything down.
- wr commands now output INFO etc. lines in a new format to STDERR instead of
  STDOUT.
- Improved logging of all kinds of errors and potential issues.
- `wr manager` --cloud_debug renamed --debug, which now also shows non-cloud
  debug messages.
- Cloud post creation scripts can now rely on config files having been copied
  over before they are run.
- `wr cloud deploy --os` prefix can be of the image's id as well as name.
- There is now a 30s gap between sequential automated database backups.
- Improved efficiency of interactions between runner and manager: fewer smaller
  calls to increase performance and scaling.
- JobQueue Server now has a single hard-coded queue for jobs, for performance
  increase.
- Default timeouts for interactions with the manager have been increased.
- Cloud deployments now delete the transferred environment file after the
  manager starts, for improved security.
- Backwards incompatible changes to many API methods to support the new logging.

### Fixed
- Wrong quota remaining after failed OpenStack server spawns.
- Makefile now works with GOPATH unset, and correctly builds a static executable
  if CGO_ENABLED is unset.
- File read errors when using uncached S3 mounts.
- `wr add --cwd_matters` no longer ignored when running remotely with a
  defaulted --cwd.
- Data races in various places.
- `wr manager` can now be started with the OpenStack scheduler on an OpenStack
  server with any character in its name.
- Performance reversion when dealing with many ~instant complete jobs.
- Schedulers no longer request unnecessary jobs be run when jobs are completing
  too quickly. OpenStack scheduler does a better job of keeping track of how
  many servers it can and should create.
- `wr cloud deploy -h` help text now correctly specifies what OpenStack
  environment variables are required.
- `wr cloud deploy` now reconnects to an existing remote manager properly.
- New servers that a created by the cloud scheduler now actually wait for the
  new servers to be fully ready before trying to run commands on them.
- Outstanding database operations are allowed to complete, and everything else
  cleans up more completely before manager shutdown.
- OpenStack scheduler and `wr cloud deploy` no longer get stuck indefinitely
  waiting for SSH to a server to work, timing out instead.


## [0.10.0] - 2017-10-27
### Added
- New REST API. See https://github.com/VertebrateResequencing/wr/wiki/REST-API
- Automatic database backups now occur. Manual ones can be taken. The backup
  location can be in S3. This allows for state to be retained across cloud
  deployments.
- OpenStack scheduler now continuously monitors the servers it creates, and
  sends a warning to the user via the web interface or REST API to let them
  know when a server might have died. The user can confirm death to have wr
  destroy the server and spawn a new one (if still needed).
- OpenStack scheduler now reports other issues it encounters to the web
  interface or REST API, so users know why they have jobs stuck pending (eg.
  they've run out of quota).
- If `wr cloud deploy` was used, and the remote `wr manager` is still running
  but your ssh connectivity to it got broken, another `wr cloud deploy` will
  reconnect.
- Running jobs can now be killed (via the web interface).

### Changed
- When the manager loses contact with a job and thinks it must be dead, the job
  is no longer automatically killed. Instead it enters "lost" state and the user
  can confirm it is dead (in order to subsequently retry it). Otherwise it will
  come back to life automatically once the (eg. connectivity) issue is resolved.
- Cloud deployments create security groups with "ALL ICMP" enabled.
- OpenStack scheduler regularly checks for changes to available flavors, instead
  of only getting a list at start-up.
- `wr mount --mounts` and similar for `add` can now take a profile name.
- Status of jobs now includes the IP address of the server the job ran on, and
  for cloud deployments, the server ID.
- OpenStack scheduler now has a minimum spawn timeout, instead of being based
  purely on the running average spawn time.
- On the status web page, if you choose to kill, retry or remove just 1 of many
  jobs in a report group, instead of acting on a random job in the report group,
  it now acts on the specific job you were looking at.

### Fixed
- LSF scheduler now works correctly when a job needs more than 1 core.
- LSF scheduler now works with LSF queues that have been configured in TB.
- `wr manager start -m` value was off by 1.
- OpenStack scheduler could sometimes think the wrong number of things were
  running.
- `wr cloud teardown` no longer hangs when the resources have already been
  destroyed (by a third party).
- OpenStack scheduler was miscalculating remaining instance quota when
  `wr cloud deploy --max_servers` was used.
- Cloud deployments and subsequent creation of servers to run jobs are now more
  likely to succeed.


## [0.9.1] - 2017-08-15
### Fixed
- Data races, for general reliability and stability improvements.
- `wr add` now defaults the cloud options to blank so they don't override
  non-default `wr cloud deploy` settings.
- Various read and write issues with the built-in S3 mounting.

### Changed
- `wr cloud deploy` now creates servers that are also in the default security
  group, increasing the chances that it work on all OpenStack systems and with
  servers that have network storage.


## [0.9.0] - 2017-07-19
### Added
- Jobs can now have mounts that are writeable and uncached.
- Web interface shows a "live" walltime for running jobs.

### Fixed
- Cloud post creation scripts that alter PATH now work as expected.
- Run behaviours with pipes now work as expected.
- `wr cloud deploy` with a default -m of 0 now gets passed through to the remote
  manager correctly.
- In cloud deployments, /etc/fuse.conf is made world readable so mounting can
  work.
- Jobs with lots of data to upload to a mount no longer time out and fail.
- Jobs with long-running behaviours no longer time out and fail.
- Immediately buried jobs are now recognised as not needing resources.
- Retried buried jobs no longer pend forever.
- Jobs with multiple mounts now correctly un-mount them all if killed.
- Long lines of STDOUT/ERR no longer hang job execution.
- Web interface now correctly displays job behaviour JSON.
- Jobs that fail due to loss of connectivity between runner and manager (eg.
  network issues, or a dead or manually terminated OpenStack instance) now obey
  the --retries option and don't retry indefinitely.
- Job unique cwd creation no longer fails if many other quick jobs are cleaning
  up after themselves in the same disk location.
- Web interface now displays correct start and end times of jobs in a list.
- OpenStack scheduler now copes with the user manually terminating wr-created
  instances, avoiding an edge case where a job could pend forever.
- For a cloud deployment, a job's --cloud_script option is now always obeyed.
- If glide is not installed and the user has a brand new Go installation, the
  makefile now ensures $GOPATH/bin exists.

### Changed
- Jobs with --mounts are now uniqued appropriately based on the mount options.
- When a cached writeable mount is used and the upload fails, jobs now get an
  exit code of -2.
- `wr cloud deploy --config_files` option now keeps the mtime of copied over
  files.
- `wr cloud deploy --config_files` option can now take a from:to form if the
  local config file is in a completely different place to where it should go on
  the cloud instance.
- OpenStack cloud scheduler now periodically checks for freed resources, in case
  you have have pending jobs because you have reached your quota and then
  terminate a non-wr instance.
- `wr add --deps` now just takes a comma separated list of dependency group
  names (ie. without the "\tgroups" suffix), and cmd-based dependencies are
  defined with new `--cmd_deps` option.
- As a stop-gap for security, the web interface no longer displays the
  environment variables used by a job.
- As a stop-gap for security, the command line clients only allow the owner of a
  manager to access it.
- OpenStack environment variables no longer get printed to screen on failure
  to start a manager in the cloud.
- `wr [add|mount] --mounts` now takes a simpler format; the old JSON format can
  be supplied to new `--mount_json` option.
- `wr add` now takes command-line options for the cloud_* and env options that
  could previously be provided in JSON only. cloud_user renamed to
  cloud_username and cloud_os_ram renamed to cloud_ram, for consistency with
  other wr commands.
- `wr add` now has a `--rerun` option to rerun added jobs if they had previously
  been added and completed. This is how it used to behave before this change.
  Now the default behaviour is to ignore added jobs that have already
  completed, making it easier to work with ongoing projects where you come up
  with commands for all your data whenever new data might have arrived, without
  having to worry about which old data you already ran the commands for.
- Backwards incompatible change to jobqueue.Client API: Add() now takes an
  ignoreComplete argument.


## [0.8.1] - 2017-06-07
### Fixed
- `make dist` fixed to work and compile to darwin once again.

## [0.8.0] - 2017-06-07
### Added
- New --debug option for `wr cloud deploy`.
- New --cwd_matters option for `wr add`: the default for new jobs is that they
  run in a unique directory, and --cwd_matters restores the old behaviour of
  running directly in --cwd. Running in a unique directory enables automatic
  cleanup (see behaviour system below) and sets $TMPDIR to a unique directory
  that will always get deleted.
- New --ChangeHome option for `wr add`: sets the $HOME environment variable to
  the unique working directory.
- Jobs now store (and display in status) their start and end time if they ran.
- `wr add` gains a new behaviour system for specifying what happens after a cmd
  exits (--on_failure, --on_success and --on_exit options).
- S3-like object stores can now be mounted just-in-time for a cmd to run using
  the new --mounts option to `wr add`, and these mounts can be tested with the
  new `wr mount` command.
- `wr add` can now be called by a command added to `wr add` when using a cloud
  deployment.


### Fixed
- Status web page 'remove' button for buried jobs was broken.
- OpenStack scheduler no longer stops spawning after a number of hours.
- OpenStack scheduler no longer miscounts how many resources have been used,
  which stopped it spawning new servers when close to your quota.
- Adding jobs with alternating resource requirements no longer results in
  unnecessarily pending jobs.
- Orders of magnitude speed improvement for runners reserving new jobs to work
  on when there are many thousands of jobs.

### Changed
- `wr cloud deploy` now waits longer for remote manager to start up.
- `wr cloud deploy --script` option now runs as a user, but lets you prefix
  commands with sudo.
- Building wr now requires Go v1.8+.
- Dependencies are now managed by glide, and include a private bug fix for
  OpenStack.
- Backwards incompatible changes to queue package API (ReserveFiltered() removed
  and replaced with Reserve("group")).


## [0.7.0] - 2017-03-09
### Added
- Status web page now lets you delete pending commands from the queue.
- Package comments (godoc documentation) are now improved with better overviews
  and examples.
- `wr cloud deploy`, on failure to start the remote manager, and
  `wr cloud teardown` now copy the remote manager's log file locally to eg.
  ~/.wr_produciton/log.openstack

### Fixed
- `wr cloud teardown` will no longer stop the remote manager if you you can't
  authenticate with the cloud provider.
- `wr status --std --limit 0` now works, getting all STDOUT/ERR for all your
  commands.
- Changed a dependency to use a fixed older version.
- Fixed a situation in which the OpenStack scheduler could fail to spawn
  servers.
- Fixed a situation in which the OpenStack scheduler could fail to terminate
  idle servers.
- `wr cloud deploy --script xyz` now ensures the script completes before wr runs
  anything on the new server.

### Changed
- Backwards incompatible changes to the cloud package API.


## [0.6.0] - 2017-02-22
### Added
- MacOS compatibility.
- Status web page now shows requested disk.
- All cloud options to `wr cloud deploy` and `wr manager start` are now config
  options, so they can be set once in your ~/.wr_config.yml file for simpler
  deployments.
- `wr status` can now take a --limit option that lets you see details of all
  commands, instead of a random one from each group.
- Cloud usage is now user-specific, allowing multiple users to have their own
  wr deployment in the same OpenStack tenant.
- There's now a wiki (see README.md for the link) that covers some gotchas.

### Fixed
- Various cases of commands getting stuck pending.
- Various cases of the OpenStack scheduler failing to spawn servers.
- OpenStack scheduler creating too many servers.
- OpenStack scheduler starting too many runners on servers.
- `wr cloud teardown` now more reliably cleans everything up if you have many
  servers that need to be terminated.
- `go get` was broken by a dependency.

### Changed
- `wr manager start -m` now allows you to specify 0 additional servers get
  spawned.
- OpenStack servers failing to spawn now results in a back-off on further
  requests.
- OpenStack servers are now created with a dynamic timeout that should avoid
  unnecessary cancellations when the system is busy.
- Status web page now shows stdout/err as pre-formatted text with progress bars
  filtered out.


## [0.5.0] - 2017-01-26
### Added
- `wr cloud deploy` now has options for setting your network CIDR, gateway IP,
  DNS name servers and minimum disk size.
- `wr add` command-specific options now allow specifying environment variable
  overrides.

### Fixed
- Manager's IP is now calculated correctly on hosts with multiple network
  interfaces.
- `wr cloud deploy` applies appropriate private permissions to the ssh key file
  it copies over to the "head" node.
- Numerous fixes made to OpenStack scheduler, allowing it to work as expected
  with multi-core flavors and not overload the system by spawning new servers
  sequentially.

### Changed
- Using `wr add` with a remote manager now no longer associates local
  environment variables with the command; commands run with the remote variables
  instead.
- Memory requirements are no longer increased by 100MB unless the resulting
  figure would be less than 1GB.
- Backwards incompatible internal API changes for the jobqueue package.


## [0.4.0] - 2017-01-19
### Added
- `wr add --disk` causes the creation of suitable sized temporary volumes when
  using the OpenStack scheduler, if necessary.
- New `wr add` command-specific options now allow specifying which cloud OS
  image to use to run that command.

### Fixed
- Improved error message if an invalid OS image name prefix is supplied.

### Changed
- Format of file taken by `wr add -f` has changed completely; read the help.
- Backwards incompatible internal API changes for the cloud package.


## [0.3.1] - 2016-12-16
### Fixed
- `wr cloud deploy` now creates working ssh tunnels for typical ssh configs.


## [0.3.0] - 2016-12-12
### Added
- Added commands can now be dependent on previously added commands, using
  arbitrary and multiple dependency groups for "live" dependencies.
- Status web page now shows dependency information.

### Fixed
- Updated help text to note what is not implemented yet.

### Changed
- Format of file taken by `wr add -f` now has an additional column for
  specifying dependency group-based dependencies, which changes the column
  order. Old files that had dependencies specified are no longer compatible!


## [0.2.0] - 2016-12-06
### Added
- Added commands can now be dependent on previously added commands.
- Status web page now has a favicon.
- `wr cloud deploy` (and `wr manager start`) now take options to limit what
  cloud flavors can be used, and to specify a post-creation script.
- Manager now has improved logging of a variety of errors.

### Fixed
- Status web page now correctly sorts the RepGroups.
- Status web page progress bars no longer get stuck in 'ready' state, even when
  complete.
- Status web page progress bars no longer flicker.
- Manager works with latest versions of OpenStack (which do not generate DER
  format SSH private keys).
- Manager running on OpenStack no longer stops spawning new servers when it
  should.

### Changed
- Format of file taken by `wr add -f` now had additional columns for specifying
  dependencies.
- Status web page no longer shows the unimplemented search box.
- Status web page now show deleted commands as deleted instead of complete.


## [0.1.1] - 2016-10-21
### Added
- `wr cloud deploy -h` now includes additional help text to explain OpenStack
  usage.
- `wr add` now has a `--retries` option, letting you choose how many automatic
  retries failed commands undergo before user action is required.
- Makefile now specifies a 'report' action to do most of goreportcard.

### Fixed
- `wr cloud deploy` now uses the --os_ram value for the initial "head" node.
- `wr status` now shows the status of currently running commands.
- Mistakes in typing a `wr` command no longer duplicate the error message.
- Test timings relaxed to hopefully pass in Travis more reliably.

### Changed
- The release zip uploaded to github has a better architecture name (x86-64
  instead of amd64).
- Removed the unused deploypidfile config option.
- Removed the unused ssh package.


## [0.1.0] - 2016-10-14
### Added
- First release of wr
- No workflow implementation
- Adding and automated running of commands
- Run commands on local machine, via LSF, or via OpenStack
