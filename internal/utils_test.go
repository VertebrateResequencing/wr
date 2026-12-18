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

package internal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VertebrateResequencing/wr/clog"
	. "github.com/smartystreets/goconvey/convey"
)

var errLegacyEOF = errors.New("EOF") // Regression sentinel for legacy close behaviour.

func TestTildaToHomeStripsOnlyTheLeadingTilda(t *testing.T) {
	Convey("Given a home directory", t, func() {
		home := t.TempDir()
		t.Setenv("HOME", home)

		Convey("TildaToHome replaces only a leading ~/ or a bare ~ with it", func() {
			for _, tc := range []struct{ path, want string }{
				{"~/~bk/db", filepath.Join(home, "~bk", "db")},
				{"~", home},
				{"~/db", filepath.Join(home, "db")},
				{"~/~/x", filepath.Join(home, "~", "x")},
				{"~bk/db", "~bk/db"},
				{"", ""},
			} {
				So(TildaToHome(tc.path), ShouldEqual, tc.want)
			}
		})
	})
}

func TestSplitCommaList(t *testing.T) {
	Convey("SplitCommaList splits on commas", t, func() {
		So(SplitCommaList("a,b"), ShouldResemble, []string{"a", "b"})

		Convey("dropping empty and whitespace-only elements", func() {
			So(SplitCommaList("interactive,"), ShouldResemble, []string{"interactive"})
			So(SplitCommaList(",a,, ,\t,b, "), ShouldResemble, []string{"a", "b"})
		})

		Convey("giving nothing for a list with no real element", func() {
			So(SplitCommaList(""), ShouldBeEmpty)
			So(SplitCommaList(", ,"), ShouldBeEmpty)
		})
	})
}

func TestBoundedShellOutput(t *testing.T) {
	ctx := context.Background()

	Convey("boundedShellOutput returns a script's stdout", t, func() {
		out, err := boundedShellOutput(ctx, "echo hi", time.Second)
		So(err, ShouldBeNil)
		So(string(out), ShouldEqual, "hi\n")
	})

	Convey("boundedShellOutput returns by its deadline from a script that hangs "+
		"with a descendant holding its stdout", t, func() {
		const bound = 200 * time.Millisecond

		// the sleep outlives the bound by far less than a test's timeout, so
		// the processes left behind are soon gone; the timeout plus WaitDelay
		// let it take at most twice the bound
		start := time.Now()
		_, err := boundedShellOutput(ctx, "sleep 3 | cat", bound)
		elapsed := time.Since(start)

		So(err, ShouldNotBeNil)
		So(elapsed, ShouldBeLessThan, 2*time.Second)
	})
}

type wrappedEOFCloser struct{}

func (wrappedEOFCloser) Close() error {
	return fmt.Errorf("wrapped close: %w", io.EOF)
}

func TestUtilsErrorWrapping(t *testing.T) {
	Convey("Given utility errors with context", t, func() {
		Convey("PathToContent preserves the read failure cause", func() {
			_, err := PathToContent(filepath.Join(t.TempDir(), "missing"))

			So(err, ShouldNotBeNil)
			So(errors.Is(err, os.ErrNotExist), ShouldBeTrue)
		})

		Convey("LogClose ignores wrapped EOF close errors", func() {
			buff := clog.ToBufferAtLevel("warn")

			defer clog.ToDefault()

			LogClose(context.Background(), wrappedEOFCloser{}, "wrapped eof")

			So(buff.String(), ShouldEqual, "")
		})

		Convey("LogClose still ignores legacy EOF string close errors", func() {
			buff := clog.ToBufferAtLevel("warn")

			defer clog.ToDefault()

			LogClose(context.Background(), legacyEOFCloser{}, "legacy eof")

			So(buff.String(), ShouldEqual, "")
		})
	})
}

type legacyEOFCloser struct{}

func (legacyEOFCloser) Close() error {
	return errLegacyEOF
}

func TestLogPanicLogsThePanicSite(t *testing.T) {
	Convey("LogPanic, deferred in a function that panics, logs where the panic happened", t, func() {
		buff := clog.ToBufferAtLevel("crit")

		defer clog.ToDefault()

		panicsUnderLogPanic(context.Background())

		logged := buff.String()
		So(logged, ShouldContainSubstring, `msg="test goroutine panic"`)
		So(logged, ShouldContainSubstring, `err="deliberate test panic"`)
		So(logged, ShouldContainSubstring, "internal.panicsUnderLogPanic(")
		So(logged, ShouldContainSubstring, "utils_test.go:")
	})
}

