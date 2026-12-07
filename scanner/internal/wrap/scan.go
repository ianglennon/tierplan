// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

// jobName is what a job directory may be called. The agent names it; a value
// from the server never reaches here, and a name outside this set could walk out
// of Root/jobs into the DB (T-30-13).
var jobName = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

// copyBuf is the size of the stdin-to-disk copy buffer.
const copyBuf = 64 << 10

// Options are the arguments of one scan, all decided by the agent.
type Options struct {
	// Job names the job directory under Root/jobs.
	Job string
	// Budget is the scanner run time allowed; Trivy's own --timeout equals it.
	Budget time.Duration
	// MaxBytes is the most image bytes accepted; exactly MaxBytes passes.
	MaxBytes int64
	// Reserve is the free space that must stay on the volume.
	Reserve int64
	// Estimate is the image's on-disk size as the engine reported it.
	Estimate int64
	// DBSchema is the DB schema version the scanner reads.
	DBSchema int
}

// Env is everything a scan touches outside its arguments, so a test can drive
// it without a volume, a clock or a cgroup.
type Env struct {
	// Root is the scanner volume, /data in the image.
	Root string
	// Trivy is the Trivy binary.
	Trivy string
	// JavaDB is the Java DB stub directory cache/java-db links to.
	JavaDB string
	// Cgroup is the container's cgroup directory.
	Cgroup string
	// TrivyEnv is the environment Trivy gets besides TMPDIR and HOME.
	TrivyEnv []string
	// Statfs returns the bytes available to an unprivileged user on the
	// filesystem holding the path.
	Statfs func(string) (uint64, error)
	// Now is the clock the budget is measured on.
	Now func() time.Time
	// After is a one-shot timer that backs the budget when no tick comes.
	After func(time.Duration) <-chan time.Time
	// Tick returns the watchdog's beat and the function that stops it.
	Tick func() (<-chan time.Time, func())
	// CheckEvery is how many streamed bytes pass between free-space checks;
	// zero means 64 MiB.
	CheckEvery int64
	// Ready, when set, is called by Idle once the layout is made, the job
	// scratch is swept and its signal handlers are installed.
	Ready func()
	// SysNet is the directory whose entries are the network interfaces, for
	// selfcheck.
	SysNet string
	// DockerSockets are the paths selfcheck looks for a Docker socket at.
	DockerSockets []string
	// RootFS is the directory selfcheck probes to see if the root is read-only.
	RootFS string
	// CreateProbe tries to create a file in a directory; selfcheck calls it
	// on RootFS and treats EROFS as a read-only root. Nil means a real create.
	CreateProbe func(dir string) error
	// Rename is the rename db-install swaps the DB in with; nil means os.Rename.
	// A test fails one rename to see the swap put the old DB back.
	Rename func(oldPath, newPath string) error
}

// ProductionEnv is the Env of the scanner image.
func ProductionEnv() Env {
	return Env{
		Root:          DefaultRoot,
		Trivy:         "/usr/local/bin/trivy",
		JavaDB:        DefaultJavaDB,
		Cgroup:        "/sys/fs/cgroup",
		SysNet:        DefaultSysNet,
		RootFS:        DefaultRootFS,
		DockerSockets: DefaultDockerSockets,
		Statfs:        statfs,
		Now:           time.Now,
		After:         time.After,
		Tick: func() (<-chan time.Time, func()) {
			t := time.NewTicker(WatchdogEvery)
			return t.C, t.Stop
		},
	}
}

// statfs is the free space an unprivileged process can use on path's filesystem.
func statfs(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil //nolint:gosec // G115: Bsize is a positive block size
}

// inventoryFile and inventoryGz are the job directory's inventory, as Trivy writes
// it and as the wrapper compresses it.
const (
	inventoryFile = "inventory.cdx.json"
	inventoryGz   = "inventory.cdx.json.gz"
)

// maxInventory is the most gzip bytes of inventory a full scan puts on stdout
// (D-07). It is a variable only so a test can lower it.
var maxInventory int64 = scanwire.MaxInventoryBytes

