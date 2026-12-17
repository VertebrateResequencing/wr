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

package main

import (
	"os"
	"path/filepath"
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

func TestFileMB(t *testing.T) {
	Convey("fileMB gives a file's size in whole MiB", t, func() {
		path := filepath.Join(t.TempDir(), "db")
		So(os.WriteFile(path, make([]byte, 3<<mibShift), 0o600), ShouldBeNil)

		So(fileMB(path), ShouldEqual, 3)
	})

	Convey("fileMB gives a store directory's size as the total of the files in it, at any depth", t, func() {
		dir := filepath.Join(t.TempDir(), "db")
		So(os.MkdirAll(filepath.Join(dir, "sub"), 0o700), ShouldBeNil)
		So(os.WriteFile(filepath.Join(dir, "a.wal"), make([]byte, 2<<mibShift), 0o600), ShouldBeNil)
		So(os.WriteFile(filepath.Join(dir, "sub", "b.hist"), make([]byte, 3<<mibShift), 0o600), ShouldBeNil)

		So(fileMB(dir), ShouldEqual, 5)
	})

	Convey("fileMB leaves out the directories' own sizes: a store directory whose files total a byte under "+
		"5MiB is 4MiB", t, func() {
		dir := t.TempDir()
		So(os.Mkdir(filepath.Join(dir, "sub"), 0o700), ShouldBeNil)
		So(os.WriteFile(filepath.Join(dir, "a"), make([]byte, 3<<mibShift), 0o600), ShouldBeNil)
		So(os.WriteFile(filepath.Join(dir, "sub", "b"), make([]byte, 2<<mibShift-1), 0o600), ShouldBeNil)

		So(fileMB(dir), ShouldEqual, 4)
	})

	Convey("fileMB gives a symlinked store directory's size as the total of the files in its target, as "+
		"<runDir>/db is when WRDEV_PRODSIM_DBDIR is set", t, func() {
		tmp := t.TempDir()
		target := filepath.Join(tmp, "elsewhere")
		So(os.MkdirAll(target, 0o700), ShouldBeNil)
		So(os.WriteFile(filepath.Join(target, "a.wal"), make([]byte, 4<<mibShift), 0o600), ShouldBeNil)

		link := filepath.Join(tmp, "db")
		So(os.Symlink(target, link), ShouldBeNil)

		So(fileMB(link), ShouldEqual, 4)
	})

	Convey("fileMB gives unknown for a path that does not exist", t, func() {
		So(fileMB(filepath.Join(t.TempDir(), "missing")), ShouldEqual, unknown)
	})
}
