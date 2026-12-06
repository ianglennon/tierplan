// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/vulndb"
)

func TestSettingsDefaultsOnAnEmptyTable(t *testing.T) {
	st := storetest.New(t)
	got, err := vulndb.LoadSettings(context.Background(), st.RQ)
	if err != nil {
		t.Fatal(err)
	}
	want := vulndb.Settings{Interval: 6 * time.Hour, RateCeiling: 4 << 20, Concurrency: 2, Upstream: ""}
	if got != want {
		t.Fatalf("LoadSettings = %+v, want %+v", got, want)
	}
	if vulndb.DefaultSettings() != want {
		t.Fatalf("DefaultSettings = %+v, want %+v", vulndb.DefaultSettings(), want)
	}
	if err := vulndb.Validate(got); err != nil {
		t.Fatalf("the defaults must validate: %v", err)
	}
}

func TestSettingsValidate(t *testing.T) {
	with := func(f func(*vulndb.Settings)) vulndb.Settings {
		s := vulndb.DefaultSettings()
		f(&s)
		return s
	}
	cases := []struct {
		name  string
		s     vulndb.Settings
		field string // "" means valid
	}{
		{"interval 59 min", with(func(s *vulndb.Settings) { s.Interval = 59 * time.Minute }), "interval"},
		{"interval 60 min", with(func(s *vulndb.Settings) { s.Interval = 60 * time.Minute }), ""},
		{"interval 10080 min", with(func(s *vulndb.Settings) { s.Interval = 10080 * time.Minute }), ""},
		{"interval 10081 min", with(func(s *vulndb.Settings) { s.Interval = 10081 * time.Minute }), "interval"},
		{"interval not whole minutes", with(func(s *vulndb.Settings) { s.Interval = 61*time.Minute + time.Second }), "interval"},
		{"ceiling 0", with(func(s *vulndb.Settings) { s.RateCeiling = 0 }), "rate ceiling"},
		{"ceiling 1 MiB", with(func(s *vulndb.Settings) { s.RateCeiling = 1 << 20 }), ""},
		{"ceiling 32 MiB", with(func(s *vulndb.Settings) { s.RateCeiling = 32 << 20 }), ""},
		{"ceiling 33 MiB", with(func(s *vulndb.Settings) { s.RateCeiling = 33 << 20 }), "rate ceiling"},
		{"ceiling not whole MiB", with(func(s *vulndb.Settings) { s.RateCeiling = 1<<20 + 1 }), "rate ceiling"},
		{"concurrency 0", with(func(s *vulndb.Settings) { s.Concurrency = 0 }), "concurrency"},
		{"concurrency 1", with(func(s *vulndb.Settings) { s.Concurrency = 1 }), ""},
		{"concurrency 8", with(func(s *vulndb.Settings) { s.Concurrency = 8 }), ""},
		{"concurrency 9", with(func(s *vulndb.Settings) { s.Concurrency = 9 }), "concurrency"},
		{"upstream empty", with(func(s *vulndb.Settings) { s.Upstream = "" }), ""},
		{"upstream with a port", with(func(s *vulndb.Settings) { s.Upstream = "registry.internal:5000/mirror/trivy-db" }), ""},
		{"upstream ghcr", with(func(s *vulndb.Settings) { s.Upstream = "ghcr.io/aquasecurity/trivy-db" }), ""},
		{"upstream localhost", with(func(s *vulndb.Settings) { s.Upstream = "localhost/trivy-db" }), ""},
		{"upstream no host", with(func(s *vulndb.Settings) { s.Upstream = "trivy-db" }), "upstream"},
		{"upstream hub path no host", with(func(s *vulndb.Settings) { s.Upstream = "aquasec/trivy-db" }), "upstream"},
		{"upstream tag", with(func(s *vulndb.Settings) { s.Upstream = "ghcr.io/aquasecurity/trivy-db:2" }), "upstream"},
		{"upstream digest", with(func(s *vulndb.Settings) {
			s.Upstream = "ghcr.io/aquasecurity/trivy-db@sha256:" + strings.Repeat("a", 64)
		}), "upstream"},
		{"upstream tag and digest", with(func(s *vulndb.Settings) {
			s.Upstream = "ghcr.io/aquasecurity/trivy-db:2@sha256:" + strings.Repeat("a", 64)
		}), "upstream"},
		{"upstream with a scheme", with(func(s *vulndb.Settings) { s.Upstream = "https://ghcr.io/aquasecurity/trivy-db" }), "upstream"},
		{"upstream upper case", with(func(s *vulndb.Settings) { s.Upstream = "ghcr.io/Aqua/trivy-db" }), "upstream"},
		{"upstream with a space", with(func(s *vulndb.Settings) { s.Upstream = "ghcr.io/aqua/trivy db" }), "upstream"},
		{"upstream with a credential", with(func(s *vulndb.Settings) { s.Upstream = "user:pw@ghcr.io/aqua/trivy-db" }), "upstream"},
		{"upstream too long", with(func(s *vulndb.Settings) {
			s.Upstream = "ghcr.io/" + strings.Repeat("a", vulndb.MaxUpstreamLen)
		}), "upstream"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := vulndb.Validate(c.s)
			if c.field == "" {
				if err != nil {
					t.Fatalf("Validate = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate = nil, want an error naming %q", c.field)
			}
			if !strings.Contains(err.Error(), c.field) {
				t.Fatalf("error %q does not name the field %q", err, c.field)
			}
		})
	}
}

