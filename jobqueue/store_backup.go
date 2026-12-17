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

// This file holds the log store's self-contained backup (spec E5), and where a
// store's backup is kept: a local path, or objects under a key in an S3
// bucket. Its incremental backups (E4) are in store_backup_tick.go.

import (
	"archive/tar"
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/VertebrateResequencing/muxfys/v5"
	"github.com/VertebrateResequencing/wr/internal"
	"github.com/VertebrateResequencing/wr/jobqueue/wal"
)

// logBackupWALHook, a test seam nil outside tests, is called by every backup
// once it has copied the history segments, before it seals and copies the wal
// files.
var logBackupWALHook atomic.Pointer[func()] //nolint:gochecknoglobals // a test seam

// newS3Objects returns the objects in the S3 bucket path (bucket and any
// directories within it) reached with the credentials of profile. Tests
// replace it with a fake.
var newS3Objects = func(profile, path string) (s3Objects, error) { //nolint:gochecknoglobals
	config, err := muxfys.S3ConfigFromEnvironment(profile, path)
	if err != nil {
		return nil, err
	}

	accessor, err := muxfys.NewS3Accessor(config)
	if err != nil {
		return nil, err
	}

	return accessor, nil
}

// errBackupNameTaken is the error of a directory backup holding, under the
// name of a file a store backup writes (see isStoreWritten), something that is
// not a regular file, such as a directory or a symbolic link, which no store
// backup writes: so a tick neither writes through, replaces nor removes it,
// and a restore does not restore from the backup, and it is left.
var errBackupNameTaken = errors.New("the backup holds entries other than regular files under names a store " +
	"backup writes, which have been left untouched")

// errBackupNoStage is an S3 backup's put's error when it has no local
// directory to stage the file in.
var errBackupNoStage = errors.New("s3 backup has no staging directory")

// errBackupSelfContained is a tick's error for a self-contained backup at the
// backup location: a restore reads it, but a tick neither ships into it nor
// replaces it, so it is left until the operator moves it aside.
var errBackupSelfContained = errors.New("the backup is a self-contained backup, which wr restores from but " +
	"does not back up into")

// backupUploadName is the name in a store's directory of the file an S3
// backup's put stages before it uploads it; recovery deletes it, as a .tmp
// file, if a crash leaves it.
const backupUploadName = "backup-upload" + storeTmpExt

// backupPreDownloadName is the name in a store's directory that an S3
// backup's move aside downloads an existing ".bolt-pre-" object to, to
// compare; recovery deletes it, as a .tmp file, if a crash leaves it.
const backupPreDownloadName = "backup-pre" + storeTmpExt

// backupDownloadName is the name in a restore's directory that a one-file
// backup on S3 is downloaded to; recovery would delete it, as a .tmp file, if
// restore did not.
const backupDownloadName = "backup" + storeTmpExt

// backupCopySyncInterval is how many bytes a backupCopyWriter writes before
// forcing writeback of that region (see backupCopyWriter.pace). It caps the
// delay a concurrent foreground fdatasync (the log store's wal sync that a
// reservation waits for) can suffer to roughly one interval's worth of backup
// writeback, independent of the DB's size. 8 MiB, the freeze-floor minimum the
// bbolt store was tuned to, cost each such sync up
// to about 150ms on NFS (about 50MB/s), past phase 1's 50ms reservation target
// (.docs/bugfixes/261111-reserve-tail-nfs-4766eb70.md); 1 MiB costs about
// 20ms there and copies at about the same speed.
const backupCopySyncInterval = 1024 * 1024

//nolint:gochecknoglobals // prod-inert test seams for exercising the backup copy's pacing.
var (
	// backupCopySyncBytes is the pacing interval backupCopyWriters use; it defaults to
	// backupCopySyncInterval and is a var only so tests can shrink it to exercise
	// pacing on a small DB. Production never changes it.
	backupCopySyncBytes int64 = backupCopySyncInterval

	// backupPaceHook, when non-nil, is called at the start of each
	// backupCopyWriter.pace(). It is nil in production and exists only so tests
	// can observe that the backup copy is being paced.
	backupPaceHook func()
)

// s3ProfilePathParts is the number of parts in a "profile@path" S3 spec.
const s3ProfilePathParts = 2

// backupForm is what a backupTarget holds.
type backupForm uint8

const (
	backupNone  backupForm = iota // no backup
	backupStore                   // a store's files: a directory, or objects under a prefix
	backupFile                    // one file: an old bbolt backup or a self-contained one
)

// s3Objects is the part of muxfys.S3Accessor that backups use, so tests can
// stand a fake in for S3 (see newS3Objects).
type s3Objects interface {
	DownloadFile(source, dest string) error
	OpenFile(path string, offset int64) (io.ReadCloser, error)
	UploadFile(source, dest, contentType string) error
	DeleteFile(path string) error
	ListEntries(dir string) ([]muxfys.RemoteAttr, error)
}

// s3BackupLocation returns the objects of the bucket an S3 dbBkFile url
// (s3://[profile@]bucket/path/file) names, and the key of the backup in it. In
// development deployment the key gets "." + deployment appended, so a
// development manager never touches a production backup.
func s3BackupLocation(dbBkFile, deployment string) (s3Objects, string, error) {
	if deployment == internal.Development {
		dbBkFile += "." + deployment
	}

	path := strings.TrimPrefix(dbBkFile, internal.S3Prefix)
	pp := strings.Split(path, "@")

	profile := "default"
	if len(pp) == s3ProfilePathParts {
		profile = pp[0]
		path = pp[1]
	}

	dir := filepath.Dir(path)

	objects, err := newS3Objects(profile, dir)
	if err != nil {
		return nil, "", err
	}

	key, err := stripBucketFromS3Path(filepath.Join(dir, filepath.Base(path)))
	if err != nil {
		return nil, "", err
	}

	return objects, key, nil
}

// backupEntry is a file of a store backup: its name, relative to the backup
// and separated by "/", and its size.
type backupEntry struct {
	name string
	size int64
}

// backupNonFiles is what a directory backup holds besides regular files, none
// of which a store writes: the names of its subdirectories but those that hold
// no data (see holdsNoData), and of its other entries, such as symbolic links,
// named pipes and sockets. wr never reads, follows or removes any of them, but
// counts them in what the backup holds and names them in its warnings.
type backupNonFiles struct {
	dirs   []string
	others []string
}

