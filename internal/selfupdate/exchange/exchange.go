// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package exchange is the folder in the data directory through which the server and the update helper talk. The files
// and their format are proto/selfupdatewire's; here is how they are written and read.
//
// A file is written whole: to a temporary file beside it that is flushed and then renamed over it, or, where the first
// writer must win, linked to its name, and the folder is flushed after that. A read returns a value, whether the file
// is there and an error. A file that cannot be read, for any reason, is there and is an error: it is never taken for
// absent. Only the plain file that TierPlan writes is read: a link is not followed, which could name any file of the
// server, and a pipe is not waited for, which would hold the start of a server for ever.
//
// The package imports neither internal/server, internal/api nor internal/dockerx, so that the commands and the backup
// code can use it.
package exchange

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"

	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// MaxFileSize bounds what is read of a file.
const MaxFileSize = 1 << 20

// SignaturesFile is where the download keeps the signatures of the image it pulled. It is this version's own and not
// part of the frozen format.
const SignaturesFile = "signatures.json"

// FailedLogLines and FailedLogBytes are the most of failed.log: the helper keeps no more, and the server gives no more.
const (
	FailedLogLines = 200
	FailedLogBytes = 64 << 10
)

// errNotPlain is what stands where a file of the folder should be and is not read as one: a link, a directory, a pipe,
// a file that has another name too, or one that is too large.
var errNotPlain = errors.New("what is there is not a plain file that can be read")

// ErrNotALog is that for failed.log.
var ErrNotALog = errors.New("what is there is not a log that can be read")

// ReserveFile holds room on the disk for the helper's way back (D-18). It is not part of the frozen format.
const ReserveFile = "reserve"

// Folder is the exchange folder of one data directory.
type Folder struct {
	dataDir, dir string
	// Log receives why kept signatures are not used. Nil means slog.Default().
	Log *slog.Logger
}

// Open names the folder of dataDir. It touches nothing: the first write makes the folder.
func Open(dataDir string) *Folder {
	return &Folder{dataDir: dataDir, dir: filepath.Join(dataDir, selfupdatewire.Dir)}
}

// Path is where the file name of the folder is.
func (f *Folder) Path(name string) string { return filepath.Join(f.dir, filepath.Base(name)) }

// ReadPlan reads plan.json.
func (f *Folder) ReadPlan() (selfupdatewire.Plan, bool, error) {
	return readFile(f, selfupdatewire.PlanFile, selfupdatewire.DecodePlan)
}

// WritePlan writes plan.json.
func (f *Folder) WritePlan(p selfupdatewire.Plan) error {
	p.V = selfupdatewire.Version
	return f.replaceJSON(selfupdatewire.PlanFile, p)
}

// ReadClaim reads claim.json.
func (f *Folder) ReadClaim() (selfupdatewire.Claim, bool, error) {
	return readFile(f, selfupdatewire.ClaimFile, selfupdatewire.DecodeClaim)
}

// Claim makes claim.json, unless there is one. Of any number of callers at once exactly one has won; the others read
// with ReadClaim who did.
func (f *Folder) Claim(c selfupdatewire.Claim) (won bool, err error) {
	c.V = selfupdatewire.Version
	return f.firstJSON(selfupdatewire.ClaimFile, c)
}

// ReadJournal reads journal.json.
func (f *Folder) ReadJournal() (selfupdatewire.Journal, bool, error) {
	return readFile(f, selfupdatewire.JournalFile, selfupdatewire.DecodeJournal)
}

// WriteJournal writes journal.json.
func (f *Folder) WriteJournal(j selfupdatewire.Journal) error {
	j.V = selfupdatewire.Version
	return f.replaceJSON(selfupdatewire.JournalFile, j)
}

// ReadReady reads ready.json.
func (f *Folder) ReadReady() (selfupdatewire.Ready, bool, error) {
	return readFile(f, selfupdatewire.ReadyFile, selfupdatewire.DecodeReady)
}

// WriteReady writes ready.json.
func (f *Folder) WriteReady(r selfupdatewire.Ready) error {
	r.V = selfupdatewire.Version
	return f.replaceJSON(selfupdatewire.ReadyFile, r)
}

// ReadResult reads result.json.
func (f *Folder) ReadResult() (selfupdatewire.Result, bool, error) {
	return readFile(f, selfupdatewire.ResultFile, selfupdatewire.DecodeResult)
}

// WriteFirstResult makes result.json, unless there is one: of two results for one update the first stands. Every party
// writes its first result with it.
func (f *Folder) WriteFirstResult(r selfupdatewire.Result) (won bool, err error) {
	r.V = selfupdatewire.Version
	return f.firstJSON(selfupdatewire.ResultFile, r)
}

// WriteResult replaces a result that is there. It is only for deliveredAt and for the helper's second word after a
// rollback.
func (f *Folder) WriteResult(r selfupdatewire.Result) error {
	r.V = selfupdatewire.Version
	return f.replaceJSON(selfupdatewire.ResultFile, r)
}