// panicsUnderLogPanic panics with LogPanic deferred, as a goroutine in wr
// would, so the test can look for this function in the logged stack.
func panicsUnderLogPanic(ctx context.Context) {
	defer LogPanic(ctx, "test goroutine", false)

	panic("deliberate test panic")
}

func TestDotDotPaths(t *testing.T) {
	Convey("Given a directory holding a store directory, and a link to a directory beside it", t, func() {
		root := t.TempDir()
		sub := filepath.Join(root, "real", "sub")
		store := filepath.Join(root, "real", "wrdb")
		data := filepath.Join(root, "data")

		So(os.MkdirAll(sub, 0o700), ShouldBeNil)
		So(os.MkdirAll(filepath.Join(store, "x"), 0o700), ShouldBeNil)
		So(os.Mkdir(data, 0o700), ShouldBeNil)
		So(os.Symlink(sub, filepath.Join(data, "link")), ShouldBeNil)

		link := filepath.Join(data, "link")
		spellings := []string{
			link + "/../wrdb/.",
			link + "/./.././wrdb//.",
			store + "/x/..",
			link + "/../wrdb/x/..",
			link + "/../wrdb/x/../.",
		}

		Convey("CleanPath of a path going up to it keeps its \"..\" and drops its \".\" elements, naming it", func() {
			for _, path := range spellings {
				cleaned := CleanPath(path)
				So(strings.Split(cleaned, "/"), ShouldNotContain, ".")
				So(HoldsDotDot(cleaned), ShouldBeTrue)
				soSameFile(cleaned, store)
			}
		})

		Convey("DirOf of a path going up to it names its directory", func() {
			for _, path := range spellings {
				soSameFile(DirOf(path), filepath.Join(root, "real"))
			}
		})

		Convey("SidecarBase of a path going up to it is a path naming it whose last element is its own, so "+
			"a name made by appending to that is beside it, not in it", func() {
			for _, path := range spellings {
				base := SidecarBase(path)
				soSameFile(base, store)
				So(filepath.Base(base), ShouldEqual, "wrdb")
			}
		})

		Convey("SidecarBase of a relative path going up to it from the working directory, through the link, is "+
			"a path naming it whose last element is its own", func() {
			t.Chdir(data)

			for _, path := range []string{"link/../wrdb/.", "link/../wrdb/x/..", "link/../wrdb/x/../."} {
				base := SidecarBase(path)
				soSameFile(base, store)
				So(filepath.Base(base), ShouldEqual, "wrdb")
			}
		})

		Convey("a path without \"..\" is cleaned and given a directory as filepath gives them, and, its last "+
			"element a name, is its own SidecarBase, cleaned", func() {
			path := store + "/./x//"
			So(CleanPath(path), ShouldEqual, filepath.Clean(path))
			So(DirOf(path), ShouldEqual, filepath.Dir(path))
			So(SidecarBase(path), ShouldEqual, filepath.Clean(path))
			So(SidecarBase("queue.db"), ShouldEqual, "queue.db")
			So(SidecarBase(""), ShouldEqual, "")
		})
	})

	Convey("A name holding \"..\" has no \"..\" element, and its directory is as filepath.Dir gives it", t, func() {
		So(HoldsDotDot("/x/a..b"), ShouldBeFalse)
		So(DirOf("/x/a..b"), ShouldEqual, "/x")
		So(DirOf("a..b"), ShouldEqual, ".")
	})

	Convey("SidecarBase of a path ending in \"..\" that cannot be resolved is that path", t, func() {
		missing := filepath.Join(t.TempDir(), "missing", "a")
		So(SidecarBase(missing+"/.."), ShouldEqual, missing+"/..")
	})
}

// soSameFile asserts that path and want name the same existing file.
func soSameFile(path, want string) {
	got, err := os.Stat(path)
	So(err, ShouldBeNil)

	wanted, err := os.Stat(want)
	So(err, ShouldBeNil)
	So(os.SameFile(got, wanted), ShouldBeTrue)
}
