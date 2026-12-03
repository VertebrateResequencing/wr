#!/usr/bin/env bash
# (rev1 copy: S is this script's directory; ab/ there holds the git archive exports p1 = 8b7ccade and head = 4951d06a and their jobqueue test binaries)
# alternate 6 rounds of BenchmarkRepGroupStatusDetails/{1000,10000} on 8b7ccade (phase 1 gate) and 4951d06a
set -u
S=$(dirname "$(readlink -f "$0")")
unset $(compgen -v | grep '^OS_') 2>/dev/null
H=$(mktemp -d -p $S/ab); export HOME=$H TMPDIR=$S/ab/tmp; mkdir -p $TMPDIR
for r in 1 2 3 4 5 6; do
  for t in p1 head; do
    (cd $S/ab/$t/jobqueue && $S/ab/$t.test -test.run '^$' -test.bench '^BenchmarkRepGroupStatusDetails$/^(1000|10000)$' \
      -test.benchtime 1s -test.count 1 -test.benchmem 2>&1 | grep -E '^Benchmark' ) >> $S/ab/$t.txt
  done
  echo "round $r done $(date -u +%T) load $(cut -d' ' -f1 /proc/loadavg)"
done
echo "temp HOME left for manual removal: $H"