// inventoryArgs is the first of the two Trivy runs of a full scan (D-09, D-14a):
// the image becomes a CycloneDX inventory in the job directory. The flags are the
// ones of sbomArgs, offline, vulnerabilities only, with Trivy's own timeout set to
// the budget and no config or ignore file read from anywhere.
//
// The scan cache is in memory (--cache-backend memory), so jobs that run at once
// (TIERPLAN_AGENT_SCAN_CONCURRENCY above 1) share nothing they write. With the
// default fs backend every Trivy opens cache/fanal/fanal.db, a bbolt file, with
// an exclusive lock for its whole run (Trivy v0.76.2 pkg/cache/fs.go, a 5 s lock
// timeout), so a second job would fail with "cache may be in use by another
// process", and one job's cache clear would delete the file under another.
// --cache-dir still names where the DBs are: Trivy opens the vulnerability DB
// read-only (pkg/db/db.go, bbolt ReadOnly, a shared lock), so every job reads the
// one copy at the same time.
func inventoryArgs(jobDir, cache string, budget time.Duration) []string {
	return stepArgs([]string{"image", "--input", filepath.Join(jobDir, "in.tar")},
		cache, "cyclonedx", []string{"--output", filepath.Join(jobDir, inventoryFile)}, budget)
}

// sbomArgs is the second run of a full scan and the only one of a rematch: the
// inventory in the job directory is matched against the DB and Trivy's JSON report
// goes to stdout. The report has no image config, layers or platform (D-09a).
func sbomArgs(jobDir, cache string, budget time.Duration) []string {
	return stepArgs([]string{"sbom", filepath.Join(jobDir, inventoryFile)}, cache, "json", nil, budget)
}

// stepArgs puts the flags both runs share after head.
func stepArgs(head []string, cache, format string, output []string, budget time.Duration) []string {
	args := append([]string(nil), head...)
	args = append(args,
		"--cache-dir", cache,
		"--cache-backend", "memory",
		"--skip-db-update", "--skip-java-db-update", "--offline-scan",
		"--scanners", "vuln",
		"--format", format)
	args = append(args, output...)
	return append(args,
		"--quiet",
		"--disable-telemetry", "--skip-version-check",
		"--list-all-pkgs=false",
		"--timeout", budget.String(),
		"-c", "",
		"--ignorefile", "",
	)
}

// lineWriter remembers whether the last byte written ended a line, so the
// wrapper's own lines always start on a fresh one even after Trivy printed an
// unterminated message.
type lineWriter struct {
	mu   sync.Mutex
	w    io.Writer
	last byte
}

func (l *lineWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := l.w.Write(p)
	if n > 0 {
		l.last = p[n-1]
	}
	return n, err
}

// line writes prefix and the JSON of v as one line.
func (l *lineWriter) line(prefix string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	var out []byte
	if l.last != 0 && l.last != '\n' {
		out = append(out, '\n')
	}
	out = append(out, prefix...)
	out = append(out, b...)
	out = append(out, '\n')
	_, _ = l.Write(out)
}

// message writes one human-readable diagnostic line.
func (l *lineWriter) message(format string, args ...any) {
	var out []byte
	if l.last != 0 && l.last != '\n' {
		out = append(out, '\n')
	}
	out = append(out, "tierplan-scanner: "...)
	out = append(out, fmt.Sprintf(format, args...)...)
	out = append(out, '\n')
	_, _ = l.Write(out)
}

// job is the state of one wrapper run that owns a job directory: the trailer it
// fills in, the directory lock and the budget clock. Scan and Rematch share it so
// both end the same way: the directory removed, the trailer the last line.
type job struct {
	env   Env
	errw  *lineWriter
	began time.Time
	tr    scanwire.Trailer
	dir   string
	// lock is the job directory's lock, held from the claim until the directory
	// is gone, so no sweep removes it while the job runs.
	lock    *os.File
	cleared bool
	before  int64
	// budgetStart is when the first Trivy run began; both runs share one budget.
	budgetStart time.Time
}

