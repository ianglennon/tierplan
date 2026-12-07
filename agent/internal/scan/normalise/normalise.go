// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package normalise turns a scanner's own output into the scanwire.Report the
// server stores. The scanner image stays dumb: what a report says, and what
// "analysable" means, is decided here, in one tested place, behind an interface
// so that another scanner can be swapped in.
//
// The scanner's output is derived from hostile image content (package names,
// versions, IDs), so every string taken from it is cleaned and capped, and the
// output is read through a size limit.
package normalise

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

// MaxRaw is the most raw scanner output the normaliser reads.
const MaxRaw = 256 << 20

// MaxValue is the most raw output one JSON token, or one value decoded whole (a
// vulnerability, a version), may take. A real vulnerability is a few KiB; the
// image's config and history in Metadata are read token by token and skipped.
const MaxValue = 1 << 20

// Caps on strings taken from the scanner's output, in bytes.
const (
	maxID         = 128
	maxPkg        = 256
	maxVersion    = 128
	maxStatus     = 32
	maxPkgType    = 32
	maxDataSource = 64
	maxCVSSSource = 32
	maxVector     = 128
	maxOSFamily   = 64
	maxOSName     = 128
	maxPlatform   = 32
	maxScannerVer = 64

	// maxCVSSSources bounds the sources kept for one finding; those kept are
	// the first by name, so the choice is deterministic.
	maxCVSSSources = 16
)

// scannerName is the name reported for Trivy output.
const scannerName = "trivy"

var (
	// ErrRawTooLarge means the scanner's output is over MaxRaw.
	ErrRawTooLarge = errors.New("normalise: scanner output is larger than the limit")
	// ErrImageMismatch means the report is about a different image than the one
	// that was exported for the scan.
	ErrImageMismatch = errors.New("normalise: the report names a different image than the one scanned")
	// ErrValueTooLarge means one token or value of the output is over MaxValue. It
	// wraps ErrRawTooLarge: the output is refused as too large either way.
	ErrValueTooLarge = fmt.Errorf("%w: one value in it is larger than %d bytes", ErrRawTooLarge, MaxValue)
)

// TooManyFindingsError means the image has more findings than a report carries
// (scanwire.MaxFindings). Counts says how many there were by severity.
type TooManyFindingsError struct {
	Counts scanwire.Counts
}

func (e *TooManyFindingsError) Error() string {
	c := e.Counts
	return fmt.Sprintf("normalise: %d findings is more than a report carries (%d)",
		c.Critical+c.High+c.Medium+c.Low+c.Unknown, scanwire.MaxFindings)
}

// Input is what the agent knows about a scan that the scanner's output does
// not say.
type Input struct {
	Ref            string
	ConfigDigest   string
	ManifestDigest string
	DB             scanwire.DBInfo
	Duration       time.Duration
	Stats          scanwire.Stats
	// Platform is the platform of the exported image or of the inventory's image,
	// read by the agent from the export or taken from the rematch request. It is
	// used, in place of the scanner's own, when FromSBOM is set.
	Platform string
	// FromSBOM says the output is that of `trivy sbom` over an inventory (D-09a): it
	// carries no image ID, config or platform, so the key is ConfigDigest and
	// Platform as the agent knows them and the output's Metadata.ImageID is not
	// compared. Without it the output is `trivy image`'s and must name ConfigDigest.
	FromSBOM bool
}

// Normaliser builds a Report from a scanner's output.
type Normaliser interface {
	Normalise(r io.Reader, in Input) (scanwire.Report, error)
}

// Trivy normalises Trivy's JSON output (schema version 2).
type Trivy struct{}

var _ Normaliser = Trivy{}

// The minimal shape of Trivy's output: only what a Report needs.
type trivyMetadata struct {
	ImageID string
	OS      *struct {
		Family, Name string
		EOSL         bool
	}
	ImageConfig struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
		Variant      string `json:"variant"`
	}
}

type trivyVuln struct {
	VulnerabilityID  string
	PkgName          string
	InstalledVersion string
	FixedVersion     string
	Status           string
	Severity         string
	CVSS             map[string]struct {
		V2Score   float64
		V2Vector  string
		V3Score   float64
		V3Vector  string
		V40Score  float64
		V40Vector string
	}
	DataSource struct{ ID string }
}

