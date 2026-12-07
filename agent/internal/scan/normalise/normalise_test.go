// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package normalise

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// fixtureInput is the Input a scan of the fixture image would carry.
func fixtureInput(t *testing.T) Input {
	t.Helper()
	m, err := scantest.FixtureDBMetadata()
	if err != nil {
		t.Fatalf("fixture DB metadata: %v", err)
	}
	return Input{
		Ref:            scantest.FixtureRef,
		ConfigDigest:   scantest.FixtureIdentity(),
		ManifestDigest: "sha256:" + string(bytes.Repeat([]byte("b"), 64)),
		DB:             scanwire.DBInfo{Schema: 2, UpdatedAt: m.UpdatedAt},
		Duration:       1500 * time.Millisecond,
		Stats:          scanwire.Stats{BytesReceived: 3072, OOMKillDelta: 0},
	}
}

func TestNormaliseTheFixtureReport(t *testing.T) {
	t.Parallel()
	raw, ok := scantest.ReportFor(scantest.FixtureIdentity())
	if !ok {
		t.Fatal("no canned report for the fixture")
	}
	in := fixtureInput(t)

	got, err := Trivy{}.Normalise(bytes.NewReader(raw), in)
	if err != nil {
		t.Fatalf("Normalise: %v", err)
	}

	if got.V != scanwire.ReportVersion {
		t.Errorf("V = %d, want %d", got.V, scanwire.ReportVersion)
	}
	want := scanwire.ImageInfo{
		Ref:            scantest.FixtureRef,
		ConfigDigest:   scantest.FixtureIdentity(),
		ManifestDigest: in.ManifestDigest,
		Platform:       "linux/amd64",
	}
	if got.Image != want {
		t.Errorf("Image = %+v, want %+v", got.Image, want)
	}
	if got.Scanner != (scanwire.ScannerInfo{Name: "trivy", Version: "0.76.2"}) {
		t.Errorf("Scanner = %+v", got.Scanner)
	}
	if got.DB != in.DB {
		t.Errorf("DB = %+v, want %+v", got.DB, in.DB)
	}
	if got.OS == nil || *got.OS != (scanwire.OSInfo{Family: "alpine", Name: "3.12.12", EOSL: true}) {
		t.Errorf("OS = %+v", got.OS)
	}
	if !got.Analysable {
		t.Error("Analysable = false for an image with an OS and a package")
	}
	if got.DurationMs != 1500 || got.Stats != in.Stats {
		t.Errorf("DurationMs/Stats = %d/%+v", got.DurationMs, got.Stats)
	}

	if len(got.Findings) != 1 {
		t.Fatalf("len(Findings) = %d, want 1", len(got.Findings))
	}
	f := got.Findings[0]
	if f.ID != scantest.FixtureCVE || f.Pkg != "zlib" || f.PkgType != "alpine" ||
		f.Installed != "1.2.12-r0" || f.Fixed != "1.2.12-r2" || f.Status != "fixed" ||
		f.Severity != "CRITICAL" || f.DataSource != "alpine" {
		t.Errorf("Finding = %+v", f)
	}
	if len(f.CVSS) != 3 {
		t.Errorf("CVSS sources = %d, want 3", len(f.CVSS))
	}
	if nvd := f.CVSS["nvd"]; nvd.V3Score != 9.8 || nvd.V3Vector != "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H" {
		t.Errorf("CVSS[nvd] = %+v", nvd)
	}
	if got.Counts != (scanwire.Counts{Critical: 1}) {
		t.Errorf("Counts = %+v", got.Counts)
	}

	// The report must survive the wire.
	if _, err := json.Marshal(got); err != nil {
		t.Errorf("Marshal: %v", err)
	}
}

// vuln is one Trivy vulnerability record, as Trivy writes it.
func vuln(id, pkg, installed, fixed, sev string) map[string]any {
	v := map[string]any{
		"VulnerabilityID":  id,
		"PkgName":          pkg,
		"InstalledVersion": installed,
		"Severity":         sev,
		"Status":           "affected",
		"DataSource":       map[string]any{"ID": "alpine", "Name": "Alpine Secdb"},
		"Description":      "dropped",
	}
	if fixed != "" {
		v["FixedVersion"] = fixed
		v["Status"] = "fixed"
	}
	return v
}

