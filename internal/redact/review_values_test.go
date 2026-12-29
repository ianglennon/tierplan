// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package redact

import (
	"errors"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"
)

// A pair that stands behind the name of a secret and a colon is hidden whole: quotes, a semicolon or spaces in its value
// do not leave the rest of it in the line.
func TestMaskLogLinePairAfterASecretsName(t *testing.T) {
	for _, line := range []string{
		`auth=secret: token='SEKRET123'`,
		`auth=password: token=s3cr3t;SEKRET99`,
		`token=secret: password="a b SEKRET d"`,
		`password=key: api_key="k-SEKRET"`,
		`password: token="SEKRET345"`,
		`password: user=SEKRET,token=SEKRET`,
	} {
		if got, masked := MaskLogLine(line, nil); !masked || strings.Contains(got, "SEKRET") {
			t.Errorf("MaskLogLine(%q) = %q, masked %v", line, got, masked)
		}
	}
	const plain = `mount: type=nfs addr=10.0.0.5`
	if got, masked := MaskLogLine(plain, nil); masked || got != plain {
		t.Errorf("MaskLogLine(%q) = %q, masked %v", plain, got, masked)
	}
}

func volumeSpec(mounts ...mount.Mount) swarm.ServiceSpec {
	return swarm.ServiceSpec{TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Mounts: mounts}}}
}

func volumeAt(source, target string, options map[string]string) mount.Mount {
	return mount.Mount{Type: mount.TypeVolume, Source: source, Target: target,
		VolumeOptions: &mount.VolumeOptions{DriverConfig: &mount.Driver{Name: "local", Options: options}}}
}

// A cifs password writes a comma doubled. An error that quotes the options shows no part of it, and still the next option.
func TestScrubServiceTextDoubledComma(t *testing.T) {
	for _, password := range []string{"Abcd,,SEKRET76", "ab,,SEKRET76", "Abcd,,SEKRET=76", "Abcd,,SEK,,RET=76"} {
		o := "addr=10.0.0.5,password=" + password + ",vers=3.0"
		got := ScrubServiceText("mount failed: "+o, volumeSpec(volumeAt("v", "/data", map[string]string{"o": o})))
		if strings.Contains(got, "SEK") || strings.Contains(got, "RET") || strings.Contains(got, "76") {
			t.Errorf("password %q: %q", password, got)
		}
		if !strings.Contains(got, "addr=10.0.0.5") || !strings.Contains(got, "vers=3.0") {
			t.Errorf("password %q: an option that is no secret went too: %q", password, got)
		}
	}
}

// A volume that is moved to the destination of another mount never gets that mount's hidden options: the new volume would
// be made on the other's share.
func TestMergeMaskedSpecVolumeMovedToAnotherMount(t *testing.T) {
	hidden := map[string]string{"device": Placeholder}
	current := volumeSpec(
		volumeAt("retired", "/data", map[string]string{"device": ":/exports/retired"}),
		volumeAt("fresh", "/staging", map[string]string{"device": ":/exports/fresh"}))
	for name, submitted := range map[string]swarm.ServiceSpec{
		"moved":   volumeSpec(volumeAt("fresh", "/data", hidden)),
		"swapped": volumeSpec(volumeAt("fresh", "/data", hidden), volumeAt("retired", "/staging", hidden)),
	} {
		if _, err := MergeMaskedSpec(current, submitted, false); !errors.Is(err, ErrPlaceholderUnmatched) {
			t.Errorf("%s: error = %v, want ErrPlaceholderUnmatched", name, err)
		}
	}
	got, err := MergeMaskedSpec(current, volumeSpec(volumeAt("fresh", "/staging", hidden)), false)
	if err != nil {
		t.Fatal(err)
	}
	if v := got.TaskTemplate.ContainerSpec.Mounts[0].VolumeOptions.DriverConfig.Options["device"]; v != ":/exports/fresh" {
		t.Errorf("a mount left in its place got %q", v)
	}
}
