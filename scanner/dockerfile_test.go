// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package scanner_test pins the shape of the scanner image (D-14, SCAN-07):
// scanner/Dockerfile unpacks a Trivy release whose hashes are the ones
// scripts/scanner-source.sh verified, ends in the repository's one distroless
// digest with no RUN, runs as 65532 and starts the wrapper's idle command. The
// directory holds no Go code of its own, so the tests are a test-only package of
// the scanner module.
package scanner_test

import (
	"bytes"
	"os"
	"regexp"
	"strings"
	"testing"
)

const (
	// trivyVersion is the release both the script and the image carry.
	trivyVersion = "0.76.2"
	// distroless is the one final base every TierPlan image shares.
	distroless = "gcr.io/distroless/static-debian13@sha256:58133991db06659feaabe0f4e97a35cebf15ef4ea08f8a4c6d2ee5f75e4aa6a0"
	// alpineBase is the build base keepalived/Dockerfile uses too.
	alpineBase = "alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf"
)

// stage is one FROM of a Dockerfile: its base reference and its instructions with the
// comments dropped and continuation lines joined, one string per instruction.
type stage struct {
	base  string
	from  string
	lines []string
}

// readFile reads a repository file relative to this directory.
func readFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // G304: a fixed repository file named by this test
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return raw
}

// parseStages splits a Dockerfile at each FROM. Comment lines are dropped (they talk about
// shells in prose) and a trailing backslash joins a line to the next one.
func parseStages(t *testing.T, text string) []stage {
	t.Helper()
	var stages []stage
	var joined string
	flush := func() {
		line := strings.TrimSpace(joined)
		joined = ""
		if line == "" {
			return
		}
		if rest, ok := strings.CutPrefix(line, "FROM "); ok {
			fields := strings.Fields(rest)
			base := ""
			for _, f := range fields {
				if !strings.HasPrefix(f, "--") {
					base = f
					break
				}
			}
			stages = append(stages, stage{base: base, from: line})
			return
		}
		if len(stages) == 0 {
			return
		}
		s := &stages[len(stages)-1]
		s.lines = append(s.lines, line)
	}
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if joined == "" && strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasSuffix(line, "\\") {
			joined += strings.TrimSuffix(line, "\\") + " "
			continue
		}
		joined += line
		flush()
	}
	flush()
	if len(stages) == 0 {
		t.Fatal("the Dockerfile has no FROM line")
	}
	return stages
}

// scriptConstant reads NAME=value from scripts/scanner-source.sh.
func scriptConstant(t *testing.T, name string) string {
	t.Helper()
	re := regexp.MustCompile(`(?m)^` + name + `=([0-9A-Za-z.]+)\s*$`)
	m := re.FindSubmatch(readFile(t, "../scripts/scanner-source.sh"))
	if m == nil {
		t.Fatalf("scripts/scanner-source.sh has no %s= line", name)
	}
	return string(m[1])
}

func TestScannerDockerfileShape(t *testing.T) {
	stages := parseStages(t, string(readFile(t, "Dockerfile")))
	if len(stages) != 2 {
		t.Fatalf("the Dockerfile has %d stages, want a Trivy stage and a final stage", len(stages))
	}
	unpack, final := stages[0], stages[1]

	if unpack.base != alpineBase {
		t.Errorf("the first stage is FROM %s, want the pinned Alpine %s", unpack.base, alpineBase)
	}
	if !strings.Contains(unpack.from, "--platform=$BUILDPLATFORM") {
		t.Errorf("the first stage does not run on the build platform, so an arm64 build would need emulation: %s", unpack.from)
	}

	if final.base != distroless {
		t.Errorf("the final stage is FROM %s, want the shared distroless digest %s", final.base, distroless)
	}
	for _, line := range final.lines {
		if strings.HasPrefix(line, "RUN ") {
			t.Errorf("the final stage has a RUN: %s", line)
		}
		for _, shell := range []string{"busybox", "/bin/sh", "/bin/ash", "/bin/bash", " apk "} {
			if strings.Contains(line, shell) {
				t.Errorf("the final stage names %q: %s", shell, line)
			}
		}
	}

	wantLines := []string{
		"USER 65532:65532",
		`ENTRYPOINT ["/usr/local/bin/tierplan-scanner", "idle"]`,
		`tierplan.role="scanner"`,
		`tierplan.keep="true"`,
		`tierplan.trivy.version="` + trivyVersion + `"`,
		"COPY --from=trivy /out/trivy /usr/local/bin/trivy",
		"COPY --from=trivy /out/LICENSE /licenses/trivy/LICENSE",
		"COPY $TARGETPLATFORM/tierplan-scanner /usr/local/bin/tierplan-scanner",
		"COPY --chown=65532:65532 scanner/image/data/ /data/",
	}
	joined := strings.Join(final.lines, "\n")
	for _, w := range wantLines {
		if !strings.Contains(joined, w) {
			t.Errorf("the final stage lacks %s", w)
		}
	}
}

// TestScannerDockerfileHashesMatchSource keeps the two copies of each Trivy hash equal:
// the Dockerfile re-checks the tarball inside the build, the script verified it before.
func TestScannerDockerfileHashesMatchSource(t *testing.T) {
	if got := scriptConstant(t, "VERSION"); got != trivyVersion {
		t.Fatalf("scripts/scanner-source.sh VERSION is %s, this test and the Dockerfile are for %s", got, trivyVersion)
	}
	text := string(readFile(t, "Dockerfile"))
	for _, c := range []struct{ constant, file, label string }{
		{"SHA256_AMD64", "trivy_" + trivyVersion + "_Linux-64bit.tar.gz", "tierplan.trivy.sha256.amd64"},
		{"SHA256_ARM64", "trivy_" + trivyVersion + "_Linux-ARM64.tar.gz", "tierplan.trivy.sha256.arm64"},
	} {
		want := scriptConstant(t, c.constant)
		if len(want) != 64 {
			t.Fatalf("%s in scripts/scanner-source.sh is %q, not a sha256", c.constant, want)
		}
		pair := regexp.MustCompile(`file=` + regexp.QuoteMeta(c.file) + `; sum=([0-9a-f]+)`).FindStringSubmatch(text)
		if pair == nil {
			t.Errorf("the Dockerfile's RUN does not pair %s with a sum", c.file)
		} else if pair[1] != want {
			t.Errorf("the Dockerfile checks %s against %s, scripts/scanner-source.sh pins %s", c.file, pair[1], want)
		}
		lab := regexp.MustCompile(regexp.QuoteMeta(c.label) + `="([0-9a-f]+)"`).FindStringSubmatch(text)
		if lab == nil {
			t.Errorf("the Dockerfile has no label %s", c.label)
		} else if lab[1] != want {
			t.Errorf("label %s is %s, scripts/scanner-source.sh pins %s", c.label, lab[1], want)
		}
		if !strings.Contains(text, "build/scanner/"+c.file) {
			t.Errorf("the Dockerfile does not copy build/scanner/%s", c.file)
		}
	}
}

// TestScannerImageJavaDBIsTheTestStub keeps the baked Java DB the empty stub the
// Phase 29 fixtures use, byte for byte.
func TestScannerImageJavaDBIsTheTestStub(t *testing.T) {
	for _, name := range []string{"trivy-java.db", "metadata.json"} {
		got := readFile(t, "image/java-db/"+name)
		want := readFile(t, "../proto/scantest/testdata/java-db/"+name)
		if !bytes.Equal(got, want) {
			t.Errorf("scanner/image/java-db/%s differs from proto/scantest/testdata/java-db/%s", name, name)
		}
	}
}
