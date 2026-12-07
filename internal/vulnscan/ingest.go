// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// CodeStaleDB is the item code of a re-match that was not saved because the DB it ran against is older than the
// one the stored result was matched against (D-10a). It is not a refusal: the report was well-formed.
const CodeStaleDB = "stale_db"

// CodeSourceRevoked is the item code of a re-match that was not saved because the stored result's source was revoked:
// its inventory is distrusted, so only a full scan replaces it (D-03, D-11.3). It is not a refusal of the report.
const CodeSourceRevoked = "source_revoked"

// ErrAudit is wrapped by the error Ingest returns when a refusal could not be written to the audit log. The
// refusal itself still stands: the Ingested that comes with the error has Code CodeBadReport and nothing was
// stored.
var ErrAudit = errors.New("vulnscan: the refusal could not be audited")

// platformSaveMinAPI is the first engine API on which the platform of a save is exactly the one asked for (D-05). On an
// older engine the agent saves the image by ID and the platform is whatever the engine holds.
const platformSaveMinAPI = "1.48"

// dbBuildSkew is how far past the server's clock a DB build time may be when the mirror holds no DB of the schema to
// compare it with.
const dbBuildSkew = time.Hour

// AuditSink is where a refusal is recorded; *audit.Writer is one.
type AuditSink interface {
	Record(ctx context.Context, e audit.Entry) error
}

var _ AuditSink = (*audit.Writer)(nil)

// Job is what the service asked one agent for. Ingest checks the answer against it (D-02).
type Job struct {
	EnvID   string
	AgentID string
	NodeID  string
	// Scope is where the result is stored: ScopeShared, or the environment when it does not share its results (D-03).
	Scope Scope
	// Mode is ModeScan, or ModeRematch for a re-evaluation of the stored inventory. "" reads as ModeScan.
	Mode Mode
	// Expected is the key the report must name: an alias or a classic inspect ID gave it, or it is the key being
	// re-matched. A job with no expected key asked for content whose key is not known yet, and is recognised by
	// Expected being nil.
	Expected *Key
	// RequestPlatform is the platform the request carried, for a job with no expected key.
	RequestPlatform string
	// EngineAPI is the API version of the engine that held the image, such as "1.47".
	EngineAPI string
	// Holder is the one holder that exported the image. Its inspect ID is the only one an alias is learned for.
	Holder Holder
	// ScannerDigest is the scanner image pin the agent reported in its facts.
	ScannerDigest string
	// Limits is the environment's limits string the job ran under, for the backoff (D-15).
	Limits string
}

// Ingested is what Ingest made of one outcome.
type Ingested struct {
	// Key is the key the report named, when it named a valid one.
	Key Key
	// ResultID is the stored header's ID when Stored.
	ResultID int64
	Via      Via
	// Stored is true when the result was saved.
	Stored bool
	// Code is empty for a stored result, CodeBadReport for a refused report, and CodeStaleDB or CodeSourceRevoked
	// for a re-match that was not saved.
	Code string
	// Detail says why a result was not stored.
	Detail string
}

// Ingester turns a scan outcome into a stored result or a refusal. It is the trust boundary of SCAN-04: only what
// the server asked for is stored. It must not be copied after first use.
type Ingester struct {
	Store *Store
	// Audit receives the refusals. Nil records none.
	Audit AuditSink
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Mirror returns the build time of the DB of a schema that the server's mirror holds. When set, a report whose
	// DB build is later than the mirror's for its schema (or, when the mirror holds none, later than now plus
	// dbBuildSkew) is refused: an agent only ever receives a DB from the mirror, so a later build is a lie that would
	// make the result look newer than any DB. Nil checks nothing.
	Mirror func(schema int) (time.Time, bool)
	Log    *slog.Logger

	// mu serialises ingests (D-16): one 50,000-finding write at a time, so a burst cannot starve other writers.
	mu sync.Mutex
}

