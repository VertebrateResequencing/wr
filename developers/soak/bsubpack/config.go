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
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	cmdBsub  = "bsub"
	cmdBjobs = "bjobs"
	cmdBkill = "bkill"

	confFile = "bsubpack.conf"
	binDir   = "bin"
	selfName = "bsubpack"

	defaultSlots        = 40
	defaultSlotMemMB    = 512
	defaultPackCores    = 2
	defaultMaxPacks     = 300
	defaultAgentIdle    = time.Minute
	defaultPackMaxAge   = 10 * time.Hour
	defaultKeepFinished = 30 * time.Minute
	defaultDaemonIdle   = time.Hour
)

var (
	errNoDir      = errors.New("no work dir: set BSUBPACK_DIR or run the bsub, bjobs and bkill links in <workdir>/bin")
	errBadSetting = errors.New("bad setting")
	errNoReal     = errors.New("no real LSF command found on PATH (set BSUBPACK_REAL_BIN)")
)

// settings are bsubpack's knobs, read by settingsFor.
type settings struct {
	dir          string        // the work dir: state, logs, daemon address
	slots        int           // BSUBPACK_SLOTS: runners per pack (K)
	slotMemMB    int           // BSUBPACK_SLOT_MEM: MB a pack reserves per slot
	packMemMB    int           // BSUBPACK_PACK_MEM: MB a pack reserves (slots*slotMemMB)
	packCores    int           // BSUBPACK_PACK_CORES: cores a pack reserves
	queue        string        // BSUBPACK_QUEUE: the packs' queue (the oldest pending element's)
	maxPacks     int           // BSUBPACK_MAX_PACKS: most packs queued or running at once
	packArgs     []string      // BSUBPACK_PACK_BSUB_ARGS: more bsub args for every pack
	agentIdle    time.Duration // BSUBPACK_AGENT_IDLE: an empty pack exits after this
	packMaxAge   time.Duration // BSUBPACK_PACK_MAX_AGE: a pack takes no new elements after this
	keepFinished time.Duration // BSUBPACK_KEEP_FINISHED: how long finished elements are kept
	daemonIdle   time.Duration // BSUBPACK_DAEMON_IDLE: the daemon exits after this with nothing live
	realBin      string        // BSUBPACK_REAL_BIN: dir of the real bsub, bjobs and bkill
}

// settingsFor returns the settings for the given work dir (or the one
// workDir finds when it is empty).
func settingsFor(dir string) (*settings, error) {
	dir, err := workDir(dir)
	if err != nil {
		return nil, err
	}

	vals, err := readConf(filepath.Join(dir, confFile))
	if err != nil {
		return nil, err
	}

	s := &settings{dir: dir, queue: vals.str("BSUBPACK_QUEUE"), realBin: vals.str("BSUBPACK_REAL_BIN"),
		packArgs: strings.Fields(vals.str("BSUBPACK_PACK_BSUB_ARGS"))}

	if err = s.readInts(vals); err != nil {
		return nil, err
	}

	return s, s.readDurations(vals)
}

func (s *settings) readInts(vals confValues) error {
	ints := []struct {
		dst  *int
		key  string
		def  int
		zero bool
	}{
		{&s.slots, "BSUBPACK_SLOTS", defaultSlots, false},
		{&s.slotMemMB, "BSUBPACK_SLOT_MEM", defaultSlotMemMB, false},
		{&s.packMemMB, "BSUBPACK_PACK_MEM", 0, true},
		{&s.packCores, "BSUBPACK_PACK_CORES", defaultPackCores, false},
		{&s.maxPacks, "BSUBPACK_MAX_PACKS", defaultMaxPacks, false},
	}

	for _, i := range ints {
		var err error
		if *i.dst, err = vals.integer(i.key, i.def, i.zero); err != nil {
			return err
		}
	}

	return nil
}

func (s *settings) readDurations(vals confValues) error {
	durs := []struct {
		dst *time.Duration
		key string
		def time.Duration
	}{
		{&s.agentIdle, "BSUBPACK_AGENT_IDLE", defaultAgentIdle},
		{&s.packMaxAge, "BSUBPACK_PACK_MAX_AGE", defaultPackMaxAge},
		{&s.keepFinished, "BSUBPACK_KEEP_FINISHED", defaultKeepFinished},
		{&s.daemonIdle, "BSUBPACK_DAEMON_IDLE", defaultDaemonIdle},
	}

	for _, d := range durs {
		var err error
		if *d.dst, err = vals.duration(d.key, d.def); err != nil {
			return err
		}
	}

	if s.packMemMB == 0 {
		s.packMemMB = s.slots * s.slotMemMB
	}

	return nil
}

// workDir returns dir, or BSUBPACK_DIR, or the parent of the bin dir this
// binary is in.
func workDir(dir string) (string, error) {
	if dir == "" {
		dir = os.Getenv("BSUBPACK_DIR")
	}

	if dir != "" {
		return filepath.Abs(dir)
	}

	exe, err := selfExe()
	if err != nil || filepath.Base(filepath.Dir(exe)) != binDir {
		return "", errNoDir
	}

	return filepath.Dir(filepath.Dir(exe)), nil
}

// selfExe returns the real path of this binary: bsubpack beside it when that
// is the same file (the bsub, bjobs and bkill hard links run as their own
// names), so what it runs as a daemon or agent is always bsubpack.
func selfExe() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}

	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return "", err
	}

	if named := filepath.Join(filepath.Dir(exe), selfName); sameFile(named, exe) {
		return named, nil
	}

	return exe, nil
}

func sameFile(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}

	bi, err := os.Stat(b)

	return err == nil && os.SameFile(ai, bi)
}

// confValues holds a work dir's conf file values, which the environment
// overrides.
type confValues map[string]string

// readConf reads KEY=VALUE lines from path, ignoring blank lines; a # line's
// key keeps its #, so it names no setting. A missing file is no values.
func readConf(path string) (confValues, error) {
	vals := confValues{}

	f, err := os.Open(path) //nolint:gosec // the work dir's own conf file
	if errors.Is(err, os.ErrNotExist) {
		return vals, nil
	} else if err != nil {
		return nil, err
	}

	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if k, v, ok := strings.Cut(line, "="); ok {
			vals[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}

	return vals, sc.Err()
}

func (c confValues) str(key string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}

	return c[key]
}

func (c confValues) integer(key string, def int, zeroOK bool) (int, error) {
	v := c.str(key)
	if v == "" {
		return def, nil
	}

	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || (n == 0 && !zeroOK) {
		return 0, fmt.Errorf("%w: %s=%q", errBadSetting, key, v)
	}

	return n, nil
}

func (c confValues) duration(key string, def time.Duration) (time.Duration, error) {
	v := c.str(key)
	if v == "" {
		return def, nil
	}

	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%w: %s=%q", errBadSetting, key, v)
	}

	return d, nil
}

// realCommand returns the path of the real LSF command name: in realBin when
// set, else the first on PATH that is not this binary.
func (s *settings) realCommand(name string) (string, error) {
	if s.realBin != "" {
		return filepath.Join(s.realBin, name), nil
	}

	self, err := selfExe()
	if err != nil {
		return "", err
	}

	for dir := range strings.SplitSeq(os.Getenv("PATH"), string(os.PathListSeparator)) {
		if path := executableNotSelf(filepath.Join(dir, name), self); path != "" {
			return path, nil
		}
	}

	return "", fmt.Errorf("%w: %s", errNoReal, name)
}

func executableNotSelf(path, self string) string {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Mode()&0o111 == 0 || sameFile(path, self) {
		return ""
	}

	return path
}