func newJob(env Env, errw *lineWriter, name string) *job {
	return &job{
		env: env, errw: errw, began: env.Now(), before: -1,
		tr:  scanwire.Trailer{V: scanwire.ProtoVersion, Exit: -1, OOMKillDelta: -1, PeakMemoryBytes: -1, PeakAnonBytes: -1, ContainerPeakBytes: -1},
		dir: filepath.Join(env.Root, jobsDir, name),
	}
}

// finish is the deferred end of every run. It removes the directory only under
// the job's own lock: a claim that failed leaves whatever is there to the next
// sweep. It depends on nothing the job's context carries.
func (j *job) finish() {
	if j.lock != nil {
		if err := os.RemoveAll(j.dir); err != nil {
			j.errw.message("remove the job directory: %v", err)
		}
		_ = j.lock.Close()
	}
	j.tr.DurationMs = j.env.Now().Sub(j.began).Milliseconds()
	j.errw.line(scanwire.TrailerPrefix, j.tr)
}

func (j *job) fail(g *gateError) int {
	j.tr.Error = g.code
	j.errw.message("%s", g.msg)
	return 1
}

// noSpace clears the scan cache once, as D-13 says of a full disk; the DB stays.
func (j *job) noSpace(g *gateError) int {
	if !j.cleared {
		if err := clearCache(j.env.Root); err == nil {
			j.cleared = true
			j.errw.message("cleared the Trivy scan cache")
		}
	}
	return j.fail(g)
}

// open prepares the volume, claims the job directory and writes the Start line.
func (j *job) open() *gateError {
	if err := EnsureLayout(j.env.Root, j.env.JavaDB); err != nil {
		return &gateError{scanwire.ErrScannerError, fmt.Sprintf("prepare the volume: %v", err)}
	}
	var err error
	if j.lock, err = claimJob(j.dir, lockExclusive); err != nil {
		return &gateError{scanwire.ErrScannerError, fmt.Sprintf("claim the job directory: %v", err)}
	}
	if err := os.Mkdir(filepath.Join(j.dir, "tmp"), 0o755); err != nil && !os.IsExist(err) { //nolint:gosec // G301: the job directory is on the scanner's own volume
		return &gateError{scanwire.ErrScannerError, fmt.Sprintf("create the job directory: %v", err)}
	}
	j.before = oomKill(j.env.Cgroup)
	j.errw.line(scanwire.StartPrefix, scanwire.Start{V: scanwire.ProtoVersion, OOMKill: j.before})

	// Clear the cache first when it is over its cap, so the space check that
	// follows sees what that freed.
	if over, err := capCache(j.env.Root); err != nil {
		j.errw.message("check the Trivy scan cache: %v", err)
	} else if over {
		j.errw.message("cleared the Trivy scan cache, it was over its cap")
	}
	return nil
}