func (i *Ingester) now() time.Time {
	if i.Now != nil {
		return i.Now()
	}
	return time.Now()
}

func (i *Ingester) log() *slog.Logger {
	if i.Log != nil {
		return i.Log
	}
	return slog.Default()
}

// Ingest checks the outcome of job and stores it, or refuses it. A refused report stores nothing, keeps the
// previous result and writes one audit row; the Ingested then has Code CodeBadReport and the error is nil (or
// wraps ErrAudit when the row could not be written). A re-match that ran against an older DB than the stored
// result's is not saved either, and has Code CodeStaleDB. An error that is not ErrAudit means nothing was
// decided: the store failed.
func (i *Ingester) Ingest(ctx context.Context, job Job, out tunnel.ScanOutcome) (Ingested, error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	rep := out.Result.Report
	if rep == nil {
		return i.refuse(ctx, job, nil, "the result has no report")
	}
	reported, err := NewKey(rep.Image.ConfigDigest, rep.Image.Platform)
	if err != nil {
		return i.refuse(ctx, job, rep, "the report names no valid content: "+err.Error())
	}
	if reason := badReportBody(rep); reason != "" {
		return i.refuse(ctx, job, rep, reason)
	}
	if out.InventoryErr != nil {
		return i.refuse(ctx, job, rep, "the inventory that came with the report is not valid")
	}
	if reason := i.futureDB(rep); reason != "" {
		return i.refuse(ctx, job, rep, reason)
	}
	if reason := mismatch(job, reported); reason != "" {
		i.forgetContradictedAlias(ctx, job)
		return i.refuse(ctx, job, rep, reason)
	}

	rematch := job.Mode == ModeRematch
	manifest := rep.Image.ManifestDigest
	if rematch {
		prev, ok, err := i.Store.ResultFor(ctx, reported, job.Scope)
		if err != nil {
			return Ingested{}, err
		}
		if ok {
			if prev.SourceRevoked {
				// The inventory the result keeps came from a revoked agent: a re-match would re-attribute it to a
				// trusted one. Only a full scan replaces it (D-03, D-11.3).
				return Ingested{Key: reported, Via: ViaRematch, Code: CodeSourceRevoked, Detail: "the stored result's source was revoked"}, nil
			}
			if prev.Status == StatusScanned && BuildTime(rep.DB.UpdatedAt).Before(BuildTime(prev.DBBuiltAt)) {
				// A re-match never moves a result back to an older DB (D-10a).
				return Ingested{Key: reported, Via: ViaRematch, Code: CodeStaleDB, Detail: "the re-match ran against an older DB than the stored result"}, nil
			}
			if manifest == "" {
				manifest = prev.ManifestDigest
			}
		}
	}

	in := SaveInput{
		Key:            reported,
		Scope:          job.Scope,
		ManifestDigest: manifest,
		Via:            ViaScan,
		Source: Source{
			EnvID: job.EnvID, AgentID: job.AgentID, NodeID: job.NodeID,
			ScannerName: rep.Scanner.Name, ScannerVersion: rep.Scanner.Version, ScannerDigest: job.ScannerDigest,
		},
		DBSchema:  rep.DB.Schema,
		DBBuiltAt: BuildTime(rep.DB.UpdatedAt),
		ScannedAt: i.now(),
		Report:    rep,
	}
	if rematch {
		// A re-match keeps the inventory it was given and learns no alias (D-09, D-04a).
		in.Via, in.KeepInventory = ViaRematch, true
	} else {
		// An inventory over the cap is dropped and the result kept, so the next DB re-scans in full (D-07, D-11). The
		// tunnel and the agent already refuse or drop one that big, so the bound is defence in depth: Save would
		// reject the whole result for it.
		if n := len(out.Inventory); n > 0 && n <= scanwire.MaxInventoryBytes {
			in.Inventory, in.InventorySHA = out.Inventory, out.InventorySHA256
		}
		if job.Holder.InspectID != "" {
			in.Aliases = []Alias{{Scope: job.Scope, InspectID: job.Holder.InspectID, Platform: reported.Platform, StoreKind: storeKindOf(job.Holder.StoreKind)}}
		}
		in.ClearFailures = clearedFailures(job, reported)
	}
	if err := i.Store.Save(ctx, in); err != nil {
		return Ingested{}, fmt.Errorf("vulnscan: ingest: %w", err)
	}
	res, _, err := i.Store.ResultFor(ctx, reported, job.Scope)
	if err != nil {
		return Ingested{}, err
	}
	return Ingested{Key: reported, ResultID: res.ID, Via: in.Via, Stored: true}, nil
}

