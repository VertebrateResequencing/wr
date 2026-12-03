#!/usr/bin/env python3
# Copyright (c) 2026 Genome Research Ltd.
#
# Author: Sendu Bala <sb10@sanger.ac.uk>
#
# Permission is hereby granted, free of charge, to any person obtaining
# a copy of this software and associated documentation files (the
# "Software"), to deal in the Software without restriction, including
# without limitation the rights to use, copy, modify, merge, publish,
# distribute, sublicense, and/or sell copies of the Software, and to
# permit persons to whom the Software is furnished to do so, subject to
# the following conditions:
#
# The above copyright notice and this permission notice shall be included
# in all copies or substantial portions of the Software.
#
# THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND,
# EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF
# MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT.
# IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY
# CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT,
# TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE
# SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
"""Write the speedjudge cases derived from round 4's recorded run of
BenchmarkRepGroupFullDetails (bugfix 261130 item 15).

usage: coldreads.py <benchstat>

item15-r4 holds that run's benchstat.csv and verdict as speed.sh recorded
them (not its benchstat-tol.csv, the same bytes, as these benchmarks report no
reserve counts), and its base.txt and head.txt cut to
BenchmarkRepGroupFullDetails' lines.
Each case below changes head's lines (or both trees') by fixed factors, round
by round, and writes its base.txt, head.txt and the benchstat.csv that
<benchstat> (the version speed.sh pins) makes of them. These benchmarks report
no reserve counts, so no case needs a tolerant CSV.
"""

import os
import re
import subprocess
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
SOURCE = os.path.join(HERE, "item15-r4")
LINE = re.compile(r"^(BenchmarkRepGroupFullDetails/(\d+)/(cold|warm)-\d+\s+\d+)((?:\s+[0-9.e+]+ \S+)+)$")


def figures(text):
    """Return each benchmark line's name and figures by unit, in file order."""
    rows = []
    for line in text.splitlines():
        m = LINE.match(line)
        if not m:
            continue
        pairs = m.group(4).split()
        rows.append((m.group(1), m.group(2), m.group(3),
                     {pairs[i + 1]: float(pairs[i]) for i in range(0, len(pairs), 2)}))
    return rows


def render(header, rows):
    out = [header]
    for prefix, _, _, figs in rows:
        out.append(prefix + "".join(f"\t{v:.12g} {u}" for u, v in figs.items()))
    return "\n".join(out) + "\n"


def scale(rows, mode, unit, factor, size=None):
    """Return rows with unit scaled by factor on mode's rows (of size, if
    given)."""
    out = []
    for prefix, sz, md, figs in rows:
        figs = dict(figs)
        if md == mode and (size is None or sz == size):
            figs[unit] *= factor
        out.append((prefix, sz, md, figs))
    return out


def warm_slower(base, head, factor):
    """Return head with each warm round's ns/op factor times base's same
    round."""
    out = []
    seen = {}
    base_by = {}
    for prefix, _, md, figs in base:
        base_by.setdefault(prefix.split()[0], []).append(figs)
    for prefix, sz, md, figs in head:
        name = prefix.split()[0]
        i = seen.get(name, 0)
        seen[name] = i + 1
        figs = dict(figs)
        if md == "warm":
            figs["ns/op"] = base_by[name][i]["ns/op"] * factor
        out.append((prefix, sz, md, figs))
    return out


def main():
    benchstat = sys.argv[1]
    with open(os.path.join(SOURCE, "base.txt")) as f:
        base_text = f.read()
    with open(os.path.join(SOURCE, "head.txt")) as f:
        head_text = f.read()
    header = "\n".join(base_text.splitlines()[:4])
    base, head = figures(base_text), figures(head_text)

    cases = {
        # Round 4's cold reads 30% slower: 1.91 and 1.82 times base, past the
        # 1.75 guard on round 4's 1.47 and 1.40, though both under 5ms.
        "item15-cold-30pc-slower": (base, scale(head, "cold", "ns/op", 1.3)),
        # Round 4's cold reads twice as slow: 2.94 and 2.80 times base.
        "item15-cold-x2": (base, scale(head, "cold", "ns/op", 2)),
        # Warm reads 15% slower than base's: no limit, so the raw rule fails
        # them.
        "item15-warm-15pc-slower": (base, warm_slower(base, head, 1.15)),
        # Round 4's cold B/op 40% higher: 3.67 and 4.53 times base, past 3.5.
        "item15-cold-bytes-40pc-more": (base, scale(head, "cold", "B/op", 1.4)),
        # Both trees' 20KB cold reads 2.5 times slower (a bigger read or slower
        # host): the same 1.40 times base, but a 5.8ms median, past 5ms.
        "item15-cold-over-5ms": (scale(base, "cold", "ns/op", 2.5, "20480"),
                                 scale(head, "cold", "ns/op", 2.5, "20480")),
    }

    for case, (b, h) in cases.items():
        d = os.path.join(HERE, case)
        os.makedirs(d, exist_ok=True)
        with open(os.path.join(d, "base.txt"), "w") as f:
            f.write(render(header, b))
        with open(os.path.join(d, "head.txt"), "w") as f:
            f.write(render(header, h))
        csv = subprocess.run(
            [benchstat, "-format", "csv", "base=base.txt", "head=head.txt"],
            cwd=d, check=True, capture_output=True, text=True).stdout
        with open(os.path.join(d, "benchstat.csv"), "w") as f:
            f.write(csv)


if __name__ == "__main__":
    main()