// collector accumulates findings while the output is decoded, so a count is
// complete even when the findings themselves are not kept.
type collector struct {
	findings []scanwire.Finding
	total    int
	counts   scanwire.Counts
	over     bool
}

func (c *collector) add(v *trivyVuln, pkgType string) {
	f := finding(v, pkgType)
	c.total++
	switch f.Severity {
	case "CRITICAL":
		c.counts.Critical++
	case "HIGH":
		c.counts.High++
	case "MEDIUM":
		c.counts.Medium++
	case "LOW":
		c.counts.Low++
	default:
		c.counts.Unknown++
	}
	if c.over {
		return
	}
	if c.total > scanwire.MaxFindings {
		c.over = true
		c.findings = nil
		return
	}
	c.findings = append(c.findings, f)
}

// limited reads from r and notes whether it was cut off at the limit.
type limited struct {
	r io.Reader
	n int64
}

func (l *limited) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	l.n += int64(n)
	return n, err
}

// valueLimit bounds what the decoder reads for one step (stream): the step fails
// with ErrValueTooLarge once it has read MaxValue bytes.
type valueLimit struct {
	r    io.Reader
	left int64
}

func (v *valueLimit) Read(p []byte) (int, error) {
	if v.left <= 0 {
		return 0, ErrValueTooLarge
	}
	if int64(len(p)) > v.left {
		p = p[:v.left]
	}
	n, err := v.r.Read(p)
	v.left -= int64(n)
	return n, err
}

// stream is the decoder with a fresh budget for each token or value it reads: what
// the decoder already holds plus what it may read for the step is MaxValue, so no
// single value of the scanner's output is buffered beyond that, whatever the raw
// cap allows (AG-10).
type stream struct {
	dec *json.Decoder
	lim *valueLimit
}

func (s *stream) budget() {
	left := int64(MaxValue)
	if b, ok := s.dec.Buffered().(interface{ Len() int }); ok {
		left -= int64(b.Len())
	}
	s.lim.left = left
}

func (s *stream) Token() (json.Token, error) { s.budget(); return s.dec.Token() }
func (s *stream) More() bool                 { s.budget(); return s.dec.More() }
func (s *stream) Decode(v any) error         { s.budget(); return s.dec.Decode(v) }

// Normalise reads Trivy's JSON from r. The raw output is limited to MaxRaw and
// decoded as a stream, one token or small value at a time, each limited to
// MaxValue.
func (Trivy) Normalise(r io.Reader, in Input) (scanwire.Report, error) {
	lr := &limited{r: io.LimitReader(r, MaxRaw+1)}
	lim := &valueLimit{r: lr}
	rep, err := decode(&stream{dec: json.NewDecoder(lim), lim: lim}, in)
	if err == nil {
		// Whatever follows the document still counts against the limit.
		_, err = io.Copy(io.Discard, lr)
	}
	if lr.n > MaxRaw {
		return scanwire.Report{}, ErrRawTooLarge
	}
	if err != nil {
		return scanwire.Report{}, err
	}
	return rep, nil
}