// forgetContradictedAlias deletes the alias a refused full-scan job was keyed through. The key came from the alias
// (or from a classic inspect ID, which has none), and the holder's own export contradicted it, so the alias is
// wrong: left in place it would send the same holder to the same refusal at every pass, and every environment would
// keep reading the wrong key. With it gone the holder is planned from its hint and learns the right one. A failure
// to delete is logged: the refusal stands either way.
func (i *Ingester) forgetContradictedAlias(ctx context.Context, job Job) {
	if job.Mode == ModeRematch || job.Expected == nil || job.Holder.InspectID == "" || job.Holder.Platform == "" {
		return
	}
	if err := i.Store.ForgetAlias(ctx, job.EnvID, job.Holder.InspectID, job.Holder.Platform, job.Expected.Digest); err != nil {
		i.log().Warn("could not forget an alias a report contradicted", "env", job.EnvID, "agent", job.AgentID, "err", err)
	}
}

// futureDB returns the reason a report's DB build time is not believed, or "" when it is: no agent holds a DB the
// server's mirror has not built, so a later time would freeze the result (nothing is newer to re-match it against, and
// an honest re-match then reads as stale) until a forced full scan.
func (i *Ingester) futureDB(rep *scanwire.Report) string {
	if i.Mirror == nil {
		return ""
	}
	built, ok := i.Mirror(rep.DB.Schema)
	if !ok {
		built = i.now().Add(dbBuildSkew)
	}
	if BuildTime(rep.DB.UpdatedAt).After(BuildTime(built)) {
		return "the report's DB was built after the newest DB the server holds"
	}
	return ""
}

// storeKindOf is the informational store kind of an alias: "classic" or "containerd", and "" for anything else,
// which includes an unknown store.
func storeKindOf(kind string) string {
	switch kind {
	case "classic", "containerd":
		return kind
	}
	return ""
}

// clearedFailures names the not-yet-keyed backoff rows the report ends: the exporting holder's, under the
// platform it listed and under the one the report named.
func clearedFailures(job Job, reported Key) []FailureRef {
	if job.Holder.InspectID == "" {
		return nil
	}
	var refs []FailureRef
	for _, p := range []string{job.Holder.Platform, reported.Platform} {
		if p == "" || len(refs) > 0 && refs[0].Platform == p {
			continue
		}
		refs = append(refs, FailureRef{Scope: job.Scope, InspectID: job.Holder.InspectID, Platform: p})
	}
	return refs
}

// badReportBody checks what the tunnel's own cleaning leaves open: a count below zero, a severity outside the
// known set, a finding that names no advisory, or more findings than a report may carry. It returns the reason, or
// "" for a body that is fine.
func badReportBody(r *scanwire.Report) string {
	c := r.Counts
	if c.Critical < 0 || c.High < 0 || c.Medium < 0 || c.Low < 0 || c.Unknown < 0 {
		return "a count is negative"
	}
	if len(r.Findings) > scanwire.MaxFindings {
		return "the report has more findings than the server keeps"
	}
	for n := range r.Findings {
		f := &r.Findings[n]
		switch f.Severity {
		case "CRITICAL", "HIGH", "MEDIUM", "LOW", "UNKNOWN":
		default:
			return "a finding has a severity outside the known set"
		}
		if f.ID == "" {
			return "a finding names no advisory"
		}
	}
	return ""
}

