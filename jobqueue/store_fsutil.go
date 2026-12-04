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
	"io/fs"
	"os"
	"path/filepath"
)

// writeFileDurably writes content to path through a .tmp file, fsynced then
// renamed into place, and fsyncs path's directory, so that path is never seen
// partly written.
func writeFileDurably(path string, content []byte) error {
	tmp := path + storeTmpExt

	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, dbFilePermission)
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
