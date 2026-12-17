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

func TestSettings(t *testing.T) {
	for _, key := range []string{"BSUBPACK_SLOTS", "BSUBPACK_SLOT_MEM", "BSUBPACK_PACK_MEM", "BSUBPACK_PACK_CORES",
		"BSUBPACK_MAX_PACKS", "BSUBPACK_QUEUE", "BSUBPACK_REAL_BIN", "BSUBPACK_PACK_BSUB_ARGS", "BSUBPACK_AGENT_IDLE",
		"BSUBPACK_PACK_MAX_AGE", "BSUBPACK_KEEP_FINISHED", "BSUBPACK_DAEMON_IDLE"} {
		t.Setenv(key, "")

		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}

	settingsOf := func(conf string) (*settings, error) {
		dir := t.TempDir()
		So(os.WriteFile(filepath.Join(dir, confFile), []byte(conf), 0o600), ShouldBeNil)

		return settingsFor(dir)
	}

	Convey("A conf's slots and slot memory give the pack memory, and a commented line is ignored", t, func() {
		s, err := settingsOf("BSUBPACK_SLOTS=4\nBSUBPACK_SLOT_MEM=100\n# BSUBPACK_QUEUE=long\n")
		So(err, ShouldBeNil)
		So(s.slots, ShouldEqual, 4)
		So(s.packMemMB, ShouldEqual, 400)
		So(s.queue, ShouldBeEmpty)
	})

	Convey("The environment overrides the conf", t, func() {
		Reset(func() { So(os.Unsetenv("BSUBPACK_SLOTS"), ShouldBeNil) })
		So(os.Setenv("BSUBPACK_SLOTS", "8"), ShouldBeNil)

		s, err := settingsOf("BSUBPACK_SLOTS=4\n")
		So(err, ShouldBeNil)
		So(s.slots, ShouldEqual, 8)
	})

	Convey("0 slots and a 0s agent idle are bad settings", t, func() {
		_, err := settingsOf("BSUBPACK_SLOTS=0\n")
		So(err, ShouldWrap, errBadSetting)

		_, err = settingsOf("BSUBPACK_AGENT_IDLE=0s\n")
		So(err, ShouldWrap, errBadSetting)
	})
}
