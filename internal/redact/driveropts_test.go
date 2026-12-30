// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package redact_test

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/redact"
)

// The options of a volume driver can hold a share's password (a CIFS "o=...,password=..."), so every value of
// the options of a mount is withheld from a caller without secrets.reveal, as the volume pages withhold them.
// The option names stay.

const cifsOptions = "addr=nas,username=u,password=cifs-pw-1234"

func cifsMount(target, driver string, opts map[string]string) mount.Mount {
	return mount.Mount{
		Type: mount.TypeVolume, Source: "share", Target: target,
		VolumeOptions: &mount.VolumeOptions{
			Labels:       map[string]string{"team": "core"},
			DriverConfig: &mount.Driver{Name: driver, Options: opts},
		},
	}
}

func cifsOpts() map[string]string {
	return map[string]string{"type": "cifs", "o": cifsOptions, "device": "//nas/share"}
}

func mountsSpec(mounts ...mount.Mount) swarm.ServiceSpec {
	return specWith(func(cs *swarm.ContainerSpec, _ *swarm.TaskSpec) { cs.Mounts = mounts })
}

func optionsOf(t *testing.T, spec swarm.ServiceSpec, i int) map[string]string {
	t.Helper()
	return spec.TaskTemplate.ContainerSpec.Mounts[i].VolumeOptions.DriverConfig.Options
}

var hiddenOpts = map[string]string{"type": "<hidden>", "o": "<hidden>", "device": "<hidden>"}

func TestMaskServiceSpecHidesEveryVolumeDriverOptionValueAndWritesNothingIntoItsInput(t *testing.T) {
	in := mountsSpec(cifsMount("/data", "local", cifsOpts()), mount.Mount{Type: mount.TypeBind, Source: "/srv/a", Target: "/a"})
	got, masked := redact.MaskServiceSpec(in, false)
	if !masked || !maps.Equal(optionsOf(t, got, 0), hiddenOpts) {
		t.Fatalf("options = %v masked %v, want every value hidden", optionsOf(t, got, 0), masked)
	}
	m := got.TaskTemplate.ContainerSpec.Mounts
	if m[0].Source != "share" || m[0].VolumeOptions.DriverConfig.Name != "local" || m[0].VolumeOptions.Labels["team"] != "core" || m[1].Source != "/srv/a" {
		t.Errorf("mounts = %+v, want everything but the option values as it was", m)
	}
	if !maps.Equal(optionsOf(t, in, 0), cifsOpts()) {
		t.Errorf("the input was written into: %v", optionsOf(t, in, 0))
	}
}

func TestMaskServiceInspectHidesVolumeDriverOptionsInSpecAndPreviousSpec(t *testing.T) {
	raw := []byte(`{"ID":"x","Spec":{"TaskTemplate":{"ContainerSpec":{"Mounts":[{"Type":"volume","Target":"/d","VolumeOptions":{"DriverConfig":{"Name":"local","Options":{"o":"password=now-secret"}}}}]}}},` +
		`"PreviousSpec":{"TaskTemplate":{"ContainerSpec":{"Mounts":[{"Type":"volume","Target":"/d","VolumeOptions":{"DriverConfig":{"Options":{"o":"password=old-secret"}}}}]}}}}`)
	got, masked, err := redact.MaskServiceInspect(raw, false)
	if err != nil || !masked || strings.Contains(string(got), "secret") {
		t.Fatalf("masked %v err %v: %s", masked, err, got)
	}
	if strings.Count(string(got), `"o": "<hidden>"`) != 2 || !strings.Contains(string(got), `"Name": "local"`) {
		t.Errorf("want the names kept and both values replaced: %s", got)
	}
}

func TestMaskServiceInspectWithholdsAMountShapeTheEngineDoesNotSend(t *testing.T) {
	for name, mounts := range map[string]string{
		"mounts":         `"leak-me"`,
		"a mount":        `["leak-me"]`,
		"volume options": `[{"VolumeOptions":"leak-me"}]`,
		"driver config":  `[{"VolumeOptions":{"DriverConfig":"leak-me"}}]`,
		"options":        `[{"VolumeOptions":{"DriverConfig":{"Options":["leak-me"]}}}]`,
	} {
		t.Run(name, func(t *testing.T) {
			got, masked, err := redact.MaskServiceInspect([]byte(`{"Spec":{"TaskTemplate":{"ContainerSpec":{"Mounts":`+mounts+`}}}}`), false)
			if err != nil || !masked || strings.Contains(string(got), "leak-me") {
				t.Errorf("masked %v err %v: %s", masked, err, got)
			}
		})
	}
}

func TestMaskContainerInspectHidesTheVolumeDriverOptionsOfItsMounts(t *testing.T) {
	raw := []byte(`{"Id":"c","HostConfig":{"Mounts":[{"Type":"volume","Source":"share","Target":"/d","VolumeOptions":{"DriverConfig":{"Name":"local","Options":{"o":"password=ctr-secret","device":"//nas/s"}}}}]},"Mounts":[{"Type":"volume","Name":"share"}]}`)
	got, masked, err := redact.MaskContainerInspect(raw, false)
	if err != nil || !masked || strings.Contains(string(got), "ctr-secret") || strings.Contains(string(got), "//nas/s") {
		t.Fatalf("masked %v err %v: %s", masked, err, got)
	}
	for _, want := range []string{`"o": "<hidden>"`, `"device": "<hidden>"`, `"Name": "share"`, `"Name": "local"`} {
		if !strings.Contains(string(got), want) {
			t.Errorf("lacks %s: %s", want, got)
		}
	}
	for name, mounts := range map[string]string{"mounts": `"leak-me"`, "a mount": `["leak-me"]`, "options": `[{"VolumeOptions":{"DriverConfig":{"Options":"leak-me"}}}]`} {
		got, masked, err := redact.MaskContainerInspect([]byte(`{"HostConfig":{"Mounts":`+mounts+`}}`), false)
		if err != nil || !masked || strings.Contains(string(got), "leak-me") {
			t.Errorf("%s: masked %v err %v: %s", name, masked, err, got)
		}
	}
}

