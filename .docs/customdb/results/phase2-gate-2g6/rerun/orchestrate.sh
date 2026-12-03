#!/usr/bin/env bash
# 2g.6 rerun: run sweep.sh's modes into one root (2g6r/s1) as groups of
# invocations (a group is modes that share a manager), then the speed
# scenarios, then prodsim and the helpers after it. Before each step it waits
# while <scratchpad>/SOAK_RUNNING exists or the 1-minute load is over 8, and
# retries a sweep the preflight refused (LSF jobs of the root still listed).
set -u
SP=/tmp/claude-11346/-nfs-users-nfs-s-sb10-src-go-github-com-VertebrateResequencing-wr/11ff1329-f08a-4839-8d20-e8b51f0456f7/scratchpad
G=$SP/g6r
W=/nfs/hgi/wr/sb10-bigdb/customdb/2g6r
gate() {
  while [ -e "$SP/SOAK_RUNNING" ] || awk '{exit !($1 > 8)}' /proc/loadavg; do
    echo "$(date -u +%T) waiting: soak=$([ -e "$SP/SOAK_RUNNING" ] && echo y || echo n) load=$(cut -d' ' -f1 /proc/loadavg)"
    sleep 120
  done
}
sweep() {  # sweep <console> <mode...>
  local con=$1; shift
  local try
  for try in $(seq 1 20); do
    gate
    echo "$(date -u +%T) group start: $*"
    "$G/sweep-driver.sh" s1 "$@" >> "$G/$con" 2>&1; rc=$?
    if [ "$rc" -ne 0 ] && tail -3 "$G/$con" | grep -q '^sweep: '; then
      echo "$(date -u +%T) preflight refused; retry in 60s"; sleep 60; continue
    fi
    echo "$(date -u +%T) group end rc=$rc: $*"; return $rc
  done
}
export FIX120K=$W/fix120k/fix120k.db
case "${1:-all}" in
all)
  sweep s1a.console build status flicker-check status-seed-overlap overprovision-check overcount-check \
    limit-stall-check priority-fairness-check backlog-rescan-check bkill-hygiene runner-started-timeout-check \
    ttrmiss-check confirm-dead-leak report-storm report-storm-profile selfconnect-check idle-backlog-cpu \
    control-rpc-history dep-granularity-check exec-impossible-retries transient-start-retries runner-log-bytes \
    retention-check web-burst
  sweep s1b.console add-storm-fixture
  sweep s1b.console add-storm-lsf
  sweep s1b.console add-storm-lsf-fix120k
  sweep s1b.console unsuspend-burst
  sweep s1c.console start probe churn monitor stop
  sweep s1c.console limit-drain backup-stall-check report-storm-lsf crash-recovery
  gate; echo "$(date -u +%T) speed start"; "$G/speed-drive.sh" > "$G/speed.console" 2>&1; echo "$(date -u +%T) speed end rc=$?"
  ;;
rest)
  sweep s1b.console add-storm-lsf
  sweep s1b.console add-storm-lsf-fix120k
  sweep s1b.console unsuspend-burst
  sweep s1c.console start probe churn monitor stop
  sweep s1c.console limit-drain backup-stall-check report-storm-lsf crash-recovery
  gate; echo "$(date -u +%T) speed start"; "$G/speed-drive.sh" > "$G/speed.console" 2>&1; echo "$(date -u +%T) speed end rc=$?"
  # limit-drain leaves its dev manager up; stop it (verified pid + this root's jobs) as the first run did
  ( unset $(compgen -v | grep '^OS_'); export HOME=$W/home WRDEV_ROOT=$W/s1/root DEV_PORT=53520 DEV_WEB=53521 PROD_PORT=53522 PROD_WEB=53523
    /nfs/users/nfs_s/sb10/src/go/github.com/VertebrateResequencing/wr/developers/wrdev.sh stop ) > "$G/s1-stop-after-limit-drain.out" 2>&1
  echo "$(date -u +%T) wrdev stop rc=$?"
  sweep s1e.console prodsim
  for d in $W/s1/root/prodsim-*; do cp "$d/calls.tsv" "$G/prodsim-calls.tsv" && echo "$(date -u +%T) copied $d/calls.tsv"; cp "$d/report.txt" "$d/samples.tsv" "$d/restarts.tsv" "$d/lsf.tsv" "$G/" 2>/dev/null; done
  sweep s1e.console prod-start prod-stop dump clean
  gate; echo "$(date -u +%T) r1 start"; "$G/r1-drive.sh" > "$G/r1.console" 2>&1; echo "$(date -u +%T) r1 end rc=$?"
  ;;
esac
echo "$(date -u +%T) orchestrate ${1:-all} done"
