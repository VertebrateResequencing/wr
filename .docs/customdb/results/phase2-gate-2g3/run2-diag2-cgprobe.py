import time,sys
ds=[];end=time.time()+float(sys.argv[1])
while time.time()<end:
    t=time.monotonic(); open("/proc/self/cgroup").read(); d=time.monotonic()-t
    t2=time.monotonic(); open("/proc/self/stat").read(); d2=time.monotonic()-t2
    ds.append((d,d2)); time.sleep(0.02)
c=sorted(x[0] for x in ds); s=sorted(x[1] for x in ds)
q=lambda a,p:a[min(len(a)-1,int(p*len(a)))]*1000
import os
print(os.uname().nodename, os.uname().release, "n",len(c), "cgroup ms p50 %.3f p99 %.3f max %.3f"%(q(c,.5),q(c,.99),c[-1]*1000), "| stat ms p50 %.3f p99 %.3f max %.3f"%(q(s,.5),q(s,.99),s[-1]*1000), "| load", open("/proc/loadavg").read().split()[0])
