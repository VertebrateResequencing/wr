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
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

func TestAgentElements(t *testing.T) {
	Convey("An element whose command exits 0 while its pack is ending is reported killed, as LSF reports "+
		"a job it killed", t, func() {
		a := newAgent(&settings{slots: 1}, assignPack, testHost)
		a.log = slog.New(slog.DiscardHandler)
		a.stopping.Store(true)

		a.start(startOrder{Key: firstID, ID: firstFakeID, Cmd: "exit 0", Cwd: t.TempDir()})
		a.reapers.Wait()

		a.mu.Lock()
		defer a.mu.Unlock()

		So(a.finished, ShouldHaveLength, 1)
		So(a.finished[0].Exit, ShouldEqual, exitSignalBase+int(syscall.SIGTERM))
	})

	Convey("An element's environment keeps the submission's variables but not its LSB_ ones", t, func() {
		a := &agent{pack: assignPack}
		env := a.envFor(startOrder{ID: firstFakeID, Env: []string{"LSB_SUBMIT_ONLY=1", "KEEP=1"}})

		So(env, ShouldContain, "KEEP=1")
		So(slices.ContainsFunc(env, func(kv string) bool { return kv == "LSB_SUBMIT_ONLY=1" }), ShouldBeFalse)
	})

	Convey("An element's stdout and stderr go to its -o file, named with its job id and index, when it has "+
		"no -e file, as LSF does", t, func() {
		dir := t.TempDir()
		a := newAgent(&settings{slots: 1}, assignPack, testHost)
		a.log = slog.New(slog.DiscardHandler)

		a.start(startOrder{
			Key: firstID + "[3]", ID: firstFakeID, Index: 3, Array: true, Cmd: "echo out; echo err >&2", Cwd: dir,
			Out: filepath.Join(dir, "%J.%I.log"),
		})
		a.reapers.Wait()

		data, err := os.ReadFile(filepath.Join(dir, strconv.Itoa(firstFakeID)+".3.log"))
		So(err, ShouldBeNil)
		So(string(data), ShouldEqual, "out\nerr\n")
	})

	Convey("Given an agent whose sync is in flight", t, func() {
		dir := t.TempDir()
		received, release := make(chan struct{}), make(chan struct{})

		var receivedOnce, releaseOnce sync.Once

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			receivedOnce.Do(func() { close(received) })

			select {
			case <-release:
			case <-time.After(testWait):
			}

			json.NewEncoder(w).Encode(syncResp{Seq: 1}) //nolint:errcheck // the agent checks it
		}))

		Reset(func() {
			releaseOnce.Do(func() { close(release) })
			srv.Close()
		})

		So(os.WriteFile(filepath.Join(dir, addrFile), []byte(srv.Listener.Addr().String()), 0o600), ShouldBeNil)
		So(os.WriteFile(filepath.Join(dir, tokenFile), []byte("token"), 0o600), ShouldBeNil)

		a := newAgent(&settings{dir: dir, slots: 1}, assignPack, testHost)
		a.log = slog.New(slog.DiscardHandler)

		synced := make(chan error, 1)

		go func() {
			_, err := a.syncOnce(context.Background(), false)
			synced <- err
		}()

		select {
		case <-received:
		case <-time.After(testWait):
			So("the sync never reached the daemon", ShouldBeEmpty)
		}

		Convey("an element that ends before the reply is still reported, with its own exit code", func() {
			a.start(startOrder{Key: firstID, ID: firstFakeID, Cmd: "exit 3", Cwd: dir})
			a.reapers.Wait()
			releaseOnce.Do(func() { close(release) })

			select {
			case err := <-synced:
				So(err, ShouldBeNil)
			case <-time.After(testWait):
				So("the sync never ended", ShouldBeEmpty)
			}

			finished := a.request(false).Finished
			So(finished, ShouldHaveLength, 1)
			So(finished[0].Key, ShouldEqual, firstID)
			So(finished[0].Exit, ShouldEqual, 3)
		})
	})
}
