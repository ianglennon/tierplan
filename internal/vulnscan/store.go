// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// ErrInventoryTooLarge is returned by Save for an inventory over scanwire.MaxInventoryBytes. The caller
// drops an inventory that big and keeps the result (D-07); the store never stores one.
var ErrInventoryTooLarge = errors.New("vulnscan: inventory over the 8 MiB cap")

// ErrBadSave is wrapped by every error a malformed SaveInput gives.
var ErrBadSave = errors.New("vulnscan: invalid result to save")

// Status is how the last attempt on a result's key ended.
type Status string

// The statuses of a stored header. Only StatusScanned has findings.
const (
	StatusScanned     Status = "scanned"
	StatusFailed      Status = "failed"
	StatusUnscannable Status = "unscannable"
)

// Via says how a stored result was produced (D-01, D-09): a re-match is never presented as a full scan.
type Via string

// The two ways a result is produced.
const (
	ViaScan    Via = "scan"
	ViaRematch Via = "rematch"
)

// Source says where a result came from (D-01).
type Source struct {
	EnvID          string
	AgentID        string
	NodeID         string
	ScannerName    string
	ScannerVersion string
	// ScannerDigest is the scanner image pin the agent reported.
	ScannerDigest string
}

// Result is the header of one stored result: the latest scan or re-match of a Key in a Scope (D-25).
// Instants are the zero time.Time when unset.
type Result struct {
	ID             int64
	Key            Key
	Scope          Scope
	ManifestDigest string
	Status         Status
	Via            Via
	Source         Source
	DBSchema       int
	// DBBuiltAt is the DB build the findings were matched against (D-10).
	DBBuiltAt time.Time
	ScannedAt time.Time
	OSFamily  string
	OSName    string
	OSEOSL    bool
	// Analysable is false when the scan found nothing it could analyse, which is not clean.
	Analysable bool
	Counts     scanwire.Counts
	// SourceRevoked is true when the agent that produced the result was revoked or retired (D-03).
	SourceRevoked bool
	// StaleDB is true when a re-match is due but no holder has a DB as new as the mirror's (D-10a).
	StaleDB bool
	// LastAttemptAt, LastError, Attempts and NextAttemptAt are the D-15 backoff: the last attempt, the
	// code it ended with ("" for a success), the content-bound failures in a row and the earliest next try.
	LastAttemptAt time.Time
	LastError     string
	Attempts      int
	NextAttemptAt time.Time
	// BackoffScannerVersion and BackoffLimits are what the backoff was recorded under; a change of either
	// resets it (D-15).
	BackoffScannerVersion string
	BackoffLimits         string
	LastRematchAt         time.Time
	FirstSeenAt           time.Time
	LastSeenAt            time.Time
}

// Alias maps what a holder's engine calls an image to the content key (D-04, D-04a). Its Platform is the
// platform of the key it resolves to.
type Alias struct {
	Scope     Scope
	InspectID string
	Platform  string
	// StoreKind is "classic", "containerd" or "" when the holder's store kind was unknown. It is
	// informational: no read resolves a key through it.
	StoreKind string
}

// SaveInput is one report to store (D-16).
type SaveInput struct {
	Key            Key
	Scope          Scope
	ManifestDigest string
	// Via is ViaScan, or ViaRematch for a re-evaluation of the stored inventory; "" reads as ViaScan.
	Via    Via
	Source Source
	// DBSchema and DBBuiltAt say which DB the findings were matched against.
	DBSchema  int
	DBBuiltAt time.Time
	ScannedAt time.Time
	Report    *scanwire.Report
	// Inventory is the gzip package inventory of this scan. With no bytes, the stored inventory is
	// deleted unless KeepInventory is set, as a re-match sets it (D-09).
	Inventory     []byte
	InventorySHA  string
	KeepInventory bool
	// Aliases are written from this one report, each for an inspect ID the caller learned the key for.
	Aliases []Alias
	// ClearFailures are the not-yet-keyed holders whose backoff this report ends.
	ClearFailures []FailureRef
}

// ResultRef names one stored result.
type ResultRef struct {
	Key   Key
	Scope Scope
}

