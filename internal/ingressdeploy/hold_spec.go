// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/proto/ingressbundle"
)

// While the gate of a rollout holds a swarm service, its image and its template stay and TierPlan's settings are still
// written onto the spec it has (D-04). What a new server version changes in the template waits with the image, or the
// tasks would restart before their turn. This file is the one place that says which spec is wanted now; every writer of
// the two services asks it.

// wantedSpec is what a service's spec should be now, with the gate's answer it was made under.
type wantedSpec struct {
	spec    swarm.ServiceSpec
	verdict rollout.Verdict
	// waits says that the image and the template of the live service stay: spec is the live one with the settings written
	// onto it.
	waits bool
	// leave says that a loop writes nothing at all, and makes nothing that is missing: the way back of a failure is under
	// way. A switch made by hand writes spec all the same (D-04).
	leave bool
}

// image is the image spec names, which is the one a write of it sends.
func (w wantedSpec) image() string { return w.spec.TaskTemplate.ContainerSpec.Image }

// claims reports whether writing spec onto a service that names live takes the one write of an "open once" verdict.
func (w wantedSpec) claims(live string) bool { return w.verdict.Once && !w.waits && w.image() != live }

// wantedProxy is the one place that decides what the swarm proxy's spec should be. cur is the live service, nil when there
// is none, and nets are the swarm's networks, which only a live service needs.
func (s *Service) wantedProxy(ctx context.Context, in serviceInput, cur *dockerx.ServiceDetail, nets []dockerx.NetworkRow) (wantedSpec, error) {
	if cur != nil && in.keepSelf {
		if row, ok := ownSelfNetwork(nets); ok && specNamesNetwork(cur.Spec, row) {
			in.selfNetwork = true
		}
	}
	return s.wanted(ctx, in.envID, rollout.KindProxy, s.desiredService(in), cur, nets, heldProxySpec)
}

// wantedKeepalived is wantedProxy for keepalived, whose wanted spec the caller builds from the virtual IP it is to carry.
func (s *Service) wantedKeepalived(ctx context.Context, envID string, desired swarm.ServiceSpec, cur *dockerx.ServiceDetail, nets []dockerx.NetworkRow) (wantedSpec, error) {
	return s.wanted(ctx, envID, rollout.KindKeepalived, desired, cur, nets, heldKeepalivedSpec)
}

// wanted asks the gate about a service and answers with desired, or, while a live service is held, with what hold writes
// onto its spec. A live service keeps its force-update counter, which the swarm owns, so that a write does not restart its
// tasks by itself.
func (s *Service) wanted(ctx context.Context, envID string, kind rollout.Kind, desired swarm.ServiceSpec, cur *dockerx.ServiceDetail, nets []dockerx.NetworkRow, hold func(live, desired swarm.ServiceSpec) swarm.ServiceSpec) (wantedSpec, error) {
	w := wantedSpec{spec: desired}
	if cur == nil {
		w.verdict, w.leave = s.held(ctx, envID, kind, "", w.image())
		return w, nil
	}
	live, err := liveServiceSpec(cur.Spec, nets)
	if err != nil {
		return wantedSpec{}, err
	}
	if live.TaskTemplate.ContainerSpec == nil {
		return wantedSpec{}, errors.New("read the service's spec: it has no container")
	}
	force := live.TaskTemplate.ForceUpdate
	w.verdict, w.waits = s.held(ctx, envID, kind, cur.Image, w.image())
	// A claimed write that the service's version shows was never made is not waited for: it is made now (D-29).
	w.waits = w.waits && !w.verdict.Unmade(cur.Version)
	w.leave = w.verdict.GoingBack
	if w.waits {
		w.spec = hold(live, desired)
	}
	w.spec.TaskTemplate.ForceUpdate = force
	return w, nil
}

// liveServiceSpec decodes a service's stored spec and puts the names back where the swarm stored the ID of a network, so
// that it compares with a wanted spec and can be written again.
func liveServiceSpec(stored json.RawMessage, nets []dockerx.NetworkRow) (swarm.ServiceSpec, error) {
	var spec swarm.ServiceSpec
	if err := json.Unmarshal(stored, &spec); err != nil {
		return swarm.ServiceSpec{}, fmt.Errorf("read the service's spec: %w", err)
	}
	for i := range spec.TaskTemplate.Networks {
		t := &spec.TaskTemplate.Networks[i]
		for _, n := range nets {
			if n.ID != "" && n.ID == t.Target {
				t.Target = n.Name
			}
		}
	}
	return spec, nil
}

// heldProxySpec is the live proxy spec with only TierPlan's settings taken from the desired one: the server's address, the
// pin, the access log, the join secret and the self network.
func heldProxySpec(live, desired swarm.ServiceSpec) swarm.ServiceSpec {
	c, want := live.TaskTemplate.ContainerSpec, desired.TaskTemplate.ContainerSpec
	c.Env = withSettings(c.Env, want.Env, ingressbundle.EnvURL, ingressbundle.EnvPin, ingressbundle.EnvAccessLog, ingressbundle.EnvJoinTokenFile)
	c.Secrets = withSecret(c.Secrets, want.Secrets[0], ingress.SecretPrefix)
	live.TaskTemplate.Networks = withSelfNetwork(live.TaskTemplate.Networks, desired.TaskTemplate.Networks)
	return live
}