// empty reports whether n names nothing.
func (n backupNonFiles) empty() bool {
	return len(n.dirs) == 0 && len(n.others) == 0
}

// backupTarget is where a store's backup is kept: what reads it for a restore
// (spec E2) and what writes it, a tick at a time (spec E4).
//
//nolint:interfacebloat // the whole surface a backup location offers, as one seam over a directory and S3
type backupTarget interface {
	// form says what the backup is, if there is one.
	form() (backupForm, error)

	// list returns the files of a store backup and, apart, what else a
	// directory backup holds, which no store writes (see backupNonFiles).
	list() ([]backupEntry, backupNonFiles, error)

	// put writes the file name of a store backup, replacing any there, with
	// what write writes: locally through a .tmp file, paced by a
	// backupCopyWriter, then renamed into place, durably; on S3 as one
	// object. It makes the backup's directory if need be, but no directory
	// above it.
	put(name string, write func(w io.Writer) error) error

	// putsThroughTmp reports whether put writes name + ".tmp" in the backup
	// before renaming it into place, so that a crash can leave one there.
	putsThroughTmp() bool

	// remove deletes the file name of a store backup, if it is there.
	remove(name string) error

	// sync makes the removes before it durable: locally by fsyncing the
	// backup's directory; on S3, whose deletes are, it does nothing.
	sync() error

	// moveAside renames a one-file backup holding bbolt to its location +
	// ".bolt-pre-" + v, as E1 keeps a converted bbolt file, so that a store
	// backup can take its place. Anything it downloads goes in dir. It returns
	// an error wrapping errBoltPreExists, naming that name, if it is taken,
	// one wrapping errBackupSelfContained if the backup is a self-contained
	// one, and one wrapping errNotABackup if it is otherwise not bbolt, in
	// each case changing nothing.
	moveAside(dir string) error

	// download copies the store backup's file name to the local path local,
	// creating any directories it needs.
	download(name, local string) error

	// readStart returns at most the first n+1 bytes of the store backup's
	// file name, so a caller can tell a file longer than n from one of n
	// bytes without reading, or downloading, all of it.
	readStart(name string, n int64) ([]byte, error)

	// fetchFile returns a local path holding a one-file backup: the file
	// itself, or a download of it into dir, which done removes.
	fetchFile(dir string) (path string, done func() error, err error)

	// describe names the backup as restore messages do: "backup directory
	// <path>", "backup file <path>" or "s3 backup file <key>".
	describe() string

	// location is the backup's path, or its key in its bucket.
	location() string

	// removeAll deletes the backup's files a store writes, and everything the
	// DB keeps beside it, returning the names of the files in the backup it
	// kept as no store writes them (see storeFilesRemoval), and the paths of
	// the directories it kept beside the backup as not wr's (see
	// boltPreSiblings), or, on S3, the keys of the prefixes, each ending in
	// "/", holding the objects it kept there (see s3Target.removeBoltPres).
	removeAll() ([]string, []string, error)
}

// backupTargetAt returns the backupTarget of dbBkFile, a local path or an S3
// url (see s3BackupLocation) for a manager of the given deployment. A local
// path holding a ".." element, which cleanStorePath keeps, is worked on at the
// path the kernel reaches by it (see reachedPath), named as configured, so that
// the paths joined to it, which joining cleans, are in the directory made or
// read there; one the kernel cannot reach is kept, failing as the kernel does.
func backupTargetAt(dbBkFile, deployment string) (backupTarget, error) {
	if !internal.InS3(dbBkFile) {
		return localBackupTarget(dbBkFile), nil
	}

	objects, key, err := s3BackupLocation(dbBkFile, deployment)
	if err != nil {
		return nil, err
	}

	return s3Target{objects: objects, key: key, refused: &s3Refusal{}}, nil
}

// s3Refusal is what moveAside last refused, as listings gave it, and the error
// it refused it with: the version of the object at an s3Target's key that it
// refused as not bbolt, with no object at its pre name; or that version and
// the version of the object at its pre name, of the same size, holding other
// bytes. moveAside refuses those versions again with the same error without
// reading them, so that each failing tick costs listings, not GETs of the
// objects, which the s3Objects interface cannot bound (see headHasBoltMagic),
// nor downloads of both whole objects (see finishMoveAside): the objects are
// read again only once a listing of either changes. An incremental backup's
// ticks, one at a time under its tickMu, are the only users of its target's
// s3Refusal; another target, as a restore makes, has its own.
type s3Refusal struct {
	attr muxfys.RemoteAttr
	pre  muxfys.RemoteAttr
	err  error
}

// of returns the error the version attr of the object was refused with, with
// the version pre of the object at its pre name (the zero RemoteAttr for
// none), or nil if the versions refused, if any, are others, so that a changed
// object is judged afresh.
func (r *s3Refusal) of(attr, pre muxfys.RemoteAttr) error {
	if r.err != nil && sameObjectVersion(r.attr, attr) && sameObjectVersion(r.pre, pre) {
		return r.err
	}

	return nil
}

// sameObjectVersion reports whether listings a and b give the same version of
// one object: the same key, size, modification time and MD5 (the ETag).
func sameObjectVersion(a, b muxfys.RemoteAttr) bool {
	return a.Name == b.Name && a.Size == b.Size && a.MTime.Equal(b.MTime) && a.MD5 == b.MD5
}

// note remembers that the version attr of the object, with the version pre of
// the object at its pre name, was refused with err, if err refuses it as not
// bbolt (errNotABackup or errBackupSelfContained) or its pre name as taken
// (errBoltPreExists), so that an object a call failed to read is read again.
func (r *s3Refusal) note(attr, pre muxfys.RemoteAttr, err error) {
	if errors.Is(err, errNotABackup) || errors.Is(err, errBackupSelfContained) || errors.Is(err, errBoltPreExists) {
		*r = s3Refusal{attr: attr, pre: pre, err: err}
	}
}

// s3Target is a backupTarget for the backup at key in a bucket.
type s3Target struct {
	objects s3Objects
	key     string

	// stage is the local directory put writes each file to before it uploads
	// it.
	stage string

	// refused is what moveAside last refused, shared by the target's copies,
	// so that a refusal is remembered per version of the object (see
	// s3Refusal). backupTargetAt sets it.
	refused *s3Refusal
}

