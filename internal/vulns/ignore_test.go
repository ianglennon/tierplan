// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulns

import (
	"testing"
	"time"
)

var (
	igNow  = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	igRepo = []string{"docker.io/library/nginx"}
)

func matchID(t *testing.T, ignores []Ignore, env, vuln, pkg string, repos []string, now time.Time) string {
	t.Helper()
	m := NewIgnoreSet(ignores, env, now).Match(vuln, pkg, repos)
	if m == nil {
		return ""
	}
	return m.ID
}

func TestIgnoreMatchScopeMatrix(t *testing.T) {
	cases := []struct {
		name string
		ig   Ignore
		want bool
	}{
		{"this env, this repo", Ignore{ID: "a", VulnID: "CVE-1", EnvID: "e1", Repository: "docker.io/library/nginx"}, true},
		{"this env, all images", Ignore{ID: "a", VulnID: "CVE-1", EnvID: "e1"}, true},
		{"all envs, this repo", Ignore{ID: "a", VulnID: "CVE-1", Repository: "docker.io/library/nginx"}, true},
		{"all envs, all images", Ignore{ID: "a", VulnID: "CVE-1"}, true},
		{"another env never matches", Ignore{ID: "a", VulnID: "CVE-1", EnvID: "e2"}, false},
		{"another env and this repo never matches", Ignore{ID: "a", VulnID: "CVE-1", EnvID: "e2", Repository: "docker.io/library/nginx"}, false},
		{"another repository", Ignore{ID: "a", VulnID: "CVE-1", Repository: "docker.io/library/redis"}, false},
		{"another vulnerability", Ignore{ID: "a", VulnID: "CVE-2"}, false},
	}
	for _, c := range cases {
		got := matchID(t, []Ignore{c.ig}, "e1", "CVE-1", "openssl", igRepo, igNow) != ""
		if got != c.want {
			t.Errorf("%s: matched = %v, want %v", c.name, got, c.want)
		}
	}

	two := []string{"docker.io/library/nginx", "ghcr.io/acme/nginx"}
	for _, repo := range two {
		if matchID(t, []Ignore{{ID: "a", VulnID: "CVE-1", Repository: repo}}, "e1", "CVE-1", "openssl", two, igNow) != "a" {
			t.Errorf("an ignore of %s should match an image held under both", repo)
		}
	}
}

func TestIgnoreMatchPackage(t *testing.T) {
	anyPkg := Ignore{ID: "any", VulnID: "CVE-1"}
	if matchID(t, []Ignore{anyPkg}, "e1", "CVE-1", "libssl3", nil, igNow) != "any" {
		t.Error("an empty Pkg should match any package")
	}
	pkg := Ignore{ID: "pkg", VulnID: "CVE-1", Pkg: "openssl"}
	if matchID(t, []Ignore{pkg}, "e1", "CVE-1", "openssl", nil, igNow) != "pkg" {
		t.Error("Pkg openssl should match openssl")
	}
	if matchID(t, []Ignore{pkg}, "e1", "CVE-1", "libssl3", nil, igNow) != "" {
		t.Error("Pkg openssl should not match libssl3")
	}
}

func TestIgnoreMatchIDCase(t *testing.T) {
	ig := Ignore{ID: "a", VulnID: "GHSA-8R8J-XVFJ-36F9"}
	if matchID(t, []Ignore{ig}, "e1", "GHSA-8r8j-xvfj-36f9", "x", nil, igNow) != "a" {
		t.Error("the ID should match ignoring case")
	}
}

func TestIgnoreMatchSpecificity(t *testing.T) {
	both := Ignore{ID: "d-both", VulnID: "CVE-1", Pkg: "openssl", Repository: "docker.io/library/nginx"}
	repo := Ignore{ID: "c-repo", VulnID: "CVE-1", Repository: "docker.io/library/nginx"}
	pkg := Ignore{ID: "b-pkg", VulnID: "CVE-1", Pkg: "openssl"}
	none := Ignore{ID: "a-none", VulnID: "CVE-1"}

	steps := []struct {
		set  []Ignore
		want string
	}{
		{[]Ignore{none, pkg, repo, both}, "d-both"},
		{[]Ignore{none, pkg, repo}, "c-repo"},
		{[]Ignore{none, pkg}, "b-pkg"},
		{[]Ignore{none}, "a-none"},
	}
	for _, s := range steps {
		if got := matchID(t, s.set, "e1", "CVE-1", "openssl", igRepo, igNow); got != s.want {
			t.Errorf("set of %d: got %q, want %q", len(s.set), got, s.want)
		}
	}

	allEnv := Ignore{ID: "a-all", VulnID: "CVE-1"}
	env := Ignore{ID: "z-env", VulnID: "CVE-1", EnvID: "e1"}
	if got := matchID(t, []Ignore{allEnv, env}, "e1", "CVE-1", "openssl", igRepo, igNow); got != "z-env" {
		t.Errorf("env vs all: got %q, want z-env", got)
	}

	x := Ignore{ID: "b", VulnID: "CVE-1", EnvID: "e1"}
	y := Ignore{ID: "a", VulnID: "CVE-1", EnvID: "e1"}
	if got := matchID(t, []Ignore{x, y}, "e1", "CVE-1", "openssl", igRepo, igNow); got != "a" {
		t.Errorf("tie: got %q, want the lower ID a", got)
	}
}

func TestIgnoreMatchExpiry(t *testing.T) {
	at := igNow
	ig := Ignore{ID: "a", VulnID: "CVE-1", ExpiresAt: at}
	if matchID(t, []Ignore{ig}, "e1", "CVE-1", "x", nil, at.Add(-time.Nanosecond)) != "a" {
		t.Error("should match just before ExpiresAt")
	}
	if matchID(t, []Ignore{ig}, "e1", "CVE-1", "x", nil, at) != "" {
		t.Error("should not match at ExpiresAt")
	}
	forever := Ignore{ID: "b", VulnID: "CVE-1"}
	if matchID(t, []Ignore{forever}, "e1", "CVE-1", "x", nil, at.AddDate(100, 0, 0)) != "b" {
		t.Error("an ignore with no expiry should match at any time")
	}
}

func TestIgnoreMatchEmpty(t *testing.T) {
	if (IgnoreSet{}).Match("CVE-1", "x", igRepo) != nil {
		t.Error("the zero set should match nothing")
	}
	if NewIgnoreSet(nil, "e1", igNow).Match("CVE-1", "x", igRepo) != nil {
		t.Error("an empty set should match nothing")
	}
	scoped := Ignore{ID: "r", VulnID: "CVE-1", Repository: "docker.io/library/nginx"}
	all := Ignore{ID: "all", VulnID: "CVE-1"}
	if got := matchID(t, []Ignore{scoped, all}, "e1", "CVE-1", "x", nil, igNow); got != "all" {
		t.Errorf("image with no repositories: got %q, want all", got)
	}
	if got := matchID(t, []Ignore{scoped}, "e1", "CVE-1", "x", nil, igNow); got != "" {
		t.Errorf("image with no repositories and a scoped ignore: got %q, want none", got)
	}
}

func TestIgnoreMatchReturnsCopy(t *testing.T) {
	set := NewIgnoreSet([]Ignore{{ID: "a", VulnID: "CVE-1"}}, "e1", igNow)
	m := set.Match("CVE-1", "x", nil)
	m.ID = "changed"
	if got := set.Match("CVE-1", "x", nil); got == nil || got.ID != "a" {
		t.Errorf("the set was changed through a returned ignore: %+v", got)
	}
}
