// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/distribution/reference"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/stackops"
)

// The wait of a way back for the environment's operation lock, on the deployer's clock, and how often it asks. A pass of
// the ensure loop or a person's operation is over well within it; one that is not may still write the proxy, so the way
// back is then not done.
const (
	rollBackLockWait = 2 * time.Minute
	rollBackLockPoll = time.Second
)

// rollBackLimit is how long a rollout waits for a way back altogether: the lock, a pull of the previous image that a
// host no longer has (at most 30 minutes, stackops) and the deploy. Only a host that accepts calls and answers none takes
// longer.
const rollBackLimit = 45 * time.Minute

// imageIDText matches a whole image ID, which is the text of a digest too.
var imageIDText = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// ProxyImage is the image a standalone proxy container was made from.
type ProxyImage struct {
	// Reference names exactly this image: the reference with a digest the container was made from, else the repository
	// and digest of its image, else the image ID. It is what a way back to this image is given.
	Reference string
	// Digest is the digest Reference names, "" for an image ID.
	Digest string
	// ID is the ID of the image on the host.
	ID string
}

// StandaloneImage reads the image of the proxy container on a standalone host, whether or not it runs: the zero value
// when the host has no proxy container. It is a read.
func (s *Service) StandaloneImage(ctx context.Context, envID, nodeID string) (ProxyImage, error) {
	var out ProxyImage
	err := s.d.Engine.OnNode(ctx, envID, nodeID, func(c *dockerx.Client) error {
		out = ProxyImage{}
		row, found, err := proxyContainer(ctx, c)
		if err != nil || !found {
			return err
		}
		out, err = proxyImage(ctx, c, row)
		return err
	})
	if err != nil {
		return ProxyImage{}, fmt.Errorf("ingressdeploy: read the image of the proxy of environment %s: %w", envID, err)
	}
	return out, nil
}

// proxyContainer is TierPlan's proxy container of the host, running or not.
func proxyContainer(ctx context.Context, c *dockerx.Client) (dockerx.ComposeContainer, bool, error) {
	rows, err := c.ComposeContainers(ctx, ingress.ProjectName)
	if err != nil {
		return dockerx.ComposeContainer{}, false, err
	}
	i := slices.IndexFunc(rows, func(r dockerx.ComposeContainer) bool { return ingress.OwnsProxyContainer(r.Labels) })
	if i < 0 {
		return dockerx.ComposeContainer{}, false, nil
	}
	return rows[i], true, nil
}

// proxyImage names the image of a proxy container. The engine lists the reference the container was made from, or the
// image ID once that reference has moved; a digest of the proxy repository that the image carries says as much.
func proxyImage(ctx context.Context, c *dockerx.Client, r dockerx.ComposeContainer) (ProxyImage, error) {
	if _, digest := referenceDigest(r.Image); digest != "" {
		return ProxyImage{Reference: r.Image, Digest: digest, ID: r.ImageID}, nil
	}
	if !imageIDText.MatchString(r.ImageID) {
		return ProxyImage{}, nil
	}
	det, _, err := c.ImageDetail(ctx, r.ImageID)
	if err != nil && !dockerx.IsNotFound(err) {
		return ProxyImage{}, err
	}
	for _, rd := range det.RepoDigests {
		if repository, digest := referenceDigest(rd); repository == ImageRepository {
			return ProxyImage{Reference: rd, Digest: digest, ID: r.ImageID}, nil
		}
	}
	return ProxyImage{Reference: r.ImageID, ID: r.ImageID}, nil
}

// referenceDigest is the repository and the digest of a reference that names a whole sha256 digest, "" and "" for every
// other text.
func referenceDigest(ref string) (repository, digest string) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", ""
	}
	canonical, ok := named.(reference.Canonical)
	if !ok || !imageIDText.MatchString(canonical.Digest().String()) {
		return "", ""
	}
	return named.Name(), canonical.Digest().String()
}