func decode(dec *stream, in Input) (scanwire.Report, error) {
	var (
		version  string
		meta     trivyMetadata
		haveMeta bool
		results  int
		col      collector
	)
	err := object(dec, func(key string) error {
		switch key {
		case "Trivy":
			var t struct{ Version string }
			if err := dec.Decode(&t); err != nil {
				return err
			}
			version = t.Version
		case "Metadata":
			haveMeta = true
			return metadata(dec, &meta)
		case "Results":
			return array(dec, func() error {
				results++
				return result(dec, &col)
			})
		default:
			return skip(dec)
		}
		return nil
	})
	if err != nil {
		return scanwire.Report{}, fmt.Errorf("normalise: read the scanner output: %w", err)
	}
	// A `trivy sbom` report may have no Metadata at all (an image with no OS), and
	// its identity is never read from the output (D-09a).
	if !in.FromSBOM && (!haveMeta || meta.ImageID != in.ConfigDigest) {
		return scanwire.Report{}, ErrImageMismatch
	}
	if col.over {
		return scanwire.Report{}, &TooManyFindingsError{Counts: col.counts}
	}

	findings := sortAndDedupe(col.findings)
	imagePlatform := platform(meta)
	if in.FromSBOM {
		imagePlatform = in.Platform
	}
	rep := scanwire.Report{
		V: scanwire.ReportVersion,
		Image: scanwire.ImageInfo{
			Ref:            in.Ref,
			ConfigDigest:   in.ConfigDigest,
			ManifestDigest: in.ManifestDigest,
			Platform:       imagePlatform,
		},
		Scanner:    scanwire.ScannerInfo{Name: scannerName, Version: clean(version, maxScannerVer)},
		DB:         in.DB,
		Analysable: meta.OS != nil || results > 0,
		Findings:   findings,
		Counts:     count(findings),
		DurationMs: in.Duration.Milliseconds(),
		Stats:      in.Stats,
	}
	if meta.OS != nil {
		rep.OS = &scanwire.OSInfo{
			Family: clean(meta.OS.Family, maxOSFamily),
			Name:   clean(meta.OS.Name, maxOSName),
			EOSL:   meta.OS.EOSL,
		}
	}
	return rep, nil
}

// metadata reads Trivy's Metadata key by key, keeping only what a Report needs.
// The rest (the image config's history and environment, the layers, the repo
// tags) is skipped token by token, so a large config is never buffered whole.
// Keys match case-insensitively, as encoding/json matches struct fields.
func metadata(dec *stream, meta *trivyMetadata) error {
	return object(dec, func(key string) error {
		switch {
		case strings.EqualFold(key, "ImageID"):
			return dec.Decode(&meta.ImageID)
		case strings.EqualFold(key, "OS"):
			return dec.Decode(&meta.OS)
		case strings.EqualFold(key, "ImageConfig"):
			return object(dec, func(key string) error {
				switch {
				case strings.EqualFold(key, "architecture"):
					return dec.Decode(&meta.ImageConfig.Architecture)
				case strings.EqualFold(key, "os"):
					return dec.Decode(&meta.ImageConfig.OS)
				case strings.EqualFold(key, "variant"):
					return dec.Decode(&meta.ImageConfig.Variant)
				}
				return skip(dec)
			})
		}
		return skip(dec)
	})
}

