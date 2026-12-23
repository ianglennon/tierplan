// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/jobstore"
)

// oaSchema is the part of a parameter's schema the tests of the published limits read.
type oaSchema struct {
	Default any      `json:"default"`
	Minimum *float64 `json:"minimum"`
	Maximum *float64 `json:"maximum"`
}

// oaParameter is one parameter of an operation.
type oaParameter struct {
	Name        string   `json:"name"`
	In          string   `json:"in"`
	Description string   `json:"description"`
	Required    bool     `json:"required"`
	Schema      oaSchema `json:"schema"`
}

// oaOperation is the part of one operation the docs tests read: the operation's id, its description, its
// parameters, the credentials it accepts and the class of token that may call it (x-tierplan-token).
type oaOperation struct {
	OperationID string                `json:"operationId"`
	Summary     string                `json:"summary"`
	Description string                `json:"description"`
	Parameters  []oaParameter         `json:"parameters"`
	Security    []map[string][]string `json:"security"`
	TokenClass  string                `json:"x-tierplan-token"`
}

// oaDocument is the committed openapi.json, as far as the docs tests read it. Paths maps a path to its
// operations by lower-case method; Schemas holds each component schema as a raw map.
type oaDocument struct {
	Paths   map[string]map[string]oaOperation
	Schemas map[string]map[string]any
}

// oaMethods are the keys of a path item that hold an operation. Others, such as "parameters", do not.
var oaMethods = []string{"get", "put", "post", "delete", "options", "head", "patch", "trace"}

// openAPIDoc decodes the committed ../../openapi.json. The tests of this package run in internal/server.
func openAPIDoc(t *testing.T) oaDocument {
	t.Helper()
	b, err := os.ReadFile("../../openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Paths      map[string]map[string]json.RawMessage `json:"paths"`
		Components struct {
			Schemas map[string]map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatalf("openapi.json is not valid JSON: %v", err)
	}
	doc := oaDocument{Paths: map[string]map[string]oaOperation{}, Schemas: raw.Components.Schemas}
	for path, item := range raw.Paths {
		ops := map[string]oaOperation{}
		for _, m := range oaMethods {
			rawOp, ok := item[m]
			if !ok {
				continue
			}
			var op oaOperation
			if err := json.Unmarshal(rawOp, &op); err != nil {
				t.Fatalf("openapi.json: %s %s: %v", strings.ToUpper(m), path, err)
			}
			ops[m] = op
		}
		doc.Paths[path] = ops
	}
	return doc
}

// operation returns the operation at a path and lower-case method, and fails the test when there is none.
func (d oaDocument) operation(t *testing.T, path, method string) oaOperation {
	t.Helper()
	op, ok := d.Paths[path][method]
	if !ok {
		t.Fatalf("openapi.json has no %s %s", strings.ToUpper(method), path)
	}
	return op
}

// param returns the named parameter of an operation.
func (o oaOperation) param(name string) (oaParameter, bool) {
	for _, p := range o.Parameters {
		if p.Name == name {
			return p, true
		}
	}
	return oaParameter{}, false
}

// jobTimeoutRange is how the job route's description gives the bounds of its timeout parameter.
var jobTimeoutRange = regexp.MustCompile(`timeout seconds \((\d+) to (\d+) seconds, (\d+) when left out\)`)

// jobCount writes the number of ended jobs the record keeps as the published texts do, with a comma: it is at least 1,000.
func jobCount(n int) string { return fmt.Sprintf("%d,%03d", n/1000, n%1000) }

// The phrases of the job route's description that hold the limits of the record (D-04).
func jobKeptPhrase(d time.Duration) string  { return "for " + accessDays(d) + " after it ends" }
func jobCountPhrase(n int) string           { return "the " + jobCount(n) + " newest ended jobs" }
func jobFloorPhrase(d time.Duration) string { return "in the last " + guideWords(d) }

// checkJobLimits reports every way the text of the job route differs from the constants of the code: how
// long an ended job is kept, how many are kept and for how long none is dropped for that count, how many wait
// slots one caller has, and the minimum, maximum and default of its timeout parameter. It is empty when they agree.
func checkJobLimits(op oaOperation) []string {
	var bad []string
	for _, phrase := range []string{
		jobKeptPhrase(jobstore.Retention),
		jobCountPhrase(jobstore.MaxEnded),
		jobFloorPhrase(jobstore.MinRetention),
		fmt.Sprintf("holds one of your %d wait slots", api.DefaultMaxWaits),
	} {
		if !strings.Contains(op.Description, phrase) {
			bad = append(bad, fmt.Sprintf("the description does not say %q", phrase))
		}
	}

	m := jobTimeoutRange.FindStringSubmatch(op.Description)
	if m == nil {
		return append(bad, "the description does not give the timeout as (<min> to <max> seconds, <default> when left out)")
	}
	said := [3]float64{}
	for i := range said {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return append(bad, fmt.Sprintf("the description's timeout number %q is not a number", m[i+1]))
		}
		said[i] = float64(n)
	}
	p, ok := op.param("timeout")
	switch {
	case !ok:
		return append(bad, "the operation has no timeout parameter")
	case p.Schema.Minimum == nil || p.Schema.Maximum == nil:
		return append(bad, "the timeout parameter has no minimum or no maximum")
	}
	def, _ := p.Schema.Default.(float64)
	if got := [3]float64{*p.Schema.Minimum, *p.Schema.Maximum, def}; got != said {
		bad = append(bad, fmt.Sprintf("the timeout parameter has minimum %v, maximum %v and default %v; the description says %v, %v and %v",
			got[0], got[1], got[2], said[0], said[1], said[2]))
	}
	return bad
}

