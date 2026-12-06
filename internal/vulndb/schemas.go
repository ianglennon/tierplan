// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb

import (
	"context"
	"os"
	"slices"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire"
)

const (
	// DefaultSchema is the DB schema of the scanner the agents pin, always mirrored (D-16). A test compares it
	// with dbSchema in agent/internal/scan/pin/scanner.pin.json.
	DefaultSchema = 2
	// SchemaTTL is how long a schema stays mirrored after the last agent reported it (D-16).
	SchemaTTL = 14 * 24 * time.Hour

	// noteEvery is the least time between two writes of one schema's last_reported_at. Agents say their schema
	// at every connect, and a row write per hello is not needed to keep a 14 day clock.
	noteEvery = time.Hour
	// noteWindow is how far from DefaultSchema a schema an agent reports may be and still be tracked. A scanner
	// one schema behind or ahead of the pinned one is a real case (an agent not yet updated, or one ahead); a
	// schema further off is not a scanner this release knows, and an agent must not be able to make the mirror
	// create a row and ask an upstream for each of the 1000 numbers it could name (B-WR-07).
	noteWindow = 1
	// noteTimeout bounds the store call NoteSchema and Refused make on their own goroutine.
	noteTimeout = 5 * time.Second
)

// validSchema is a schema number the mirror accepts from an agent (T-31-40).
func validSchema(schema int) bool { return schema >= 1 && schema <= dbwire.MaxSchema }

// inUse reports whether the row of schema holds a report within SchemaTTL of now. DefaultSchema is always in use.
func inUse(schema int, reported, now time.Time) bool {
	if schema == DefaultSchema {
		return true
	}
	return !reported.IsZero() && now.Sub(reported) <= SchemaTTL
}

// Schemas returns, in ascending order, the schemas to mirror: DefaultSchema, and every schema an agent reported
// within the last SchemaTTL as of now (D-16).
func (m *Mirror) Schemas(ctx context.Context, now time.Time) ([]int, error) {
	rows, err := m.Store.List(ctx)
	if err != nil {
		return nil, err
	}
	out := []int{DefaultSchema}
	for _, r := range rows {
		if r.Schema != DefaultSchema && inUse(r.Schema, r.LastReportedAt, now) {
			out = append(out, r.Schema)
		}
	}
	slices.Sort(out)
	return out, nil
}

// DropStale deletes the state row and the blobs of every schema other than DefaultSchema that no agent reported
// within SchemaTTL of now. A schema whose refresh is running is left for the next call.
func (m *Mirror) DropStale(ctx context.Context, now time.Time) error {
	rows, err := m.Store.List(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range rows {
		if inUse(r.Schema, r.LastReportedAt, now) {
			continue
		}
		if _, running := m.calls[r.Schema]; running {
			continue
		}
		if err := m.Store.Delete(ctx, r.Schema); err != nil {
			return err
		}
		if r.Schema >= 0 {
			if err := os.RemoveAll(m.store().schemaDir(r.Schema)); err != nil {
				return err
			}
		}
		delete(m.noted, r.Schema)
		m.log().Info("vulndb: dropped a schema no agent reported", "schema", r.Schema, "last_reported_at", r.LastReportedAt)
	}
	return nil
}

// NoteSchema records that an agent runs a scanner that reads schema (D-16). It returns at once: the write, and
// the Wake for a schema with no state row, happen on a goroutine under a bounded context. A schema outside
// DefaultSchema-1..DefaultSchema+1 is ignored with a debug log, and one reported within the last hour writes nothing.
func (m *Mirror) NoteSchema(schema int) {
	if !validSchema(schema) {
		return
	}
	if schema < DefaultSchema-noteWindow || schema > DefaultSchema+noteWindow {
		m.log().Debug("vulndb: ignore a reported schema outside the tracked window", "schema", schema, "default", DefaultSchema)
		return
	}
	now := m.now()
	m.mu.Lock()
	if last, ok := m.noted[schema]; ok && now.Sub(last) < noteEvery {
		m.mu.Unlock()
		return
	}
	if m.noted == nil {
		m.noted = map[int]time.Time{}
	}
	m.noted[schema] = now
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		ctx, cancel := context.WithTimeout(m.readCtx(), noteTimeout)
		defer cancel()
		_, known, err := m.Store.Get(ctx, schema)
		if err == nil {
			err = m.Store.NoteReported(ctx, schema, now)
		}
		if err != nil {
			// Let the next report try again instead of waiting out the hour.
			m.mu.Lock()
			delete(m.noted, schema)
			m.mu.Unlock()
			m.log().Warn("vulndb: record a reported schema", "schema", schema, "err", err)
			return
		}
		if !known && m.Wake != nil {
			m.Wake()
		}
	}()
}

// Refused records that an agent refused the blob with digest of schema under code (D-15). A refusal of a digest
// that is no longer the promoted one changes nothing, and a code the DB wire does not define is ignored. Like
// NoteSchema it returns at once.
func (m *Mirror) Refused(schema int, digest, code string) {
	if !validSchema(schema) || !dbwire.ValidDigest(digest) || !dbwire.ValidCode(code) {
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		ctx, cancel := context.WithTimeout(m.readCtx(), noteTimeout)
		defer cancel()
		if err := m.Store.RecordRefusal(ctx, schema, digest, code); err != nil {
			m.log().Warn("vulndb: record a refusal", "schema", schema, "digest", digest, "code", code, "err", err)
		}
	}()
}
