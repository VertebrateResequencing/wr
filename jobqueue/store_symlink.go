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

// This file resolves a dbFile that is a symbolic link to the path the store is
// opened at (spec E2).

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/VertebrateResequencing/wr/internal"
)

const (
	// storeMaxLinks is how many symbolic links resolveDBFile follows before it
	// gives up, as Linux's path lookup does.
	storeMaxLinks = 40

	// storeLookupOp is the op of the error a lookup of dbFile through its
	// links fails with, as an open of dbFile would.
	storeLookupOp = "open"
)

// ResolveDBFile returns dbFile, absolute (see reachedDBFile), or, if it is a
// symbolic link, the path the last of the links it leads through names, whether
// or not anything is there, or, if it holds a ".." element, the path the kernel
// reaches by it (see reachedDBFile), which is where a manager start opens the
// store (spec E2), so where a cloud teardown or deploy works on it (spec E7).
// Unlike an open, it does not refuse a ".corrupt" beside a dbFile that is a
// link, which a teardown never touches and the next open refuses. Its errors
// name dbFile as configured.
func ResolveDBFile(dbFile string) (string, error) {
	return followDBFileLinks(cleanStorePath(dbFile), false)
}

// resolveDBFile returns dbFile, absolute (see reachedDBFile), or, if it is a
// symbolic link, the path the last of the links it leads through names, whether
// or not anything is there, or, if it holds a ".." element, the path the kernel
// reaches by it (spec E2, see reachedDBFile): the store is opened, converted,
// restored and wiped there, as the bbolt store opened or created its file at a
// link's target, while its lock stays beside dbFile. Working at the link itself
// would rename or replace the link, and build the store beside it rather than
// where it points. A ".corrupt" beside a dbFile that is a link was not left by
// a restore, which works at the target, so it is refused as beside any dbFile
// that is not a store directory (see refuseCorruptBeside). An error looking at
// a link's target names it as dbFile, as configured, as an error opening dbFile
// through the links would.
func resolveDBFile(dbFile string) (string, error) {
	return followDBFileLinks(dbFile, true)
}

// followDBFileLinks is resolveDBFile, refusing a ".corrupt" beside a dbFile
// that is a link only if refuseCorrupt.
func followDBFileLinks(dbFile string, refuseCorrupt bool) (string, error) {
	path, err := reachedDBFile(dbFile)
	if err != nil {
		return "", err
	}

	for followed := 0; ; followed++ {
		target, err := linkTarget(path)
		if err != nil || target == "" {
			return path, namedUnder(err, path, dbFile)
		}

		if err = mayFollowLink(dbFile, path, followed, refuseCorrupt); err != nil {
			return "", err
		}

		if path, err = linkedPath(path, target); err != nil {
			return "", &fs.PathError{Op: storeLookupOp, Path: dbFile, Err: lookupErrno(err)}
		}
	}
}

// reachedDBFile returns dbFile, absolute, or, if it holds a ".." element,
// which cleanStorePath keeps, the path the kernel reaches by it (see
// reachedPath), so that the paths built from it by joining names to it, which
// cleans them, name what the kernel reaches, and those built by appending a
// suffix to it, such as a ".restoring" or ".corrupt", are beside the store,
// never in it nor in the working directory, as they would be for a relative
// "." or "..". A relative dbFile is appended to the working directory, not
// cleaned as text (see internal.CleanPath), so a ".." in it goes up from where
// the kernel would. Its error names dbFile, as configured.
func reachedDBFile(dbFile string) (string, error) {
	path, err := absDBFile(dbFile)
	if err != nil {
		return "", &fs.PathError{Op: storeLookupOp, Path: dbFile, Err: err}
	}

	if !internal.HoldsDotDot(path) {
		return path, nil
	}

	if path, err = reachedPath(path); err != nil {
		return "", &fs.PathError{Op: storeLookupOp, Path: dbFile, Err: lookupErrno(err)}
	}

	return path, nil
}

