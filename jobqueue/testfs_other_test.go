//go:build !linux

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
	"errors"
	"fmt"
)

// residencyUnobservable returns why files in dir cannot show whether pages are
// kept in the page cache or dropped from it: FADV_DONTNEED, which the linux
// build uses to check that they can, is linux-only.
func residencyUnobservable(_ string) string {
	return "mincore and FADV_DONTNEED are checked on linux only"
}

// failWritesTo returns an error: it fails writes to path by putting /dev/full
// in place of the descriptors /proc/self/fd shows open on it, which the linux
// build has.
func failWritesTo(path string) error {
	return fmt.Errorf("%w: failing writes to %s needs linux's /proc/self/fd and /dev/full",
		errors.ErrUnsupported, path)
}
