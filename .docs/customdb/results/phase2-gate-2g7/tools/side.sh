#!/usr/bin/env bash
# side.sh <side> <starts> - time wr status -i on one side's isolated prod-mode manager.
set -u
S=<scratch>/impl2g7  # set to your scratch dir before running
SOAK=<scratch>/SOAK_RUNNING
side="$1"; starts="$2"
BIN="$S/bin/wr-$side"; RUN="$S/mgr-${side}_production"; OUT="$S/evidence/$side"
BIG=ip13.bsftools_stats; MIX=portal_20260724T115039_compress
mkdir -p "$OUT"
TSV="$OUT/timings.tsv"
[ -f "$TSV" ] || printf 'side\tstart\tseq\tphase\trg\tflags\tms\trc\tload1\n' > "$TSV"
w() { env -i PATH=/usr/bin:/bin HOME="$S/home" WR_CONFIG_DIR="$S/cfg-$side" "$BIN" "$@"; }
soakcheck() { if [ -e "$SOAK" ]; then echo "SOAK_RUNNING present: aborting" | tee -a "$OUT/log"; stop_mgr; exit 3; fi; }
loadwait() { local l; while :; do l=$(cut -d' ' -f1 /proc/loadavg); awk -v l="$l" 'BEGIN{exit !(l>8)}' || break; echo "load $l > 8, waiting" >> "$OUT/log"; sleep 30; done; }
alive() { [ -n "$1" ] && [ -e "/proc/$1" ] && [ "$(awk '{print $3}' "/proc/$1/stat" 2>/dev/null)" != Z ]; }
stop_mgr() {
  local pid; pid=$(cat "$RUN/pid" 2>/dev/null)
  timeout 300 env -i PATH=/usr/bin:/bin HOME="$S/home" WR_CONFIG_DIR="$S/cfg-$side" "$BIN" manager stop --deployment production >> "$OUT/log" 2>&1
  if alive "$pid"; then
    if tr '\0' ' ' < "/proc/$pid/cmdline" | grep -qF "$BIN manager start"; then
      for _ in $(seq 1 60); do alive "$pid" || break; sleep 1; done
      alive "$pid" && { echo "killing verified pid $pid" >> "$OUT/log"; kill -9 "$pid"; }
    fi
  fi
}
q() { # q <start> <seq> <phase> <rg> <flags...>
  local st="$1" sq="$2" ph="$3" rg="$4"; shift 4
  soakcheck; loadwait
  local l t0 t1 rc tag
  l=$(cut -d' ' -f1 /proc/loadavg)
  tag="s${st}-q${sq}-${ph}-${rg}-$(echo "$*" | tr -d ' -')"
  t0=$(date +%s%N)
  w status --deployment production -i "$rg" "$@" --timeout 900 > "$OUT/$tag.out" 2> "$OUT/$tag.err"; rc=$?
  t1=$(date +%s%N)
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n' "$side" "$st" "$sq" "$ph" "$rg" "${*:-default}" $(( (t1-t0)/1000000 )) "$rc" "$l" >> "$TSV"
}
for st in $(seq 1 "$starts"); do
  soakcheck; loadwait
  echo "== start $st $(date -Is) $(uptime)" >> "$OUT/log"
  python3 -I "$S/evict.py" "$RUN/db" >> "$OUT/log" 2>&1
  t0=$(date +%s%N)
  timeout 3600 env -i PATH=/usr/bin:/bin HOME="$S/home" WR_CONFIG_DIR="$S/cfg-$side" "$BIN" manager start --deployment production -s local --max_cores 1 --max_ram 1 -t 3600 >> "$OUT/log" 2>&1
  t1=$(date +%s%N)
  echo "start $st took $(( (t1-t0)/1000000 ))ms pid=$(cat "$RUN/pid" 2>/dev/null)" >> "$OUT/log"
  printf 'startms\t%s\t%d\n' "$st" $(( (t1-t0)/1000000 )) >> "$OUT/starts.tsv"
  # cold: the first query after start; starts 1..n/2 cold-time the default form, the rest -z --limit 1
  if [ "$st" -le $(( starts / 2 )) ]; then
    q "$st" 1 cold "$BIG"; q "$st" 2 warm "$BIG" -z --limit 1
  else
    q "$st" 1 cold "$BIG" -z --limit 1; q "$st" 2 warm "$BIG"
  fi
  q "$st" 3 warm "$BIG"; q "$st" 4 warm "$BIG" -z --limit 1
  q "$st" 5 first "$MIX"; q "$st" 6 first "$MIX" -z --limit 1
  q "$st" 7 warm "$MIX"; q "$st" 8 warm "$MIX" -z --limit 1
  stop_mgr
  echo "stopped $st $(date -Is)" >> "$OUT/log"
done
echo DONE >> "$OUT/log"