// AliasRef names one stored alias.
type AliasRef struct {
	Scope     Scope
	InspectID string
	Platform  string
}

// FailureRef names the backoff row of one not-yet-keyed holder.
type FailureRef struct {
	Scope     Scope
	InspectID string
	Platform  string
}

// Store reads and writes the scan service's results, findings, inventories, aliases and backoff. Docker is
// not mirrored here: every row is TierPlan's own derived result, keyed by content.
type Store struct {
	St *store.Store
	// Now stamps first_seen_at, last_seen_at and the inventory's created_at; nil means time.Now.
	Now func() time.Time
}

// NewStore returns a Store over st. now nil means time.Now.
func NewStore(st *store.Store, now func() time.Time) *Store { return &Store{St: st, Now: now} }

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// nanos is the one conversion of an instant to its stored form: UTC unix nanoseconds, 0 for unset.
func nanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// instant is the inverse of nanos.
func instant(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func resultOf(r sqlc.VulnResult) Result {
	return Result{
		ID:             r.ID,
		Key:            Key{Digest: r.Digest, Platform: r.Platform},
		Scope:          Scope(r.Scope),
		ManifestDigest: r.ManifestDigest,
		Status:         Status(r.Status),
		Via:            Via(r.Via),
		Source: Source{
			EnvID: r.SourceEnvID, AgentID: r.SourceAgentID, NodeID: r.SourceNodeID,
			ScannerName: r.ScannerName, ScannerVersion: r.ScannerVersion, ScannerDigest: r.ScannerDigest,
		},
		DBSchema:   int(r.DbSchema),
		DBBuiltAt:  instant(r.DbBuiltAt),
		ScannedAt:  instant(r.ScannedAt),
		OSFamily:   r.OsFamily,
		OSName:     r.OsName,
		OSEOSL:     r.OsEosl != 0,
		Analysable: r.Analysable != 0,
		Counts: scanwire.Counts{
			Critical: int(r.CountCritical), High: int(r.CountHigh), Medium: int(r.CountMedium),
			Low: int(r.CountLow), Unknown: int(r.CountUnknown),
		},
		SourceRevoked:         r.SourceRevoked != 0,
		StaleDB:               r.StaleDb != 0,
		LastAttemptAt:         instant(r.LastAttemptAt),
		LastError:             r.LastError,
		Attempts:              int(r.Attempts),
		NextAttemptAt:         instant(r.NextAttemptAt),
		BackoffScannerVersion: r.BackoffScannerVersion,
		BackoffLimits:         r.BackoffLimits,
		LastRematchAt:         instant(r.LastRematchAt),
		FirstSeenAt:           instant(r.FirstSeenAt),
		LastSeenAt:            instant(r.LastSeenAt),
	}
}

// readScopes is the order a reader environment looks in (D-03, D-04a): its own scope, then shared. An
// environment ID is never "shared", and another environment's scope is never in the list.
func readScopes(readerEnv string) []Scope {
	if readerEnv == "" || readerEnv == string(ScopeShared) {
		return []Scope{ScopeShared}
	}
	return []Scope{Scope(readerEnv), ScopeShared}
}

// ResultFor returns the header stored for k in exactly this scope; ok is false when there is none.
func (s *Store) ResultFor(ctx context.Context, k Key, scope Scope) (Result, bool, error) {
	r, err := s.St.RQ.GetVulnResult(ctx, sqlc.GetVulnResultParams{Digest: k.Digest, Platform: k.Platform, Scope: string(scope)})
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, false, nil
	}
	if err != nil {
		return Result{}, false, fmt.Errorf("vulnscan: read result: %w", err)
	}
	return resultOf(r), true, nil
}

// ReadResult returns the result readerEnv may read for k (D-03): the one in its own scope, else the shared
// one. Another environment's scoped row is never returned. A header that is not StatusScanned does not hide
// a scanned result in the next scope; with no scanned result at all the first header found is returned, so
// its backoff stays visible. ok is false, with no error, when no scope has a row.
func (s *Store) ReadResult(ctx context.Context, k Key, readerEnv string) (Result, bool, error) {
	var first Result
	found := false
	for _, scope := range readScopes(readerEnv) {
		r, ok, err := s.ResultFor(ctx, k, scope)
		if err != nil {
			return Result{}, false, err
		}
		if !ok {
			continue
		}
		if r.Status == StatusScanned {
			return r, true, nil
		}
		if !found {
			first, found = r, true
		}
	}
	return first, found, nil
}