// form lists t.key: objects under t.key + "/" are a store backup, which wins
// over an object at t.key itself, a one-file backup.
func (t s3Target) form() (backupForm, error) {
	entries, err := t.objects.ListEntries(t.key)
	if err != nil {
		return backupNone, err
	}

	form := backupNone

	for _, entry := range entries {
		switch entry.Name {
		case t.key + "/":
			return backupStore, nil
		case t.key:
			form = backupFile
		}
	}

	return form, nil
}

// list returns the objects under t.key + "/", their keys relative to it,
// leaving out folder markers. It returns no backupNonFiles, as S3 has no
// subdirectories, nor anything but objects.
func (t s3Target) list() ([]backupEntry, backupNonFiles, error) {
	prefix := t.key + "/"

	var entries []backupEntry

	err := t.walkUnder(prefix, func(entry muxfys.RemoteAttr) error {
		if name := strings.TrimPrefix(entry.Name, prefix); name != "" && !strings.HasSuffix(name, "/") {
			entries = append(entries, backupEntry{name: name, size: entry.Size})
		}

		return nil
	})

	return entries, backupNonFiles{}, err
}

// put writes what write writes to a .tmp file in t.stage, the store's
// directory, paced as dirTarget paces, then uploads it as the object t.key +
// "/" + name and removes it. It stages the file because an upload of unknown
// length buffers a 537MiB part in memory. Something other than a regular file
// at the .tmp's name is errStoreNameTaken, and left (see writePacedFile).
func (t s3Target) put(name string, write func(w io.Writer) error) error {
	if t.stage == "" {
		return errBackupNoStage
	}

	path := filepath.Join(t.stage, backupUploadName)

	if err := writePacedFile(path, errStoreNameTaken, write); err != nil {
		return err
	}

	err := t.objects.UploadFile(path, t.key+"/"+name, "")

	if errr := os.Remove(path); !errors.Is(errr, fs.ErrNotExist) {
		err = errors.Join(err, errr)
	}

	return err
}

// writePacedFile writes what write writes to the file at path through a
// backupCopyWriter, pacing its writeback every backupCopySyncBytes, then
// fsyncs it. A failed write removes the file. Something other than a regular
// file at path, which wr never writes there, is taken, naming path (see
// refuseNotRegular), and left; one put there after that check is not
// followed, so nothing outside the directory is ever written through it.
func writePacedFile(path string, taken error, write func(w io.Writer) error) error {
	f, err := openStoreFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, taken)
	if err != nil {
		return err
	}

	err = write(&backupCopyWriter{f: f, syncEvery: backupCopySyncBytes})
	if err == nil {
		err = f.Sync()
	}

	if err = errors.Join(err, f.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}

	return nil
}

// putsThroughTmp returns false: put uploads one object, staging it in the
// store's directory.
func (s3Target) putsThroughTmp() bool {
	return false
}

// remove deletes the object t.key + "/" + name.
func (t s3Target) remove(name string) error {
	return t.objects.DeleteFile(t.key + "/" + name)
}

// sync does nothing, as an S3 delete is durable once it returns.
func (t s3Target) sync() error {
	return nil
}

// moveAside copies the bbolt object at t.key to t.key + ".bolt-pre-" + v
// through a download into dir, then deletes it. If that name is taken by a
// copy of it, as a crash between the copy and the delete leaves, it finishes
// the move (see finishMoveAside), refusing one holding other bytes from the
// listings alone while neither object has changed since. An object that is
// not bbolt is refused from the start of it, or from its listing alone once
// refused while it has not changed since (see refuseNotBolt), without
// downloading it.
func (t s3Target) moveAside(dir string) error {
	pre := t.key + storeBoltPreInfix + convertVersion()

	entries, err := t.objects.ListEntries(pre)
	if err != nil {
		return err
	}

	if i := slices.IndexFunc(entries, func(e muxfys.RemoteAttr) bool { return e.Name == pre }); i >= 0 {
		return t.finishMoveAside(dir, entries[i])
	}

	if err = t.refuseNotBolt(dir); err != nil {
		return err
	}

	path, done, err := t.fetchFile(dir)
	if err != nil {
		return err
	}

	err = uploadBolt(t.objects, path, pre, t.key)

	return errors.Join(err, done())
}

// uploadBolt uploads the bbolt file at path to the object pre, then deletes
// the object key it was downloaded from. A file that is not bbolt is
// notBoltBackupError's error.
func uploadBolt(objects s3Objects, path, pre, key string) error {
	isBolt, err := hasBoltMagic(path, path)
	if err != nil {
		return err
	}

	if !isBolt {
		return notBoltBackupError(path, "s3 backup file "+key)
	}

	if err = objects.UploadFile(path, pre, ""); err != nil {
		return err
	}

	return objects.DeleteFile(key)
}

// refuseNotBolt returns notBoltBackupError's error, naming the object, if the
// object at t.key is not bbolt, judging it as hasBoltMagic would the whole of
// it from no more than the bytes it looks at (see headHasBoltMagic), the
// first page of which it writes to the download's name in dir and then
// removes. It remembers the version of the object its listing gives with
// that error, and returns the error again without reading the object while
// the listing gives that version (see s3Refusal). Something other than a
// regular file at that name is errStoreNameTaken, and is left (see
// download).
func (t s3Target) refuseNotBolt(dir string) error {
	attr, err := t.objectAttr()
	if err != nil {
		return err
	}

	if err = t.refused.of(attr, muxfys.RemoteAttr{}); err != nil {
		return err
	}

	path := filepath.Join(dir, backupDownloadName)
	if err = refuseNotRegular(path, errStoreNameTaken); err != nil {
		return err
	}

	isBolt, err := t.headHasBoltMagic(path, attr.Size)
	if err == nil && !isBolt {
		err = notBoltBackupError(path, "s3 backup file "+t.key)
		t.refused.note(attr, muxfys.RemoteAttr{}, err)
	}

	if errr := os.Remove(path); !errors.Is(errr, fs.ErrNotExist) {
		err = errors.Join(err, errr)
	}

	return err
}

