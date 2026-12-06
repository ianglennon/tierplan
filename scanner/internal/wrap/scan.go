// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"context"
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

// trivyArgs is the exact Trivy command line (D-14a): offline, vulnerabilities
// only, JSON, with Trivy's own timeout set to the budget and no config or ignore
// file read from anywhere.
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
func trivyArgs(jobDir, cache string, budget time.Duration) []string {
	return []string{
		"image", "--input", filepath.Join(jobDir, "in.tar"),
		"--cache-dir", cache,
		"--cache-backend", "memory",
		"--skip-db-update", "--skip-java-db-update", "--offline-scan",
		"--scanners", "vuln",
		"--format", "json", "--quiet",
		"--disable-telemetry", "--skip-version-check",
		"--list-all-pkgs=false",
		"--timeout", budget.String(),
		"-c", "",
		"--ignorefile", "",
	}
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

// Scan runs one scan: the image arrives on stdin, Trivy's JSON report leaves on
// stdout, diagnostics and the Start and Trailer lines go to stderr. It returns 0
// when Trivy produced a report and 1 otherwise. The job directory is removed on
// every path, and the Trailer is always the last line written.
func Scan(ctx context.Context, opts Options, env Env, stdin io.Reader, stdout, stderr io.Writer) (code int) {
	errw := &lineWriter{w: stderr}
	began := env.Now()
	tr := scanwire.Trailer{V: scanwire.ProtoVersion, Exit: -1, OOMKillDelta: -1, PeakMemoryBytes: -1, PeakAnonBytes: -1, ContainerPeakBytes: -1}

	if !jobName.MatchString(opts.Job) {
		errw.message("the job name %q is not allowed", opts.Job)
		tr.Error = scanwire.ErrScannerError
		tr.DurationMs = env.Now().Sub(began).Milliseconds()
		errw.line(scanwire.TrailerPrefix, tr)
		return 1
	}
	jobDir := filepath.Join(env.Root, jobsDir, opts.Job)
	// lock is the job directory's lock, held from the claim until the directory
	// is gone, so no sweep removes it while the job runs.
	var lock *os.File

	// The deferred cleanup depends on nothing the job's context carries. It
	// removes the directory only under the job's own lock: a claim that failed
	// leaves whatever is there to the next sweep.
	defer func() {
		if lock != nil {
			if err := os.RemoveAll(jobDir); err != nil {
				errw.message("remove the job directory: %v", err)
			}
			_ = lock.Close()
		}
		tr.DurationMs = env.Now().Sub(began).Milliseconds()
		errw.line(scanwire.TrailerPrefix, tr)
	}()

	fail := func(g *gateError) int {
		tr.Error = g.code
		errw.message("%s", g.msg)
		return 1
	}
	// noSpace clears the scan cache once, as D-13 says of a full disk; the DB stays.
	cleared := false
	noSpace := func(g *gateError) int {
		if !cleared {
			if err := clearCache(env.Root); err == nil {
				cleared = true
				errw.message("cleared the Trivy scan cache")
			}
		}
		return fail(g)
	}
	// refuse ends a job that was turned away before its stream was read: the
	// agent's copy is drained so it ends cleanly instead of on a broken pipe, for
	// at most refuseDrain (drain).
	refuse := func(g *gateError) int {
		drain(env, stdin, opts.MaxBytes)
		if g.code == scanwire.ErrNoSpace {
			return noSpace(g)
		}
		return fail(g)
	}

	if err := EnsureLayout(env.Root, env.JavaDB); err != nil {
		return fail(&gateError{scanwire.ErrScannerError, fmt.Sprintf("prepare the volume: %v", err)})
	}
	var err error
	if lock, err = claimJob(jobDir, lockExclusive); err != nil {
		return fail(&gateError{scanwire.ErrScannerError, fmt.Sprintf("claim the job directory: %v", err)})
	}
	if err := os.Mkdir(filepath.Join(jobDir, "tmp"), 0o755); err != nil && !os.IsExist(err) { //nolint:gosec // G301: the job directory is on the scanner's own volume
		return fail(&gateError{scanwire.ErrScannerError, fmt.Sprintf("create the job directory: %v", err)})
	}

	before := oomKill(env.Cgroup)
	errw.line(scanwire.StartPrefix, scanwire.Start{V: scanwire.ProtoVersion, OOMKill: before})

	// Clear the cache first when it is over its cap, so the space check below
	// sees what that freed.
	if over, err := capCache(env.Root); err != nil {
		errw.message("check the Trivy scan cache: %v", err)
	} else if over {
		errw.message("cleared the Trivy scan cache, it was over its cap")
	}

	free, err := env.free()
	if err != nil {
		return fail(&gateError{scanwire.ErrScannerError, fmt.Sprintf("read the free space: %v", err)})
	}
	tr.FreeBytes = free
	if free < opts.needsSpace() {
		return refuse(&gateError{scanwire.ErrNoSpace, fmt.Sprintf("the volume has %d bytes free, the job needs %d", free, opts.needsSpace())})
	}
	db, gerr := checkDB(env.Root, opts.DBSchema)
	if db.schema != 0 {
		tr.DBSchema, tr.DBUpdatedAt = db.schema, db.updatedAt.UTC().Format(time.RFC3339)
	}
	if gerr != nil {
		return refuse(gerr)
	}

	n, gerr := receive(env, opts, filepath.Join(jobDir, "in.tar"), stdin, &tr.FreeBytes)
	tr.Bytes = n
	if gerr != nil {
		if gerr.code == scanwire.ErrNoSpace {
			return noSpace(gerr)
		}
		return fail(gerr)
	}

	res, err := runTrivy(ctx, env, opts, jobDir, tr.FreeBytes, stdout, errw)
	tr.Exit, tr.Signal = res.exit, res.signal
	if res.cleared {
		cleared = true
		errw.message("cleared the Trivy scan cache")
	}
	tr.PeakMemoryBytes, tr.PeakAnonBytes, tr.FreeBytes = res.peakMemory, res.peakAnon, res.free
	if err != nil {
		return fail(&gateError{scanwire.ErrScannerError, fmt.Sprintf("run trivy: %v", err)})
	}
	if after := oomKill(env.Cgroup); before >= 0 && after >= 0 {
		tr.OOMKillDelta = int(after - before)
	}
	tr.ContainerPeakBytes = lifetimePeak(env.Cgroup)

	switch {
	case res.code == scanwire.ErrNoSpace:
		return noSpace(&gateError{res.code, "the volume ran below its free-space reserve while Trivy ran, Trivy was stopped"})
	case res.code != "":
		return fail(&gateError{res.code, "Trivy ran past its budget and was stopped"})
	case ctx.Err() != nil:
		return fail(&gateError{scanwire.ErrScannerError, "the scan was interrupted"})
	case res.signal != "":
		// Killed by something else, most likely the kernel's OOM killer: the
		// agent classifies it with the oom_kill delta.
		return 1
	case res.exit != 0:
		return fail(&gateError{scanwire.ErrScannerError, fmt.Sprintf("trivy exited with status %d", res.exit)})
	}
	return 0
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

// runTrivy runs Trivy in its own process group in the job directory, with the
// watchdog beside it, and reports how it ended.
func runTrivy(ctx context.Context, env Env, opts Options, jobDir string, free int64, stdout, stderr io.Writer) (trivyResult, error) {
	res := trivyResult{exit: -1, peakMemory: -1, peakAnon: -1, free: free}
	cmd := exec.CommandContext(ctx, env.Trivy, trivyArgs(jobDir, filepath.Join(env.Root, cacheDir), opts.Budget)...) //nolint:gosec // G204: the binary is the image's own Trivy and the arguments are the fixed set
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
