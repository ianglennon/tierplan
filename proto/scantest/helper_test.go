// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scantest

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	MaybeRunFake()
	os.Exit(m.Run())
}

func TestFakeRunsAsASubprocess(t *testing.T) {
	cmd := Command("image", "--input", "-")
	cmd.Stdin = bytes.NewReader(FixtureTar())
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("the fake subprocess failed: %v, stderr %q", err, stderr.String())
	}
	if !bytes.Equal(stdout.Bytes(), trivyReport) {
		t.Fatal("the subprocess did not write the canned report")
	}

	// The exit status travels through the process boundary.
	cmd = Command("image", "--input", "-")
	cmd.Stdin = bytes.NewReader(nil)
	cmd.Stderr = &stderr
	var exit *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("empty stdin: err = %v, want exit status 1", err)
	}
}

func TestFakeRefusesBadInput(t *testing.T) {
	otherConfig := strings.Repeat("ab", 32)
	otherImage := tarOf([]entry{
		{"manifest.json", []byte(`[{"Config":"blobs/sha256/` + otherConfig + `","RepoTags":null,"Layers":[]}]`)},
	})
	noManifest := tarOf([]entry{{"etc/alpine-release", []byte(alpineRelease)}})
	emptyManifest := tarOf([]entry{{"manifest.json", []byte(`[]`)}})
	notJSON := tarOf([]entry{{"manifest.json", []byte(`not json`)}})

	tests := []struct {
		name       string
		stdin      []byte
		wantExit   int
		wantStderr string
	}{
		{"empty stdin", nil, 1, "scantest:"},
		{"a tar with no manifest.json", noManifest, 1, "scantest:"},
		{"a manifest.json naming no image", emptyManifest, 1, "scantest:"},
		{"a manifest.json that is not JSON", notJSON, 1, "scantest:"},
		{"random bytes", bytes.Repeat([]byte("this is not a tar archive. "), 40), 1, "scantest:"},
		{"a truncated tar", FixtureTar()[:700], 1, "scantest:"},
		{"an image with no canned report", otherImage, 2, "scantest: no canned report for image identity sha256:" + otherConfig},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := Run(bytes.NewReader(tt.stdin), []string{"image", "--input", "-"}, &stdout, &stderr)
			if code != tt.wantExit {
				t.Errorf("exit = %d, want %d (stderr %q)", code, tt.wantExit, stderr.String())
			}
			if !strings.HasPrefix(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want it to start with %q", stderr.String(), tt.wantStderr)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want nothing on a failure", stdout.String())
			}
		})
	}

	t.Run("an unreadable --input file", func(t *testing.T) {
		var stderr bytes.Buffer
		code := Run(nil, []string{"image", "--input", t.TempDir() + "/missing.tar"}, nil, &stderr)
		if code != 1 || !strings.HasPrefix(stderr.String(), "scantest:") {
			t.Errorf("exit = %d, stderr %q, want exit 1 and a scantest: message", code, stderr.String())
		}
	})
}

func TestNormaliseReportIsStable(t *testing.T) {
	got, err := NormaliseReport(trivyReport)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, trivyReport) {
		t.Fatal("normalising the canned report changed it")
	}

	other := bytes.Replace(trivyReport, []byte(fixedReportID), []byte("01a22ec5-d737-75c0-ae4f-82ea04e47dfc"), 1)
	other = bytes.Replace(other, []byte(fixedCreatedAt), []byte("2026-11-30T23:24:07.351378952Z"), 1)
	if bytes.Equal(other, trivyReport) {
		t.Fatal("the test copy was not changed")
	}
	// Real Trivy writes keys in its own order and no indentation; both must settle.
	for name, in := range map[string][]byte{"another id and time": other, "compact": mustCompact(t, other)} {
		got, err := NormaliseReport(in)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.Equal(got, trivyReport) {
			t.Errorf("%s: did not normalise to the canned report", name)
		}
	}

	for _, bad := range []string{"", "not json", "[1]", `{"a":1} {"b":2}`} {
		if _, err := NormaliseReport([]byte(bad)); err == nil {
			t.Errorf("NormaliseReport(%q) = nil error, want one", bad)
		}
	}
}

func mustCompact(t *testing.T, b []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := json.Compact(&out, b); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}