// headHasBoltMagic reports whether hasBoltMagic finds bbolt's magic in the
// object at t.key, of size bytes. It writes its first page at bbolt's smallest
// page size, which holds a bbolt file's first magic and a tar's, to path (see
// stageFirstPage) and judges that, and only if it holds neither reads the
// places secondBoltMetaIn looks in an object of its size (see readObjectAt).
//
// Each of those reads is a GET open-ended from its offset, as s3Objects'
// OpenFile cannot ask for a range with an end: it reads only the bytes it
// needs and then closes the body, which bounds what S3 sends to what is in
// flight by then, not to what is read. refuseNotBolt so reads an object it
// refuses once per version of it (see s3Refusal), not once per tick.
func (t s3Target) headHasBoltMagic(path string, size int64) (bool, error) {
	if err := t.stageFirstPage(path); err != nil {
		return false, err
	}

	isBolt, isTar, err := boltOrTarMagic(path)
	if err != nil || isBolt || isTar {
		return isBolt, err
	}

	return secondBoltMetaIn(size, t.readObjectAt)
}

// stageFirstPage writes the first boltMinPageSize bytes of the object at
// t.key, or all of it if it is shorter, to path, through a GET of the whole
// object whose body it closes once it has read them (see headHasBoltMagic).
func (t s3Target) stageFirstPage(path string) error {
	f, err := openStoreFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, errStoreNameTaken)
	if err != nil {
		return err
	}

	rc, err := t.objects.OpenFile(t.key, 0)
	if err != nil {
		return errors.Join(err, f.Close())
	}

	return errors.Join(copyAtMost(f, rc, boltMinPageSize), rc.Close(), f.Close())
}

// objectAttr returns the object at t.key as its listing gives it: its size,
// modification time and MD5. An object not listed wraps fs.ErrNotExist,
// naming it.
func (t s3Target) objectAttr() (muxfys.RemoteAttr, error) {
	entries, err := t.objects.ListEntries(t.key)
	if err != nil {
		return muxfys.RemoteAttr{}, err
	}

	i := slices.IndexFunc(entries, func(e muxfys.RemoteAttr) bool { return e.Name == t.key })
	if i < 0 {
		return muxfys.RemoteAttr{}, fmt.Errorf("%w: s3 backup file %s", fs.ErrNotExist, t.key)
	}

	return entries[i], nil
}

// readObjectAt returns n bytes of the object at t.key from offset off, or nil
// if it ends before them, through a GET of the object from off to its end
// whose body it closes once it has read them (see headHasBoltMagic).
func (t s3Target) readObjectAt(off int64, n int) ([]byte, error) {
	rc, err := t.objects.OpenFile(t.key, off)
	if err != nil {
		return nil, err
	}

	buf := make([]byte, n)
	_, err = io.ReadFull(rc, buf)

	if errc := rc.Close(); err == nil {
		err = errc
	}

	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return nil, nil
	case err != nil:
		return nil, err
	}

	return buf, nil
}

// finishMoveAside deletes the object t.key if the object pre, as its listing
// gave it, holds the same bytes, comparing downloads of both into dir only
// when their sizes match. Otherwise it returns an error wrapping
// errBoltPreExists, naming pre, changing nothing, once per version of the two
// objects holding other bytes (see refuseOtherPre).
func (t s3Target) finishMoveAside(dir string, pre muxfys.RemoteAttr) error {
	taken := fmt.Errorf("%w: s3 backup file %s", errBoltPreExists, pre.Name)

	attr, err := t.objectAttr()
	if errors.Is(err, fs.ErrNotExist) || (err == nil && attr.Size != pre.Size) {
		return taken
	}

	if err != nil {
		return err
	}

	if err = t.refuseOtherPre(dir, attr, pre, taken); err != nil {
		return err
	}

	return t.objects.DeleteFile(t.key)
}

// refuseOtherPre returns taken if the object pre, as its listing gave it,
// holds other bytes than the version attr of the object t.key, of its size,
// comparing downloads of both into dir (see sameObjects). It remembers those
// versions with taken, and returns taken again without downloading either
// while the listings give them (see s3Refusal).
func (t s3Target) refuseOtherPre(dir string, attr, pre muxfys.RemoteAttr, taken error) error {
	if err := t.refused.of(attr, pre); err != nil {
		return err
	}

	same, err := t.sameObjects(dir, pre.Name)
	if err != nil || same {
		return err
	}

	t.refused.note(attr, pre, taken)

	return taken
}

// sameObjects reports whether the objects t.key and pre hold the same bytes,
// downloading both into dir, then removing the downloads. Something other
// than a regular file at either download's name is errStoreNameTaken, and is
// left (see download).
func (t s3Target) sameObjects(dir, pre string) (bool, error) {
	path, done, err := t.fetchFile(dir)
	if err != nil {
		return false, err
	}

	prePath := filepath.Join(dir, backupPreDownloadName)

	if err = refuseNotRegular(prePath, errStoreNameTaken); err != nil {
		return false, errors.Join(err, done())
	}

	err = t.objects.DownloadFile(pre, prePath)

	var same bool

	if err == nil {
		same, err = sameFileContent(path, prePath)
	}

	if errr := os.Remove(prePath); !errors.Is(errr, fs.ErrNotExist) {
		err = errors.Join(err, errr)
	}

	return same, errors.Join(err, done())
}

// sameFileContent reports whether the files at a and b hold the same bytes.
func sameFileContent(a, b string) (bool, error) {
	sumA, err := fileSum(a)
	if err != nil {
		return false, err
	}

	sumB, err := fileSum(b)

	return err == nil && sumA == sumB, err
}

// download downloads the object t.key + "/" + name to local. The object store
// creates local's directories, and stages the object beside local, so a
// restore downloads only inside the directory it removes on failure.
//
// Something other than a regular file at local is errStoreNameTaken, and is
// left (see refuseNotRegular), as for openStoreFile's writers. minio (v7.3.0)
// would not write through a symbolic link there, as it stages the object in
// a ".part.minio" file and renames that over local, but it would replace the
// link, and it follows a link to a directory to refuse it unnamed. The same
// check guards fetchFile's and sameObjects' downloads.
func (t s3Target) download(name, local string) error {
	if err := refuseNotRegular(local, errStoreNameTaken); err != nil {
		return err
	}

	return t.objects.DownloadFile(t.key+"/"+name, local)
}

// readStart returns at most the first n+1 bytes of the object name under
// t.key, through a GET of the whole object whose body it closes once it has
// read them, so it reads no more than that, though S3 may send more before
// the close (see headHasBoltMagic).
func (t s3Target) readStart(name string, n int64) ([]byte, error) {
	rc, err := t.objects.OpenFile(t.key+"/"+name, 0)
	if err != nil {
		return nil, err
	}

	data, err := io.ReadAll(io.LimitReader(rc, n+1))

	return data, errors.Join(err, rc.Close())
}