// RollBackStandalone puts the proxy of a standalone host back to previous, the reference StandaloneImage answered before
// the update (D-18): the project of the running server, with the settings of now and without a new join token, is brought
// up with previous as its pin, in a job of the ensure loop's kind and under its lock. Only a digest of the proxy
// repository or an image ID is ever brought up. It takes no part of the gate: the caller records the failure first, so
// the part is held by then (D-14). It may be asked again at any time, also after a restart: it reads the container first
// and makes no deploy when previous runs already (D-29).
//
// The answer is done (previous was brought up and then read in the running container, D-33), unchanged (previous ran
// already, so nothing was written), not done, or unknown (the host could not be read after the deploy). An error comes
// with no answer and, unless ctx ended, is rollout.ErrNotSent: nothing was sent to the host.
func (s *Service) RollBackStandalone(ctx context.Context, envID, nodeID, previous string) (rollout.Rollback, error) {
	if repository, _ := referenceDigest(previous); repository != ImageRepository && !imageIDText.MatchString(previous) {
		s.log().Warn("a standalone proxy has no recorded image to go back to", "environment", envID)
		return rollout.RolledBackNotDone, nil
	}
	release, ok, err := s.rollBackLock(ctx, envID)
	if err != nil {
		return "", err
	}
	if !ok {
		return rollout.RolledBackNotDone, nil
	}
	defer release()
	answer, err := s.rollBackLocked(ctx, envID, nodeID, previous)
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err() // cut short, which says nothing: it is asked again
	case err != nil:
		return "", fmt.Errorf("ingressdeploy: the way back of the proxy of environment %s: %w: %w", envID, rollout.ErrNotSent, err)
	}
	return answer, nil
}

// rollBackLock waits for the environment's operation lock, at most rollBackLockWait of the deployer's clock. ok false
// says that another operation held it all that time.
func (s *Service) rollBackLock(ctx context.Context, envID string) (release func(), ok bool, err error) {
	deadline := s.d.Clock.Now().Add(rollBackLockWait)
	for {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		release, held, ok := s.d.Locks.TryAcquire(envID, stackops.Holder{
			Kind: stackops.HolderKindIngress, By: ensureHolder, Workload: "ingress", Started: s.d.Clock.Now(),
		})
		if ok {
			return release, true, nil
		}
		if !s.d.Clock.Now().Before(deadline) {
			s.log().Warn("a standalone proxy was not put back: another operation held the environment",
				"environment", envID, "holder", held.Kind, "stack", held.StackName, "waited", rollBackLockWait)
			return nil, false, nil
		}
		select {
		case <-ctx.Done():
		case <-s.d.Clock.After(rollBackLockPoll):
		}
	}
}

// rollBackLocked is the way back once the caller holds the operation lock. An error says that nothing was sent to the
// host; once something may have been, the outcome is an answer.
func (s *Service) rollBackLocked(ctx context.Context, envID, nodeID, previous string) (rollout.Rollback, error) {
	info, err := s.d.Envs.Info(ctx, envID)
	if err != nil {
		return "", fmt.Errorf("read the environment: %w", err)
	}
	switch {
	case info.Swarm:
		return rollout.RolledBackNotDone, nil
	case len(info.Nodes) == 0 || !info.Nodes[0].Connected:
		return "", rollout.ErrUnreachable
	case info.Nodes[0].AgentID != nodeID:
		return rollout.RolledBackNotDone, nil // the image was recorded on a host the environment no longer has
	}
	state, err := s.d.Store.DeployState(ctx, envID)
	switch {
	case err != nil:
		return "", fmt.Errorf("read the environment's state: %w", err)
	case !state.Enabled:
		return rollout.RolledBackNotDone, nil // switched off since: there is no proxy to bring back
	case state.Paused:
		return "", errors.New("the environment's ingress is paused")
	}
	runs, err := s.proxyRuns(ctx, envID, nodeID, previous)
	if err != nil {
		return "", fmt.Errorf("%w: %w", rollout.ErrUnreachable, err)
	}
	if runs {
		return rollout.RolledBackUnchanged, nil
	}
	written, found, err := s.writtenAs(ctx, envID, nodeID, previous)
	if err != nil {
		return "", fmt.Errorf("%w: %w", rollout.ErrUnreachable, err)
	}
	if !found || s.d.System == nil || !validIngressURL(s.url()) {
		s.log().Warn("a standalone proxy was not put back: the image is gone, or its project cannot be built",
			"environment", envID, "image_found", found)
		return rollout.RolledBackNotDone, nil
	}
	l, err := s.readStandaloneLive(ctx, info)
	if err != nil {
		return "", fmt.Errorf("%w: %w", rollout.ErrUnreachable, err)
	}
	// The proxy is never brought up on a network whose name a stored container would take for it (T-25-47).
	shadow, err := s.standaloneShadow(ctx, info, l)
	if err != nil {
		return "", fmt.Errorf("%w: %w", rollout.ErrUnreachable, err)
	}
	if len(shadow) > 0 {
		return rollout.RolledBackNotDone, nil // the ensure loop takes the project down and says why
	}
	sp := s.selfPassOf(ctx, info)
	if err := s.standaloneSelfStep(ctx, info, sp, l); err != nil {
		s.log().Warn("a standalone proxy was not put back: TierPlan's own network could not be put right", "environment", envID, "error", err)
		return rollout.RolledBackNotDone, nil
	}
	subnet := ""
	if l.network != nil && len(l.network.Subnets) > 0 {
		subnet = l.network.Subnets[0]
	}
	project := StandaloneProject(StandaloneInput{
		Image: written, URL: s.url(), Pin: strings.Join(s.pins(), ","), AccessLog: state.AccessLogs,
		Subnet: subnet, SelfNetwork: sp.net.attach,
	})
	s.log().Info("a standalone proxy is being put back to the image it had", "environment", envID, "image", previous)
	res, began, err := s.runSystemJob(ctx, envID, stackops.SystemDeployInput{
		EnvID: envID, NodeID: nodeID, Project: project, Network: standaloneNetworkKey,
		Prefix: StandaloneNetworkPrefix, NoWait: true, Pins: map[string]string{ingress.ProxyComposeService: previous},
	})
	switch {
	case err != nil && !began:
		return "", err
	case err != nil:
		s.log().Warn("could not wait for the job that puts a standalone proxy back", "environment", envID, "error", err)
		return rollout.RolledBackUnknown, nil
	}
	refs, err := s.shadowRefs(ctx, info)
	switch {
	case err != nil:
		s.log().Warn("could not read a standalone host after putting its proxy back, and took the proxy down", "environment", envID, "error", err)
		s.downSystem(ctx, envID, info)
		return rollout.RolledBackUnknown, nil
	case len(refs) > 0:
		s.downShadowed(ctx, envID, info, refs)
		return rollout.RolledBackNotDone, nil
	}
	if err := s.removeStandaloneSelf(ctx, sp, !sp.net.attach); err != nil {
		s.log().Warn("could not remove TierPlan's own network from a standalone host", "environment", envID, "error", err)
	}
	if !res.OK() {
		return rollout.RolledBackNotDone, nil
	}
	// What the deploy says is not believed until the container has been read (D-33).
	runs, err = s.proxyRuns(ctx, envID, nodeID, previous)
	switch {
	case err != nil:
		s.log().Warn("could not read a standalone proxy after putting it back", "environment", envID, "error", err)
		return rollout.RolledBackUnknown, nil
	case !runs:
		return rollout.RolledBackNotDone, nil
	}
	return rollout.RolledBackDone, nil
}