// result reads one element of Results. The findings are counted as they are
// read; they are held back only when the Type comes after them.
func result(dec *stream, col *collector) error {
	var (
		pkgType string
		haveTyp bool
		pending []trivyVuln
	)
	err := object(dec, func(key string) error {
		switch key {
		case "Type":
			if err := dec.Decode(&pkgType); err != nil {
				return err
			}
			haveTyp = true
			for i := range pending {
				col.add(&pending[i], pkgType)
			}
			pending = nil
		case "Vulnerabilities":
			return array(dec, func() error {
				var v trivyVuln
				if err := dec.Decode(&v); err != nil {
					return err
				}
				if haveTyp {
					col.add(&v, pkgType)
				} else {
					pending = append(pending, v)
				}
				return nil
			})
		default:
			return skip(dec)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := range pending {
		col.add(&pending[i], "")
	}
	return nil
}

func finding(v *trivyVuln, pkgType string) scanwire.Finding {
	f := scanwire.Finding{
		ID:         clean(v.VulnerabilityID, maxID),
		Pkg:        clean(v.PkgName, maxPkg),
		PkgType:    clean(pkgType, maxPkgType),
		Installed:  clean(v.InstalledVersion, maxVersion),
		Fixed:      clean(v.FixedVersion, maxVersion),
		Status:     clean(v.Status, maxStatus),
		Severity:   severity(v.Severity),
		DataSource: clean(v.DataSource.ID, maxDataSource),
	}
	if len(v.CVSS) == 0 {
		return f
	}
	keys := make([]string, 0, len(v.CVSS))
	for k := range v.CVSS {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		s := v.CVSS[k]
		c := scanwire.CVSS{
			V2Score:   s.V2Score,
			V3Score:   s.V3Score,
			V40Score:  s.V40Score,
			V2Vector:  clean(s.V2Vector, maxVector),
			V3Vector:  clean(s.V3Vector, maxVector),
			V40Vector: clean(s.V40Vector, maxVector),
		}
		if c == (scanwire.CVSS{}) {
			continue
		}
		if f.CVSS == nil {
			f.CVSS = make(map[string]scanwire.CVSS)
		}
		if len(f.CVSS) == maxCVSSSources {
			break
		}
		f.CVSS[clean(k, maxCVSSSource)] = c
	}
	return f
}

func severity(s string) string {
	switch s {
	case "UNKNOWN", "LOW", "MEDIUM", "HIGH", "CRITICAL":
		return s
	}
	return "UNKNOWN"
}

func platform(m trivyMetadata) string {
	var parts []string
	for _, p := range []string{m.ImageConfig.OS, m.ImageConfig.Architecture, m.ImageConfig.Variant} {
		if p = clean(p, maxPlatform); p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "/")
}

func count(findings []scanwire.Finding) scanwire.Counts {
	var c scanwire.Counts
	for i := range findings {
		switch findings[i].Severity {
		case "CRITICAL":
			c.Critical++
		case "HIGH":
			c.High++
		case "MEDIUM":
			c.Medium++
		case "LOW":
			c.Low++
		default:
			c.Unknown++
		}
	}
	return c
}

// sortAndDedupe orders findings by (ID, package, installed version, package
// type, fixed version), then by the remaining fields so that the order never
// depends on the input order, and drops exact duplicates. It returns a non-nil
// slice so an empty report says "findings":[].
func sortAndDedupe(in []scanwire.Finding) []scanwire.Finding {
	keys := make([]string, len(in))
	for i := range in {
		keys[i] = cvssKey(in[i].CVSS)
	}
	idx := make([]int, len(in))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		x, y := &in[idx[a]], &in[idx[b]]
		return compare(x, keys[idx[a]], y, keys[idx[b]]) < 0
	})
	out := make([]scanwire.Finding, 0, len(in))
	prev := -1
	for _, i := range idx {
		if prev >= 0 && compare(&in[prev], keys[prev], &in[i], keys[i]) == 0 {
			continue
		}
		out = append(out, in[i])
		prev = i
	}
	return out
}

func compare(x *scanwire.Finding, xc string, y *scanwire.Finding, yc string) int {
	for _, p := range [][2]string{
		{x.ID, y.ID}, {x.Pkg, y.Pkg}, {x.Installed, y.Installed}, {x.PkgType, y.PkgType}, {x.Fixed, y.Fixed},
		{x.Status, y.Status}, {x.Severity, y.Severity}, {x.DataSource, y.DataSource}, {xc, yc},
	} {
		if c := strings.Compare(p[0], p[1]); c != 0 {
			return c
		}
	}
	return 0
}

// cvssKey is a canonical string for a finding's scores; encoding/json writes
// map keys in sorted order.
func cvssKey(m map[string]scanwire.CVSS) string {
	if len(m) == 0 {
		return ""
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "" // unreachable: the values are strings and finite-or-zero numbers
	}
	return string(b)
}

// clean makes scanner-supplied text safe to store and show: valid UTF-8, no
// control characters, at most max bytes, cut on a rune boundary.
func clean(s string, max int) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	if len(s) > max {
		s = s[:max]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}

var errNotJSONContainer = errors.New("not the JSON value expected")

// object reads a JSON object (or null), calling f for each key; f must consume
// the key's value.
func object(dec *stream, f func(key string) error) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok == nil {
		return nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return errNotJSONContainer
	}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := kt.(string)
		if !ok {
			return errNotJSONContainer
		}
		if err := f(key); err != nil {
			return err
		}
	}
	_, err = dec.Token() // the closing brace
	return err
}

// array reads a JSON array (or null), calling f for each element; f must
// consume the element.
func array(dec *stream, f func() error) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok == nil {
		return nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return errNotJSONContainer
	}
	for dec.More() {
		if err := f(); err != nil {
			return err
		}
	}
	_, err = dec.Token() // the closing bracket
	return err
}

// skip consumes one JSON value without keeping it.
func skip(dec *stream) error {
	depth := 0
	for {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{', '[':
				depth++
			default:
				depth--
			}
		}
		if depth == 0 {
			return nil
		}
	}
}