func TestSettingsSaveThenLoadRoundTrips(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t)
	want := vulndb.Settings{
		Interval: 90 * time.Minute, RateCeiling: 16 << 20, Concurrency: 5,
		Upstream: "registry.internal:5000/mirror/trivy-db",
	}
	if err := vulndb.SaveSettings(ctx, st.Q, want); err != nil {
		t.Fatal(err)
	}
	got, err := vulndb.LoadSettings(ctx, st.RQ)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("LoadSettings = %+v, want %+v", got, want)
	}
	// Clearing the upstream stores the empty string and reads back empty.
	want.Upstream = ""
	if err := vulndb.SaveSettings(ctx, st.Q, want); err != nil {
		t.Fatal(err)
	}
	if got, _ = vulndb.LoadSettings(ctx, st.RQ); got != want {
		t.Fatalf("after clearing the upstream LoadSettings = %+v, want %+v", got, want)
	}
}

func TestSettingsSaveRefusesBeforeStoringAnything(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t)
	bad := vulndb.DefaultSettings()
	bad.Concurrency = 9
	bad.Interval = 2 * time.Hour // a valid change that must not be stored beside the refused one
	if err := vulndb.SaveSettings(ctx, st.Q, bad); err == nil {
		t.Fatal("SaveSettings accepted an out-of-range concurrency")
	}
	for _, k := range []string{vulndb.SettingInterval, vulndb.SettingRateCeiling, vulndb.SettingConcurrency, vulndb.SettingUpstream} {
		if _, err := st.RQ.GetSetting(ctx, k); err == nil {
			t.Errorf("a refused save stored %s", k)
		}
	}
}

func TestSettingsMalformedStoredValueReadsAsTheDefault(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t)
	for k, v := range map[string]string{
		vulndb.SettingInterval:    "soon",
		vulndb.SettingRateCeiling: "99999",
		vulndb.SettingConcurrency: "0",
		vulndb.SettingUpstream:    "ghcr.io/aqua/trivy-db:2",
	} {
		if err := st.Q.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: k, Value: v, UpdatedAt: 1}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := vulndb.LoadSettings(ctx, st.RQ)
	if err != nil {
		t.Fatal(err)
	}
	if got != vulndb.DefaultSettings() {
		t.Fatalf("LoadSettings = %+v, want the defaults %+v", got, vulndb.DefaultSettings())
	}
}

func TestSettingsKeysArePinned(t *testing.T) {
	for got, want := range map[string]string{
		vulndb.SettingInterval:    "vulndb_interval_minutes",
		vulndb.SettingRateCeiling: "vulndb_rate_ceiling_mib",
		vulndb.SettingConcurrency: "vulndb_concurrency",
		vulndb.SettingUpstream:    "vulndb_upstream",
	} {
		if got != want {
			t.Errorf("key = %q, want %q", got, want)
		}
	}
}
