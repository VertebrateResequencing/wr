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

// This file holds the filesystem helpers every part of the store uses to
// rename and write its files durably.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// moveThemAside is the advice of a refusal whose sentinel does not give it.
const moveThemAside = "; move them aside"

// nameTakenError is the refusal of something at path, a name the store or its
// backup writes, that the store will not use: taken, such as
// errStoreNameTaken, naming path, then advice, if taken does not give it.
type nameTakenError struct {
	taken  error
	path   string
	advice string
}

// Error returns taken's message, then path and advice.
func (e *nameTakenError) Error() string {
	return fmt.Sprintf("%s: %s%s", e.taken, e.path, e.advice)
}

// Unwrap returns taken.
func (e *nameTakenError) Unwrap() error {
	return e.taken
}

// notRegular is refuseNotRegular, but returns fs.ErrNotExist if nothing is at
// path.
func notRegular(path string, taken error) error {
	info, err := os.Lstat(path)

	switch {
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		return &nameTakenError{taken: taken, path: path, advice: moveThemAside}
	}

	return nil
}

// namedUnder returns err with the path of every refusal in its tree of an
// entry in dir (see nameTakenError) named under name, the path dir was
// configured as (dir being the target of a symbolic link at it), wherever its
// message gives it, wrappers' messages included. A refusal of a path outside
// dir, such as a leftover beside it, keeps its real path.
func namedUnder(err error, dir, name string) error {
	if err == nil || dir == name {
		return err
	}

	var renames []string

	walkErrors(err, func(e error) {
		taken, ok := e.(*nameTakenError) //nolint:errorlint // walkErrors visits each error of the tree
		if !ok {
			return
		}

		if rel, errr := filepath.Rel(dir, taken.path); errr == nil && filepath.IsLocal(rel) {
			renames = append(renames, taken.path, filepath.Join(name, rel))
		}
	})

	if len(renames) == 0 {
		return err
	}

	return &renamedError{err: err, names: strings.NewReplacer(renames...)}
}

// walkErrors calls fn with err and every error its tree wraps, as errors.Is
// visits them.
func walkErrors(err error, fn func(error)) {
	if err == nil {
		return
	}

	fn(err)

	//nolint:errorlint // walks the tree itself, as errors.As stops at the first match
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		for _, inner := range e.Unwrap() {
			walkErrors(inner, fn)
		}
	case interface{ Unwrap() error }:
		walkErrors(e.Unwrap(), fn)
	}
}

// renamedError is err, whose message gives refusals' paths as names replaces
// them (see namedUnder).
type renamedError struct {
	err   error
	names *strings.Replacer
}

// Error returns err's message with names' replacements made.
func (e *renamedError) Error() string {
	return e.names.Replace(e.err.Error())
}

// Unwrap returns err.
func (e *renamedError) Unwrap() error {
	return e.err
}

// writeFileDurably writes content to path through a .tmp file, fsynced then
// renamed into place, and fsyncs path's directory, so that path is never seen
// partly written. Something other than a regular file at the .tmp's name is
// errStoreNameTaken, and left (see openStoreFile).
func writeFileDurably(path string, content []byte) error {
	tmp := path + storeTmpExt

	f, err := openStoreFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, errStoreNameTaken)
	if err != nil {
		return err
	}

	_, err = f.Write(content)
	if err == nil {
		err = f.Sync()
	}

	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}

	if err = storeRename(tmp, path); err != nil {
		return err
	}

	return syncDir(filepath.Dir(path))
}

// openStoreFile opens path, a name the store writes in its directory or in one
// wr made for it, with flag, unless something other than a regular file, such
// as a directory or a symbolic link, is there: that is taken, naming path (see
// refuseNotRegular), and is left as it is. One put there after that check is
// not followed, so nothing outside the directory is ever written through it.
// Every open that creates or truncates such a name goes through it.
func openStoreFile(path string, flag int, taken error) (*os.File, error) {
	if err := refuseNotRegular(path, taken); err != nil {
		return nil, err
	}

	return os.OpenFile(path, flag|syscall.O_NOFOLLOW, dbFilePermission)
}

// refuseNotRegular returns taken, naming path, if something other than a
// regular file, such as a directory or a symbolic link, is at path; nil if a
// regular file or nothing is; or the error of looking.
func refuseNotRegular(path string, taken error) error {
	err := notRegular(path, taken)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}

// storeRename renames src to dst, as every rename of the store's files does:
// it is renameChecked of os.Rename.
func storeRename(src, dst string) error {
	return renameChecked(os.Rename, src, dst)
}

// renameChecked renames src to dst with rename. When rename reports an error
// yet src is gone and dst is there, the rename happened, as one that a network
// filesystem retried after it succeeded can report, so it returns nil; else it
// returns rename's error. The check is made wherever the store lives. It cannot
// tell that from src having been removed by something else while dst was
// already there, which nothing but the store's own renames does.
func renameChecked(rename func(src, dst string) error, src, dst string) error {
	err := rename(src, dst)
	if err == nil {
		return nil
	}

	_, errSrc := os.Lstat(src)
	_, errDst := os.Lstat(dst)

	if errors.Is(errSrc, fs.ErrNotExist) && errDst == nil {
		return nil
	}

	return err
}

// syncDir fsyncs dir, making renames and creations in it durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}

	return errors.Join(d.Sync(), d.Close())
}

// underName returns err with the path of every refusal it holds of an entry
// in s.dir (see nameTakenError) named under s.name, dbFile as configured, as
// the open's refusal names it (see refuseStoreNamesTaken).
func (s *logStore) underName(err error) error {
	return namedUnder(err, s.dir, s.name)
}
