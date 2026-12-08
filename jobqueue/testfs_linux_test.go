//go:build linux

/*******************************************************************************
 * Copyright (c) 2026 Genome Research Ltd.
 *
 * Author: Sendu Bala <sb10@sanger.ac.uk>
 *
 * Permission is hereby granted, free of charge, to any person obtaining
 * a copy of this software and associated documentation files (the
 * "Software"), to deal in the Software without restriction, including
 * without limitation the rights to use, copy, modify, merge, publish,
 * distribute, sublicense, and/or sell copies of the Software, and to
 * permit persons to whom the Software is furnished to do so, subject to
 * the following conditions:
 *
 * The above copyright notice and this permission notice shall be included
 * in all copies or substantial portions of the Software.
 *
 * THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND,
 * EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF
 * MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT.
 * IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY
 * CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT,
 * TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE
 * SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
 ******************************************************************************/

package jobqueue

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	. "github.com/smartystreets/goconvey/convey"
	"golang.org/x/sys/unix"
)

// residencyUnobservable returns why files in dir cannot show whether pages are
// kept in the page cache or dropped from it, or "" if they can: a probe file
// there, written, synced, renamed and opened again, as the tests' files are,
// must have its pages resident, as on ext4 (NFS's mincore then shows none),
// and must lose them on FADV_DONTNEED (tmpfs keeps them).
func residencyUnobservable(dir string) string {
	w, err := os.CreateTemp(dir, "residency-probe")
	So(err, ShouldBeNil)

	const size = 16 << 12

	_, err = w.Write(make([]byte, size))
	So(err, ShouldBeNil)
	So(w.Sync(), ShouldBeNil)
	So(w.Close(), ShouldBeNil)

	path := w.Name() + ".renamed"
	So(os.Rename(w.Name(), path), ShouldBeNil)

	defer func() { So(os.Remove(path), ShouldBeNil) }()

	f, err := os.Open(path)
	So(err, ShouldBeNil)

	defer f.Close()

	if residentFraction(f, size) == 0 {
		return "a file written, synced, renamed and opened again there shows no page resident (as on NFS)"
	}

	So(unix.Fadvise(int(f.Fd()), 0, size, unix.FADV_DONTNEED), ShouldBeNil)

	if residentFraction(f, size) == 1 {
		return "FADV_DONTNEED leaves its pages resident there (as on tmpfs)"
	}

	return ""
}

// failWritesTo makes writes to the file at path, which this process has
// open, fail with ENOSPC, as on a full disk, by putting /dev/full in place of
// each of its descriptors open on it.
func failWritesTo(path string) error {
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		return err
	}

	defer full.Close()

	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return err
	}

	replaced := 0

	for _, entry := range entries {
		target, errl := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if errl != nil || target != path {
			continue
		}

		fd, errc := strconv.Atoi(entry.Name())
		if errc != nil {
			return errc
		}

		if err = unix.Dup3(int(full.Fd()), fd, unix.O_CLOEXEC); err != nil {
			return err
		}

		replaced++
	}

	if replaced == 0 {
		return fmt.Errorf("%w: no descriptor of this process is open on %s", os.ErrNotExist, path)
	}

	return nil
}