// refuseCorruptBesideLink refuses a ".corrupt" beside link, the path dbFile
// reaches (see reachedDBFile), rather than one appended to dbFile as
// configured, which for a "." names an entry in the store. It names the
// ".corrupt" as configured, beside dbFile, if that is the same path made
// absolute, else as checked.
func refuseCorruptBesideLink(dbFile, link string) error {
	corrupt := link + storeCorruptSuffix
	if configured := dbFile + storeCorruptSuffix; sameAbsPath(configured, corrupt) {
		corrupt = configured
	}

	return refuseCorruptBeside(dbFile, corrupt)
}

// sameAbsPath reports whether path, made absolute as absDBFile makes it, is
// abs.
func sameAbsPath(path, abs string) bool {
	made, err := absDBFile(path)

	return err == nil && made == abs
}

// absDBFile returns dbFile if it is absolute or "", else it appended to the
// working directory, as internal.CleanPath gives it.
func absDBFile(dbFile string) (string, error) {
	if dbFile == "" || filepath.IsAbs(dbFile) {
		return dbFile, nil
	}

	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}

	return internal.CleanPath(wd + string(filepath.Separator) + dbFile), nil
}

// linkTarget returns the path the symbolic link at path names, as the link
// holds it, or "" if path is not a link or does not exist.
func linkTarget(path string) (string, error) {
	info, err := os.Lstat(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil
	case err != nil:
		return "", err
	case info.Mode()&os.ModeSymlink == 0:
		return "", nil
	}

	return os.Readlink(path)
}

// mayFollowLink returns ELOOP if followDBFileLinks has followed storeMaxLinks
// links from dbFile already, so as many as Linux follows, and, if
// refuseCorrupt, before it follows the first refuses a ".corrupt" beside path,
// the link dbFile reaches (see resolveDBFile and refuseCorruptBesideLink).
func mayFollowLink(dbFile, path string, followed int, refuseCorrupt bool) error {
	switch {
	case followed == storeMaxLinks:
		return fmt.Errorf("%s: %w", dbFile, syscall.ELOOP)
	case followed == 0 && refuseCorrupt:
		return refuseCorruptBesideLink(dbFile, path)
	default:
		return nil
	}
}

// linkedPath returns the path that target, read from the symbolic link at
// link, names, as the kernel resolves it (see reachedPath): relative to link's
// directory if it is relative.
func linkedPath(link, target string) (string, error) {
	if !filepath.IsAbs(target) {
		target = filepath.Dir(link) + string(filepath.Separator) + target
	}

	return reachedPath(target)
}

// reachedPath returns the path that path names as the kernel resolves it, with
// its directory's links followed before any ".." in it, so that one goes up
// from where a linked directory leads rather than from the link. Its last
// element is left unresolved, for resolveDBFile to follow if it is a link. A
// last element of "." or ".." joins the resolved directory as the kernel would
// take it. If its directory does not exist, all of it is left unresolved,
// unless path holds a ".." element, which the kernel cannot pass through a
// missing directory, so that is ENOENT, as an open of path fails with, rather
// than a path lexically cleaned to one path does not lead to. Trailing
// separators are trimmed first (but not a lone root), so a missing last
// element before them is left unresolved like any other.
func reachedPath(path string) (string, error) {
	upward := internal.HoldsDotDot(path)

	if trimmed := strings.TrimRight(path, string(filepath.Separator)); trimmed != "" {
		path = trimmed
	}

	// Every caller's path holds a separator today (an absolute one, a link's
	// directory joined to its target, or a relative backup path holding
	// ".."); a bare name is taken in the working directory, as the kernel
	// would, rather than split at no separator.
	if !strings.ContainsRune(path, filepath.Separator) {
		path = "." + string(filepath.Separator) + path
	}

	i := strings.LastIndexByte(path, filepath.Separator)
	dir, base := path[:i+1], path[i+1:]

	resolved, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if upward {
			return "", syscall.ENOENT
		}

		return filepath.Clean(path), nil
	}

	if err != nil {
		return "", err
	}

	return filepath.Join(resolved, base), nil
}

// lookupErrno returns the errno that err, of filepath.EvalSymlinks, carries, as
// an open through the same links would fail with, so dropping the path inside
// dbFile's links it names; or ELOOP for one that carries none, which is its
// "too many links", as it has no sentinel for that and its other errors are
// errnos or those of Lstat and Readlink.
func lookupErrno(err error) error {
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		return errno
	}

	return syscall.ELOOP
}
