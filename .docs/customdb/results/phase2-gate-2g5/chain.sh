#!/usr/bin/env bash
# phase 2 gate item 2g.5, Wednesday 2026-12-02: the gate soak (soak.sh gate 1)
# from 10:00:00 GMT, then TestAddLatency1000 x3 (addbench.sh 1-3), never
# overlapping. Refuses to start the soak after 10:30 (1h run + final stop must
# end well before 17:00) or the adds after 16:50; checks the export is still
# 4951d06a's tree, /tmp has at least 45G free and SOAK_RUNNING is absent.
set -u
W=/nfs/hgi/wr/sb10-bigdb/customdb/2g5
SP=/tmp/claude-11346/-nfs-users-nfs-s-sb10-src-go-github-com-VertebrateResequencing-wr/11ff1329-f08a-4839-8d20-e8b51f0456f7/scratchpad
src=$SP/impl2g5/src
DAY=2026-12-02
die() { echo "chain: $* ($(date -u))"; exit 1; }
at() { date -u -d "$DAY $1" +%s; }
echo "chain: pid $$, waiting for 10:00:00 UTC on $DAY ($(date -u))"
until [ "$(date +%s)" -ge "$(at 10:00:00)" ]; do sleep 1; done
[ "$(date +%s)" -le "$(at 10:30:00)" ] || die "too late for the soak"
[ -e "$SP/SOAK_RUNNING" ] && die "SOAK_RUNNING exists"
[ "$(git -C "$src" rev-parse 'HEAD^{tree}')" = 330fcb1edac47843aea6d7bc1818f7fa5de191c9 ] || die "export tree changed"
[ -z "$(git -C "$src" status --porcelain)" ] || die "export has changes"
tmpfree=$(df -B1G --output=avail /tmp | tail -1 | tr -d ' ')
[ "$tmpfree" -ge 45 ] || die "/tmp has ${tmpfree}G free, under 45G"
echo "chain: /tmp ${tmpfree}G free, load $(cut -d' ' -f1-3 /proc/loadavg); soak start $(date -u)"
"$W/tools/soak.sh" gate 1 > "$W/gate.out" 2>&1 < /dev/null
echo "chain: soak done rc=$? $(date -u)"
[ "$(date +%s)" -le "$(at 16:50:00)" ] || die "too late for the adds"
for n in 1 2 3; do
  "$W/tools/addbench.sh" $n; echo "chain: addbench $n rc=$? $(date -u)"
done
echo "chain: done $(date -u)"
