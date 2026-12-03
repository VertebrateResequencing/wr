# writes jobqueue/zz_fulldetails_ab_test.go into an exported tree: a copy of
# benchRepGroupStatusDetails whose loop times retrieveCompleteJobsByRepGroup (the
# full-decode path the status web page's search takes) instead of the summary.
import re, sys
root, head = sys.argv[1], sys.argv[2] == "head"
src = open(root + "/jobqueue/status_summary_decode_test.go").read()
i = src.index("func benchRepGroupStatusDetails(")
j = src.index("\n}\n", i) + 3
fn = src[i:j].replace("benchRepGroupStatusDetails", "benchFullDetailsAB")
fn = fn.replace("retrieveCompleteJobStatusByRepGroup(statusSummaryDecodeRepGroup, true)",
                "retrieveCompleteJobsByRepGroup(statusSummaryDecodeRepGroup)")
assert "retrieveCompleteJobsByRepGroup(" in fn
args = ", statusSummaryStartZoneMinutes, statusSummaryStartZoneMinutes" if head else ""
imports = re.search(r"import \((.*?)\)", src, re.S).group(0)
out = "package jobqueue\n\n" + imports + "\n\nfunc BenchmarkFullDetailsAB(b *testing.B) {\n" \
    "\tfor _, n := range []int{1000, 10000} {\n\t\tb.Run(strconv.Itoa(n), func(b *testing.B) { benchFullDetailsAB(b, n" + args + ") })\n\t}\n}\n\n" + fn
open(root + "/jobqueue/zz_fulldetails_ab_test.go", "w").write(out)
