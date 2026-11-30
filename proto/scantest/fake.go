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

// Run is the fake scanner. args are those the real wrapper passes to Trivy:
// "image --input PATH ..." reads the tar at PATH ("-" means stdin), and without
// --input the tar comes from stdin; every other flag is ignored. It reads the
// tar's manifest.json, takes manifest.json[0].Config as the image identity and
// writes the canned report for that identity to stdout.
//
// It returns 0 on success, 1 for input that is not a docker-archive (empty,
// corrupt, no manifest.json, unreadable file), and 2 when the archive is valid
// but its identity has no canned report; every failure writes a "scantest:"
// line to stderr. The tar is streamed and only manifest.json is kept, so a
// large image costs no memory.
func Run(stdin io.Reader, args []string, stdout, stderr io.Writer) int {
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

// inputPath finds the value of --input (or -input) in args.
func inputPath(args []string) (string, bool) {
	for i, a := range args {
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if name != "input" || !strings.HasPrefix(a, "-") {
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