func TestMergeMaskedSpecKeepsHiddenDriverOptionsOfTheMountWithTheSameTarget(t *testing.T) {
	current := mountsSpec(cifsMount("/other", "local", map[string]string{"o": "other-value"}), cifsMount("/data", "local", cifsOpts()))
	// The caller reordered the mounts, typed one option, left two and renamed the volume.
	sub := mountsSpec(cifsMount("/data", "local", map[string]string{"type": "<hidden>", "o": "addr=new", "device": "<hidden>"}))
	sub.TaskTemplate.ContainerSpec.Mounts[0].Source = "share2"
	got, err := redact.MergeMaskedSpec(current, sub, false)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"type": "cifs", "o": "addr=new", "device": "//nas/share"}
	if !maps.Equal(optionsOf(t, got, 0), want) || got.TaskTemplate.ContainerSpec.Mounts[0].Source != "share2" {
		t.Errorf("merged = %+v, want %v", got.TaskTemplate.ContainerSpec.Mounts[0], want)
	}
	if optionsOf(t, sub, 0)["type"] != "<hidden>" || !maps.Equal(optionsOf(t, current, 1), cifsOpts()) {
		t.Error("an input was written into")
	}
	// An option taken out is gone, a removed mount is removed.
	for name, s := range map[string]swarm.ServiceSpec{
		"an option removed": mountsSpec(cifsMount("/data", "local", map[string]string{"o": "<hidden>"})),
		"the mount removed": mountsSpec(),
	} {
		got, err := redact.MergeMaskedSpec(current, s, false)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if name == "an option removed" && !maps.Equal(optionsOf(t, got, 0), map[string]string{"o": cifsOptions}) {
			t.Errorf("%s: %v", name, optionsOf(t, got, 0))
		}
	}
}

func TestMergeMaskedSpecAHiddenDriverOptionWithNothingBehindItIsRefusedWithItsPath(t *testing.T) {
	current := mountsSpec(cifsMount("/data", "local", cifsOpts()))
	hidden := func() map[string]string { return map[string]string{"o": "<hidden>"} }
	const path = "TaskTemplate.ContainerSpec.Mounts[/data].VolumeOptions.DriverConfig.Options[o]"
	cases := []struct {
		name    string
		current swarm.ServiceSpec
		sub     swarm.ServiceSpec
		path    string
		err     error
	}{
		{"the driver changed", current, mountsSpec(cifsMount("/data", "other", hidden())), path, redact.ErrPlaceholderUnmatched},
		{"the driver left out", current, mountsSpec(cifsMount("/data", "", hidden())), path, redact.ErrPlaceholderUnmatched},
		{"the target changed", current, mountsSpec(cifsMount("/new", "local", hidden())), strings.Replace(path, "/data", "/new", 1), redact.ErrPlaceholderUnmatched},
		{"an option the mount does not have", current, mountsSpec(cifsMount("/data", "local", map[string]string{"x": "<hidden>"})), strings.Replace(path, "[o]", "[x]", 1), redact.ErrPlaceholderUnmatched},
		{"a new service", swarm.ServiceSpec{}, mountsSpec(cifsMount("/data", "local", hidden())), path, redact.ErrPlaceholderUnmatched},
		{"two mounts of one target in the spec", current, mountsSpec(cifsMount("/data", "local", hidden()), cifsMount("/data", "local", hidden())), path, redact.ErrPlaceholderUnmatched},
		{"two mounts of one target now", mountsSpec(cifsMount("/data", "local", cifsOpts()), cifsMount("/data", "local", cifsOpts())), mountsSpec(cifsMount("/data", "local", hidden())), path, redact.ErrPlaceholderUnmatched},
		// The placeholder inside a longer value would be sent to Docker as it stands: it is never a value.
		{"a placeholder with text around it", current, mountsSpec(cifsMount("/data", "local", map[string]string{"o": "<hidden>,ro"})), path, redact.ErrPlaceholderReserved},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := redact.MergeMaskedSpec(tc.current, tc.sub, false)
			var pe *redact.PlaceholderError
			if !errors.As(err, &pe) || !errors.Is(err, tc.err) || pe.Path != tc.path {
				t.Fatalf("err = %v, want %v at %s (merged %+v)", err, tc.err, tc.path, got)
			}
			if strings.Contains(err.Error(), "cifs-pw") {
				t.Errorf("the error carries the value: %v", err)
			}
		})
	}
}

func TestMergeMaskedSpecWithRevealAHiddenDriverOptionIsReserved(t *testing.T) {
	for _, v := range []string{"<hidden>", "password=<hidden>"} {
		_, err := redact.MergeMaskedSpec(swarm.ServiceSpec{}, mountsSpec(cifsMount("/data", "local", map[string]string{"o": v})), true)
		if !errors.Is(err, redact.ErrPlaceholderReserved) {
			t.Errorf("%q: err = %v, want reserved", v, err)
		}
	}
}
