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
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const tokenBytes = 16

// load reads the saved state, if any, moving the next fake id on by idGap and
// queueing the pending elements in submission order.
func (d *daemon) load() error {
	data, err := os.ReadFile(filepath.Join(d.set.dir, stateFile)) //nolint:gosec // the work dir
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}

	st := newState()
	if err = json.Unmarshal(data, st); err != nil {
		return err
	}

	st.NextID += idGap
	d.st = st

	pending := make([]*element, 0, len(st.Elements))

	for _, e := range st.Elements {
		if e.State == statePend {
			pending = append(pending, e)
		}
	}

	slices.SortFunc(pending, func(a, b *element) int { return cmp.Compare(a.Order, b.Order) })

	for _, e := range pending {
		d.pendQ = append(d.pendQ, e.key())
	}

	return nil
}

// save writes the state if it changed since the last save. Saves run one at a
// time, so when save returns, every change made before it was called is on
// disk.
func (d *daemon) save() error {
	d.saveMu.Lock()
	defer d.saveMu.Unlock()

	d.mu.Lock()

	if !d.dirty {
		d.mu.Unlock()

		return nil
	}

	data, err := json.Marshal(d.st)
	d.dirty = false
	d.mu.Unlock()

	if err == nil {
		err = writeAtomic(filepath.Join(d.set.dir, stateFile), data)
	}

	if err != nil {
		d.mu.Lock()
		d.dirty = true
		d.mu.Unlock()
	}

	return err
}

func (d *daemon) saveLogged() {
	if err := d.save(); err != nil {
		d.log.Error("saving state failed", "err", err)
	}
}

// writeAtomic writes data to a temp file beside path and renames it over path.
func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"

	if err := os.WriteFile(tmp, data, fileMode); err != nil { //nolint:gosec // in the work dir
		return err
	}

	return os.Rename(tmp, path) //nolint:gosec // in the work dir
}

// ensureToken returns the work dir's token, creating it if needed.
func ensureToken(dir string) (string, error) {
	path := filepath.Join(dir, tokenFile)

	data, err := os.ReadFile(path) //nolint:gosec // the work dir
	if err == nil {
		return strings.TrimSpace(string(data)), nil
	}

	b := make([]byte, tokenBytes)
	if _, err = rand.Read(b); err != nil {
		return "", err
	}

	token := hex.EncodeToString(b)

	return token, writeAtomic(path, []byte(token+"\n"))
}

// writeAddr advertises the daemon's address in the work dir: this host's name
// when it listens on all interfaces, else the address it listens on.
func writeAddr(dir string, addr net.Addr) error {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		return errNoDir
	}

	host := tcp.IP.String()

	if tcp.IP.IsUnspecified() {
		var err error
		if host, err = os.Hostname(); err != nil {
			return err
		}
	}

	return writeAtomic(filepath.Join(dir, addrFile), []byte(net.JoinHostPort(host, strconv.Itoa(tcp.Port))+"\n"))
}

// readEndpoint returns the daemon's advertised address and the token.
func readEndpoint(dir string) (string, string, error) {
	addr, err := os.ReadFile(filepath.Join(dir, addrFile)) //nolint:gosec // own work dir
	if err != nil {
		return "", "", err
	}

	token, err := os.ReadFile(filepath.Join(dir, tokenFile)) //nolint:gosec // own work dir
	if err != nil {
		return "", "", err
	}

	return strings.TrimSpace(string(addr)), strings.TrimSpace(string(token)), nil
}

// prune forgets elements, arrays, envs and packs that ended more than
// keepFinished ago, and shuts the daemon down once nothing has been live for
// daemonIdle.
func (d *daemon) prune(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()

	cutoff := now.Add(-d.set.keepFinished)
	liveElements := d.pruneElements(cutoff)
	d.pruneArraysAndEnvs()

	live := d.prunePacks(cutoff) || liveElements
	d.dirty = true

	if live {
		d.idleSince = now
	} else if now.Sub(d.idleSince) > d.set.daemonIdle && d.shutdown != nil {
		d.log.Info("idle; exiting")
		d.shutdown()
	}
}

// prunePacks deletes packs that ended before cutoff, returning whether any pack
// is live.
func (d *daemon) prunePacks(cutoff time.Time) bool {
	live := false

	for id, p := range d.st.Packs {
		live = live || p.live()

		if !p.live() && p.Ended.Before(cutoff) {
			delete(d.st.Packs, id)
		}
	}

	return live
}

// pruneElements deletes elements that ended before cutoff, returning whether
// any element is live.
func (d *daemon) pruneElements(cutoff time.Time) bool {
	live := false

	for k, e := range d.st.Elements {
		live = live || e.live()

		if !e.live() && e.End.Before(cutoff) {
			delete(d.st.Elements, k)
			delete(d.killSent, k)
		}
	}

	return live
}

func (d *daemon) pruneArraysAndEnvs() {
	used := map[int64]bool{}
	for _, e := range d.st.Elements {
		used[e.ID] = true
	}

	envs := map[string]bool{}

	for id, a := range d.st.Arrays {
		if !used[id] {
			delete(d.st.Arrays, id)

			continue
		}

		envs[a.EnvKey] = true
	}

	for k := range d.st.Envs {
		if !envs[k] {
			delete(d.st.Envs, k)
		}
	}
}
