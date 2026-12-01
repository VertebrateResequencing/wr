"""Evict a file, or every file under a directory, from the page cache."""
import os
import sys

def evict(p):
    fd = os.open(p, os.O_RDONLY)
    try:
        os.posix_fadvise(fd, 0, 0, os.POSIX_FADV_DONTNEED)
    finally:
        os.close(fd)

n = 0
for root in sys.argv[1:]:
    if os.path.isfile(root):
        evict(root); n += 1
        continue
    for d, _, fs in os.walk(root):
        for f in fs:
            p = os.path.join(d, f)
            if os.path.isfile(p) and not os.path.islink(p):
                evict(p); n += 1
print(f"evicted {n} files")