// step runs one Trivy step under what is left of the budget and folds how it ended
// into the trailer. It returns false with the exit status of the whole job when
// the step failed or was stopped.
func (j *job) step(ctx context.Context, opts Options, args func(budget time.Duration) []string, stdout io.Writer) (int, bool) {
	if j.budgetStart.IsZero() {
		j.budgetStart = j.env.Now()
	} else if left := opts.Budget - j.env.Now().Sub(j.budgetStart); left > 0 {
		opts.Budget = left
	} else {
		return j.fail(&gateError{scanwire.ErrTimeout, "Trivy ran past its budget and was stopped"}), false
	}

	res, err := runTrivy(ctx, j.env, opts, args(opts.Budget), j.dir, j.tr.FreeBytes, stdout, j.errw)
	j.tr.Exit, j.tr.Signal = res.exit, res.signal
	if res.cleared {
		j.cleared = true
		j.errw.message("cleared the Trivy scan cache")
	}
	j.tr.PeakMemoryBytes, j.tr.PeakAnonBytes = max(j.tr.PeakMemoryBytes, res.peakMemory), max(j.tr.PeakAnonBytes, res.peakAnon)
	j.tr.FreeBytes = res.free
	if err != nil {
		return j.fail(&gateError{scanwire.ErrScannerError, fmt.Sprintf("run trivy: %v", err)}), false
	}
	if after := oomKill(j.env.Cgroup); j.before >= 0 && after >= 0 {
		j.tr.OOMKillDelta = int(after - j.before)
	}
	j.tr.ContainerPeakBytes = lifetimePeak(j.env.Cgroup)

	switch {
	case res.code == scanwire.ErrNoSpace:
		return j.noSpace(&gateError{res.code, "the volume ran below its free-space reserve while Trivy ran, Trivy was stopped"}), false
	case res.code != "":
		return j.fail(&gateError{res.code, "Trivy ran past its budget and was stopped"}), false
	case ctx.Err() != nil:
		return j.fail(&gateError{scanwire.ErrScannerError, "the scan was interrupted"}), false
	case res.signal != "":
		// Killed by something else, most likely the kernel's OOM killer: the
		// agent classifies it with the oom_kill delta.
		return 1, false
	case res.exit != 0:
		return j.fail(&gateError{scanwire.ErrScannerError, fmt.Sprintf("trivy exited with status %d", res.exit)}), false
	}
	return 0, true
}

// Scan runs one scan: the image arrives on stdin, then two Trivy runs follow (D-09).
// The first writes the image's inventory, which goes to stdout as an
// InventoryPrefix line, exactly Size gzip bytes and then the second run's JSON
// report (D-07); an inventory over MaxInventoryBytes is left out, header and
// bytes, and the report follows alone. Diagnostics and the Start and Trailer lines
// go to stderr. It returns 0 when Trivy produced a report and 1 otherwise. The job
// directory is removed on every path, and the Trailer is always the last line
// written.
func Scan(ctx context.Context, opts Options, env Env, stdin io.Reader, stdout, stderr io.Writer) (code int) {
	errw := &lineWriter{w: stderr}
	j := newJob(env, errw, opts.Job)
	defer j.finish()

	if !jobName.MatchString(opts.Job) {
		errw.message("the job name %q is not allowed", opts.Job)
		j.tr.Error = scanwire.ErrScannerError
		return 1
	}
	// refuse ends a job that was turned away before its stream was read: the
	// agent's copy is drained so it ends cleanly instead of on a broken pipe, for
	// at most refuseDrain (drain).
	refuse := func(g *gateError) int {
		drain(env, stdin, opts.MaxBytes)
		if g.code == scanwire.ErrNoSpace {
			return j.noSpace(g)
		}
		return j.fail(g)
	}

	if g := j.open(); g != nil {
		return j.fail(g)
	}

	free, err := env.free()
	if err != nil {
		return j.fail(&gateError{scanwire.ErrScannerError, fmt.Sprintf("read the free space: %v", err)})
	}
	j.tr.FreeBytes = free
	if free < opts.needsSpace() {
		return refuse(&gateError{scanwire.ErrNoSpace, fmt.Sprintf("the volume has %d bytes free, the job needs %d", free, opts.needsSpace())})
	}
	db, gerr := checkDB(env.Root, opts.DBSchema)
	if db.schema != 0 {
		j.tr.DBSchema, j.tr.DBUpdatedAt = db.schema, db.updatedAt.UTC().Format(time.RFC3339)
	}
	if gerr != nil {
		return refuse(gerr)
	}

	n, gerr := receive(env, opts, filepath.Join(j.dir, "in.tar"), stdin, &j.tr.FreeBytes)
	j.tr.Bytes = n
	if gerr != nil {
		if gerr.code == scanwire.ErrNoSpace {
			return j.noSpace(gerr)
		}
		return j.fail(gerr)
	}

	cache := filepath.Join(env.Root, cacheDir)
	if code, ok := j.step(ctx, opts, func(b time.Duration) []string { return inventoryArgs(j.dir, cache, b) }, io.Discard); !ok {
		return code
	}
	if g := j.sendInventory(stdout); g != nil {
		if g.code == scanwire.ErrNoSpace {
			return j.noSpace(g)
		}
		return j.fail(g)
	}
	if code, ok := j.step(ctx, opts, func(b time.Duration) []string { return sbomArgs(j.dir, cache, b) }, stdout); !ok {
		return code
	}
	return 0
}

