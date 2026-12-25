// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// stubDocker is a POSIX sh docker for the generated commands. It logs each call to STUB_LOG: every argument ends with
// a NUL and every call with a record separator, so that a test sees where one argument ends and the next begins. A value
// with a control character other than a newline is never written into a command, so neither mark can be part of an
// argument. Besides that, ps prints STUB_PS as the containers it found, and exec fails without a container's name, as
// docker does.
const stubDocker = `#!/bin/sh
for a in "$@"; do printf '%s\0' "$a"; done >> "$STUB_LOG"
printf '\036' >> "$STUB_LOG"
case $1 in
ps) if [ -n "$STUB_PS" ]; then printf '%s\n' "$STUB_PS"; fi ;;
exec) [ -n "$3" ] || exit 1 ;;
esac
`

// shells are the shells a generated command is run under: sh, dash and bash, each when it is installed and is not one
// of the others already. An admin pastes a command into whichever they have, and the command is POSIX sh.
func shells(t *testing.T) []string {
	t.Helper()
	var out []string
	seen := map[string]bool{}
	for _, name := range []string{"sh", "dash", "bash"} {
		p, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		target, err := filepath.EvalSymlinks(p)
		if err != nil {
			target = p
		}
		if !seen[target] {
			seen[target] = true
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		t.Skip("no POSIX shell")
	}
	return out
}

// runScript runs text under shell with the stub docker first on the PATH and env added to an environment that holds
// nothing else. It returns the arguments of each docker call and the exit status.
func runScript(t *testing.T, shell, text string, env ...string) (calls [][]string, status int) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(stubDocker), 0o700); err != nil { //nolint:gosec // G306: a test stub in a temp dir has to run
		t.Fatal(err)
	}
	cmd := exec.Command(shell, "-c", text) //nolint:gosec // G204: the text under test, run against the stub
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + dir + ":/usr/bin:/bin", "STUB_LOG=" + log}, env...)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		status = exit.ExitCode()
	case err != nil:
		t.Fatalf("%s: %v\n%s", shell, err, out)
	}
	logged, err := os.ReadFile(log) //nolint:gosec // G304: a file of the test's own temp dir
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for record := range strings.SplitSeq(string(logged), "\x1e") {
		if record != "" {
			calls = append(calls, strings.Split(strings.TrimSuffix(record, "\x00"), "\x00"))
		}
	}
	return calls, status
}