func resultOf(typ string, vulns ...map[string]any) map[string]any {
	return map[string]any{"Class": "os-pkgs", "Type": typ, "Target": "t", "Vulnerabilities": vulns}
}

// export is a Trivy export of the fixture image. withOS adds Metadata.OS.
func export(t *testing.T, withOS bool, results ...map[string]any) []byte {
	t.Helper()
	meta := map[string]any{
		"ImageID":     scantest.FixtureIdentity(),
		"ImageConfig": map[string]any{"os": "linux", "architecture": "arm64", "variant": "v8"},
	}
	if withOS {
		meta["OS"] = map[string]any{"Family": "alpine", "Name": "3.20.1"}
	}
	doc := map[string]any{"SchemaVersion": 2, "Trivy": map[string]any{"Version": "0.76.2"}, "Metadata": meta}
	if len(results) > 0 {
		doc["Results"] = results
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal export: %v", err)
	}
	return b
}

func normalise(t *testing.T, raw []byte) (scanwire.Report, error) {
	t.Helper()
	return Trivy{}.Normalise(bytes.NewReader(raw), fixtureInput(t))
}

func mustNormalise(t *testing.T, raw []byte) scanwire.Report {
	t.Helper()
	rep, err := normalise(t, raw)
	if err != nil {
		t.Fatalf("Normalise: %v", err)
	}
	return rep
}

func TestEmptyExportIsNotAnalysable(t *testing.T) {
	t.Parallel()
	rep := mustNormalise(t, []byte(`{"Metadata":{"ImageID":"`+scantest.FixtureIdentity()+`"}}`))

	if rep.Analysable {
		t.Error("Analysable = true for an export with no OS and no Results")
	}
	if rep.OS != nil {
		t.Errorf("OS = %+v, want nil", rep.OS)
	}
	if rep.Findings == nil || len(rep.Findings) != 0 {
		t.Errorf("Findings = %#v, want a non-nil empty slice", rep.Findings)
	}
	if rep.Counts != (scanwire.Counts{}) {
		t.Errorf("Counts = %+v, want zero", rep.Counts)
	}
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(`"findings":[]`)) || !bytes.Contains(b, []byte(`"analysable":false`)) {
		t.Errorf("report JSON = %s", b)
	}
}

func TestLanguageOnlyIsAnalysable(t *testing.T) {
	t.Parallel()
	rep := mustNormalise(t, export(t, false, resultOf("gobinary", vuln("CVE-2024-1", "stdlib", "1.21", "1.22", "HIGH"))))

	if !rep.Analysable {
		t.Error("Analysable = false for an image with a language result")
	}
	if rep.OS != nil {
		t.Errorf("OS = %+v, want nil", rep.OS)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].PkgType != "gobinary" {
		t.Errorf("Findings = %+v", rep.Findings)
	}
	if rep.Image.Platform != "linux/arm64/v8" {
		t.Errorf("Platform = %q", rep.Image.Platform)
	}

	// A result with no vulnerabilities is still something that was analysed.
	rep = mustNormalise(t, export(t, false, resultOf("debian")))
	if !rep.Analysable || len(rep.Findings) != 0 {
		t.Errorf("clean OS result: Analysable = %v, findings = %d", rep.Analysable, len(rep.Findings))
	}
}

