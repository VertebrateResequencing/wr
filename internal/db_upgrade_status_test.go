/*******************************************************************************
 * Copyright (c) 2026 Genome Research Ltd.
 *
 * Author: Sendu Bala <sb10@sanger.ac.uk>
 *
 * Permission is hereby granted, free of charge, to any person obtaining
 * a copy of this software and associated documentation files (the
 * "Software"), to deal in the Software without restriction, including
 * without limitation the rights to use, copy, modify, merge, publish,
 * distribute, sublicense, and/or sell copies of the Software, and to permit
 * persons to whom the Software is furnished to do so, subject to the following
 * conditions:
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

package internal

import (
	"os"
	"path/filepath"
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

func TestDBUpgradeStatusFileReplacement(t *testing.T) {
	Convey("DB upgrade status replacement retries after destination-exists rename failures", t, func() {
		dir := t.TempDir()
		tmpName := filepath.Join(dir, "status.tmp")
		path := filepath.Join(dir, "status")

		So(os.WriteFile(path, []byte("old"), 0o600), ShouldBeNil)

		renameCalls := 0
		rename := func(oldName, newName string) error {
			renameCalls++

			So(oldName, ShouldEqual, tmpName)
			So(newName, ShouldEqual, path)

			if renameCalls == 1 {
				return &os.LinkError{Op: "rename", Old: oldName, New: newName, Err: os.ErrExist}
			}

			return nil
		}

		err := replaceDBUpgradeStatusFileWith(tmpName, path, rename, os.Remove, os.Stat)
		So(err, ShouldBeNil)
		So(renameCalls, ShouldEqual, 2)

		_, err = os.Stat(path)
		So(os.IsNotExist(err), ShouldBeTrue)
	})
}

func TestDBUpgradeStatusDotDotAfterLinkedDir(t *testing.T) {
	Convey("Given a db file going up out of a linked directory, beside an unwritable directory holding the "+
		"link", t, func() {
		root := t.TempDir()
		sub := filepath.Join(root, "real", "sub")
		data := filepath.Join(root, "data")

		So(os.MkdirAll(sub, 0o700), ShouldBeNil)
		So(os.Mkdir(data, 0o700), ShouldBeNil)
		So(os.Symlink(sub, filepath.Join(data, "link")), ShouldBeNil)

		Reset(func() { So(os.Chmod(data, 0o700), ShouldBeNil) })

		So(os.Chmod(data, 0o500), ShouldBeNil)

		dbFile := filepath.Join(data, "link") + "/../wrdb"
		original := DBUpgradeStatus{State: DBStartupRecoveryState, Detail: "dotdot"}

		Convey("its status is written and read where the kernel reaches it, the link's target's parent", func() {
			So(WriteDBUpgradeStatus(dbFile, original), ShouldBeNil)

			status, _, err := ReadDBUpgradeStatus(dbFile)
			So(err, ShouldBeNil)
			So(status.Detail, ShouldEqual, original.Detail)

			entries, err := os.ReadDir(filepath.Join(root, "real"))
			So(err, ShouldBeNil)
			So(entries, ShouldHaveLength, 2)
		})
	})
}

func TestDBUpgradeStatusDotDotLast(t *testing.T) {
	Convey("Given a store directory holding a directory", t, func() {
		dbFile := filepath.Join(t.TempDir(), "wrdb")
		inside := filepath.Join(dbFile, "x")
		So(os.MkdirAll(inside, 0o700), ShouldBeNil)

		original := DBUpgradeStatus{State: DBStartupRecoveryState, Detail: "dotdot last"}

		Convey("a status written for the db file named as going up out of that directory is beside the "+
			"store, read for the db file however named, and makes nothing in the store", func() {
			for _, named := range []string{inside + "/..", inside + "/../."} {
				So(WriteDBUpgradeStatus(named, original), ShouldBeNil)

				status, _, err := ReadDBUpgradeStatus(dbFile)
				So(err, ShouldBeNil)
				So(status.Detail, ShouldEqual, original.Detail)

				So(RemoveDBUpgradeStatus(named), ShouldBeNil)

				_, err = os.Stat(DBUpgradeStatusPath(dbFile))
				So(err, ShouldWrap, os.ErrNotExist)
			}

			entries, err := os.ReadDir(dbFile)
			So(err, ShouldBeNil)
			So(entries, ShouldHaveLength, 1)

			entries, err = os.ReadDir(inside)
			So(err, ShouldBeNil)
			So(entries, ShouldBeEmpty)
		})
	})
}

func TestDBUpgradeStatusRelativeDotLast(t *testing.T) {
	Convey("Given a store directory holding a directory, which is the working directory", t, func() {
		dbFile := filepath.Join(t.TempDir(), "wrdb")
		So(os.MkdirAll(filepath.Join(dbFile, "x"), 0o700), ShouldBeNil)

		reached, err := filepath.EvalSymlinks(dbFile)
		So(err, ShouldBeNil)

		t.Chdir(dbFile)

		Convey("the status path of the db file named relatively with a last \".\" or \"..\" is beside the "+
			"store, not in it", func() {
			for _, named := range []string{".", "./", "x/..", "x/../."} {
				So(DBUpgradeStatusPath(named), ShouldEqual, reached+".upgrade")
			}
		})
	})
}

func TestDBUpgradeStatusPathCleaned(t *testing.T) {
	Convey("The status path of a db file named with a trailing slash, a last \".\" or a doubled separator is "+
		"beside the store, not in it", t, func() {
		for _, named := range []string{"/x/wrdb/", "/x/wrdb/.", "/x/wrdb//", "/x/./wrdb"} {
			So(DBUpgradeStatusPath(named), ShouldEqual, "/x/wrdb.upgrade")
		}

		So(DBUpgradeStatusPath("queue.db"), ShouldEqual, "queue.db.upgrade")
	})
}

// TestDBUpgradeStatusTotalRoundTrip covers E4 acceptance test 1: Total is
// additive, so a file written without it is byte-identical to one written before
// the field existed and an older reader ignores it.
//
// The equality is scoped to the four payload fields because
// WriteDBUpgradeStatus overwrites PID and UpdatedAt and fills a zero StartedAt,
// so no whole-struct comparison can hold.
func TestDBUpgradeStatusTotalRoundTrip(t *testing.T) {
	Convey("A status with no total writes no total key", t, func() {
		dbFile := filepath.Join(t.TempDir(), "db")
		original := DBUpgradeStatus{State: DBStartupRecoveryState, Detail: "no total here"}

		So(WriteDBUpgradeStatus(dbFile, original), ShouldBeNil)
		So(readDBUpgradeStatusJSON(t, dbFile), ShouldNotContainSubstring, `"total"`)

		status, _, err := ReadDBUpgradeStatus(dbFile)
		So(err, ShouldBeNil)
		So(status.State, ShouldEqual, original.State)
		So(status.Detail, ShouldEqual, original.Detail)
		So(status.Processed, ShouldEqual, 0)
		So(status.Total, ShouldEqual, 0)
	})

	Convey("A status with a total writes and reads it back", t, func() {
		dbFile := filepath.Join(t.TempDir(), "db")
		original := DBUpgradeStatus{
			State: DBStartupRecoveryState, Detail: "1m2s elapsed", Processed: 9000, Total: 150472,
		}

		So(WriteDBUpgradeStatus(dbFile, original), ShouldBeNil)
		So(readDBUpgradeStatusJSON(t, dbFile), ShouldContainSubstring, `"total": 150472`)

		status, _, err := ReadDBUpgradeStatus(dbFile)
		So(err, ShouldBeNil)
		So(status.State, ShouldEqual, original.State)
		So(status.Detail, ShouldEqual, original.Detail)
		So(status.Processed, ShouldEqual, original.Processed)
		So(status.Total, ShouldEqual, original.Total)
	})
}

func readDBUpgradeStatusJSON(t *testing.T, dbFile string) string {
	t.Helper()

	payload, err := os.ReadFile(DBUpgradeStatusPath(dbFile))
	So(err, ShouldBeNil)

	return string(payload)
}