// proxyRuns reports whether the proxy container of the host runs, and runs the image previous names.
func (s *Service) proxyRuns(ctx context.Context, envID, nodeID, previous string) (bool, error) {
	runs := false
	err := s.d.Engine.OnNode(ctx, envID, nodeID, func(c *dockerx.Client) error {
		runs = false
		row, found, err := proxyContainer(ctx, c)
		if err != nil || !found || row.State != "running" {
			return err
		}
		_, want := referenceDigest(previous)
		if _, have := referenceDigest(row.Image); row.ImageID == previous || want != "" && have == want {
			runs = true
			return nil
		}
		det, _, err := c.ImageDetail(ctx, previous)
		if dockerx.IsNotFound(err) {
			return nil
		}
		runs = err == nil && det.ID == row.ImageID
		return err
	})
	return runs, err
}

// writtenAs is the reference a project that goes back to previous names, which the container is labelled with and the
// ensure loop keeps (keptImage). For a reference with a digest it is the tag it was written with, where it has one. An
// image ID is no such reference: it is the tag of the proxy repository the host holds the image under, and else a
// reference of the repository that says which image it is. found false says that the host no longer has the image ID,
// which no registry can give again.
func (s *Service) writtenAs(ctx context.Context, envID, nodeID, previous string) (written string, found bool, err error) {
	if !imageIDText.MatchString(previous) {
		tagged, _, _ := strings.Cut(previous, "@")
		if named, err := reference.ParseNormalizedNamed(tagged); err == nil && !reference.IsNameOnly(named) {
			return tagged, true, nil
		}
		return previous, true, nil
	}
	err = s.d.Engine.OnNode(ctx, envID, nodeID, func(c *dockerx.Client) error {
		written, found = "", false
		det, _, err := c.ImageDetail(ctx, previous)
		switch {
		case dockerx.IsNotFound(err):
			return nil
		case err != nil:
			return err
		}
		written, found = ImageRepository+"@"+previous, true
		for _, tag := range det.RepoTags {
			if named, err := reference.ParseNormalizedNamed(tag); err == nil && named.Name() == ImageRepository {
				written = tag
				break
			}
		}
		return nil
	})
	return written, found, err
}

// keptPins pins the proxy of a redeploy that keeps its image to the very image its container was made from, so that a
// tag that has moved is not followed (D-43). nil when the host says none.
func (s *Service) keptPins(ctx context.Context, envID, nodeID string) (map[string]string, error) {
	img, err := s.StandaloneImage(ctx, envID, nodeID)
	if err != nil || img.Reference == "" {
		return nil, err
	}
	return map[string]string{ingress.ProxyComposeService: img.Reference}, nil
}