// fetchFile downloads the object at t.key into dir. Something other than a
// regular file at the download's name is errStoreNameTaken, and is left (see
// download).
func (t s3Target) fetchFile(dir string) (string, func() error, error) {
	path := filepath.Join(dir, backupDownloadName)
	if err := refuseNotRegular(path, errStoreNameTaken); err != nil {
		return "", nil, err
	}

	if err := t.objects.DownloadFile(t.key, path); err != nil {
		return "", nil, err
	}

	return path, func() error { return os.Remove(path) }, nil
}

// describe returns "s3 backup file <key>".
func (t s3Target) describe() string {
	return "s3 backup file " + t.key
}

// location returns t.key.
func (t s3Target) location() string {
	return t.key
}

// removeAll deletes the objects of the backup at t.key, as dirTarget's does
// the files: those of a store backup under key + "/" whose names under it are
// a store's (see isStoreWrittenObject), an old bbolt backup at
// key, and the bbolt files E1 keeps beside it at key + ".bolt-pre-" + v. It
// keeps, and returns the names under key + "/" of, the other objects there,
// and keeps the folder markers there, which no store writes, as a directory
// backup's wipe keeps the directory, naming none of them. It keeps too the
// objects under a prefix named as such a bbolt file, key + ".bolt-pre-" + v +
// "/", which no store writes, as a directory backup's wipe keeps a directory
// of that name, and returns each such prefix once (see removeBoltPres). Other
// objects whose keys merely start with key are left.
func (t s3Target) removeAll() ([]string, []string, error) {
	kept, err := t.removeStoreObjects(t.key + "/")
	if err != nil {
		return nil, nil, err
	}

	keptBeside, err := t.removeBoltPres(t.key + storeBoltPreInfix)
	if err != nil {
		return nil, nil, err
	}

	return kept, keptBeside, t.objects.DeleteFile(t.key)
}

// removeStoreObjects deletes the objects under prefix whose names under it
// are a store's (see isStoreWritten), but for a VERSION or IDENTITY holding
// no store's (see isStoreWrittenObject), returning the names under prefix of
// the objects it kept, the folder markers there counting for nothing. It
// judges every object before deleting any, as a directory backup's
// wipe does, so a VERSION or IDENTITY it cannot read fails it with nothing
// deleted.
func (t s3Target) removeStoreObjects(prefix string) ([]string, error) {
	var kept, removed []string

	err := t.walkUnder(prefix, func(entry muxfys.RemoteAttr) error {
		name := strings.TrimPrefix(entry.Name, prefix)

		written, err := t.isStoreWrittenObject(name)

		switch {
		case err != nil:
			return err
		case strings.HasSuffix(entry.Name, "/"):
			// a folder marker, which no store writes, counts for nothing
		case written:
			removed = append(removed, entry.Name)
		default:
			kept = append(kept, name)
		}

		return nil
	})
	if err == nil {
		err = t.deleteObjects(marksFirst(removed))
	}

	return kept, err
}

// isStoreWrittenObject is isStoreWritten of name, an object's name under
// t.key + "/", but for a VERSION, IDENTITY or backup-mark, which is a store's
// only if it holds a store's, and a name a store writes only in its own
// directory (see isStoreLocalName), which is never a store's, as
// isStoreWrittenIn judges each in a backup directory. A backup-mark.tmp is
// not a store's: a put to S3 is one object, so none ever writes one there. No
// more of it is read than storeVersionQuoted+1 bytes, and the error of reading
// it is returned.
func (t s3Target) isStoreWrittenObject(name string) (bool, error) {
	switch {
	case isStoreLocalName(name):
		return false, nil
	case !contentDecides(name, false):
		return isStoreWritten(name), nil
	}

	data, err := t.readStart(name, storeVersionQuoted)
	if err != nil {
		return false, err
	}

	return isStoreFileContent(name, data), nil
}

// deleteObjects deletes the objects at keys, stopping at the first failure.
func (t s3Target) deleteObjects(keys []string) error {
	for _, key := range keys {
		if err := t.objects.DeleteFile(key); err != nil {
			return err
		}
	}

	return nil
}

// removeBoltPres deletes the objects whose keys are prefix followed by a name
// with no "/", as those of the bbolt files E1 keeps are, leaving those under
// a deeper prefix, which no store writes, and returning, once each and in
// listing order, the top-level prefixes holding them: prefix followed by a
// name and "/".
func (t s3Target) removeBoltPres(prefix string) ([]string, error) {
	entries, err := t.objects.ListEntries(prefix)
	if err != nil {
		return nil, err
	}

	var kept []string

	for _, entry := range entries {
		if name, _, deeper := strings.Cut(strings.TrimPrefix(entry.Name, prefix), "/"); deeper {
			if under := prefix + name + "/"; !slices.Contains(kept, under) {
				kept = append(kept, under)
			}

			continue
		}

		if err = t.objects.DeleteFile(entry.Name); err != nil {
			return nil, err
		}
	}

	return kept, nil
}

// walkUnder calls fn with every object whose key starts with prefix,
// descending into the common prefixes S3 lists in place of deeper keys.
func (t s3Target) walkUnder(prefix string, fn func(entry muxfys.RemoteAttr) error) error {
	entries, err := t.objects.ListEntries(prefix)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if strings.HasSuffix(entry.Name, "/") && entry.Name != prefix {
			err = t.walkUnder(entry.Name, fn)
		} else {
			err = fn(entry)
		}

		if err != nil {
			return err
		}
	}

	return nil
}

// dirTarget is a backupTarget at a local path. name, if set, is what messages
// call it in place of path: a self-contained dbFile's as configured, when path
// is a link's target.
type dirTarget struct {
	path string
	name string
}

// localBackupTarget returns the dirTarget of dbBkFile, a local path (see
// backupTargetAt). A relative dbBkFile whose last element is "." or "..", such
// as "." or "x/..", is worked on at the absolute path the kernel reaches by it
// (see internal.SidecarBase), named as configured, so that the names made by
// appending to it, such as the bbolt files E1 keeps beside the backup, are
// beside the backup, not in it.
func localBackupTarget(dbBkFile string) dirTarget {
	if !filepath.IsAbs(dbBkFile) {
		if base := internal.SidecarBase(dbBkFile); filepath.IsAbs(base) {
			return dirTarget{path: base, name: dbBkFile}
		}
	}

	if !internal.HoldsDotDot(dbBkFile) {
		return dirTarget{path: dbBkFile}
	}

	path, err := reachedPath(dbBkFile)
	if err != nil {
		path = dbBkFile
	}

	return dirTarget{path: path, name: dbBkFile}
}

