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

// Package soak holds the soak harness's scripts; this test runs soakgate.py's
// case harness, so make test and CI check the gate the soaks rest on.
package soak

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

const soakgateCases = "testdata/soakgate"

func TestSoakgateCases(t *testing.T) {
	Convey("soakgate.py gives each case under testdata/soakgate its expected output and exit status", t, func() {
		entries, err := os.ReadDir(soakgateCases)
		So(err, ShouldBeNil)

		cases := 0

		for _, e := range entries {
			if e.IsDir() {
				cases++
			}
		}

		So(cases, ShouldBeGreaterThan, 0)

		//nolint:noctx // A local script whose cases each run one short python3.
		cmd := exec.Command("bash", soakgateCases+"/run.sh")

		cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")

		out, err := cmd.CombinedOutput()
		So(strings.TrimSpace(string(out)), ShouldEndWith, "PASS: "+strconv.Itoa(cases)+" soakgate cases")
		So(string(out), ShouldNotContainSubstring, "FAIL")
		So(err, ShouldBeNil)
	})
}
