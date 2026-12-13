// SPDX-License-Identifier: Apache-2.0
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
	"encoding/json"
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
		`org.opencontainers.image.licenses="Apache-2.0"`,
		"COPY LICENSE NOTICE /licenses/tierplan/",
		"COPY --from=trivy /out/sbom/tierplan-scanner.spdx.json /usr/share/tierplan/sbom/tierplan-scanner.spdx.json",
		"COPY $TARGETPLATFORM/tierplan-scanner /usr/local/bin/tierplan-scanner",
		"COPY --chown=65532:65532 scanner/image/data/ /data/",
	}
	joined := strings.Join(final.lines, "\n")
	for _, w := range wantLines {
		if !strings.Contains(joined, w) {
			t.Errorf("the final stage lacks %s", w)
		}
	}

	// The SBOM entry (D-05): the Trivy stage copies the template, fills it from the variables
	// its verified RUN selected, and fails the build when a placeholder is left.
	unpackText := strings.Join(unpack.lines, "\n")
	for _, w := range []string{
		"COPY scanner/image/sbom/tierplan-scanner.spdx.json.in /src/tierplan-scanner.spdx.json.in",
		"ARG SOURCE_DATE_EPOCH=0",
		`"s/@TRIVY_FILE@/${file}/g"`,
		`"s/@TRIVY_SHA256@/${sum}/g"`,
		`"s/@CREATED@/${created}/g"`,
		"! grep -Eq '@[A-Z_0-9]+@' /out/sbom/tierplan-scanner.spdx.json",
	} {
		if !strings.Contains(unpackText, w) {
			t.Errorf("the Trivy stage lacks %s", w)
		}
	}
	// The placeholder check must be the RUN's last command: a `!` pipeline is exempt from set -e,
	// so only the exit status of the RUN itself makes a leftover placeholder fail the build.
	if !strings.HasSuffix(strings.TrimSpace(unpack.lines[len(unpack.lines)-1]), "! grep -Eq '@[A-Z_0-9]+@' /out/sbom/tierplan-scanner.spdx.json") {
		t.Errorf("the placeholder check is not the last command of the Trivy stage's RUN")
	}
}

// spdxDoc is the part of an SPDX 2.3 document the template test reads.
type spdxDoc struct {
	SPDXVersion string   `json:"spdxVersion"`
	Describes   []string `json:"documentDescribes"`
	Packages    []struct {
		ID          string `json:"SPDXID"`
		Name        string `json:"name"`
		VersionInfo string `json:"versionInfo"`
		Download    string `json:"downloadLocation"`
		Declared    string `json:"licenseDeclared"`
		Concluded   string `json:"licenseConcluded"`
		Checksums   []struct {
			Algorithm string `json:"algorithm"`
			Value     string `json:"checksumValue"`
		} `json:"checksums"`
	} `json:"packages"`
}

// TestScannerSBOMTemplate fills the three placeholders as the Trivy stage does and checks the
// result is SPDX 2.3 JSON that declares Trivy 0.76.2 as Apache-2.0 with the tarball's sum and
// the wrapper as Apache-2.0 (D-05). BuildKit's own scan of the image declares no licence
// for Trivy; this document is what closes that gap.
func TestScannerSBOMTemplate(t *testing.T) {
	text := string(readFile(t, "image/sbom/tierplan-scanner.spdx.json.in"))
	for _, p := range []string{"@CREATED@", "@TRIVY_SHA256@", "@TRIVY_FILE@"} {
		if !strings.Contains(text, p) {
			t.Errorf("the template has no %s placeholder", p)
		}
	}
	sum := scriptConstant(t, "SHA256_AMD64")
	file := "trivy_" + trivyVersion + "_Linux-64bit.tar.gz"
	filled := strings.NewReplacer("@CREATED@", "1970-01-01T00:00:00Z", "@TRIVY_SHA256@", sum, "@TRIVY_FILE@", file).Replace(text)
	if m := regexp.MustCompile(`@[A-Z_0-9]+@`).FindString(filled); m != "" {
		t.Errorf("a placeholder %s is left after the three are replaced", m)
	}

	var doc spdxDoc
	if err := json.Unmarshal([]byte(filled), &doc); err != nil {
		t.Fatalf("the filled template is not JSON: %v", err)
	}
	if doc.SPDXVersion != "SPDX-2.3" {
		t.Errorf("spdxVersion is %q, want SPDX-2.3", doc.SPDXVersion)
	}

	var sawTrivy, sawWrapper bool
	for _, p := range doc.Packages {
		switch p.Name {
		case "trivy":
			sawTrivy = true
			if p.VersionInfo != trivyVersion {
				t.Errorf("trivy versionInfo is %q, want %s", p.VersionInfo, trivyVersion)
			}
			if p.Declared != "Apache-2.0" || p.Concluded != "Apache-2.0" {
				t.Errorf("trivy licenses are declared %q concluded %q, want Apache-2.0", p.Declared, p.Concluded)
			}
			if want := "https://github.com/aquasecurity/trivy/releases/download/v" + trivyVersion + "/" + file; p.Download != want {
				t.Errorf("trivy downloadLocation is %q, want %s", p.Download, want)
			}
			if len(p.Checksums) != 1 || p.Checksums[0].Algorithm != "SHA256" || p.Checksums[0].Value != sum {
				t.Errorf("trivy checksums are %+v, want one SHA256 of %s", p.Checksums, sum)
			}
		case "tierplan-scanner":
			sawWrapper = true
			if p.Declared != "Apache-2.0" || p.Concluded != "Apache-2.0" {
				t.Errorf("the wrapper's licenses are declared %q concluded %q, want Apache-2.0", p.Declared, p.Concluded)
			}
		}
	}
	if !sawTrivy || !sawWrapper {
		t.Errorf("the template lists trivy (%v) and the wrapper (%v), want both", sawTrivy, sawWrapper)
	}
	for _, id := range []string{"SPDXRef-Package-trivy", "SPDXRef-Package-tierplan-scanner"} {
		found := false
		for _, d := range doc.Describes {
			found = found || d == id
		}
		if !found {
			t.Errorf("documentDescribes lacks %s", id)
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

// TestScannerNoticeNamesTierPlanLicence keeps the image notice naming TierPlan's own
// licence and the path where the image carries it, the path the README and the other
// docs point readers to.
func TestScannerNoticeNamesTierPlanLicence(t *testing.T) {
	notice := string(readFile(t, "image/doc/NOTICE.md"))
	for _, want := range []string{"`/licenses/tierplan/LICENSE`", "is TierPlan's own wrapper and is licensed Apache-2.0"} {
		if !strings.Contains(notice, want) {
			t.Errorf("image/doc/NOTICE.md does not contain %s", want)
		}
	}
}