// removeAll removes the backup at t.path, a file, or a directory's files a
// store writes (see storeFilesRemoval), and the bbolt files E1 keeps beside it
// at path + ".bolt-pre-" + v, returning the names of the files it kept, and
// the paths of the directories of such a name it kept beside it (see
// removeOwned).
func (t dirTarget) removeAll() ([]string, []string, error) {
	return removeOwned(t.path, t.path, false)
}

// form stats t.path: a directory is a store backup and a regular file a
// one-file backup. An empty path holds no backup.
func (t dirTarget) form() (backupForm, error) {
	if t.path == "" {
		return backupNone, nil
	}

	info, err := os.Stat(t.path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return backupNone, nil
	case err != nil:
		return backupNone, err
	case info.IsDir():
		return backupStore, nil
	case info.Mode().IsRegular():
		return backupFile, nil
	default:
		return backupNone, fmt.Errorf("%w: backup %s is neither a directory nor a regular file",
			errNotABackup, t.location())
	}
}

// list returns the regular files in the directory t.path and, apart, the
// names of its subdirectories but those that hold no data (see holdsNoData),
// which it does not otherwise read: a store and its backup write no nested
// names, and a subdirectory may be one wr cannot read; and the names of its
// other entries, such as symbolic links, named pipes and sockets, which it
// neither follows nor reads. Anything that is not a regular file under a name
// a store backup writes (see isBackupNameTaken), such as a directory or a
// symbolic link, is errBackupNameTaken, naming each under t.path, as
// configured, so that no tick or restore acts on the backup as though that
// file were absent, nor reads, writes or removes through it.
func (t dirTarget) list() ([]backupEntry, backupNonFiles, error) {
	dirEntries, err := t.readDir()
	if err != nil {
		return nil, backupNonFiles{}, err
	}

	var (
		entries []backupEntry
		non     backupNonFiles
	)

	for _, entry := range dirEntries {
		switch {
		case holdsNoData(t.path, entry):
		case entry.IsDir():
			non.dirs = append(non.dirs, entry.Name())
		case entry.Type().IsRegular():
			info, err := entry.Info()
			if err != nil {
				return nil, backupNonFiles{}, err
			}

			entries = append(entries, backupEntry{name: entry.Name(), size: info.Size()})
		default:
			non.others = append(non.others, entry.Name())
		}
	}

	return entries, non, nil
}

// readDir returns the entries of the directory t.path, or errBackupNameTaken,
// naming each under t.path, if any is not a regular file but is under a name a
// store backup writes (see isBackupNameTaken).
func (t dirTarget) readDir() ([]fs.DirEntry, error) {
	dirEntries, err := os.ReadDir(t.path)
	if err != nil {
		return nil, err
	}

	var taken []string

	for _, entry := range dirEntries {
		if isBackupNameTaken(entry) {
			taken = append(taken, pathUnder(t.path, entry.Name()))
		}
	}

	if len(taken) == 0 {
		return dirEntries, nil
	}

	return nil, fmt.Errorf("%w: %s; move them aside", errBackupNameTaken, strings.Join(taken, ", "))
}

// isBackupNameTaken reports whether entry, of a directory backup, is not a
// regular file but is named as a file a store backup writes: one a store
// writes (see isStoreNameTaken), or the backup's mark or the name a put of it
// writes through (see isBackupMarkName), which a store's directory never
// holds, so that there neither name is taken (see refuseStoreNamesTaken).
func isBackupNameTaken(entry fs.DirEntry) bool {
	return isStoreNameTaken(entry) || (isBackupMarkName(entry.Name()) && !entry.Type().IsRegular())
}

// put writes name under t.path through name + ".tmp", paced by a
// backupCopyWriter, then fsyncs it, renames it into place and fsyncs the
// directory. A failed write removes the .tmp file. Something other than a
// regular file at name or its .tmp, such as a directory or a symbolic link,
// is errBackupNameTaken, naming it, and is left: nothing is written through
// it or renamed over it.
func (t dirTarget) put(name string, write func(w io.Writer) error) error {
	if err := t.makeDir(); err != nil {
		return err
	}

	path := pathUnder(t.path, name)
	tmp := path + storeTmpExt

	if err := refuseNotRegular(path, errBackupNameTaken); err != nil {
		return err
	}

	if err := writePacedFile(tmp, errBackupNameTaken, write); err != nil {
		return err
	}

	if err := storeRename(tmp, path); err != nil {
		return errors.Join(err, removeIfExists(tmp))
	}

	return syncDir(t.path)
}

// makeDir makes t.path a directory, durably, if it is not there. It makes no
// directory above it, as the store's open makes none above dbFile: one whose
// parent does not exist, as with a typo or an unmounted mount point, fails
// with ENOENT, naming the backup location, so that no backup is made on the
// wrong disk.
func (t dirTarget) makeDir() error {
	_, err := os.Stat(t.path)
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	err = os.Mkdir(t.path, logStoreDirPerm)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("backup location %s cannot be made, as its parent directory does not exist: %w",
			t.location(), err)
	}

	if err != nil {
		return err
	}

	return syncDir(internal.DirOf(t.path))
}

// putsThroughTmp returns true: put writes through name + ".tmp".
func (dirTarget) putsThroughTmp() bool {
	return true
}

// remove deletes name under t.path, if it is there. Something other than a
// regular file there is errBackupNameTaken, naming it, and is left.
func (t dirTarget) remove(name string) error {
	path := pathUnder(t.path, name)

	err := refuseNotRegular(path, errBackupNameTaken)
	if err == nil {
		err = os.Remove(path)
	}

	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}

// sync fsyncs t.path, so that the removes made in it are durable.
func (t dirTarget) sync() error {
	return syncDir(t.path)
}