// sendInventory compresses the inventory Trivy wrote and puts it on stdout, ahead
// of the report: the InventoryHeader line, then its gzip bytes. Over maxInventory
// it writes neither and says so; the report is still wanted (D-07).
func (j *job) sendInventory(stdout io.Writer) *gateError {
	size, sum, gerr := gzipFile(filepath.Join(j.dir, inventoryFile), filepath.Join(j.dir, inventoryGz))
	if gerr != nil {
		return gerr
	}
	if size > maxInventory {
		j.errw.message("the inventory is %d bytes compressed, over the %d allowed, so it is not sent", size, maxInventory)
		return nil
	}
	f, err := os.Open(filepath.Join(j.dir, inventoryGz)) //nolint:gosec // G304: a fixed name under the job directory
	if err != nil {
		return &gateError{scanwire.ErrScannerError, fmt.Sprintf("open the compressed inventory: %v", err)}
	}
	defer func() { _ = f.Close() }()
	if _, err := stdout.Write(scanwire.FormatInventoryHeader(scanwire.InventoryHeader{V: scanwire.InventoryHeaderVersion, Size: size, SHA256: sum})); err != nil {
		return &gateError{scanwire.ErrScannerError, fmt.Sprintf("write the inventory header: %v", err)}
	}
	if _, err := io.CopyN(stdout, f, size); err != nil {
		return &gateError{scanwire.ErrScannerError, fmt.Sprintf("write the inventory: %v", err)}
	}
	return nil
}

// gzipFile compresses src into the new file dst and returns the compressed size
// and its lower-case hex SHA-256. A missing src means Trivy wrote no inventory.
func gzipFile(src, dst string) (int64, string, *gateError) {
	in, err := os.Open(src) //nolint:gosec // G304: a fixed name under the job directory
	if err != nil {
		return 0, "", &gateError{scanwire.ErrScannerError, fmt.Sprintf("Trivy wrote no inventory: %v", err)}
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: a fixed name under the job directory
	if err != nil {
		return 0, "", &gateError{scanwire.ErrScannerError, fmt.Sprintf("create the compressed inventory: %v", err)}
	}
	defer func() { _ = out.Close() }()

	h := sha256.New()
	cw := &countWriter{w: io.MultiWriter(out, h)}
	zw := gzip.NewWriter(cw)
	_, err = io.Copy(zw, in)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = out.Close()
	}
	if err != nil {
		if isNoSpace(err) {
			return 0, "", &gateError{scanwire.ErrNoSpace, "the volume is full"}
		}
		return 0, "", &gateError{scanwire.ErrScannerError, fmt.Sprintf("compress the inventory: %v", err)}
	}
	return cw.n, hex.EncodeToString(h.Sum(nil)), nil
}

// countWriter counts the bytes written through it.
type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// refuseDrain is the longest a refused job reads its input before it writes the
// trailer and exits.
const refuseDrain = 10 * time.Second

// drain reads and discards up to limit bytes of r, for at most refuseDrain. A job
// refused before its stream was read (db_missing, db_schema, a preflight
// no_space) already knows its answer, and reading a whole export, up to the
// 4 GiB default, would hold the answer back by minutes on a small host, or until
// the agent's hard deadline if the export stalls. Small exports still end
// cleanly. A larger one is cut: the wrapper exits, the exec ends, the agent closes
// its side and cancels the export, and the trailer's code is what the agent
// reports, because its classification takes a trailer error before a broken copy.
// The reader is left to the goroutine, which ends when the process does.
func drain(env Env, r io.Reader, limit int64) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(io.Discard, io.LimitReader(r, limit))
	}()
	if env.After == nil {
		<-done
		return
	}
	select {
	case <-done:
	case <-env.After(refuseDrain):
	}
}