// Findings returns the findings stored for a result, in report order, with their CVSS maps decoded.
func (s *Store) Findings(ctx context.Context, resultID int64) ([]scanwire.Finding, error) {
	rows, err := s.St.RQ.ListVulnFindings(ctx, resultID)
	if err != nil {
		return nil, fmt.Errorf("vulnscan: read findings: %w", err)
	}
	out := make([]scanwire.Finding, 0, len(rows))
	for _, r := range rows {
		f := scanwire.Finding{
			ID: r.VulnID, Pkg: r.Pkg, PkgType: r.PkgType, Installed: r.Installed, Fixed: r.Fixed,
			Status: r.Status, Severity: r.Severity, DataSource: r.DataSource,
		}
		if r.Cvss != "" {
			if err := json.Unmarshal([]byte(r.Cvss), &f.CVSS); err != nil {
				return nil, fmt.Errorf("vulnscan: decode the CVSS of %s: %w", r.VulnID, err)
			}
		}
		out = append(out, f)
	}
	return out, nil
}

// Inventory returns the stored gzip inventory of a result and its sha256; ok is false when there is none.
func (s *Store) Inventory(ctx context.Context, resultID int64) (gz []byte, sha string, ok bool, err error) {
	r, err := s.St.RQ.GetVulnInventory(ctx, resultID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", false, nil
	}
	if err != nil {
		return nil, "", false, fmt.Errorf("vulnscan: read inventory: %w", err)
	}
	return r.Gz, r.Sha256, true, nil
}

// HasInventory reports whether a result has a stored inventory, without reading it.
func (s *Store) HasInventory(ctx context.Context, resultID int64) (bool, error) {
	has, err := s.St.RQ.HasVulnInventory(ctx, resultID)
	if err != nil {
		return false, fmt.Errorf("vulnscan: check inventory: %w", err)
	}
	return has, nil
}

// ResolveAlias returns the key an inspect ID and platform resolve to for readerEnv (D-04a): its own scope's
// alias first, then the shared one. Another environment's alias is never returned.
func (s *Store) ResolveAlias(ctx context.Context, readerEnv, inspectID, platform string) (Key, bool, error) {
	for _, scope := range readScopes(readerEnv) {
		a, err := s.St.RQ.GetVulnAlias(ctx, sqlc.GetVulnAliasParams{Scope: string(scope), InspectID: inspectID, Platform: platform})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return Key{}, false, fmt.Errorf("vulnscan: read alias: %w", err)
		}
		return Key{Digest: a.Digest, Platform: a.Platform}, true, nil
	}
	return Key{}, false, nil
}

// ForgetAlias deletes the alias readerEnv would have resolved inspectID and platform through, in its own scope and
// the shared one, when it names digest. It is how a wrong alias heals (D-04): a report that contradicts it proves
// the mapping wrong, and the holder is then planned from its hint again. An alias that names another digest is left.
func (s *Store) ForgetAlias(ctx context.Context, readerEnv, inspectID, platform, digest string) error {
	for _, scope := range readScopes(readerEnv) {
		err := s.St.Q.DeleteVulnAliasForDigest(ctx, sqlc.DeleteVulnAliasForDigestParams{
			Scope: string(scope), InspectID: inspectID, Platform: platform, Digest: digest,
		})
		if err != nil {
			return fmt.Errorf("vulnscan: forget alias: %w", err)
		}
	}
	return nil
}

// findingColumns is the number of values one stored finding binds: result_id and the nine report fields.
const findingColumns = 10

// findingBatch is how many findings one INSERT statement carries.
const findingBatch = 200

