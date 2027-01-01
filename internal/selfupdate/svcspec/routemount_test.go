// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package svcspec_test

import (
	"testing"

	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
)

// Newer kernels refuse a bind mount of the host's route file (CVE-2026-99841), so the switch leaves it out of the
// service. Only that exact source goes.

const (
	dataEntry      = `{"Source":"d","Target":"/data","Type":"volume"}`
	directoryEntry = `{"ReadOnly":true,"Source":"/proc/1/net","Target":"/host/net","Type":"bind"}`
	routeEntry     = `{"ReadOnly":true,"Source":"/proc/1/net/route","Target":"/host/route","Type":"bind"}`
)

// serviceWith is a spec of the image whose container spec has mounts, written as encode writes it.
func serviceWith(image, mounts, update string) string {
	return `{"Mode":{"Replicated":{"Replicas":1}},"Name":"tp","TaskTemplate":{"ContainerSpec":{"Image":"` + image + `"` + mounts +
		`}}` + update + `}`
}

const switched = `,"UpdateConfig":{"FailureAction":"pause","Order":"stop-first","Parallelism":1}`

func TestForwardLeavesRouteMountOut(t *testing.T) {
	for name, c := range map[string]struct{ mounts, want string }{
		"the route file": {
			`,"Mounts":[` + dataEntry + `,` + routeEntry + `]`, `,"Mounts":[` + dataEntry + `]`,
		},
		"at another target": {
			`,"Mounts":[{"Source":"/proc/1/net/route","Target":"/elsewhere","Type":"bind"},` + dataEntry + `]`,
			`,"Mounts":[` + dataEntry + `]`,
		},
		"the route file beside the directory": {
			`,"Mounts":[` + dataEntry + `,` + routeEntry + `,` + directoryEntry + `]`,
			`,"Mounts":[` + dataEntry + `,` + directoryEntry + `]`,
		},
		"the route file alone": {`,"Mounts":[` + routeEntry + `]`, `,"Mounts":[]`},
		// As the engine gave it before the change: byte for byte.
		"without it": {
			`,"Mounts":[` + dataEntry + `,` + directoryEntry + `]`, `,"Mounts":[` + dataEntry + `,` + directoryEntry + `]`,
		},
		"no mounts": {``, ``},
		"a volume of that name": {
			`,"Mounts":[{"Source":"/proc/1/net/route","Target":"/x","Type":"volume"}]`,
			`,"Mounts":[{"Source":"/proc/1/net/route","Target":"/x","Type":"volume"}]`,
		},
		"a path below it": {
			`,"Mounts":[{"Source":"/proc/1/net/route/","Target":"/x","Type":"bind"}]`,
			`,"Mounts":[{"Source":"/proc/1/net/route/","Target":"/x","Type":"bind"}]`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := svcspec.Forward([]byte(serviceWith("a", c.mounts, "")), "b")
			if err != nil {
				t.Fatal(err)
			}
			if want := serviceWith("b", c.want, switched); string(got) != want {
				t.Errorf("Forward\n%s\nwant\n%s", got, want)
			}
		})
	}
}

func TestHasRouteMount(t *testing.T) {
	for mounts, want := range map[string]bool{
		`,"Mounts":[` + dataEntry + `,` + routeEntry + `]`:     true,
		`,"Mounts":[` + dataEntry + `,` + directoryEntry + `]`: false,
		``: false,
	} {
		if got := svcspec.HasRouteMount([]byte(serviceWith("a", mounts, ""))); got != want {
			t.Errorf("%q: %t", mounts, got)
		}
	}
	if svcspec.HasRouteMount([]byte(`[1]`)) {
		t.Error("what cannot be read has no mount")
	}
}

// The plan's fingerprint is made of the spec with the mount, and every later place of the update has a spec without it:
// the two have to be the same, also where swarm leaves an emptied list out.
func TestFingerprintLeavesRouteMountOut(t *testing.T) {
	of := func(mounts string) string {
		t.Helper()
		got, err := svcspec.Fingerprint([]byte(serviceWith("a", mounts, "")))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	without := `,"Mounts":[` + dataEntry + `,` + directoryEntry + `]`
	if of(`,"Mounts":[`+dataEntry+`,`+routeEntry+`,`+directoryEntry+`]`) != of(without) {
		t.Error("the route mount is part of the fingerprint")
	}
	if of(`,"Mounts":[`+routeEntry+`]`) != of(``) || of(`,"Mounts":[]`) != of(``) {
		t.Error("an emptied list is not the same as none")
	}
	// The other mounts are compared as strictly as before.
	for name, mounts := range map[string]string{
		"no directory":       `,"Mounts":[` + dataEntry + `]`,
		"no data":            `,"Mounts":[` + directoryEntry + `]`,
		"the directory gone": `,"Mounts":[` + dataEntry + `,{"Source":"/proc/1","Target":"/host/net","Type":"bind"}]`,
	} {
		if of(mounts) == of(without) {
			t.Errorf("%s: the same fingerprint", name)
		}
	}
	// What this spec, which has no route mount, gave before the mount was ever left out.
	want := "99896406f7adda4427a474d86c8c812a9040e668c2093ff8894f4d2e2d02f209"
	got, err := svcspec.Fingerprint([]byte(serviceWith("a",
		`,"Mounts":[{"Type":"volume","Source":"d","Target":"/data"},{"Type":"bind","Source":"/proc/1/net","Target":"/host/net","ReadOnly":true}]`, "")))
	if err != nil || got != want {
		t.Errorf("fingerprint %s, %v", got, err)
	}
}