// mismatch is the D-02 match: the report must be for what the job asked. It returns the reason, or "" when it is.
func mismatch(job Job, reported Key) string {
	if job.Mode == ModeRematch && job.Expected == nil {
		return "a re-match has no expected content"
	}
	if job.Expected != nil {
		switch {
		case job.Expected.Digest != reported.Digest:
			return "the report is for another config digest than the job's"
		case job.Expected.Platform != reported.Platform:
			return "the report is for another platform than the job's"
		}
		return ""
	}
	// Content whose key was not known: the digest is learned from the report. The platform is held to the one
	// requested only where the engine honours a platform on save (D-05).
	if job.RequestPlatform != "" && apiAtLeast(job.EngineAPI, platformSaveMinAPI) && reported.Platform != job.RequestPlatform {
		return "the report is for another platform than the one requested"
	}
	return ""
}

// apiAtLeast reports whether the engine API version v ("1.47") is at least floor. An unparseable v is never at
// least anything, so an engine of unknown version is treated as an old one.
func apiAtLeast(v, floor string) bool {
	vMaj, vMin, ok := parseAPI(v)
	if !ok {
		return false
	}
	fMaj, fMin, ok := parseAPI(floor)
	if !ok {
		return false
	}
	return vMaj > fMaj || vMaj == fMaj && vMin >= fMin
}

func parseAPI(v string) (major, minor int, ok bool) {
	maj, mnr, found := strings.Cut(v, ".")
	if !found {
		return 0, 0, false
	}
	var err error
	if major, err = strconv.Atoi(maj); err != nil || major < 0 {
		return 0, 0, false
	}
	if minor, err = strconv.Atoi(mnr); err != nil || minor < 0 {
		return 0, 0, false
	}
	return major, minor, true
}

// refuse records the refusal and returns the Ingested for it. Nothing was stored, so the previous result stays.
func (i *Ingester) refuse(ctx context.Context, job Job, rep *scanwire.Report, reason string) (Ingested, error) {
	var reportedDigest, reportedPlatform string
	var key Key
	if rep != nil {
		reportedDigest, reportedPlatform = rep.Image.ConfigDigest, rep.Image.Platform
		if k, err := NewKey(reportedDigest, reportedPlatform); err == nil {
			key = k
		}
	}
	var expectedDigest, expectedPlatform string
	if job.Expected != nil {
		expectedDigest, expectedPlatform = job.Expected.Digest, job.Expected.Platform
	} else {
		expectedPlatform = job.RequestPlatform
	}
	i.log().Warn("scan report refused", "env", job.EnvID, "agent", job.AgentID, "node", job.NodeID, "reason", reason)
	res := Ingested{Key: key, Via: ViaScan, Code: CodeBadReport, Detail: reason}
	if job.Mode == ModeRematch {
		res.Via = ViaRematch
	}
	if i.Audit == nil {
		return res, nil
	}
	err := i.Audit.Record(ctx, audit.Entry{
		Actor:      audit.SystemVulnScan,
		Action:     audit.ActionVulnReportRefused,
		TargetType: "agent",
		TargetID:   job.AgentID,
		EnvID:      job.EnvID,
		Result:     audit.ResultDenied,
		Reason:     reason,
		Details: map[string]string{
			audit.DetailTag:     audit.TagSecurity,
			"agent":             job.AgentID,
			"node":              job.NodeID,
			"expected_digest":   expectedDigest,
			"reported_digest":   reportedDigest,
			"expected_platform": expectedPlatform,
			"reported_platform": reportedPlatform,
			"reason":            reason,
		},
	})
	if err != nil {
		i.log().Error("the refusal of a scan report could not be audited", "env", job.EnvID, "agent", job.AgentID, "err", err)
		return res, fmt.Errorf("%w: %w", ErrAudit, err)
	}
	return res, nil
}