// ReadRolledBack reads rolled-back.json.
func (f *Folder) ReadRolledBack() (selfupdatewire.RolledBack, bool, error) {
	return readFile(f, selfupdatewire.RolledBackFile, selfupdatewire.DecodeRolledBack)
}

// WriteRolledBack writes rolled-back.json.
func (f *Folder) WriteRolledBack(r selfupdatewire.RolledBack) error {
	r.V = selfupdatewire.Version
	return f.replaceJSON(selfupdatewire.RolledBackFile, r)
}

// ReadFailedLog reads failed.log. What it holds goes to a browser; what is not the plain file that the helper writes is
// ErrNotALog.
func (f *Folder) ReadFailedLog() ([]byte, bool, error) {
	raw, there, err := f.read(selfupdatewire.FailedLogFile)
	if errors.Is(err, errNotPlain) {
		err = fmt.Errorf("%w: %w", err, ErrNotALog)
	}
	return raw, there, err
}

// WriteFailedLog writes failed.log.
func (f *Folder) WriteFailedLog(text []byte) error {
	return f.replace(selfupdatewire.FailedLogFile, text)
}

// WriteReserve writes ReserveFile with size bytes that take their room on the disk, so that removing it frees as much.
func (f *Folder) WriteReserve(size int) error {
	raw := make([]byte, size)
	_, _ = rand.Read(raw) // it never fails; bytes that cannot be compressed
	return f.replace(ReserveFile, raw)
}