// findingsInsert returns the statement that inserts n findings. It holds placeholders only: the values of a
// report reach SQL as bound parameters and are never formatted into the text (T-32-09).
func findingsInsert(n int) string {
	const head = "INSERT INTO vuln_findings (result_id, vuln_id, pkg, pkg_type, installed, fixed, status, severity, cvss, data_source) VALUES "
	row := "(" + strings.TrimSuffix(strings.Repeat("?,", findingColumns), ",") + ")"
	var b strings.Builder
	b.Grow(len(head) + n*(len(row)+1))
	b.WriteString(head)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(row)
	}
	return b.String()
}

// insertFindings stores the findings of one result in batches. The findings bypass sqlc on purpose: one
// multi-row statement per 200 rows keeps a 50,000-finding report inside one short transaction on the single
// writer connection (Pitfall 7), where one generated statement per row would not.
func insertFindings(ctx context.Context, tx *sql.Tx, resultID int64, findings []scanwire.Finding) error {
	full := findingsInsert(findingBatch)
	args := make([]any, 0, findingBatch*findingColumns)
	for start := 0; start < len(findings); start += findingBatch {
		end := min(start+findingBatch, len(findings))
		args = args[:0]
		for _, f := range findings[start:end] {
			cvss := ""
			if len(f.CVSS) > 0 {
				b, err := json.Marshal(f.CVSS)
				if err != nil {
					return fmt.Errorf("vulnscan: encode the CVSS of %s: %w", f.ID, err)
				}
				cvss = string(b)
			}
			args = append(args, resultID, f.ID, f.Pkg, f.PkgType, f.Installed, f.Fixed, f.Status, f.Severity, cvss, f.DataSource)
		}
		stmt := full
		if end-start != findingBatch {
			stmt = findingsInsert(end - start)
		}
		if _, err := tx.ExecContext(ctx, stmt, args...); err != nil {
			return fmt.Errorf("vulnscan: store findings: %w", err)
		}
	}
	return nil
}

func (in *SaveInput) check() error {
	if err := in.Key.Valid(); err != nil {
		return err
	}
	if in.Scope == "" {
		return fmt.Errorf("%w: a result needs a scope", ErrBadSave)
	}
	if in.Report == nil {
		return fmt.Errorf("%w: a result needs a report", ErrBadSave)
	}
	switch in.Via {
	case "", ViaScan, ViaRematch:
	default:
		return fmt.Errorf("%w: unknown way %q", ErrBadSave, in.Via)
	}
	if len(in.Inventory) > scanwire.MaxInventoryBytes {
		return ErrInventoryTooLarge
	}
	for _, a := range in.Aliases {
		if a.Scope == "" || a.InspectID == "" {
			return fmt.Errorf("%w: an alias needs a scope and an inspect ID", ErrBadSave)
		}
		if a.Platform != in.Key.Platform {
			return fmt.Errorf("%w: the alias platform %q is not the key's platform %q", ErrBadSave, a.Platform, in.Key.Platform)
		}
		switch a.StoreKind {
		case "", "classic", "containerd":
		default:
			return fmt.Errorf("%w: unknown store kind %q", ErrBadSave, a.StoreKind)
		}
	}
	return nil
}

