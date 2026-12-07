// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// CodeStaleDB is the item code of a re-match that was not saved because the DB it ran against is older than the
// one the stored result was matched against (D-10a). It is not a refusal: the report was well-formed.
const CodeStaleDB = "stale_db"

// ErrAudit is wrapped by the error Ingest returns when a refusal could not be written to the audit log. The
// refusal itself still stands: the Ingested that comes with the error has Code CodeBadReport and nothing was
// stored.
var ErrAudit = errors.New("vulnscan: the refusal could not be audited")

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
	// Code is empty for a stored result, CodeBadReport for a refused report and CodeStaleDB for a re-match that
	// was not saved.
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
	Log *slog.Logger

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

// ErrNoReport is returned by Ingest for a result that carries no report. The refusals of D-02 and D-16 and
// their audit row follow in a later step.
var ErrNoReport = errors.New("vulnscan: the result has no report")

// Ingest stores the outcome of job as the result of the key its report names, in the job's scope, with its
// source and inventory, and one alias for the inspect ID of the holder that exported the image (D-01, D-04,
// D-04a, D-07). It holds the ingester's lock for its whole run.
func (i *Ingester) Ingest(ctx context.Context, job Job, out tunnel.ScanOutcome) (Ingested, error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	rep := out.Result.Report
	if rep == nil {
		return Ingested{}, ErrNoReport
	}
	reported, err := NewKey(rep.Image.ConfigDigest, rep.Image.Platform)
	if err != nil {
		return Ingested{}, err
	}
	in := SaveInput{
		Key:            reported,
		Scope:          job.Scope,
		ManifestDigest: rep.Image.ManifestDigest,
		Via:            ViaScan,
		Source: Source{
			EnvID: job.EnvID, AgentID: job.AgentID, NodeID: job.NodeID,
			ScannerName: rep.Scanner.Name, ScannerVersion: rep.Scanner.Version, ScannerDigest: job.ScannerDigest,
		},
		DBSchema:  rep.DB.Schema,
		DBBuiltAt: rep.DB.UpdatedAt,
		ScannedAt: i.now(),
		Report:    rep,
	}
	if n := len(out.Inventory); n > 0 && n <= scanwire.MaxInventoryBytes {
		in.Inventory, in.InventorySHA = out.Inventory, out.InventorySHA256
	}
	if job.Holder.InspectID != "" {
		in.Aliases = []Alias{{Scope: job.Scope, InspectID: job.Holder.InspectID, Platform: reported.Platform, StoreKind: storeKindOf(job.Holder.StoreKind)}}
	}
	in.ClearFailures = clearedFailures(job, reported)
	if err := i.Store.Save(ctx, in); err != nil {
		return Ingested{}, fmt.Errorf("vulnscan: ingest: %w", err)
	}
	res, _, err := i.Store.ResultFor(ctx, reported, job.Scope)
	if err != nil {
		return Ingested{}, err
	}
	return Ingested{Key: reported, ResultID: res.ID, Via: in.Via, Stored: true}, nil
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