// RemoveReserve removes ReserveFile. One that is not there is no error.
func (f *Folder) RemoveReserve() error {
	if err := os.Remove(f.Path(ReserveFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the reserve: %w", err)
	}
	return nil
}

// ReadOwn reads a file of the folder that is this version's own and no part of the frozen format, at most limit bytes of
// it, with the care a frozen file is read with: no link is followed and no pipe is waited for.
func (f *Folder) ReadOwn(name string, limit int) ([]byte, bool, error) {
	return f.readAtMost(filepath.Base(name), limit)
}

// WriteOwn writes such a file whole, over the one that is there, and makes the folder when there is none.
func (f *Folder) WriteOwn(name string, raw []byte) error { return f.replace(filepath.Base(name), raw) }

// EndedByOther says whether the helper of the update updateID has no part in it any more: the result or the claim is by
// the server, or the plan is gone or of another update. The helper asks it before every change, so that one that wakes
// up late changes nothing (D-74). What cannot be read is an error, never "no".
func (f *Folder) EndedByOther(updateID string) (bool, error) {
	res, there, err := f.ReadResult()
	if err != nil {
		return false, err
	}
	if there && res.By == selfupdatewire.PartyServer {
		return true, nil
	}
	claim, there, err := f.ReadClaim()
	if err != nil {
		return false, err
	}
	if there && claim.By == selfupdatewire.PartyServer {
		return true, nil
	}
	plan, there, err := f.ReadPlan()
	if err != nil {
		return false, err
	}
	return !there || plan.UpdateID != updateID, nil
}

// Clear empties the folder of everything but the versions that were rolled back and the signatures. The plan goes
// first, so that a folder a crash left half cleared holds no unfinished update.
func (f *Folder) Clear() error {
	entries, err := os.ReadDir(f.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("clear the self-update folder: %w", err)
	}
	if err := os.RemoveAll(filepath.Join(f.dir, selfupdatewire.PlanFile)); err != nil {
		return fmt.Errorf("clear the self-update folder: %w", err)
	}
	if err := syncDir(f.dir); err != nil {
		return fmt.Errorf("clear the self-update folder: %w", err)
	}
	for _, e := range entries {
		switch e.Name() {
		case selfupdatewire.PlanFile, selfupdatewire.RolledBackFile, SignaturesFile:
			continue
		}
		if err := os.RemoveAll(filepath.Join(f.dir, e.Name())); err != nil {
			return fmt.Errorf("clear the self-update folder: %w", err)
		}
	}
	if err := syncDir(f.dir); err != nil {
		return fmt.Errorf("clear the self-update folder: %w", err)
	}
	return nil
}

// SetAside renames name to name.unreadable, so that a file that cannot be read is out of the way and can still be looked
// at. A file that is not there is no error. Clear removes what was put aside.
func (f *Folder) SetAside(name string) error {
	path := filepath.Join(f.dir, name)
	err := os.Rename(path, path+".unreadable")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil {
		err = syncDir(f.dir)
	}
	if err != nil {
		return fmt.Errorf("put %s aside: %w", name, err)
	}
	return nil
}

// Unfinished says whether dataDir holds an update that has not ended: a plan without its result. What cannot be read
// counts as unfinished and is returned with the error.
func Unfinished(dataDir string) (bool, error) {
	f := Open(dataDir)
	plan, there, err := f.ReadPlan()
	if err != nil {
		return true, err
	}
	if !there {
		return false, nil
	}
	res, there, err := f.ReadResult()
	if err != nil {
		return true, err
	}
	return !there || res.UpdateID != plan.UpdateID, nil
}

// read returns the bytes of a file of the folder.
func (f *Folder) read(name string) ([]byte, bool, error) { return f.readAtMost(name, MaxFileSize) }

// readAtMost is read with a limit of its own for the file.
func (f *Folder) readAtMost(name string, limit int) ([]byte, bool, error) {
	//nolint:gosec // a fixed name in the data directory
	file, err := os.OpenFile(filepath.Join(f.dir, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, false, nil
	case errors.Is(err, syscall.ELOOP):
		return nil, true, fmt.Errorf("read %s: it is a link: %w", name, errNotPlain)
	case err != nil:
		return nil, true, fmt.Errorf("read %s: %w", name, err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, true, fmt.Errorf("read %s: %w", name, err)
	}
	switch {
	case info.IsDir():
		return nil, true, fmt.Errorf("read %s: it is a directory: %w", name, errNotPlain)
	case !info.Mode().IsRegular():
		return nil, true, fmt.Errorf("read %s: it is not a regular file: %w", name, errNotPlain)
	case info.Size() > int64(limit):
		return nil, true, fmt.Errorf("read %s: it is larger than %d bytes: %w", name, limit, errNotPlain)
	}
	// The claim and the first result are made by linking a temporary file to their name, which is removed after
	// (firstJSON): for that moment, and for good after a crash in between, they have two names.
	linked := name == selfupdatewire.ClaimFile || name == selfupdatewire.ResultFile
	if st, ok := info.Sys().(*syscall.Stat_t); ok && (st.Nlink > 2 || (st.Nlink == 2 && !linked)) {
		return nil, true, fmt.Errorf("read %s: it has another name too: %w", name, errNotPlain)
	}
	return readBounded(file, name, limit)
}

// readBounded reads the open file name, and fails when it is larger than limit.
func readBounded(file io.Reader, name string, limit int) ([]byte, bool, error) {
	raw, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil, true, fmt.Errorf("read %s: %w", name, err)
	}
	if len(raw) > limit {
		return nil, true, fmt.Errorf("read %s: it is larger than %d bytes", name, limit)
	}
	return raw, true, nil
}

func readFile[T any](f *Folder, name string, decode func([]byte) (T, error)) (T, bool, error) {
	var none T
	raw, present, err := f.read(name)
	if err != nil || !present {
		return none, present, err
	}
	v, err := decode(raw)
	if err != nil {
		return none, true, fmt.Errorf("%s: %w", name, err)
	}
	return v, true, nil
}

func (f *Folder) replaceJSON(name string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	return f.replace(name, raw)
}

// replace writes name whole, over the file that is there.
func (f *Folder) replace(name string, raw []byte) error {
	tmp, err := f.temporary(name, raw)
	if err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	defer func() { _ = os.Remove(tmp) }() // a no-op after the rename
	if err := os.Rename(tmp, filepath.Join(f.dir, name)); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := syncDir(f.dir); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	return nil
}

// firstJSON writes name whole unless it is there. A link to a name that is taken fails, and the file it makes has all
// of its content from the first moment.
func (f *Folder) firstJSON(name string, v any) (bool, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return false, fmt.Errorf("write %s: %w", name, err)
	}
	tmp, err := f.temporary(name, raw)
	if err != nil {
		return false, fmt.Errorf("write %s: %w", name, err)
	}
	linkErr := os.Link(tmp, filepath.Join(f.dir, name))
	rmErr := os.Remove(tmp)
	if errors.Is(linkErr, fs.ErrExist) {
		return false, nil
	}
	if linkErr != nil {
		return false, fmt.Errorf("write %s: %w", name, linkErr)
	}
	if err := errors.Join(rmErr, syncDir(f.dir)); err != nil {
		return true, fmt.Errorf("write %s: %w", name, err)
	}
	return true, nil
}

// temporary makes the folder and writes raw to a new file in it, 0600 and flushed.
func (f *Folder) temporary(name string, raw []byte) (string, error) {
	if err := f.make(); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(f.dir, "."+name+"-*")
	if err != nil {
		return "", err
	}
	err = tmp.Chmod(0o600)
	if err == nil {
		_, err = tmp.Write(raw)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		_ = os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}

// make makes the folder, 0700, and flushes the data directory when it is new.
func (f *Folder) make() error {
	err := os.Mkdir(f.dir, 0o700)
	switch {
	case err == nil:
		return syncDir(f.dataDir)
	case !errors.Is(err, fs.ErrExist):
		return err
	}
	info, err := os.Stat(f.dir)
	if err != nil {
		return err
	}
	if info.Mode().Perm() != 0o700 {
		return os.Chmod(f.dir, 0o700) //nolint:gosec // a directory needs its search bit
	}
	return nil
}

// syncDir flushes a directory, so that a name made, renamed or removed in it survives a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // the data directory or the folder in it
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
