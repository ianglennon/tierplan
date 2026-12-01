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
	"strings"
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
}

// ProductionEnv is the Env of the scanner image.
func ProductionEnv() Env {
	return Env{
		Root:   DefaultRoot,
		Trivy:  "/usr/local/bin/trivy",
		JavaDB: DefaultJavaDB,
		Cgroup: "/sys/fs/cgroup",
		Statfs: statfs,
		Now:    time.Now,
		After:  time.After,
		Tick: func() (<-chan time.Time, func()) {
			t := time.NewTicker(500 * time.Millisecond)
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
func trivyArgs(jobDir, cache string, budget time.Duration) []string {
	return []string{
		"image", "--input", filepath.Join(jobDir, "in.tar"),
		"--cache-dir", cache,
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
	w    io.Writer
	last byte
}

func (l *lineWriter) Write(p []byte) (int, error) {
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

	// The deferred cleanup depends on nothing the job's context carries.
	defer func() {
		if err := os.RemoveAll(jobDir); err != nil {
			errw.message("remove the job directory: %v", err)
		}
		tr.DurationMs = env.Now().Sub(began).Milliseconds()
		errw.line(scanwire.TrailerPrefix, tr)
	}()

	fail := func(code, format string, args ...any) int {
		tr.Error = code
		errw.message(format, args...)
		return 1
	}

	if err := EnsureLayout(env.Root, env.JavaDB); err != nil {
		return fail(scanwire.ErrScannerError, "prepare the volume: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(jobDir, "tmp"), 0o755); err != nil { //nolint:gosec // G301: the job directory is on the scanner's own volume
		return fail(scanwire.ErrScannerError, "create the job directory: %v", err)
	}

	before := oomKill(env.Cgroup)
	errw.line(scanwire.StartPrefix, scanwire.Start{V: scanwire.ProtoVersion, OOMKill: before})

	n, err := copyToFile(filepath.Join(jobDir, "in.tar"), stdin)
	tr.Bytes = n
	if err != nil {
		return fail(scanwire.ErrScannerError, "receive the image: %v", err)
	}

	exit, signal, err := runTrivy(ctx, env, opts, jobDir, stdout, errw)
	tr.Exit, tr.Signal = exit, signal
	if err != nil {
		return fail(scanwire.ErrScannerError, "run trivy: %v", err)
	}
	after := oomKill(env.Cgroup)
	if before >= 0 && after >= 0 {
		tr.OOMKillDelta = int(after - before)
	}
	tr.ContainerPeakBytes = lifetimePeak(env.Cgroup)
	if signal != "" {
		return 1
	}
	if exit != 0 {
		tr.Error = scanwire.ErrScannerError
		return 1
	}
	return 0
}

// copyToFile writes r to a new file at path and returns the bytes copied.
func copyToFile(path string, r io.Reader) (int64, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: a path under the validated job directory
	if err != nil {
		return 0, err
	}
	n, err := io.CopyBuffer(f, r, make([]byte, copyBuf))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return n, err
}

// runTrivy runs Trivy in its own process group in the job directory and returns
// its exit code and, when a signal ended it, the signal's name.
func runTrivy(ctx context.Context, env Env, opts Options, jobDir string, stdout io.Writer, stderr io.Writer) (exit int, signal string, err error) {
	cmd := exec.CommandContext(ctx, env.Trivy, trivyArgs(jobDir, filepath.Join(env.Root, cacheDir), opts.Budget)...) //nolint:gosec // G204: the binary is the image's own Trivy and the arguments are the fixed set
	cmd.Dir = jobDir
	cmd.Env = append(append([]string(nil), env.TrivyEnv...), "TMPDIR="+filepath.Join(jobDir, "tmp"), "HOME="+os.Getenv("HOME"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killGroup(cmd.Process) }
	cmd.WaitDelay = 5 * time.Second
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			return -1, "", err
		}
	}
	return exitOf(cmd.ProcessState)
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