// trivyResult is how one Trivy run ended.
type trivyResult struct {
	exit   int
	signal string
	// code is the gate the watchdog stopped it for, empty otherwise.
	code                 string
	peakMemory, peakAnon int64
	free                 int64
	cleared              bool
}

// runTrivy runs Trivy with args in its own process group in the job directory,
// with the watchdog beside it, and reports how it ended. opts.Budget is what the
// watchdog allows this run.
func runTrivy(ctx context.Context, env Env, opts Options, args []string, jobDir string, free int64, stdout, stderr io.Writer) (trivyResult, error) {
	res := trivyResult{exit: -1, peakMemory: -1, peakAnon: -1, free: free}
	cmd := exec.CommandContext(ctx, env.Trivy, args...) //nolint:gosec // G204: the binary is the image's own Trivy and the arguments are the fixed sets
	cmd.Dir = jobDir
	cmd.Env = trivyEnv(env, jobDir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killGroup(cmd.Process) }
	cmd.WaitDelay = 5 * time.Second
	cmd.Stdout, cmd.Stderr = stdout, stderr

	started := env.Now()
	if err := cmd.Start(); err != nil {
		return res, err
	}
	done := make(chan struct{})
	seen := make(chan watched, 1)
	go func() { seen <- watch(env, opts, cmd.Process, started, free, done) }()
	werr := cmd.Wait()
	close(done)
	w := <-seen
	res.code, res.peakMemory, res.peakAnon, res.free, res.cleared = w.code, w.peakMemory, w.peakAnon, w.free, w.cleared

	var err error
	res.exit, res.signal, err = exitOf(cmd.ProcessState)
	// An exit status or a signal is a result; any other error from Wait is a
	// failure to carry the report out (a broken stdout, a pipe held open).
	var ee *exec.ExitError
	if werr != nil && !errors.As(werr, &ee) && err == nil {
		err = werr
	}
	return res, err
}

// trivyEnv is Trivy's environment: the caller's, then TMPDIR in the job
// directory (the root filesystem is read-only), HOME from the process, and a Go
// memory limit (D-06). The limit is the caller's when TrivyEnv sets one, else
// the GOMEMLIMIT of this process, which the agent sets in the exec's environment
// to 75% of one scan's memory, else 75% of the container's limit. The process's
// value must win over the container's: with N scans at once the container has N
// times one scan's memory, and a Trivy told it may use all of that would not
// collect before the cgroup's OOM killer hits it or a neighbouring job.
func trivyEnv(env Env, jobDir string) []string {
	out := append([]string(nil), env.TrivyEnv...)
	out = append(out, "TMPDIR="+filepath.Join(jobDir, "tmp"), "HOME="+os.Getenv("HOME"))
	for _, e := range env.TrivyEnv {
		if strings.HasPrefix(e, "GOMEMLIMIT=") {
			return out
		}
	}
	// The wrapper is a Go program too: a malformed value would have stopped its
	// own runtime before this line, so what is here parses.
	if v := os.Getenv("GOMEMLIMIT"); v != "" {
		return append(out, "GOMEMLIMIT="+v)
	}
	if limit := memoryMax(env.Cgroup); limit > 0 {
		out = append(out, "GOMEMLIMIT="+strconv.FormatInt(limit/memoryHeadroomDen*memoryHeadroomNum, 10))
	}
	return out
}

// exitOf reads how a finished process ended.
func exitOf(ps *os.ProcessState) (exit int, signal string, err error) {
	if ps == nil {
		return -1, "", errors.New("trivy did not start")
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		sig := ws.Signal()
		if sig == syscall.SIGKILL {
			return -1, "killed", nil
		}
		return -1, strings.ToLower(sig.String()), nil
	}
	return ps.ExitCode(), "", nil
}

// killGroup sends SIGKILL to the process group led by p.
func killGroup(p *os.Process) error {
	if p == nil {
		return nil
	}
	if err := syscall.Kill(-p.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
