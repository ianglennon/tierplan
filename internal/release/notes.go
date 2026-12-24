// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/mod/semver"

	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

const (
	// maxNotes is for how many releases, from the offered one down, the notes are kept and told
	// (D-27).
	maxNotes = 10
	// maxNotesBytes is how much of the notes of one release is kept (D-44).
	maxNotesBytes = 200 << 10
	// maxNotesResponse is the largest answer of GitHub that is read.
	maxNotesResponse = 1 << 20
	// notesURL is where GitHub is asked for one release, by its tag (D-05). No list is ever asked for:
	// which releases there are is the registry's to say.
	notesURL = "https://" + notesHost + "/repos/ianglennon/tierplan/releases/tags/"
)

// releaseNotes are the notes of one release as they are kept: Markdown as the project wrote it on
// GitHub, and whether it was cut at maxNotesBytes. Their text never goes into a log line, a warning,
// an audit entry or an error.
type releaseNotes struct {
	text      string
	truncated bool
}

// notesClient reads release notes from GitHub, through the client of the check and so through its
// Guard.
type notesClient struct{ client *http.Client }

// fetch reads the notes of version. status is GitHub's answer, and 0 when there is none or it did
// not arrive whole. The notes hold only when err is nil. err may quote a part of the answer and is
// therefore not for the log when status is 200.
func (c notesClient) fetch(ctx context.Context, version string) (notes releaseNotes, status int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, notesURL+version, nil)
	if err != nil {
		return notes, 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	res, err := c.client.Do(req)
	if err != nil {
		return notes, 0, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return notes, res.StatusCode, fmt.Errorf("GitHub answered %d", res.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxNotesResponse+1))
	if err != nil {
		return notes, 0, err
	}
	if len(raw) > maxNotesResponse {
		return notes, res.StatusCode, errAnswerTooLarge
	}
	// A release with no notes has a null body, which leaves the empty string.
	var release struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(raw, &release); err != nil {
		return notes, res.StatusCode, err
	}
	notes.text, notes.truncated = capNotes(release.Body)
	return notes, res.StatusCode, nil
}

// capNotes is text with one newline at each line end and no longer than maxNotesBytes. A longer one
// is cut after the last line that fits, or between two characters when its first line does not.
func capNotes(text string) (string, bool) {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	if len(text) <= maxNotesBytes {
		return text, false
	}
	if i := strings.LastIndexByte(text[:maxNotesBytes], '\n'); i >= 0 {
		return text[:i+1], true
	}
	end := maxNotesBytes
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end], true
}

// inBetween are the releases among tags that are newer than running and no newer than offer, highest
// first: the offered one and those an install passes over on the way to it (D-27). It is empty when
// nothing is offered.
func inBetween(tags []string, running, offer string) []string {
	if offer == "" {
		return nil
	}
	newer := Candidates(tags, running, 0)
	i := slices.IndexFunc(newer, func(v string) bool { return semver.Compare(v, offer) <= 0 })
	if i < 0 {
		return nil
	}
	return newer[i:]
}

// stopsNotes says that after this answer no other release is asked for in this check: there was no
// answer, or GitHub refused or asked to be left alone. Every request counts against a quota that
// everyone behind one address shares.
func stopsNotes(status int) bool {
	return status == 0 || status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusTooManyRequests
}

// fetchNotes reads and stores the notes of releases, which are highest first and begin with the
// offered one: of the newest maxNotes, those not stored yet, and the offered one again when a person
// asked for the round (D-28). Nothing that goes wrong here fails the check, and a later one tries
// again. When ctx ends, the request under way ends with it and nothing more is stored.
func (s *Service) fetchNotes(ctx context.Context, releases []string) {
	source := notesClient{client: s.client}
	for i, version := range releases[:min(len(releases), maxNotes)] {
		// Asked here and not when the round began, so that a person who joined it since is served.
		if i > 0 || !s.askedByPerson() {
			row, err := s.store.RQ.GetReleaseVersion(ctx, version)
			if err != nil {
				if ctx.Err() == nil {
					s.log.Warn("release check: the release notes were not read from the database", "version", version, "error", err)
				}
				return
			}
			if row.NotesFetchedAt != 0 {
				continue
			}
		}
		notes, status, err := source.fetch(ctx, version)
		// The switch, the server's stop or the round's limit: what has arrived is not stored either.
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			attrs := []any{"version", version, "status", status}
			// Only an error of the request itself: one of reading an answer may quote its text.
			if status == 0 {
				attrs = append(attrs, "error", logText(err))
			}
			s.log.Info("release check: the release notes were not had", attrs...)
			if stopsNotes(status) {
				return
			}
			continue
		}
		s.log.Info("release check: the release notes were read", "version", version, "status", status)
		if err := s.saveNotes(ctx, version, notes); err != nil {
			if ctx.Err() == nil && !errors.Is(err, ErrOff) {
				s.log.Warn("release check: the release notes were not stored", "version", version, "error", err)
			}
			return
		}
	}
}

// saveNotes stores the notes of version, unless the check was turned off meanwhile.
func (s *Service) saveNotes(ctx context.Context, version string, notes releaseNotes) error {
	tx, err := s.store.Write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var truncated int64
	if notes.truncated {
		truncated = 1
	}
	if err := s.store.Q.WithTx(tx).SaveReleaseNotes(ctx, sqlc.SaveReleaseNotesParams{
		Version: version, Notes: notes.text, NotesTruncated: truncated, NotesFetchedAt: s.clock.Now().UnixNano(),
	}); err != nil {
		return err
	}
	return s.commitUnlessOff(tx)
}