// moveAside renames the bbolt file at t.path to t.path + ".bolt-pre-" + v,
// durably.
func (t dirTarget) moveAside(string) error {
	pre := t.path + storeBoltPreInfix + convertVersion()

	_, err := os.Lstat(pre)

	switch {
	case err == nil:
		return fmt.Errorf("%w: backup file %s", errBoltPreExists, pre)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}

	isBolt, err := hasBoltMagic(t.path, t.location())
	if err != nil {
		return err
	}

	if !isBolt {
		return notBoltBackupError(t.path, "backup file "+t.location())
	}

	if err = storeRename(t.path, pre); err != nil {
		return err
	}

	return syncDir(internal.DirOf(t.path))
}

// notBoltBackupError is moveAside's error for the one-file backup at path, which
// is not bbolt, and which it calls what: errBackupSelfContained, advising
// that it be moved aside, if it is a self-contained backup, else errNotABackup;
// either way it has been left in place.
func notBoltBackupError(path, what string) error {
	isTar, err := hasTarMagic(path, path)
	if err != nil {
		return err
	}

	if isTar {
		return fmt.Errorf("%w: %s has been left in place; move it aside to let backups resume and free the "+
			"local wal files kept for them", errBackupSelfContained, what)
	}

	return fmt.Errorf("%w: %s is not a bbolt file, so it has been left in place", errNotABackup, what)
}

// download copies the file name under t.path to local. Something other than a
// regular file at name is errBackupNameTaken, naming it, and is not read; one
// put there after that check is not followed (see writePacedFile), so a tick
// reading IDENTITY mid-run, or a restore after its listing, never reads
// through a symbolic link. Something other than a regular file at local is
// errStoreNameTaken, and is not written through (see openStoreFile).
func (t dirTarget) download(name, local string) error {
	path := pathUnder(t.path, filepath.FromSlash(name))

	if err := refuseNotRegular(path, errBackupNameTaken); err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(local), logStoreDirPerm); err != nil {
		return err
	}

	in, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}

	out, err := openStoreFile(local, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, errStoreNameTaken)
	if err != nil {
		return errors.Join(err, in.Close())
	}

	_, err = io.Copy(out, in)

	return errors.Join(err, out.Close(), in.Close())
}

// readStart returns at most the first n+1 bytes of the file name of the
// backup (see readFileStart). Something other than a regular file there is
// errBackupNameTaken, naming it, and is left, as download refuses it.
func (t dirTarget) readStart(name string, n int64) ([]byte, error) {
	path := pathUnder(t.path, filepath.FromSlash(name))

	if err := refuseNotRegular(path, errBackupNameTaken); err != nil {
		return nil, err
	}

	return readFileStart(path, n)
}

// fetchFile returns t.path itself, which it never changes.
func (t dirTarget) fetchFile(string) (string, func() error, error) {
	return t.path, func() error { return nil }, nil
}

// describe returns "backup file <location>" if t.path is a regular file, else
// "backup directory <location>", as a store backup is once it is removed.
func (t dirTarget) describe() string {
	if form, err := t.form(); err == nil && form == backupFile {
		return "backup file " + t.location()
	}

	return "backup directory " + t.location()
}

// location returns t.name, or t.path if it has none.
func (t dirTarget) location() string {
	return cmp.Or(t.name, t.path)
}

// backupCopyWriter streams a big write to f - a backup file, a checkpoint or a
// history segment - forcing writeback every syncEvery bytes via pace(). Without
// this the writes accumulate as gigabytes of dirty (e.g. NFS) pages that starve
// a concurrent foreground fdatasync, such as the wal sync a reservation waits
// for, freezing the manager for the write's duration (what froze bbolt's
// periodic full-file backup copy).
type backupCopyWriter struct {
	f            *os.File
	written      int64
	sinceSync    int64
	syncedOffset int64
	prevOffset   int64 // previous paced chunk (SFR pipeline: one chunk behind)
	prevLength   int64
	syncEvery    int64

	// keepCached keeps the paced ranges in the page cache, for a file read
	// soon after it is written, as a checkpoint's records are (by folds and
	// queries, through their Refs).
	keepCached bool
}

// pace bounds the backup copy's dirty-page backlog for the bytes written since the
// last pace. On Linux it starts asynchronous writeback of the just-written range
// and waits on the previous one (cheap, pipelined, no full-file round-trip);
// elsewhere it falls back to a full fsync (portable, but adds copy duration).
func (w *backupCopyWriter) pace() error {
	if backupPaceHook != nil {
		backupPaceHook()
	}

	curOffset, curLength := w.syncedOffset, w.written-w.syncedOffset
	if handled, err := backupPaceRange(w.f, curOffset, curLength, w.prevOffset, w.prevLength, !w.keepCached); handled {
		w.prevOffset, w.prevLength = curOffset, curLength
		w.syncedOffset = w.written

		return err
	}

	return w.f.Sync()
}

// writePacedChunk writes the leading syncEvery-bounded slice of p to the backup
// file, advancing w.written and w.sinceSync, and paces once if that slice completes
// a syncEvery interval. Sizing each slice to the interval boundary keeps pacing at
// most one interval behind regardless of len(p). It returns the bytes consumed and
// the first error (a short write or a pace failure).
func (w *backupCopyWriter) writePacedChunk(p []byte) (int, error) {
	chunk := p[:min(int64(len(p)), w.syncEvery-w.sinceSync)]

	n, err := w.f.Write(chunk)
	w.written += int64(n)
	w.sinceSync += int64(n)

	if err != nil {
		return n, err
	}

	if w.sinceSync < w.syncEvery {
		return n, nil
	}

	w.sinceSync = 0

	return n, w.pace()
}

// Write streams p to the backup file, pacing writeback every syncEvery bytes. It
// splits p into sub-writes that each land on a syncEvery boundary, so a single
// write larger than syncEvery (a caller can hand us one) still paces once per
// interval instead of accumulating an unbounded dirty-page backlog behind one late
// pace. It returns the bytes consumed from p and the first error encountered.
func (w *backupCopyWriter) Write(p []byte) (int, error) {
	if w.syncEvery <= 0 {
		n, err := w.f.Write(p)
		w.written += int64(n)

		return n, err
	}

	var total int

	for len(p) > 0 {
		n, err := w.writePacedChunk(p)
		total += n
		p = p[n:]

		if err != nil {
			return total, err
		}
	}

	return total, nil
}

// copyAtMost copies n bytes from r to w, or all of r if it ends sooner.
func copyAtMost(w io.Writer, r io.Reader, n int64) error {
	_, err := io.CopyN(w, r, n)
	if errors.Is(err, io.EOF) {
		return nil
	}

	return err
}

