#!/usr/bin/env bash
# 1g.3 run3 (1g3run3b) analysis with the export's (5404c706) tools, read-only
# on the soak tree; dbstart runs on a scratch copy of the stopped store.
set -u
W=/nfs/hgi/wr/sb10-bigdb/customdb/g3r3b-analysis
T=/nfs/hgi/wr/sb10-bigdb/customdb/1g3run3b/src-5404c706/developers/soak
R=/nfs/hgi/wr/sb10-bigdb/customdb/1g3run3b/soak/run3
out=$R/prodsim-1796994473; rl=$R/runnerlogs; A=$W/a
step() { echo "$(date +%T) run3: $*"; }
mkdir -p "$W/store"; cd "$A" || exit 1
step copy; cp -a --sparse=always /nfs/hgi/wr/sb10-bigdb/customdb/1g3run3b/soak/run3/dbdir/db $W/store/ && du -sh $W/store; df -h /nfs/hgi | tail -1
step markers; nice -n 19 python3 -I $T/markers.py "$out" > markers.txt 2>&1
step doubles; nice -n 19 python3 -I $T/doubles.py "$out" "$A/doubles.tsv" > doubles.txt 2>&1
step runnerlogs; nice -n 19 python3 -I $T/runnerlogs.py "$rl" "$A/unacked.tsv" > runnerlogs.txt 2>&1
step latency; nice -n 19 python3 -I $T/latency.py "$out" "$rl" > latency.txt 2>&1
step rundepcheck; nice -n 19 python3 -I $T/rundepcheck.py "$out" > rundepcheck.txt 2>&1
step dbstart; /usr/bin/time -v $W/bin/dbstart "$W/store/db" > dbstart.tsv 2> dbstart.err; echo "dbstart rc=$?" >> dbstart.err
step starttimes; nice -n 19 python3 -I $T/starttimes.py "$out" "$A/dbstart.tsv" "$A/unacked.tsv" > starttimes.txt 2>&1
step relburycheck; nice -n 19 python3 -I $T/relburycheck.py "$out" "$rl" "$A/dbstart.tsv" > relburycheck.txt 2>&1
step soakgate; nice -n 19 python3 -I $T/soakgate.py --source wait "$out" "$rl" "$A/doubles.tsv" "$A/dbstart.tsv" > soakgate.txt 2> soakgate.err; echo "soakgate rc=$?" >> soakgate.err
step done