// Save stores one result in one transaction (D-16, D-25): the header is upserted (it keeps its id and
// first_seen_at and clears the backoff and the revoked and stale-DB marks), the previous findings are
// deleted and the new ones inserted, the inventory is stored, kept or deleted, the aliases are written and
// the named backoff rows of not-yet-keyed holders are removed. The previous result is replaced atomically
// and no history is kept: an error leaves it exactly as it was.
func (s *Store) Save(ctx context.Context, in SaveInput) error {
	if err := in.check(); err != nil {
		return err
	}
	rep := in.Report
	via := in.Via
	if via == "" {
		via = ViaScan
	}
	now := s.now()

	tx, err := s.St.Write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("vulnscan: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := s.St.Q.WithTx(tx)

	p := sqlc.UpsertVulnResultParams{
		Digest: in.Key.Digest, Platform: in.Key.Platform, Scope: string(in.Scope),
		ManifestDigest: in.ManifestDigest, Via: string(via),
		SourceEnvID: in.Source.EnvID, SourceAgentID: in.Source.AgentID, SourceNodeID: in.Source.NodeID,
		ScannerName: in.Source.ScannerName, ScannerVersion: in.Source.ScannerVersion, ScannerDigest: in.Source.ScannerDigest,
		DbSchema: int64(in.DBSchema), DbBuiltAt: nanos(in.DBBuiltAt), ScannedAt: nanos(in.ScannedAt),
		Analysable:    b2i(rep.Analysable),
		CountCritical: int64(rep.Counts.Critical), CountHigh: int64(rep.Counts.High), CountMedium: int64(rep.Counts.Medium),
		CountLow: int64(rep.Counts.Low), CountUnknown: int64(rep.Counts.Unknown),
		LastAttemptAt: nanos(in.ScannedAt),
		FirstSeenAt:   nanos(now), LastSeenAt: nanos(now),
	}
	if via == ViaRematch {
		// Only a re-match moves the pacing clock of D-10; a full scan leaves it as it was.
		p.LastRematchAt = nanos(in.ScannedAt)
	}
	if rep.OS != nil {
		p.OsFamily, p.OsName, p.OsEosl = rep.OS.Family, rep.OS.Name, b2i(rep.OS.EOSL)
	}
	id, err := q.UpsertVulnResult(ctx, p)
	if err != nil {
		return fmt.Errorf("vulnscan: store result: %w", err)
	}
	if err := q.DeleteVulnFindings(ctx, id); err != nil {
		return fmt.Errorf("vulnscan: replace findings: %w", err)
	}
	if err := insertFindings(ctx, tx, id, rep.Findings); err != nil {
		return err
	}

	switch {
	case len(in.Inventory) > 0:
		sum := in.InventorySHA
		if sum == "" {
			h := sha256.Sum256(in.Inventory)
			sum = hex.EncodeToString(h[:])
		}
		err = q.UpsertVulnInventory(ctx, sqlc.UpsertVulnInventoryParams{
			ResultID: id, Gz: in.Inventory, Size: int64(len(in.Inventory)), Sha256: sum, CreatedAt: nanos(now),
		})
	case !in.KeepInventory:
		err = q.DeleteVulnInventory(ctx, id)
	}
	if err != nil {
		return fmt.Errorf("vulnscan: store inventory: %w", err)
	}

	for _, a := range in.Aliases {
		if err := q.UpsertVulnAlias(ctx, sqlc.UpsertVulnAliasParams{
			Scope: string(a.Scope), InspectID: a.InspectID, Platform: a.Platform, StoreKind: a.StoreKind,
			Digest: in.Key.Digest, LearnedAt: nanos(now), LastSeenAt: nanos(now),
		}); err != nil {
			return fmt.Errorf("vulnscan: store alias: %w", err)
		}
	}
	for _, f := range in.ClearFailures {
		if err := q.DeleteVulnFailure(ctx, sqlc.DeleteVulnFailureParams{Scope: string(f.Scope), InspectID: f.InspectID, Platform: f.Platform}); err != nil {
			return fmt.Errorf("vulnscan: clear failure: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("vulnscan: commit: %w", err)
	}
	return nil
}

// Attempt is an attempt on a known key that produced no result (D-15).
type Attempt struct {
	Key   Key
	Scope Scope
	// EnvID is the environment of the holder that tried; a key with no header yet records it as the source.
	EnvID string
	// Code is the failure code the attempt ended with.
	Code string
	At   time.Time
	// Next is the earliest time the next attempt is allowed; the zero time means at the next pass.
	Next     time.Time
	Attempts int
	// ScannerVersion and Limits are what the backoff is recorded under: a change of either resets it.
	ScannerVersion string
	Limits         string
	// Unscannable makes a new header unscannable (it is not tried again until something changes) instead
	// of failed.
	Unscannable bool
}

// RecordAttempt records an attempt on a known key that produced no result (D-15). A key with no header gets
// a failed (or unscannable) one; a key with a scanned result keeps its findings, source and status and only
// the backoff columns change.
func (s *Store) RecordAttempt(ctx context.Context, a Attempt) error {
	if err := a.Key.Valid(); err != nil {
		return err
	}
	if a.Scope == "" {
		return fmt.Errorf("%w: an attempt needs a scope", ErrBadSave)
	}
	status := StatusFailed
	if a.Unscannable {
		status = StatusUnscannable
	}
	seen := nanos(s.now())
	err := s.St.Q.RecordVulnResultAttempt(ctx, sqlc.RecordVulnResultAttemptParams{
		Digest: a.Key.Digest, Platform: a.Key.Platform, Scope: string(a.Scope), Status: string(status),
		SourceEnvID: a.EnvID, LastAttemptAt: nanos(a.At), LastError: a.Code, Attempts: int64(a.Attempts),
		NextAttemptAt: nanos(a.Next), BackoffScannerVersion: a.ScannerVersion, BackoffLimits: a.Limits,
		FirstSeenAt: seen, LastSeenAt: seen,
	})
	if err != nil {
		return fmt.Errorf("vulnscan: record attempt: %w", err)
	}
	return nil
}

// Failure is the D-15 backoff of a holder whose content key is not known yet. It is keyed by what the
// holder's own engine names the image, in a scope: the content key does not exist before the first export,
// and the pre-send grouping value is never stored as one (D-04).
type Failure struct {
	Scope     Scope
	InspectID string
	Platform  string
	EnvID     string
	Code      string
	At        time.Time
	Next      time.Time
	Attempts  int
	// ScannerVersion and Limits are what the backoff is recorded under.
	ScannerVersion string
	Limits         string
	// LastSeenAt is set when read; a write stamps the store's clock.
	LastSeenAt time.Time
}

// RecordFailure upserts the backoff of a not-yet-keyed holder.
func (s *Store) RecordFailure(ctx context.Context, f Failure) error {
	if f.Scope == "" || f.InspectID == "" || f.Platform == "" {
		return fmt.Errorf("%w: a failure needs a scope, an inspect ID and a platform", ErrBadSave)
	}
	err := s.St.Q.UpsertVulnFailure(ctx, sqlc.UpsertVulnFailureParams{
		Scope: string(f.Scope), InspectID: f.InspectID, Platform: f.Platform, EnvID: f.EnvID,
		LastAttemptAt: nanos(f.At), LastError: f.Code, Attempts: int64(f.Attempts), NextAttemptAt: nanos(f.Next),
		ScannerVersion: f.ScannerVersion, Limits: f.Limits, LastSeenAt: nanos(s.now()),
	})
	if err != nil {
		return fmt.Errorf("vulnscan: record failure: %w", err)
	}
	return nil
}

// FailureFor reads the backoff of a not-yet-keyed holder, in exactly this scope; ok is false when there is none.
func (s *Store) FailureFor(ctx context.Context, scope Scope, inspectID, platform string) (Failure, bool, error) {
	r, err := s.St.RQ.GetVulnFailure(ctx, sqlc.GetVulnFailureParams{Scope: string(scope), InspectID: inspectID, Platform: platform})
	if errors.Is(err, sql.ErrNoRows) {
		return Failure{}, false, nil
	}
	if err != nil {
		return Failure{}, false, fmt.Errorf("vulnscan: read failure: %w", err)
	}
	return Failure{
		Scope: Scope(r.Scope), InspectID: r.InspectID, Platform: r.Platform, EnvID: r.EnvID, Code: r.LastError,
		At: instant(r.LastAttemptAt), Next: instant(r.NextAttemptAt), Attempts: int(r.Attempts),
		ScannerVersion: r.ScannerVersion, Limits: r.Limits, LastSeenAt: instant(r.LastSeenAt),
	}, true, nil
}

// MarkSourceRevoked marks every result the given agents produced as source_revoked (D-03), in one
// transaction, and returns their (key, scope) refs so the caller can queue those keys for a full scan on
// another holder. The results stay readable until replaced.
func (s *Store) MarkSourceRevoked(ctx context.Context, agentIDs []string) ([]ResultRef, error) {
	byAgent, err := s.MarkSourceRevokedByAgent(ctx, agentIDs)
	if err != nil {
		return nil, err
	}
	var refs []ResultRef
	for _, r := range byAgent {
		refs = append(refs, r...)
	}
	return refs, nil
}

// MarkSourceRevokedByAgent is MarkSourceRevoked with the refs kept apart: element i holds the results agentIDs[i]
// produced, so the caller can audit each agent on its own (D-03). Nothing is marked for no agents.
func (s *Store) MarkSourceRevokedByAgent(ctx context.Context, agentIDs []string) ([][]ResultRef, error) {
	if len(agentIDs) == 0 {
		return nil, nil
	}
	tx, err := s.St.Write.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("vulnscan: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := s.St.Q.WithTx(tx)
	out := make([][]ResultRef, len(agentIDs))
	for i, id := range agentIDs {
		rows, err := q.MarkVulnResultsSourceRevoked(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("vulnscan: mark revoked: %w", err)
		}
		for _, r := range rows {
			out[i] = append(out[i], ResultRef{Key: Key{Digest: r.Digest, Platform: r.Platform}, Scope: Scope(r.Scope)})
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("vulnscan: commit: %w", err)
	}
	return out, nil
}

// RevokedMark is a result MarkRevokedAgentResults marked: which one, and the agent and environment it came from.
type RevokedMark struct {
	Ref     ResultRef
	AgentID string
	EnvID   string
}

// MarkRevokedAgentResults marks every result whose source agent is revoked in the agents table and that is not marked
// yet, and returns them (D-03). It is the backstop of MarkSourceRevoked: the revoke hook marks once, in the
// background, and a failure or a restart would otherwise leave the results unmarked for good.
func (s *Store) MarkRevokedAgentResults(ctx context.Context) ([]RevokedMark, error) {
	rows, err := s.St.Q.MarkVulnResultsOfRevokedAgents(ctx)
	if err != nil {
		return nil, fmt.Errorf("vulnscan: mark results of revoked agents: %w", err)
	}
	out := make([]RevokedMark, 0, len(rows))
	for _, r := range rows {
		out = append(out, RevokedMark{
			Ref:     ResultRef{Key: Key{Digest: r.Digest, Platform: r.Platform}, Scope: Scope(r.Scope)},
			AgentID: r.SourceAgentID, EnvID: r.SourceEnvID,
		})
	}
	return out, nil
}

// TouchSeen stamps last_seen_at on the named results, aliases and backoff rows in one transaction: a pass of
// an environment that holds the content saw it, which keeps it from the 30-day GC (D-25). A name with no row
// is skipped.
func (s *Store) TouchSeen(ctx context.Context, results []ResultRef, aliases []AliasRef, failures []FailureRef, at time.Time) error {
	if len(results)+len(aliases)+len(failures) == 0 {
		return nil
	}
	tx, err := s.St.Write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("vulnscan: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := s.St.Q.WithTx(tx)
	seen := nanos(at)
	for _, r := range results {
		if err := q.TouchVulnResultSeen(ctx, sqlc.TouchVulnResultSeenParams{LastSeenAt: seen, Digest: r.Key.Digest, Platform: r.Key.Platform, Scope: string(r.Scope)}); err != nil {
			return fmt.Errorf("vulnscan: touch result: %w", err)
		}
	}
	for _, a := range aliases {
		if err := q.TouchVulnAliasSeen(ctx, sqlc.TouchVulnAliasSeenParams{LastSeenAt: seen, Scope: string(a.Scope), InspectID: a.InspectID, Platform: a.Platform}); err != nil {
			return fmt.Errorf("vulnscan: touch alias: %w", err)
		}
	}
	for _, f := range failures {
		if err := q.TouchVulnFailureSeen(ctx, sqlc.TouchVulnFailureSeenParams{LastSeenAt: seen, Scope: string(f.Scope), InspectID: f.InspectID, Platform: f.Platform}); err != nil {
			return fmt.Errorf("vulnscan: touch failure: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("vulnscan: commit: %w", err)
	}
	return nil
}

// DueRematch returns up to limit scanned results matched against a DB built before builtBefore and not
// re-matched since rematchedBefore (D-10: pass the mirror's build and now minus 24 hours), ordered by source
// environment then digest so the rematch scheduler can spread them by environment.
func (s *Store) DueRematch(ctx context.Context, builtBefore, rematchedBefore time.Time, limit int) ([]Result, error) {
	rows, err := s.St.RQ.ListVulnResultsDueRematch(ctx, sqlc.ListVulnResultsDueRematchParams{
		DbBuiltAt: nanos(builtBefore), LastRematchAt: nanos(rematchedBefore), Limit: int64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("vulnscan: list due re-matches: %w", err)
	}
	out := make([]Result, 0, len(rows))
	for _, r := range rows {
		out = append(out, resultOf(r))
	}
	return out, nil
}

// SetStaleDB marks or unmarks a result as waiting for a holder with a current DB (D-10a).
func (s *Store) SetStaleDB(ctx context.Context, ref ResultRef, stale bool) error {
	err := s.St.Q.SetVulnResultStaleDB(ctx, sqlc.SetVulnResultStaleDBParams{
		StaleDb: b2i(stale), Digest: ref.Key.Digest, Platform: ref.Key.Platform, Scope: string(ref.Scope),
	})
	if err != nil {
		return fmt.Errorf("vulnscan: set stale DB: %w", err)
	}
	return nil
}

// SetRematched moves the 24 hour pacing clock of a result without changing anything else (D-10): a re-match that
// was tried and produced no newer result still counts as this key's one re-match of the day.
func (s *Store) SetRematched(ctx context.Context, ref ResultRef, at time.Time) error {
	err := s.St.Q.SetVulnResultRematched(ctx, sqlc.SetVulnResultRematchedParams{
		LastRematchAt: nanos(at), Digest: ref.Key.Digest, Platform: ref.Key.Platform, Scope: string(ref.Scope),
	})
	if err != nil {
		return fmt.Errorf("vulnscan: set rematched: %w", err)
	}
	return nil
}

// CountFromEnv counts the scanned results whose source is the environment, in any scope.
func (s *Store) CountFromEnv(ctx context.Context, envID string) (int, error) {
	n, err := s.St.RQ.CountVulnResultsFromEnv(ctx, envID)
	if err != nil {
		return 0, fmt.Errorf("vulnscan: count results: %w", err)
	}
	return int(n), nil
}

// GCCounts is what one GC removed.
type GCCounts struct {
	Results     int
	Findings    int
	Inventories int
	Aliases     int
	Failures    int
}

// GC deletes, in one transaction, every result, alias and backoff row whose last_seen_at is before the cut
// (D-25: 30 days without a holder), with the findings and inventory of each deleted result, and returns the
// counts. Failed and unscannable headers age out the same way.
func (s *Store) GC(ctx context.Context, before time.Time) (GCCounts, error) {
	tx, err := s.St.Write.BeginTx(ctx, nil)
	if err != nil {
		return GCCounts{}, fmt.Errorf("vulnscan: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := s.St.Q.WithTx(tx)
	cut := nanos(before)
	// The findings and inventories go with their result (ON DELETE CASCADE), so they are counted first.
	findings, err := q.CountVulnFindingsUnseenBefore(ctx, cut)
	if err != nil {
		return GCCounts{}, fmt.Errorf("vulnscan: gc: %w", err)
	}
	inventories, err := q.CountVulnInventoriesUnseenBefore(ctx, cut)
	if err != nil {
		return GCCounts{}, fmt.Errorf("vulnscan: gc: %w", err)
	}
	results, err := q.DeleteVulnResultsUnseenBefore(ctx, cut)
	if err != nil {
		return GCCounts{}, fmt.Errorf("vulnscan: gc: %w", err)
	}
	aliases, err := q.DeleteVulnAliasesUnseenBefore(ctx, cut)
	if err != nil {
		return GCCounts{}, fmt.Errorf("vulnscan: gc: %w", err)
	}
	failures, err := q.DeleteVulnFailuresUnseenBefore(ctx, cut)
	if err != nil {
		return GCCounts{}, fmt.Errorf("vulnscan: gc: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return GCCounts{}, fmt.Errorf("vulnscan: commit: %w", err)
	}
	return GCCounts{Results: int(results), Findings: int(findings), Inventories: int(inventories), Aliases: int(aliases), Failures: int(failures)}, nil
}
