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

// This file rebuilds, in a restored store, each wal file from the parts an
// incremental backup holds of it (spec E4).

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/VertebrateResequencing/wr/jobqueue/wal"
)

// assembleWALParts rebuilds, in dir, each wal file whose parts an incremental
// backup holds (spec E4, "Location, lock, ..."): it concatenates them in
// offset order, from a whole wal file of that number if there is one, and
// stops at the first gap, leaving what follows to recovery as a torn tail;
// then it removes the parts.
func assembleWALParts(dir string) error {
	parts, err := walPartsIn(dir)
	if err != nil {
		return err
	}

	for n, ps := range parts {
		if err = assembleWALFile(dir, n, sortedParts(ps)); err != nil {
			return err
		}
	}

	return nil
}

// walPartsIn returns the wal parts and whole wal files in dir, by number.
func walPartsIn(dir string) (map[uint32][]backupPart, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	parts := make(map[uint32][]backupPart)

	for _, entry := range entries {
		n, off, ok := parseBackupPart(entry.Name())
		if !ok || !entry.Type().IsRegular() {
			continue
		}

		info, erri := entry.Info()
		if erri != nil {
			return nil, erri
		}

		parts[n] = append(parts[n], backupPart{name: entry.Name(), off: off, size: info.Size()})
	}

	return parts, nil
}

// assembleWALFile appends to wal file n in dir, created if need be, each of
// parts, sorted by offset, that starts where the file ends, until one does
// not, then removes every part but the whole file. When there is no whole file
// and no part starts at offset 0, it makes no file, only removing the parts.
func assembleWALFile(dir string, n uint32, parts []backupPart) error {
	whole := filepath.Base(wal.SegmentPath(dir, n))

	var end int64

	if parts[0].name == whole {
		end = parts[0].size
		parts = parts[1:]
	}

	tiled := 0

	for _, p := range parts {
		if p.off != end {
			break
		}

		end += p.size
		tiled++
	}

	var err error
	if tiled > 0 {
		err = appendParts(dir, wal.SegmentPath(dir, n), parts[:tiled])
	}

	for _, p := range parts {
		err = errors.Join(err, os.Remove(filepath.Join(dir, p.name)))
	}

	return err
}

// appendParts appends the content of each of parts, files in dir, to the file
// at path, creating it if need be, and fsyncs it. Something other than a
// regular file at path is errStoreNameTaken, and left (see openStoreFile).
func appendParts(dir, path string, parts []backupPart) error {
	out, err := openStoreFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, errStoreNameTaken)
	if err != nil {
		return err
	}

	for _, p := range parts {
		if err = appendFileTo(out, filepath.Join(dir, p.name)); err != nil {
			return errors.Join(err, out.Close())
		}
	}

	return errors.Join(out.Sync(), out.Close())
}

// appendFileTo copies the file at path to out.
func appendFileTo(out io.Writer, path string) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}

	_, err = io.Copy(out, in)

	return errors.Join(err, in.Close())
}
