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
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	stateFile = "state.json"
	addrFile  = "daemon.addr"
	tokenFile = "token"
	lockFile  = "daemon.lock"
	logFile   = "daemon.log"

	tokenHeader = "X-Bsubpack-Token" //nolint:gosec // a header name, not a credential

	// idGap is how far a restarted daemon moves its next fake id past the saved
	// one, so ids handed out after the last save are never handed out again.
	idGap = 100000

	saveEvery      = 10 * time.Second
	provisionEvery = 5 * time.Second
	pollEvery      = 30 * time.Second
	pruneEvery     = time.Minute
	syncWait       = 2 * time.Second
	headerTimeout  = 10 * time.Second
	stopWait       = time.Minute
	shutdownWait   = 10 * time.Second
	fileMode       = 0o600
)

var errLocked = errors.New("another bsubpack daemon holds the lock")

// daemon holds the fake LSF state and serves the fake commands and pack agents.
type daemon struct {
	set      *settings
	launcher packLauncher
	log      *slog.Logger
	token    string

	saveMu    sync.Mutex // held for a whole save; taken before mu
	mu        sync.Mutex
	st        *state
	pendQ     []string // keys of pending elements, oldest first; may hold stale keys
	killSent  map[string]bool
	dirty     bool
	wake      chan struct{}
	stopping  bool
	idleSince time.Time
	backoff   time.Time // no pack submission before this

	shortfallSince time.Time            // when pending elements began to lack slots
	surplusSince   map[string]time.Time // when each queued pack began to be surplus

	kick     chan struct{}
	shutdown context.CancelFunc
	every    loopIntervals
}

// loopIntervals are how often the daemon's loops run (shortened by tests).
type loopIntervals struct {
	save, provision, poll, prune time.Duration
}

func newDaemon(set *settings, launcher packLauncher, logger *slog.Logger) *daemon {
	return &daemon{
		set:          set,
		launcher:     launcher,
		log:          logger,
		st:           newState(),
		killSent:     map[string]bool{},
		wake:         make(chan struct{}),
		kick:         make(chan struct{}, 1),
		idleSince:    time.Now(),
		surplusSince: map[string]time.Time{},
		every:        loopIntervals{saveEvery, provisionEvery, pollEvery, pruneEvery},
	}
}

// comparePackIDs orders pack ids, id[index], by id then index, numerically.
func comparePackIDs(a, b string) int {
	ai, aIdx := splitPackID(a)
	bi, bIdx := splitPackID(b)

	return cmp.Or(cmp.Compare(ai, bi), cmp.Compare(aIdx, bIdx), strings.Compare(a, b))
}

// runDaemon is `bsubpack daemon [workdir]`.
func runDaemon(args []string) int {
	set, err := settingsFor(firstArg(args))
	if err != nil {
		return fail(err)
	}

	unlock, err := lockDir(set.dir)
	if errors.Is(err, errLocked) {
		return exitOK
	} else if err != nil {
		return fail(err)
	}
	defer unlock()

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	launcher, err := newLSFLauncher(set)
	if err != nil {
		return fail(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if err = newDaemon(set, launcher, logger).serve(ctx); err != nil {
		return fail(err)
	}

	return exitOK
}

func firstArg(args []string) string {
	if len(args) > 0 {
		return args[0]
	}

	return ""
}

func fail(err error) int {
	fmt.Fprintln(os.Stderr, "bsubpack:", err)

	return exitLSF
}

// lockDir takes the work dir's daemon lock, so only one daemon serves it.
func lockDir(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_CREATE|os.O_RDWR, fileMode) //nolint:gosec // own work dir
	if err != nil {
		return nil, err
	}

	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()

		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errLocked
		}

		return nil, err
	}

	return func() { f.Close() }, nil
}

// serve listens on all interfaces, then serves as serveOn does.
func (d *daemon) serve(ctx context.Context) error {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", ":0")
	if err != nil {
		return err
	}

	return d.serveOn(ctx, ln)
}

// serveOn loads the saved state, advertises ln's address and serves on it
// until ctx ends, a stop request, or it has been idle for daemonIdle.
func (d *daemon) serveOn(ctx context.Context, ln net.Listener) error {
	if err := d.prepare(ln); err != nil {
		return err
	}

	ctx, d.shutdown = context.WithCancel(ctx)
	defer d.shutdown()

	srv := &http.Server{Handler: d.mux(), ReadHeaderTimeout: headerTimeout}

	var wg sync.WaitGroup

	wg.Go(func() { d.loops(ctx) })
	wg.Go(func() {
		<-ctx.Done()
		shutdownServer(srv) //nolint:contextcheck // ctx is done; the shutdown has its own deadline
	})

	d.log.Info("bsubpack daemon serving", "addr", ln.Addr().String(), "dir", d.set.dir)

	err := srv.Serve(ln)

	wg.Wait()

	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}

	return errors.Join(err, d.save())
}

// prepare loads the saved state and the token, and advertises ln's address.
func (d *daemon) prepare(ln net.Listener) error {
	if err := d.load(); err != nil {
		return err
	}

	token, err := ensureToken(d.set.dir)
	if err != nil {
		return err
	}

	d.token = token

	return writeAddr(d.set.dir, ln.Addr())
}

