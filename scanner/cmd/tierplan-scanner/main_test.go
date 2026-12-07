// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/scanner/internal/wrap"
)

func TestRunRefusesAnUnknownOrMissingSubcommand(t *testing.T) {
	for _, args := range [][]string{nil, {"idle", "now"}, {"sweep", "--all"}, {"bogus"}, {"--version"}, {"scan"}, {"scan", "--job", "j"}, {"scan", "--job", "j", "--db-schema", "2", "extra"}} {
		var out, errb bytes.Buffer
		if code := run(context.Background(), args, strings.NewReader(""), &out, &errb); code != 2 {
			t.Fatalf("run(%q) = %d, want 2; stderr %q", args, code, errb.String())
		}
		if !strings.Contains(errb.String(), "usage: tierplan-scanner scan") {
			t.Fatalf("run(%q) printed %q, want the usage", args, errb.String())
		}
	}
}

// volumeEnv is an Env on a temporary volume with plenty of free space.
func volumeEnv(t *testing.T) wrap.Env {
	t.Helper()
	return wrap.Env{
		Root:   t.TempDir(),
		JavaDB: t.TempDir(),
		Statfs: func(string) (uint64, error) { return 100 << 30, nil },
	}
}

// runDB runs one subcommand on env and decodes the single JSON line it printed into v.
func runDB(t *testing.T, env wrap.Env, stdin []byte, v any, args ...string) int {
	t.Helper()
	var out, errb bytes.Buffer
	code := runEnv(testsupport.Context(t), env, args, bytes.NewReader(stdin), &out, &errb)
	if code != 0 {
		return code
	}
	if lines := strings.Count(strings.TrimSuffix(out.String(), "\n"), "\n"); lines != 0 || !strings.HasSuffix(out.String(), "\n") {
		t.Fatalf("%v printed %q, want exactly one JSON line", args, out.String())
	}
	if err := json.Unmarshal(out.Bytes(), v); err != nil {
		t.Fatalf("%v printed %q: %v", args, out.String(), err)
	}
	return code
}

