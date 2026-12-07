// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scantest

import (
	"archive/tar"
	_ "embed" // the canned report is embedded
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

//go:embed testdata/trivy-report.json
var trivyReport []byte

//go:embed testdata/trivy-inventory.cdx.json
var trivyInventory []byte

// Exit codes of Run.
const (
	exitOK       = 0 // the canned report was written
	exitBadInput = 1 // empty, corrupt or manifest-less tar, or an unreadable --input
	exitNoReport = 2 // a valid image whose identity has no canned report
)

// maxManifest bounds how much of manifest.json the fake reads.
const maxManifest = 1 << 20

// ReportFor returns the canned Trivy report for an image identity ("sha256:"
// plus the config digest) and whether there is one. Only the fixture has one.
func ReportFor(identity string) ([]byte, bool) {
	if identity != FixtureIdentity() {
		return nil, false
	}
	return append([]byte(nil), trivyReport...), true
}

// logEnv names a file the fake appends one line to for every call it answers: the
// arguments joined by spaces. A test sets it in the environment the wrapper gives
// the fake to see which steps ran and with what.
const logEnv = "TIERPLAN_FAKE_SCANNER_LOG"

// logCall appends the call to the file logEnv names, when it names one. A failure
// to write is ignored: the log is a test aid and never changes an answer.
func logCall(args []string) {
	path := os.Getenv(logEnv)
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600) //nolint:gosec // G304: the path a test named
	if err != nil {
		return
	}
	_, _ = fmt.Fprintln(f, strings.Join(args, " "))
	_ = f.Close()
}

// Run is the fake scanner. args are those the real wrapper passes to Trivy; every
// flag not named here is ignored.
//
//   - "image --input PATH ..." reads the tar at PATH ("-" means stdin), and
//     without --input the tar comes from stdin. It reads the tar's manifest.json,
//     takes manifest.json[0].Config as the image identity and writes the canned
//     report for that identity to stdout.
//   - "image ... --format cyclonedx --output PATH" is the inventory step: it
//     reads the tar the same way and writes the canned inventory for that identity
//     to PATH (stdout without --output).
//   - "sbom PATH ..." is the matching step: it reads the file at PATH and writes
//     the canned report to stdout when the bytes are the canned inventory.
//
// It returns 0 on success, 1 for input that is not a docker-archive (empty,
// corrupt, no manifest.json, unreadable file), and 2 when the archive is valid
// but its identity has no canned report or inventory, or the sbom input is not
// the canned inventory; every failure writes a "scantest:" line to stderr. The
// tar is streamed and only manifest.json is kept, so a large image costs no
// memory.
func Run(stdin io.Reader, args []string, stdout, stderr io.Writer) int {
	logCall(args)
	if len(args) > 0 && args[0] == "sbom" {
		return runSBOM(args[1:], stdout, stderr)
	}
	src := stdin
	if path, ok := inputPath(args); ok && path != "-" {
		f, err := os.Open(path) //nolint:gosec // G304: the path is the --input a test passed, as the real scanner reads it
		if err != nil {
			fmt.Fprintf(stderr, "scantest: open input: %v\n", err)
			return exitBadInput
		}
		defer func() { _ = f.Close() }()
		src = f
	}

	identity, err := identityOf(src)
	if err != nil {
		fmt.Fprintf(stderr, "scantest: %v\n", err)
		return exitBadInput
	}
	if format, _ := flagValue(args, "format"); format == "cyclonedx" {
		return writeInventory(identity, args, stdout, stderr)
	}
	report, ok := ReportFor(identity)
	if !ok {
		fmt.Fprintf(stderr, "scantest: no canned report for image identity %s\n", identity)
		return exitNoReport
	}
	if _, err := stdout.Write(report); err != nil {
		fmt.Fprintf(stderr, "scantest: write report: %v\n", err)
		return exitBadInput
	}
	return exitOK
}

// writeInventory is the cyclonedx step: the canned inventory for the identity
// goes to --output, or to stdout when there is none.
func writeInventory(identity string, args []string, stdout, stderr io.Writer) int {
	if identity != FixtureIdentity() {
		fmt.Fprintf(stderr, "scantest: no canned inventory for image identity %s\n", identity)
		return exitNoReport
	}
	if path, ok := flagValue(args, "output"); ok && path != "" {
		if err := os.WriteFile(path, trivyInventory, 0o600); err != nil { //nolint:gosec // G306,G703: the --output a test passed, as the real scanner writes it
			fmt.Fprintf(stderr, "scantest: write inventory: %v\n", err)
			return exitBadInput
		}
		return exitOK
	}
	if _, err := stdout.Write(trivyInventory); err != nil {
		fmt.Fprintf(stderr, "scantest: write inventory: %v\n", err)
		return exitBadInput
	}
	return exitOK
}

// runSBOM is the sbom step: args follow the "sbom" word, and the first one that
// is not a flag is the inventory file.
func runSBOM(args []string, stdout, stderr io.Writer) int {
	path := ""
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			path = a
			break
		}
	}
	if path == "" {
		fmt.Fprintln(stderr, "scantest: sbom names no inventory file")
		return exitBadInput
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path is the one a test passed, as the real scanner reads it
	if err != nil {
		fmt.Fprintf(stderr, "scantest: open inventory: %v\n", err)
		return exitBadInput
	}
	report, ok := ReportForInventory(b)
	if !ok {
		fmt.Fprintln(stderr, "scantest: no canned report for this inventory")
		return exitNoReport
	}
	if _, err := stdout.Write(report); err != nil {
		fmt.Fprintf(stderr, "scantest: write report: %v\n", err)
		return exitBadInput
	}
	return exitOK
}

// inputPath finds the value of --input (or -input) in args.
func inputPath(args []string) (string, bool) { return flagValue(args, "input") }

// flagValue finds the value of --name (or -name, or --name=value) in args.
func flagValue(args []string, want string) (string, bool) {
	for i, a := range args {
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if name != want || !strings.HasPrefix(a, "-") {
			continue
		}
		if hasValue {
			return value, true
		}
		if i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

// identityOf reads a docker-archive and returns "sha256:<hex>" for the config
// that manifest.json[0].Config names. It reads every entry so a truncated or
// corrupt tar is noticed and the writer on the other end of a pipe is drained.
func identityOf(r io.Reader) (string, error) {
	tr := tar.NewReader(r)
	var manifest []byte
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("read tar: %w", err)
		}
		if hdr.Name != "manifest.json" || manifest != nil {
			continue
		}
		manifest, err = io.ReadAll(io.LimitReader(tr, maxManifest))
		if err != nil {
			return "", fmt.Errorf("read manifest.json: %w", err)
		}
	}
	if manifest == nil {
		return "", errors.New("no manifest.json in the image tar")
	}

	var entries []struct {
		Config string `json:"Config"`
	}
	if err := json.Unmarshal(manifest, &entries); err != nil {
		return "", fmt.Errorf("parse manifest.json: %w", err)
	}
	if len(entries) == 0 || entries[0].Config == "" {
		return "", errors.New("manifest.json names no config")
	}
	cfg := strings.TrimSuffix(strings.TrimPrefix(entries[0].Config, "blobs/sha256/"), ".json")
	return "sha256:" + cfg, nil
}
