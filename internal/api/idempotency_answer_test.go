// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/proto/testsupport"
)

// What is kept of the first answer to a start with an Idempotency-Key, and what a repeat is told when nothing was kept
// (plan 49-13, JOB-03: D-36, T-49-41).

// keyedStartOf is the row of idempotentStarts of that name.
func keyedStartOf(t *testing.T, name string) keyedStart {
	t.Helper()
	for _, row := range idempotentStarts {
		if row.name == name {
			return row.setup(t)
		}
	}
	t.Fatalf("idempotentStarts has no row %q", name)
	return keyedStart{}
}

// The value of a secret variable of a stack's draft, which a deploy of it acts on.
const draftSentinel = "sentinel-DRAFT-5e8c0a7d31"

// keyedSecretStarts are the starts whose request, or what it acts on, holds a secret value: a deploy of a draft with a
// secret variable, and a service create and change with staged secrets and configs and a secret variable.
var keyedSecretStarts = []struct {
	name  string
	setup func(t *testing.T) keyedStart
}{
	{"deploy", func(t *testing.T) keyedStart {
		k := newKeyedStack(t, nil)
		compose := composeWeb127 + "    environment:\n      TOKEN: ${TOKEN}\n"
		v := saveCompose(t, k.op, k.st.ID, compose, `[{"name":"TOKEN","value":"`+draftSentinel+`","secret":true}]`)
		path := "stacks/" + k.st.ID + "/deploys"
		s := k.start("stack_deploy", k.op, path, `{"draftVersion":`+itoaT(v)+`}`, path, `{"draftVersion":`+itoaT(v+1)+`}`)
		s.secrets = []string{draftSentinel}
		return s
	}},
	{"service create", func(t *testing.T) keyedStart { return keyedStartOf(t, "service create") }},
	{"service apply", func(t *testing.T) keyedStart { return keyedStartOf(t, "service apply") }},
}

// Neither the stored first answer nor the stored job of a start with a secret holds the secret, while the job runs or
// once it has ended, and neither does a repeat.
func TestIdempotencyStoredAnswerHoldsNoSecret(t *testing.T) {
	t.Parallel()
	for _, row := range keyedSecretStarts {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			s := row.setup(t)
			if len(s.secrets) == 0 {
				t.Fatal("the row names no secret")
			}
			release := s.hold(t)
			req := keyed(s.req, "k-secret")
			first := s.f.call(t, req)
			id := assertAccepted(t, first)
			// held fails when a column of a row that is on record holds one of the secrets.
			held := func(when string) {
				t.Helper()
				var answer, items string
				if err := s.f.st.Read.QueryRow(`SELECT COALESCE(answer, '') FROM idempotency_keys`).Scan(&answer); err != nil {
					t.Fatal(err)
				}
				if err := s.f.st.Read.QueryRow(`SELECT items FROM jobs WHERE id = ?`, id).Scan(&items); err != nil {
					t.Fatal(err)
				}
				if answer == "" || items == "" {
					t.Fatalf("%s: nothing stored to look at: answer %d bytes, items %d bytes", when, len(answer), len(items))
				}
				for i, secret := range s.secrets {
					// By its place in the list: a failure must not print the value.
					if strings.Contains(answer, secret) {
						t.Errorf("%s: the stored answer holds secret %d", when, i)
					}
					if strings.Contains(items, secret) {
						t.Errorf("%s: the stored items hold secret %d", when, i)
					}
				}
			}
			held("while the job runs")
			release()
			if _, err := s.f.jobHub.Wait(testsupport.Context(t), id); err != nil {
				t.Fatal(err)
			}
			rec := s.f.call(t, req)
			if rec.Code != http.StatusOK || rec.Header().Get("Idempotency-Replayed") != "true" {
				t.Fatalf("the repeat: %d, want a replayed 200", rec.Code)
			}
			// The end of the job is written after the hub has ended it, which the repeat above does not wait for. Close returns
			// once the ends the hub still holds are written.
			s.f.jobHub.Close()
			if n := s.f.countIf(t, `SELECT COUNT(*) FROM jobs WHERE id = '`+id+`' AND finished_at IS NOT NULL`); n != 1 {
				t.Fatalf("the job's end is on record %d times, want once", n)
			}
			held("once the job has ended")
			for i, secret := range s.secrets {
				if strings.Contains(rec.Body.String(), secret) {
					t.Errorf("the repeat holds secret %d", i)
				}
			}
		})
	}
}

func (f *authFixture) countIf(t *testing.T, query string) int {
	t.Helper()
	var n int
	if err := f.st.Read.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// assertEmptyBut requires that the body of a repeat without a first answer has, beside the job's own fields, only empty
// values, and no null: a list is an empty list, the lists of an object included.
func assertEmptyBut(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for name, value := range body {
		// The job's own fields, and a pull's credential, whose documented empty value is null.
		if name == "jobId" || name == "statusUrl" || name == "job" || (name == "credential" && value == nil) {
			continue
		}
		if !emptyValue(value) {
			t.Errorf("%s = %#v in a repeat without a first answer, want it empty and not null: %s", name, value, rec.Body)
		}
	}
}

// emptyValue reports whether a decoded JSON value says nothing: "", 0, false, an empty list, or an object of such values.
func emptyValue(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case []any:
		return len(v) == 0
	case map[string]any:
		for _, member := range v {
			if !emptyValue(member) {
				return false
			}
		}
		return true
	default:
		return reflect.ValueOf(v).IsZero()
	}
}

// A key whose first answer was never recorded still answers for its job: 409 while it runs and 200 afterwards, with jobId,
// statusUrl and job, and the route's other fields empty (D-36). Every start route is driven, so every answer type is.
func TestIdempotencyWithoutAStoredAnswer(t *testing.T) {
	t.Parallel()
	for _, row := range idempotentStarts {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			s := row.setup(t)
			release := s.hold(t)
			req := keyed(s.req, "k-lost")
			id := assertAccepted(t, s.f.call(t, req))
			// What a process that died before it recorded the answer leaves.
			if _, err := s.f.st.Write.Exec(`UPDATE idempotency_keys SET answer = NULL`); err != nil {
				t.Fatal(err)
			}
			assertKeyRunning(t, s.f.call(t, req), id)
			release()
			if _, err := s.f.jobHub.Wait(testsupport.Context(t), id); err != nil {
				t.Fatal(err)
			}
			rec := s.f.call(t, req)
			if rec.Code != http.StatusOK || rec.Header().Get("Idempotency-Replayed") != "true" {
				t.Fatalf("the repeat: %d %s, want a replayed 200", rec.Code, rec.Body)
			}
			if a := answerStart(t, rec); a.JobID != id || a.StatusURL != "/api/jobs/"+id || a.Job == nil {
				t.Errorf("the repeat = %s, want jobId, statusUrl and job", rec.Body)
			}
			assertEmptyBut(t, rec)
		})
	}
}