func TestDBReceiveAndInstallTheFixture(t *testing.T) {
	env := volumeEnv(t)
	blob := dbwiretest.FixtureBlob(t)
	size := strconv.FormatInt(blob.Size, 10)

	var st dbwire.Status
	if code := runDB(t, env, nil, &st, "db-status"); code != 0 {
		t.Fatalf("db-status exit %d", code)
	}
	if st.DB != dbwire.DBAbsent || st.UnpackedBytes != 0 || len(st.Parts) != 0 || st.FreeBytes != 100<<30 {
		t.Fatalf("db-status on an empty volume = %+v", st)
	}

	// The stream is cut at a byte offset and resumed from it.
	cut := len(blob.Bytes) / 3
	var rr dbwire.ReceiveResult
	if code := runDB(t, env, blob.Bytes[:cut], &rr, "db-receive", "--digest", blob.Digest, "--offset", "0", "--size", size); code != 0 || rr.Error != "" || rr.Size != int64(cut) {
		t.Fatalf("first receive: exit %d, %+v, want size %d", code, rr, cut)
	}
	if code := runDB(t, env, nil, &st, "db-status"); code != 0 || len(st.Parts) != 1 || st.Parts[0] != (dbwire.Part{Digest: blob.Digest, Size: int64(cut)}) {
		t.Fatalf("db-status after the first receive = %+v", st)
	}
	if code := runDB(t, env, blob.Bytes[cut:], &rr, "db-receive", "--digest", blob.Digest, "--offset", strconv.Itoa(cut), "--size", size); code != 0 || rr.Error != "" || rr.Size != blob.Size {
		t.Fatalf("resumed receive: exit %d, %+v, want size %d", code, rr, blob.Size)
	}

	var ir dbwire.InstallResult
	if code := runDB(t, env, nil, &ir, "db-install", "--digest", blob.Digest, "--size", size, "--schema", strconv.Itoa(blob.Schema)); code != 0 || ir.Error != "" {
		t.Fatalf("db-install: exit %d, %+v", code, ir)
	}
	if ir.Schema != blob.Schema || ir.BuiltAt == nil || !ir.BuiltAt.Equal(blob.UpdatedAt) {
		t.Fatalf("db-install = %+v, want schema %d built %v", ir, blob.Schema, blob.UpdatedAt)
	}

	st = dbwire.Status{} // Unmarshal keeps what a missing key does not overwrite
	if code := runDB(t, env, nil, &st, "db-status"); code != 0 {
		t.Fatalf("db-status exit %d", code)
	}
	if st.DB != dbwire.DBPresent || st.Schema != 2 || st.BuiltAt == nil || !st.BuiltAt.Equal(blob.UpdatedAt) || st.UnpackedBytes < blob.UnpackedBytes || len(st.Parts) != 0 {
		t.Fatalf("db-status after the install = %+v", st)
	}

	entries, err := os.ReadDir(filepath.Join(env.Root, "db", "trivy"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"metadata.json", "trivy.db"}) {
		t.Fatalf("db/trivy holds %v, want exactly trivy.db and metadata.json", names)
	}
	want, err := filepath.EvalSymlinks(filepath.Join(env.Root, "db", "trivy"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := filepath.EvalSymlinks(filepath.Join(env.Root, "cache", "db")); err != nil || got != want {
		t.Fatalf("cache/db resolves to %q (%v), want %q", got, err, want)
	}
	left, err := os.ReadDir(filepath.Join(env.Root, "db", "staging"))
	if err != nil || len(left) != 0 {
		t.Fatalf("staging holds %v (%v), want nothing", left, err)
	}
}

func TestDBRefusesBadArgumentsWithExit2AndCreatesNothing(t *testing.T) {
	good := "sha256:" + strings.Repeat("a", 64)
	for _, args := range [][]string{
		{"db-status", "extra"},
		{"db-receive"},
		{"db-receive", "--digest", "sha256:ABC", "--offset", "0", "--size", "10"},
		{"db-receive", "--digest", "../x", "--offset", "0", "--size", "10"},
		{"db-receive", "--digest", "", "--offset", "0", "--size", "10"},
		{"db-receive", "--digest", good, "--offset", "-1", "--size", "10"},
		{"db-receive", "--digest", good, "--offset", "0", "--size", "0"},
		{"db-receive", "--digest", good, "--offset", "11", "--size", "10"},
		{"db-receive", "--digest", good, "--size", "10"},
		{"db-receive", "--digest", good, "--offset", "0", "--size", "10", "extra"},
		{"db-receive", "--bogus"},
		{"db-install", "--digest", "sha256:ABC", "--size", "10", "--schema", "2"},
		{"db-install", "--digest", "../x", "--size", "10", "--schema", "2"},
		{"db-install", "--digest", "", "--size", "10", "--schema", "2"},
		{"db-install", "--digest", good, "--size", "0", "--schema", "2"},
		{"db-install", "--digest", good, "--size", "10", "--schema", "0"},
		{"db-install", "--digest", good, "--size", "10", "--schema", "1001"},
		{"db-install", "--digest", good, "--size", "10"},
	} {
		env := volumeEnv(t)
		var out, errb bytes.Buffer
		if code := runEnv(testsupport.Context(t), env, args, strings.NewReader("x"), &out, &errb); code != 2 {
			t.Fatalf("%q exit %d, want 2; stderr %q", args, code, errb.String())
		}
		if out.Len() != 0 {
			t.Fatalf("%q printed %q on stdout, want nothing", args, out.String())
		}
		if entries, _ := os.ReadDir(env.Root); len(entries) != 0 {
			t.Fatalf("%q created %d entries on the volume, want none", args, len(entries))
		}
	}
}

func TestRematchIsDispatchedAndRefusesAZeroSize(t *testing.T) {
	env := volumeEnv(t)
	env.Now = time.Now // the trailer's duration is read from the clock
	sum := strings.Repeat("a", 64)
	var out, errb bytes.Buffer
	code := runEnv(testsupport.Context(t), env, []string{"rematch", "--job", "j", "--size", "0", "--sha256", sum, "--db-schema", "2"}, strings.NewReader("x"), &out, &errb)
	// Exit 1 and a trailer, not exit 2 and the usage: the wrapper was reached and
	// refused the size.
	if code != 1 || out.Len() != 0 {
		t.Fatalf("exit %d, stdout %q, want 1 and no stdout; stderr %q", code, out.String(), errb.String())
	}
	if !strings.Contains(errb.String(), `"error":"invalid_request"`) || strings.Contains(errb.String(), "usage:") {
		t.Fatalf("stderr %q, want a trailer with invalid_request and no usage", errb.String())
	}
	if entries, _ := os.ReadDir(env.Root); len(entries) != 0 {
		t.Fatalf("a refused rematch created %d entries on the volume, want none", len(entries))
	}
}

func TestRematchRefusesBadArgumentsWithExit2(t *testing.T) {
	sum := strings.Repeat("a", 64)
	for _, args := range [][]string{
		{"rematch"},
		{"rematch", "--size", "10", "--sha256", sum, "--db-schema", "2"},
		{"rematch", "--job", "j", "--sha256", sum, "--db-schema", "2"},
		{"rematch", "--job", "j", "--size", "10", "--db-schema", "2"},
		{"rematch", "--job", "j", "--size", "10", "--sha256", sum},
		{"rematch", "--job", "j", "--size", "-1", "--sha256", sum, "--db-schema", "2"},
		{"rematch", "--job", "j", "--size", "10", "--sha256", sum, "--db-schema", "2", "--budget", "0s"},
		{"rematch", "--job", "j", "--size", "10", "--sha256", sum, "--db-schema", "2", "extra"},
		{"rematch", "--bogus"},
	} {
		env := volumeEnv(t)
		var out, errb bytes.Buffer
		if code := runEnv(testsupport.Context(t), env, args, strings.NewReader("x"), &out, &errb); code != 2 {
			t.Fatalf("%q exit %d, want 2; stderr %q", args, code, errb.String())
		}
		if out.Len() != 0 {
			t.Fatalf("%q printed %q on stdout, want nothing", args, out.String())
		}
		if entries, _ := os.ReadDir(env.Root); len(entries) != 0 {
			t.Fatalf("%q created %d entries on the volume, want none", args, len(entries))
		}
	}
}

func TestUsageListsRematch(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), nil, strings.NewReader(""), &out, &errb); code != 2 || !strings.Contains(errb.String(), "tierplan-scanner rematch --job ID --size N --sha256 HEX") {
		t.Fatalf("usage = %q (exit %d), want it to list rematch", errb.String(), code)
	}
}