func TestFindingsAreSortedAndDeduplicated(t *testing.T) {
	t.Parallel()
	all := []map[string]any{
		vuln("CVE-2024-2", "b", "1", "2", "HIGH"),
		vuln("CVE-2024-1", "z", "1", "", "LOW"),
		vuln("CVE-2024-1", "a", "2", "3", "LOW"),
		vuln("CVE-2024-1", "a", "1", "3", "LOW"),
		vuln("CVE-2024-1", "a", "1", "2", "LOW"),
		vuln("CVE-2024-3", "c", "1", "", "MEDIUM"),
		vuln("CVE-2024-3", "c", "1", "", "MEDIUM"), // an exact duplicate
		// Same sort key, different severity: both are kept, in a fixed order.
		vuln("CVE-2024-4", "d", "1", "", "HIGH"),
		vuln("CVE-2024-4", "d", "1", "", "LOW"),
	}
	run := func(seed int64) []byte {
		shuffled := append([]map[string]any(nil), all...)
		rng := rand.New(rand.NewSource(seed)) //nolint:gosec // G404: a repeatable shuffle for a test, not a secret
		rng.Shuffle(len(shuffled), func(i, j int) {
			shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
		})
		// Split across two results so the order cannot come from one list.
		mid := len(shuffled) / 2
		rep := mustNormalise(t, export(t, true, resultOf("alpine", shuffled[:mid]...), resultOf("alpine", shuffled[mid:]...)))
		b, err := json.Marshal(rep)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	first := run(1)
	for _, seed := range []int64{2, 3, 4, 5} {
		if got := run(seed); !bytes.Equal(first, got) {
			t.Fatalf("seed %d gave different report JSON:\n%s\n%s", seed, first, got)
		}
	}

	var rep scanwire.Report
	if err := json.Unmarshal(first, &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Findings) != len(all)-1 {
		t.Fatalf("len(Findings) = %d, want %d (one duplicate dropped)", len(rep.Findings), len(all)-1)
	}
	var order []string
	for _, f := range rep.Findings {
		order = append(order, f.ID+"/"+f.Pkg+"/"+f.Installed+"/"+f.Fixed)
	}
	want := []string{
		"CVE-2024-1/a/1/2", "CVE-2024-1/a/1/3", "CVE-2024-1/a/2/3", "CVE-2024-1/z/1/",
		"CVE-2024-2/b/1/2", "CVE-2024-3/c/1/", "CVE-2024-4/d/1/", "CVE-2024-4/d/1/",
	}
	if !slices.Equal(order, want) {
		t.Errorf("order = %v\nwant    %v", order, want)
	}
	if rep.Counts != (scanwire.Counts{High: 2, Medium: 1, Low: 5}) {
		t.Errorf("Counts = %+v", rep.Counts)
	}
}

func TestTypeAfterVulnerabilities(t *testing.T) {
	t.Parallel()
	raw := `{"Metadata":{"ImageID":"` + scantest.FixtureIdentity() + `"},` +
		`"Results":[{"Vulnerabilities":[{"VulnerabilityID":"CVE-1","PkgName":"p","InstalledVersion":"1","Severity":"LOW"}],"Type":"jar"}]}`
	rep := mustNormalise(t, []byte(raw))
	if len(rep.Findings) != 1 || rep.Findings[0].PkgType != "jar" {
		t.Errorf("Findings = %+v, want the result's type on the finding", rep.Findings)
	}
}

func TestTooManyFindingsKeepsCounts(t *testing.T) {
	t.Parallel()
	sevs := []string{"CRITICAL", "HIGH", "MEDIUM", "LOW", "UNKNOWN"}
	var b bytes.Buffer
	b.WriteString(`{"Metadata":{"ImageID":"` + scantest.FixtureIdentity() + `"},"Results":[{"Type":"alpine","Vulnerabilities":[`)
	const n = scanwire.MaxFindings + 1
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"VulnerabilityID":"CVE-%d","PkgName":"p","InstalledVersion":"1","Severity":%q}`, i, sevs[i%len(sevs)])
	}
	b.WriteString(`]}]}`)

	_, err := normalise(t, b.Bytes())
	var tooMany *TooManyFindingsError
	if !errors.As(err, &tooMany) {
		t.Fatalf("err = %v, want *TooManyFindingsError", err)
	}
	c := tooMany.Counts
	if sum := c.Critical + c.High + c.Medium + c.Low + c.Unknown; sum != n {
		t.Errorf("Counts sum = %d, want %d (%+v)", sum, n, c)
	}
	if c.Critical != 10001 || c.Unknown != 10000 {
		t.Errorf("Counts = %+v, want the severities counted after the cap too", c)
	}

	// Exactly the cap is a report.
	b.Reset()
	b.WriteString(`{"Metadata":{"ImageID":"` + scantest.FixtureIdentity() + `"},"Results":[{"Type":"alpine","Vulnerabilities":[`)
	for i := range scanwire.MaxFindings {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"VulnerabilityID":"CVE-%d","PkgName":"p","InstalledVersion":"1","Severity":"LOW"}`, i)
	}
	b.WriteString(`]}]}`)
	rep := mustNormalise(t, b.Bytes())
	if len(rep.Findings) != scanwire.MaxFindings {
		t.Errorf("len(Findings) = %d, want %d", len(rep.Findings), scanwire.MaxFindings)
	}
}

// fill yields n copies of a byte.
type fill struct {
	b byte
	n int64
}

func (f *fill) Read(p []byte) (int, error) {
	if f.n == 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > f.n {
		n = f.n
	}
	p = p[:n]
	if len(p) > 0 {
		p[0] = f.b
		for filled := 1; filled < len(p); filled *= 2 {
			copy(p[filled:], p[:filled])
		}
	}
	f.n -= n
	return int(n), nil
}

func TestRawOverCapIsRefused(t *testing.T) {
	t.Parallel()
	doc := `{"Metadata":{"ImageID":"` + scantest.FixtureIdentity() + `"}}`
	pad := func(total int64) io.Reader {
		return io.MultiReader(strings.NewReader(doc), &fill{b: ' ', n: total - int64(len(doc))})
	}

	_, err := Trivy{}.Normalise(pad(MaxRaw+1), fixtureInput(t))
	if !errors.Is(err, ErrRawTooLarge) {
		t.Errorf("MaxRaw+1 bytes: err = %v, want ErrRawTooLarge", err)
	}
	if _, err := (Trivy{}).Normalise(pad(MaxRaw), fixtureInput(t)); err != nil {
		t.Errorf("MaxRaw bytes: err = %v, want a report", err)
	}

	// A document cut off by the limit is too large, not merely malformed.
	cut := io.MultiReader(strings.NewReader(`{"Metadata":{"ImageID":"x"},"Pad":"`), &fill{b: 'a', n: MaxRaw})
	if _, err := (Trivy{}).Normalise(cut, fixtureInput(t)); !errors.Is(err, ErrRawTooLarge) {
		t.Errorf("cut-off document: err = %v, want ErrRawTooLarge", err)
	}
}

// One value is bounded by MaxValue, not only by the raw cap: a hostile record is
// refused before it is buffered whole, and the refusal is a too-large output
// (AG-10). A large image config made of ordinary values still reads.
func TestOneValueOverMaxValueIsRefused(t *testing.T) {
	t.Parallel()
	head := `{"Metadata":{"ImageID":"` + scantest.FixtureIdentity() + `"},"Results":[{"Type":"alpine","Vulnerabilities":[`
	vuln := func(desc int) string {
		return `{"VulnerabilityID":"CVE-1","PkgName":"p","InstalledVersion":"1","Severity":"LOW","Description":"` +
			strings.Repeat("a", desc) + `"}`
	}

	for name, doc := range map[string]string{
		"a vulnerability":     head + vuln(MaxValue+1) + `]}]}`,
		"a skipped string":    `{"Metadata":{"ImageID":"` + scantest.FixtureIdentity() + `"},"Pad":"` + strings.Repeat("a", MaxValue+1) + `"}`,
		"a string in config":  `{"Metadata":{"ImageID":"x","ImageConfig":{"history":[{"created_by":"` + strings.Repeat("a", MaxValue+1) + `"}]}}}`,
		"a version":           `{"Trivy":{"Version":"` + strings.Repeat("1", MaxValue+1) + `"}}`,
		"an image identifier": `{"Metadata":{"ImageID":"` + strings.Repeat("a", MaxValue+1) + `"}}`,
	} {
		_, err := Trivy{}.Normalise(strings.NewReader(doc), fixtureInput(t))
		if !errors.Is(err, ErrValueTooLarge) || !errors.Is(err, ErrRawTooLarge) {
			t.Errorf("%s over MaxValue: err = %v, want ErrValueTooLarge, which is ErrRawTooLarge", name, err)
		}
	}

	if rep := mustNormalise(t, []byte(head+vuln(MaxValue/2)+`]}]}`)); len(rep.Findings) != 1 {
		t.Errorf("a vulnerability under MaxValue: %d findings, want 1", len(rep.Findings))
	}

	var b strings.Builder
	b.WriteString(`{"Metadata":{"ImageID":"` + scantest.FixtureIdentity() + `","ImageConfig":{"architecture":"amd64","os":"linux","history":[`)
	for i := range 4096 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"created_by":"` + strings.Repeat("r", 1000) + `"}`)
	}
	b.WriteString(`]}},"Results":[]}`)
	rep := mustNormalise(t, []byte(b.String()))
	if rep.Image.Platform != "linux/amd64" {
		t.Errorf("a 4 MiB image config: platform = %q, want linux/amd64", rep.Image.Platform)
	}
}

func TestMalformedOutputIsAnError(t *testing.T) {
	t.Parallel()
	for name, raw := range map[string]string{
		"empty":     ``,
		"not json":  `<html>`,
		"truncated": `{"Metadata":{"ImageID":"` + scantest.FixtureIdentity() + `"},"Results":[{"Type":`,
		"array":     `[]`,
	} {
		if _, err := normalise(t, []byte(raw)); err == nil {
			t.Errorf("%s: err = nil, want an error", name)
		}
	}
}

func TestImageMismatchIsAnError(t *testing.T) {
	t.Parallel()
	other := `{"Metadata":{"ImageID":"sha256:` + strings.Repeat("0", 64) + `"},"Results":[{"Type":"alpine"}]}`
	if _, err := normalise(t, []byte(other)); !errors.Is(err, ErrImageMismatch) {
		t.Errorf("different ImageID: err = %v, want ErrImageMismatch", err)
	}
	if _, err := normalise(t, []byte(`{"Results":[{"Type":"alpine"}]}`)); !errors.Is(err, ErrImageMismatch) {
		t.Errorf("no ImageID: err = %v, want ErrImageMismatch", err)
	}
}

func TestHostileStringsAreCleaned(t *testing.T) {
	t.Parallel()
	hostile := vuln(strings.Repeat("A", 10000), "evil\x1b[31mpkg\x00\n", "1.0\t\r", "2.0\x7f", "HIGH")
	hostile["Status"] = "fix\x07ed"
	hostile["DataSource"] = map[string]any{"ID": "alp\x1bine"}
	multibyte := vuln(strings.Repeat("é", 10000), "multibyte", "1", "", "LOW") // 2 bytes a rune: 128 is a boundary
	odd := vuln("x"+strings.Repeat("é", 10000), "odd", "1", "", "LOW")         // the cap falls inside a rune

	rep := mustNormalise(t, export(t, true, resultOf("al\x1bpine", hostile, multibyte, odd)))
	byPkg := map[string]scanwire.Finding{}
	for _, f := range rep.Findings {
		byPkg[f.Pkg] = f
	}

	f := byPkg["evil[31mpkg"]
	if f.ID != strings.Repeat("A", maxID) {
		t.Errorf("ID length = %d, want %d", len(f.ID), maxID)
	}
	if f.Installed != "1.0" || f.Fixed != "2.0" || f.Status != "fixed" || f.DataSource != "alpine" || f.PkgType != "alpine" {
		t.Errorf("Finding = %+v, want control characters removed", f)
	}
	for _, f := range rep.Findings {
		for _, s := range []string{f.ID, f.Pkg, f.PkgType, f.Installed, f.Fixed, f.Status, f.DataSource} {
			if !utf8.ValidString(s) || len(s) > maxPkg || strings.ContainsFunc(s, unicode.IsControl) {
				t.Errorf("unclean string %q in %+v", s, f)
			}
		}
		if len(f.ID) > maxID {
			t.Errorf("ID is %d bytes", len(f.ID))
		}
	}
	if got := byPkg["multibyte"]; len(got.ID) != maxID {
		t.Errorf("multibyte ID is %d bytes, want %d", len(got.ID), maxID)
	}
	if got := byPkg["odd"]; len(got.ID) != maxID-1 {
		t.Errorf("ID cut inside a rune is %d bytes, want %d", len(got.ID), maxID-1)
	}
}

func TestCleanCuts(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"":          "",
		"abc":       "abc",
		"a\x1b[0mb": "a[0mb",
		"a\xffb":    "ab",
		"ééé":       "éé", // 4 of 6 bytes is a boundary; max below is 5
		"\u0085 x":  " x",
	} {
		if got := clean(in, 5); got != want {
			t.Errorf("clean(%q, 5) = %q, want %q", in, got, want)
		}
	}
	if got := clean("éé", 3); got != "é" {
		t.Errorf("clean(%q, 3) = %q, want a cut on the rune boundary", "éé", got)
	}
}

func TestUnknownSeverityIsUnknown(t *testing.T) {
	t.Parallel()
	rep := mustNormalise(t, export(t, true, resultOf("alpine",
		vuln("CVE-1", "a", "1", "", "SEVERE"),
		vuln("CVE-2", "a", "1", "", ""),
		vuln("CVE-3", "a", "1", "", "critical"),
		vuln("CVE-4", "a", "1", "", "CRITICAL"),
	)))
	got := map[string]string{}
	for _, f := range rep.Findings {
		got[f.ID] = f.Severity
	}
	want := map[string]string{"CVE-1": "UNKNOWN", "CVE-2": "UNKNOWN", "CVE-3": "UNKNOWN", "CVE-4": "CRITICAL"}
	if !maps.Equal(got, want) {
		t.Errorf("severities = %v, want %v", got, want)
	}
	if rep.Counts != (scanwire.Counts{Critical: 1, Unknown: 3}) {
		t.Errorf("Counts = %+v", rep.Counts)
	}
}

func TestCVSSBySourceIsKept(t *testing.T) {
	t.Parallel()
	v := vuln("CVE-1", "a", "1", "2", "HIGH")
	v["CVSS"] = map[string]any{
		"nvd":    map[string]any{"V2Score": 7.5, "V2Vector": "AV:N/AC:L/Au:N/C:P/I:P/A:P", "V3Score": 9.8, "V3Vector": "CVSS:3.1/AV:N"},
		"redhat": map[string]any{"V3Score": 7.0, "V3Vector": "CVSS:3.1/AV:L"},
		"ghsa":   map[string]any{"V40Score": 8.7, "V40Vector": "CVSS:4.0/AV:N", "V3Score": 8.1},
		"empty":  map[string]any{},
	}
	f := mustNormalise(t, export(t, true, resultOf("alpine", v))).Findings[0]

	want := map[string]scanwire.CVSS{
		"nvd":    {V2Score: 7.5, V2Vector: "AV:N/AC:L/Au:N/C:P/I:P/A:P", V3Score: 9.8, V3Vector: "CVSS:3.1/AV:N"},
		"redhat": {V3Score: 7, V3Vector: "CVSS:3.1/AV:L"},
		"ghsa":   {V40Score: 8.7, V40Vector: "CVSS:4.0/AV:N", V3Score: 8.1},
	}
	if !maps.Equal(f.CVSS, want) {
		t.Errorf("CVSS = %+v, want %+v", f.CVSS, want)
	}
}

func TestMissingFixedAndCVSSStayEmpty(t *testing.T) {
	t.Parallel()
	f := mustNormalise(t, export(t, true, resultOf("alpine", vuln("CVE-1", "a", "1", "", "LOW")))).Findings[0]

	if f.Fixed != "" || f.CVSS != nil {
		t.Errorf("Fixed = %q, CVSS = %#v, want both empty", f.Fixed, f.CVSS)
	}
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte(`"fixed"`)) || bytes.Contains(b, []byte(`"cvss"`)) {
		t.Errorf("finding JSON = %s, want no fixed and no cvss", b)
	}
}

// A `trivy sbom` report names no image and no platform: with FromSBOM the key is
// the agent's own, and nothing in the output is compared with it (D-09a).
func TestFromSBOMTakesTheKeyFromTheInput(t *testing.T) {
	const platform = "linux/arm64/v8"
	cases := map[string]string{
		"no image ID":      `{"Metadata":{"OS":{"Family":"alpine","Name":"3.20"}},"Results":[]}`,
		"no Metadata":      `{"Results":[]}`,
		"another image ID": `{"Metadata":{"ImageID":"sha256:` + strings.Repeat("0", 64) + `","ImageConfig":{"os":"linux","architecture":"s390x"}},"Results":[]}`,
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			rep, err := Trivy{}.Normalise(strings.NewReader(doc), Input{
				ConfigDigest: scantest.FixtureIdentity(),
				Platform:     platform,
				FromSBOM:     true,
			})
			if err != nil {
				t.Fatalf("Normalise: %v", err)
			}
			if rep.Image.ConfigDigest != scantest.FixtureIdentity() || rep.Image.Platform != platform {
				t.Errorf("Image = %+v, want the input's digest and platform, nothing from the output", rep.Image)
			}
		})
	}
	// Without FromSBOM the output must still name the image.
	_, err := Trivy{}.Normalise(strings.NewReader(`{"Results":[]}`), Input{ConfigDigest: scantest.FixtureIdentity()})
	if !errors.Is(err, ErrImageMismatch) {
		t.Errorf("no FromSBOM and no image ID: err = %v, want ErrImageMismatch", err)
	}
}
