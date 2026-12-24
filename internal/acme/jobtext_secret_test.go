// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package acme

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/acme/dns"
	"github.com/ianglennon/tierplan/internal/jobs"
)

// A job's items are stored for a week (D-46). The CA and the DNS provider answer in their own words, which the ledger keeps
// for an administrator. Here those words carry the provider's token and a made-up secret, and no item may hold either.

const jobTextSecret = "made-up-acme-secret-2b8e5f4a" //nolint:gosec // G101: a made-up value, so a test can prove it never reaches a job

func TestJobTextHoldsNoSecret(t *testing.T) {
	words := "request refused: Authorization: Bearer " + dnsToken + " secret=" + jobTextSecret
	provider := func(op string) error {
		return &dns.Error{Provider: "fake", Op: op, Class: dns.ClassUnavailable, Err: errors.New(words)}
	}
	// reached is what tells that the injected failure was met: the step it ended, and the code on that step.
	type scenario struct {
		setup      func(e *dnsEnv)
		step, code string
	}
	for name, tc := range map[string]scenario{
		"the CA's problem document": {func(e *dnsEnv) {
			e.fake.FailValidation(testHost, acmetest.Problem{Type: "connection", Detail: words})
		}, StepValidate, ClassValidationTXT},
		"the DNS provider fails the zone lookup":   {func(e *dnsEnv) { e.prov.FailZone(provider("find zone")) }, StepChallenge, dns.ClassUnavailable},
		"the DNS provider fails to write a record": {func(e *dnsEnv) { e.prov.FailCreate(provider("create record")) }, StepChallenge, dns.ClassUnavailable},
		// An error of a kind the run does not know keeps its own words, which then go to the ledger.
		"the DNS provider answers an unknown error": {func(e *dnsEnv) { e.prov.FailCreate(errors.New(words)) }, StepChallenge, ClassInternal},
		"the DNS provider fails to delete a record": {func(e *dnsEnv) { e.prov.FailDelete(-1, provider("delete record")) }, StepCleanup, "left_over"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newDNSEnv(t, ChallengeDNS01)
			tc.setup(e)

			job := e.issue()

			raw, err := json.Marshal(job.Items)
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{dnsToken, jobTextSecret} {
				if strings.Contains(string(raw), secret) {
					t.Errorf("an item holds %q: %s", secret, raw)
				}
			}
			it := itemsOf(job)[tc.step]
			if it.Code != tc.code || it.Message == "" {
				t.Errorf("step %s = %+v, want it to carry %s and TierPlan's sentence: the failure was not met", tc.step, it, tc.code)
			}
			// A record that cannot be deleted leaves the run green: only its clean-up step tells.
			if tc.step != StepCleanup && it.State != jobs.ItemFailed {
				t.Errorf("step %s is %s, want failed", tc.step, it.State)
			}
			for _, it := range job.Items {
				if it.Detail != "" {
					t.Errorf("item %s has a detail, and a certificate run sets none: %q", it.ID, it.Detail)
				}
			}
		})
	}
}
