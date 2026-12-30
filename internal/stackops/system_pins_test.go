// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stacks"
)

// The image of the system project as it was written, and the two forms a pin of it takes.
const (
	pinnedRepository = "ghcr.io/example/tierplan-ingress"
	pinnedWritten    = pinnedRepository + ":1.2.2"
)

var (
	pinnedDigest  = "sha256:" + strings.Repeat("a", 64)
	pinnedImageID = "sha256:" + strings.Repeat("b", 64)
)

// imagePulls are the pulls the fake engine was asked for.
func imagePulls(r *swarmRig) []string {
	var out []string
	for _, w := range r.fake.Writes() {
		if strings.Contains(w, "/images/create") {
			out = append(out, w)
		}
	}
	return out
}

// TestDeploySystemPins: a caller that knows the image gets that image and no other. No registry is asked what a tag means
// now, what the host holds is not pulled, an image ID is never pulled, and pins that do not fit the project are refused
// before anything is written.
func TestDeploySystemPins(t *testing.T) {
	t.Parallel()

	deploy := func(t *testing.T, pins map[string]string, images ...dockertest.FakeImage) (*swarmRig, *upStandIn, stackops.DeployResult, jobs.Job) {
		t.Helper()
		rig := systemRig(t, func(c *dockertest.FakeConfig) { c.Images = images })
		up := &upStandIn{}
		rig.deps.Up = up.up
		project := systemProject()
		svc := project.Services[ingress.ProxyComposeService]
		svc.Image = pinnedWritten
		project.Services[ingress.ProxyComposeService] = svc
		res, job := rig.deploySystem(t, stackops.SystemDeployInput{
			Project: project, Network: "ingress", Prefix: 24, NoWait: true, Pins: pins,
		})
		return rig, up, res, job
	}

	// sent holds the project the SDK was handed to the pin, with the label of the text the caller's project had, and the
	// registry to having been asked nothing.
	sent := func(t *testing.T, rig *swarmRig, up *upStandIn, res stackops.DeployResult, job jobs.Job, pin string) {
		t.Helper()
		if !res.OK() || up.calls != 1 {
			t.Fatalf("result %+v %v, the up ran %d times", res, itemStates(job), up.calls)
		}
		svc := up.project.Services[ingress.ProxyComposeService]
		if svc.Image != pin {
			t.Errorf("the project was brought up with %q, want %q", svc.Image, pin)
		}
		if got := svc.CustomLabels[stacks.LabelStackImage]; got != pinnedWritten {
			t.Errorf("image label = %q, want the text the caller's project had, %q", got, pinnedWritten)
		}
		if got := res.Pins[ingress.ProxyComposeService].Ref; got != pin {
			t.Errorf("the result's pin = %q, want %q", got, pin)
		}
		if refs := rig.fake.DistributionRefs(); len(refs) != 0 {
			t.Errorf("the registry was asked about %v, want nothing", refs)
		}
	}

	held := dockertest.FakeImage{ID: pinnedImageID, RepoDigests: []string{pinnedRepository + "@" + pinnedDigest}}

	t.Run("a digest reference the host holds", func(t *testing.T) {
		t.Parallel()
		pin := pinnedWritten + "@" + pinnedDigest
		rig, up, res, job := deploy(t, map[string]string{ingress.ProxyComposeService: pin}, held)
		sent(t, rig, up, res, job, pin)
		if got := imagePulls(rig); len(got) != 0 {
			t.Errorf("pulls = %v, want none", got)
		}
	})

	t.Run("a digest reference the host lacks", func(t *testing.T) {
		t.Parallel()
		pin := pinnedRepository + "@" + pinnedDigest
		rig, up, res, job := deploy(t, map[string]string{ingress.ProxyComposeService: pin})
		sent(t, rig, up, res, job, pin)
		if got := imagePulls(rig); len(got) != 1 {
			t.Errorf("pulls = %v, want the one of the pinned reference", got)
		}
	})

	for name, images := range map[string][]dockertest.FakeImage{
		"an image ID the host holds": {{ID: pinnedImageID}},
		"an image ID the host lacks": nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig, up, res, job := deploy(t, map[string]string{ingress.ProxyComposeService: pinnedImageID}, images...)
			sent(t, rig, up, res, job, pinnedImageID)
			if got := imagePulls(rig); len(got) != 0 {
				t.Errorf("pulls = %v, want none: an image ID is never pulled", got)
			}
		})
	}

	good := pinnedWritten + "@" + pinnedDigest
	for name, pins := range map[string]map[string]string{
		"no pin at all":                    {},
		"a service without a pin":          {"other": good},
		"an empty pin":                     {ingress.ProxyComposeService: ""},
		"a pin that names no service":      {ingress.ProxyComposeService: good, "other": good},
		"a tag":                            {ingress.ProxyComposeService: pinnedWritten},
		"a short image ID":                 {ingress.ProxyComposeService: "sha256:abcdefabcdef"},
		"a digest of another length":       {ingress.ProxyComposeService: pinnedRepository + "@sha256:abc"},
		"text that is no reference at all": {ingress.ProxyComposeService: "Not A Reference@" + pinnedDigest},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig, up, res, job := deploy(t, pins, held)
			if res.OK() || res.Code != stackops.CodeStackInvalid {
				t.Fatalf("result %+v, want an invalid project", res)
			}
			if it := itemByID(t, job, stackops.ItemCheck); it.State != jobs.ItemFailed || it.Code != stackops.CodeStackInvalid {
				t.Errorf("check = %s %s, want it to fail there", it.State, it.Code)
			}
			if writes := rig.fake.Writes(); up.calls != 0 || res.Wrote || !slices.Equal(writes, nil) {
				t.Errorf("the SDK ran %d times, wrote %v, engine writes %v: want nothing", up.calls, res.Wrote, writes)
			}
		})
	}
}