// boltOrTarMagic reports whether hasBoltMagic finds bbolt's magic in the file
// at path and, if it does not, whether the file holds a tar's.
func boltOrTarMagic(path string) (bool, bool, error) {
	isBolt, err := hasBoltMagic(path, path)
	if err != nil || isBolt {
		return isBolt, false, err
	}

	isTar, err := hasTarMagic(path, path)

	return false, isTar, err
}

// isBackupMarkName reports whether name is backupMarkFile or
// backupMarkTmpName.
func isBackupMarkName(name string) bool {
	return name == backupMarkFile || name == backupMarkTmpName
}

// fileSum returns the sha256 of the file at path.
func fileSum(path string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte

	f, err := os.Open(path)
	if err != nil {
		return sum, err
	}

	h := sha256.New()
	_, err = io.Copy(h, f)
	h.Sum(sum[:0])

	return sum, errors.Join(err, f.Close())
}

// tarFile writes the file at path, which must not change while it is copied,
// to tw as one member named for its base name.
func tarFile(tw *tar.Writer, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}

	info, err := f.Stat()
	if err == nil {
		err = tw.WriteHeader(backupTarHeader(filepath.Base(path), info.Size()))
	}

	if err == nil {
		_, err = io.CopyN(tw, f, info.Size())
	}

	return errors.Join(err, f.Close())
}

// tarOpenSegment writes to tw, as a member named for its .tmp, the bytes of
// open history segment open in dir that its commits made durable, which a
// restore keeps as its open segment (see loadHistOpen); or nothing, if open is
// nil or has no commit. If the segment has sealed since, its bytes are read
// from its .hist, which holds them too.
func tarOpenSegment(tw *tar.Writer, dir string, open *histOpen) error {
	if open == nil {
		return nil
	}

	end := open.mark().end
	if end == 0 {
		return nil
	}

	f, err := historyOpenFile(dir, open.seg)
	if err != nil {
		return err
	}

	err = tw.WriteHeader(backupTarHeader(filepath.Base(histSegmentPath(dir, open.seg.n))+storeTmpExt, end))
	if err == nil {
		_, err = io.Copy(tw, io.NewSectionReader(f, 0, end))
	}

	return errors.Join(err, f.Close())
}

// backupTarHeader returns the tar header of a self-contained backup's member
// called name holding size bytes.
func backupTarHeader(name string, size int64) *tar.Header {
	return &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Size:     size,
		Mode:     dbFilePermission,
		ModTime:  time.Now(),
	}
}

// stripBucketFromS3Path removes the first directory from the given path. If
// there are no directories, returns an error.
func stripBucketFromS3Path(path string) (string, error) {
	if _, after, ok := strings.Cut(path, "/"); ok {
		return after, nil
	}

	return "", Error{Err: ErrS3DBBackupPath}
}

// tarSegments writes to tw the sealed history segments, then the open one's
// committed bytes (see tarOpenSegment).
func (s *logStore) tarSegments(tw *tar.Writer) error {
	segs := s.segs()

	for _, seg := range segs.segs {
		if err := tarFile(tw, histSegmentPath(s.dir, seg.n)); err != nil {
			return err
		}
	}

	return tarOpenSegment(tw, s.dir, segs.open)
}

// backup writes a self-contained backup of the store to w (spec E5): a tar of
// VERSION, the newest checkpoint, the sealed history segments,
// what the open one holds durably, and the wal files from the checkpoint's
// walFrom through one it seals once history is copied, so that the backup holds
// every write acknowledged before backup was called. A store with no
// checkpoint gets one first. No earlier wal file is needed: the copied
// history's folded position is at or past the checkpoint's histFrom, whose
// backlog holds what history has yet to fold before walFrom, and recovery
// replays no wal file before walFrom.
//
// It holds ckptMu throughout, so no checkpoint deletes a file it copies, at
// the cost of delaying a checkpoint due meanwhile until it ends. A close
// meanwhile waits for it (see close).
func (s *logStore) backup(w io.Writer) (retErr error) {
	defer s.nameErr(&retErr)

	if !s.startBackup() {
		return errDBClosed
	}

	defer s.backups.Done()

	s.ckptMu.Lock()
	defer s.ckptMu.Unlock()

	if s.ckptFrom == 0 {
		if err := s.checkpointLocked(); err != nil {
			return err
		}
	}

	tw := tar.NewWriter(w)

	if err := s.writeBackup(tw); err != nil {
		return err
	}

	return tw.Close()
}

// startBackup joins backups, so that close waits for the backup, and reports
// whether it did: it does not once the store is closed.
func (s *logStore) startBackup() bool {
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	if s.closed.Load() {
		return false
	}

	s.backups.Add(1)

	return true
}

// writeBackup writes backup's tar members to tw. The caller holds ckptMu.
//
// It first checks that the live checkpoint has a valid trailer, as
// shipNewCheckpoint does, failing with errStoreCorrupt naming it under dbFile
// as configured, and writing nothing, if it has not: no manager could start
// from a backup holding it. Damage inside its blocks is not looked for, which
// would mean reading the whole checkpoint.
func (s *logStore) writeBackup(tw *tar.Writer) error {
	_, _, f, err := openCheckpoint(s.dir, s.ckptFrom)
	if err != nil {
		return checkpointCorrupt(pathUnder(s.name, checkpointPath("", s.ckptFrom)), err)
	}

	if err = f.Close(); err != nil {
		return err
	}

	for _, path := range []string{filepath.Join(s.dir, storeVersionFile), checkpointPath(s.dir, s.ckptFrom)} {
		if err := tarFile(tw, path); err != nil {
			return err
		}
	}

	if err := s.tarSegments(tw); err != nil {
		return err
	}

	callHook(&logBackupWALHook)

	return s.tarWALFiles(tw, s.ckptFrom)
}

// tarWALFiles seals the current wal file and writes to tw each wal file
// starting at number from and ending at the sealed one. The caller holds
// ckptMu.
func (s *logStore) tarWALFiles(tw *tar.Writer, from uint32) error {
	sealed, err := s.rotate()
	if err != nil {
		return err
	}

	files, err := walFileNumbers(s.dir)
	if err != nil {
		return err
	}

	for _, n := range files {
		if n < from || n > sealed {
			continue
		}

		if err = tarFile(tw, wal.SegmentPath(s.dir, n)); err != nil {
			return err
		}
	}

	return nil
}