// TestOpenAPIJobLimitsMatchTheConstants: the published text of GET /api/jobs/{jobId} gives the retention, the
// number of jobs kept and the wait slots of the constants of the code, and the bounds of its timeout
// parameter are the numbers the description gives for them. Each way of drifting is tried and must be seen.
func TestOpenAPIJobLimitsMatchTheConstants(t *testing.T) {
	op := openAPIDoc(t).operation(t, "/api/jobs/{jobId}", "get")
	if op.OperationID != "getJob" {
		t.Fatalf("GET /api/jobs/{jobId} has operation id %q, want getJob", op.OperationID)
	}
	if bad := checkJobLimits(op); len(bad) != 0 {
		t.Fatalf("the job route's text differs from the code:\n%s", strings.Join(bad, "\n"))
	}

	// Known bad: one number changed at a time in a copy must be reported. A change of the text and a change
	// of the parameter's bounds are both tried.
	mutate := func(from, to string) oaOperation {
		c := op
		c.Description = strings.Replace(op.Description, from, to, 1)
		if c.Description == op.Description {
			t.Fatalf("the description has no %q to change", from)
		}
		return c
	}
	bound := func(f func(p *oaParameter)) oaOperation {
		c := op
		c.Parameters = append([]oaParameter(nil), op.Parameters...)
		for i := range c.Parameters {
			if c.Parameters[i].Name == "timeout" {
				f(&c.Parameters[i])
			}
		}
		return c
	}
	cases := map[string]oaOperation{
		"retention":      mutate(jobKeptPhrase(jobstore.Retention), jobKeptPhrase(jobstore.Retention+24*time.Hour)),
		"jobs kept":      mutate(jobCountPhrase(jobstore.MaxEnded), jobCountPhrase(jobstore.MaxEnded+1)),
		"count floor":    mutate(jobFloorPhrase(jobstore.MinRetention), jobFloorPhrase(jobstore.MinRetention-time.Hour)),
		"wait slots":     mutate(fmt.Sprintf("one of your %d wait slots", api.DefaultMaxWaits), fmt.Sprintf("one of your %d wait slots", api.DefaultMaxWaits+1)),
		"text minimum":   mutate("(1 to 50 seconds", "(2 to 50 seconds"),
		"text maximum":   mutate("to 50 seconds,", "to 51 seconds,"),
		"text default":   mutate("30 when left out", "31 when left out"),
		"schema maximum": bound(func(p *oaParameter) { v := *p.Schema.Maximum + 1; p.Schema.Maximum = &v }),
		"schema minimum": bound(func(p *oaParameter) { v := *p.Schema.Minimum + 1; p.Schema.Minimum = &v }),
		"schema default": bound(func(p *oaParameter) { p.Schema.Default = 31.0 }),
	}
	for name, bad := range cases {
		t.Run("known-bad/"+name, func(t *testing.T) {
			if got := checkJobLimits(bad); len(got) == 0 {
				t.Fatalf("a changed %s was not noticed", name)
			}
		})
	}
}
