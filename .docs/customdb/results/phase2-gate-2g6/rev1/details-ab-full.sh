#!/usr/bin/env bash
# alternate 6 rounds of BenchmarkFullDetailsAB/{1000,10000} on d1a4b6d7 (dev), 8b7ccade (p1) and 4951d06a (head)
set -u
S=$(dirname "$(readlink -f "$0")")  # holds ab/: the exports dev = d1a4b6d7, p1 = 8b7ccade, head = 4951d06a, each with details-ab-mkbench.py's file, and their <t>-fd.test binaries
unset $(compgen -v | grep '^OS_') 2>/dev/null
H=$(mktemp -d -p $S/ab); export HOME=$H TMPDIR=$S/ab/tmp; mkdir -p $TMPDIR
for r in 1 2 3 4 5 6; do
  for t in dev p1 head; do
    (cd $S/ab/$t/jobqueue && $S/ab/$t-fd.test -test.run '^$' -test.bench '^BenchmarkFullDetailsAB$/^(1000|10000)$' \
      -test.benchtime 1s -test.count 1 -test.benchmem 2>&1 | grep -E '^Benchmark' ) >> $S/ab/$t-fd3.txt
  done
  echo "round $r done $(date -u +%T) load $(cut -d' ' -f1 /proc/loadavg)"
done
echo "temp HOME left for manual removal: $H"