// heldKeepalivedSpec is the live keepalived spec with only TierPlan's settings taken from the desired one: the virtual IP,
// the router ID and the key secret.
func heldKeepalivedSpec(live, desired swarm.ServiceSpec) swarm.ServiceSpec {
	c, want := live.TaskTemplate.ContainerSpec, desired.TaskTemplate.ContainerSpec
	c.Env = withSettings(c.Env, want.Env, ingressbundle.EnvVIPAddress, ingressbundle.EnvVIPRouterID, ingressbundle.EnvVIPKeyFile)
	c.Secrets = withSecret(c.Secrets, want.Secrets[0], ingress.SecretPrefixKeepalived)
	return live
}

// keepalivedWrite is one write of the keepalived service made by hand: the spec, what is sent with it, and the way to give
// back the claim it took when the write fails.
type keepalivedWrite struct {
	spec     swarm.ServiceSpec
	raw      json.RawMessage
	auth     string
	giveBack func()
	// opened says that a rollout had opened the part for the write.
	opened bool
}

// prepareKeepalived makes ready a write of the keepalived service for a switch or a change made by hand. cur is the live
// service, nil for one that is missing, which is made at the server's version. Such a write is made also while the way
// back of a failure is under way (D-04), onto the image the service has. A write that changes the image of a part that is
// open once claims it; where the claim is not given, the image stays and the settings are written all the same. code is the
// job's code for a registry credential that cannot be chosen, whose words stay out of the job. c is a manager's client.
func (s *Service) prepareKeepalived(ctx context.Context, c *dockerx.Client, code, envID string, desired swarm.ServiceSpec, cur *dockerx.ServiceDetail) (keepalivedWrite, error) {
	var nets []dockerx.NetworkRow
	if cur != nil {
		var err error
		if nets, err = keepalivedNetworks(ctx, c, cur.Spec); err != nil {
			return keepalivedWrite{}, err
		}
	}
	w, err := s.wantedKeepalived(ctx, envID, desired, cur, nets)
	if err != nil {
		return keepalivedWrite{}, err
	}
	out := keepalivedWrite{spec: w.spec, giveBack: func() {}, opened: w.verdict.Once}
	if cur != nil {
		giveBack, ok, err := s.claimWrite(ctx, w.verdict, cur.Version, cur.Image, w.image())
		switch {
		case err == nil && ok:
			out.giveBack = giveBack
		default:
			if err != nil {
				s.log().Warn("could not claim the write of a new image, so the image stays", "environment", envID, "error", err)
			}
			live, err := liveServiceSpec(cur.Spec, nets)
			if err != nil {
				return keepalivedWrite{}, err
			}
			out.spec = heldKeepalivedSpec(live, desired)
		}
	}
	out.auth, err = s.authFor(ctx, envID, out.spec.TaskTemplate.ContainerSpec.Image)
	if err != nil {
		out.giveBack()
		return keepalivedWrite{}, &stepError{code: code, err: err}
	}
	if out.raw, err = json.Marshal(out.spec); err != nil {
		out.giveBack()
		return keepalivedWrite{}, err
	}
	return out, nil
}

// withSettings is env with the variables of names as desired has them: set, added at the end, or taken away. The order of
// the others, and of those that stay, is kept, so that nothing else counts as a change.
func withSettings(env, desired []string, names ...string) []string {
	out := slices.Clone(env)
	for _, name := range names {
		named := func(e string) bool { return strings.HasPrefix(e, name+"=") }
		have, want := slices.IndexFunc(out, named), slices.IndexFunc(desired, named)
		switch {
		case want < 0:
			out = slices.DeleteFunc(out, named)
		case have < 0:
			out = append(out, desired[want])
		default:
			out[have] = desired[want]
		}
	}
	return out
}

// withSecret points the live reference to a secret of TierPlan's, told by its prefix, at the one want names: the secret,
// and the file name the environment's variable leads to. Owner and mode are the template's and stay.
func withSecret(refs []*swarm.SecretReference, want *swarm.SecretReference, prefix string) []*swarm.SecretReference {
	for _, ref := range refs {
		if ref == nil || !strings.HasPrefix(ref.SecretName, prefix) {
			continue
		}
		ref.SecretName, ref.SecretID = want.SecretName, want.SecretID
		if ref.File == nil {
			ref.File = want.File
		} else if want.File != nil {
			ref.File.Name = want.File.Name
		}
		return refs
	}
	return append(refs, want)
}

// withSelfNetwork attaches the live networks to the self network, or takes them off it, as desired does.
func withSelfNetwork(live, desired []swarm.NetworkAttachmentConfig) []swarm.NetworkAttachmentConfig {
	self := func(n swarm.NetworkAttachmentConfig) bool { return n.Target == ingress.SelfNetworkName }
	i := slices.IndexFunc(desired, self)
	switch {
	case i < 0:
		return slices.DeleteFunc(live, self)
	case !slices.ContainsFunc(live, self):
		return append(live, desired[i])
	}
	return live
}
