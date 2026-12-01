import csv, statistics, sys
rows = []
for p in sys.argv[1:]:
    with open(p) as f:
        rows += list(csv.DictReader(f, delimiter="\t"))
groups = {}
for r in rows:
    k = (r["rg"], r["flags"], r["phase"], r["side"])
    groups.setdefault(k, []).append(int(r["ms"]))
    assert r["rc"] == "0", r
for k in sorted(groups):
    v = groups[k]
    print("\t".join(k), len(v), statistics.median(v), min(v), max(v), " ".join(map(str, v)), sep="\t")