// shutdownServer lets in-flight requests finish, for up to shutdownWait.
func shutdownServer(srv *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownWait)
	defer cancel()

	if srv.Shutdown(ctx) != nil {
		srv.Close()
	}
}

func (d *daemon) mux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /cmd", d.handleCmd)
	mux.HandleFunc("POST /sync", d.handleSync)
	mux.HandleFunc("POST /stop", d.handleStop)
	mux.HandleFunc("POST /status", d.handleStatus)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(tokenHeader)), []byte(d.token)) != 1 {
			http.Error(w, "bad token", http.StatusForbidden)

			return
		}

		mux.ServeHTTP(w, r)
	})
}

// loops runs the daemon's periodic work until ctx ends. Provisioning also
// runs whenever a bsub kicks it.
func (d *daemon) loops(ctx context.Context) {
	var wg sync.WaitGroup

	wg.Go(func() { every(ctx, d.every.save, nil, d.saveLogged) })
	wg.Go(func() { every(ctx, d.every.provision, d.kick, func() { d.provision(ctx) }) })
	wg.Go(func() { every(ctx, d.every.poll, nil, func() { d.pollPacks(ctx) }) })
	wg.Go(func() { every(ctx, d.every.prune, nil, func() { d.prune(time.Now()) }) })
	wg.Wait()
}

// every runs fn every interval, and whenever kick receives, until ctx ends.
func every(ctx context.Context, interval time.Duration, kick <-chan struct{}, fn func()) {
	t := time.NewTicker(interval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-kick:
		}

		fn()
	}
}

// notify wakes agent syncs waiting for news. Callers hold mu.
func (d *daemon) notify() {
	close(d.wake)
	d.wake = make(chan struct{})
	d.dirty = true
}

// kickProvision asks the loop to check whether more packs are needed.
func (d *daemon) kickProvision() {
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return false
	}

	return true
}

// encodeJSON replies with v as JSON. Only a v that cannot be encoded gets an
// error reply: a failed write means the client has gone, and its status was
// already sent.
func encodeJSON(w http.ResponseWriter, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(append(data, '\n')) //nolint:errcheck // a client that has gone needs no reply
}

// handleStop kills every live element and pack, then shuts the daemon down.
func (d *daemon) handleStop(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	d.stopping = true
	now := time.Now()

	for _, e := range d.st.Elements {
		d.killElement(e, false, now)
	}

	d.notify()
	d.mu.Unlock()

	d.waitOffPacks(r.Context(), stopWait)
	killed := d.killLivePacks(r.Context())

	fmt.Fprintf(w, "bsubpack: stopped; %d elements still on packs, %d packs bkilled\n", d.onPackCount(), killed)
	d.shutdown()
}

func (d *daemon) waitOffPacks(ctx context.Context, limit time.Duration) {
	deadline := time.Now().Add(limit)

	for d.onPackCount() > 0 && time.Now().Before(deadline) && ctx.Err() == nil {
		time.Sleep(syncWait)
	}
}

func (d *daemon) onPackCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()

	n := 0

	for _, e := range d.st.Elements {
		if e.onPack() {
			n++
		}
	}

	return n
}

// handleStatus writes a summary of the elements and packs.
func (d *daemon) handleStatus(w http.ResponseWriter, _ *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()

	counts := map[string]int{}
	for _, e := range d.st.Elements {
		counts[e.State]++
	}

	fmt.Fprintf(w, "elements: %s\n", formatCounts(counts))

	counts = map[string]int{}
	loads := d.packLoads()

	for _, p := range d.sortedPacks() {
		counts[p.State]++

		if p.live() {
			fmt.Fprintf(w, "pack %s %s host=%s load=%d/%d\n", p.ID, p.State, p.Host, loads[p.ID], p.Slots)
		}
	}

	fmt.Fprintf(w, "packs: %s\n", formatCounts(counts))
}

func formatCounts(counts map[string]int) string {
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}

	slices.Sort(keys)

	var sb strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&sb, "%s=%d ", k, counts[k])
	}

	return sb.String()
}

// sortedPacks returns the packs in submission order, which within an array is
// index order, as LSF queues them.
func (d *daemon) sortedPacks() []*pack {
	packs := make([]*pack, 0, len(d.st.Packs))
	for _, p := range d.st.Packs {
		packs = append(packs, p)
	}

	slices.SortFunc(packs, func(a, b *pack) int {
		return cmp.Or(a.Submitted.Compare(b.Submitted), comparePackIDs(a.ID, b.ID))
	})

	return packs
}

// packLoads returns, per pack id, how many elements are on it.
func (d *daemon) packLoads() map[string]int {
	loads := map[string]int{}

	for _, e := range d.st.Elements {
		if e.onPack() {
			loads[e.Pack]++
		}
	}

	return loads
}

// splitPackID returns a pack id's array id and index, 0 for any it lacks.
func splitPackID(id string) (int64, int) {
	arr, rest, _ := strings.Cut(id, "[")
	n, _ := strconv.ParseInt(arr, 10, 64)                 //nolint:errcheck // 0 if not numeric
	idx, _ := strconv.Atoi(strings.TrimSuffix(rest, "]")) //nolint:errcheck // 0 if none

	return n, idx
}
