// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/agent/internal/scan/pin"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/wire"
)

const (
	// probeTimeout bounds one Refresh.
	probeTimeout = 30 * time.Second
	// probeCleanupTimeout bounds the removal of a probe container, which runs even
	// when the probe's own context has ended.
	probeCleanupTimeout = 15 * time.Second
	// probeLateCreateTries is how many times the agent tries to remove a probe
	// container by name after a create whose outcome it never learned.
	probeLateCreateTries = 4
	// probeLateCreatePause is the wait on the service clock between those tries, so
	// an engine that finishes the create a little later is still caught.
	probeLateCreatePause = 2 * time.Second
	// metadataPath is Trivy's DB metadata file on the scanner volume.
	metadataPath = scannerData + "/db/trivy/metadata.json"
	// maxMetadataBytes caps the metadata file the agent reads (T-30-54); the real
	// file is about 100 bytes.
	maxMetadataBytes = 64 << 10
	// maxProbeTarBytes caps everything read from the copy stream, tar headers
	// included.
	maxProbeTarBytes = 4 * maxMetadataBytes
)

// dbFacts is what a probe learned about the DB on the volume. state is a
// wire.ScanDB* value.
type dbFacts struct {
	state     string
	schema    int
	updatedAt string
}

var (
	dbUnknown = dbFacts{state: wire.ScanDBUnknown}
	dbAbsent  = dbFacts{state: wire.ScanDBAbsent}
)

// parseMetadata reads Trivy's metadata.json from the first entry of a tar, at most
// maxMetadataBytes of it, into a typed value. The file is written by a process that
// handles hostile input, so anything unexpected is an error and nothing else is read.
func parseMetadata(r io.Reader) (schema int, updatedAt time.Time, err error) {
	tr := tar.NewReader(io.LimitReader(r, maxProbeTarBytes))
	hdr, err := tr.Next()
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("read the metadata archive: %w", err)
	}
	if hdr.Typeflag != tar.TypeReg {
		return 0, time.Time{}, errors.New("the metadata path is not a regular file")
	}
	if hdr.Size > maxMetadataBytes {
		return 0, time.Time{}, fmt.Errorf("the metadata file is %d bytes, more than %d", hdr.Size, maxMetadataBytes)
	}
	body, err := io.ReadAll(io.LimitReader(tr, maxMetadataBytes+1))
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("read the metadata file: %w", err)
	}
	if len(body) > maxMetadataBytes {
		return 0, time.Time{}, fmt.Errorf("the metadata file is more than %d bytes", maxMetadataBytes)
	}
	var md struct {
		Version   int       `json:"Version"`
		UpdatedAt time.Time `json:"UpdatedAt"`
	}
	if err := json.Unmarshal(body, &md); err != nil {
		return 0, time.Time{}, fmt.Errorf("decode the metadata file: %w", err)
	}
	if md.Version <= 0 || md.UpdatedAt.IsZero() {
		return 0, time.Time{}, errors.New("the metadata file names no DB version or build time")
	}
	return md.Version, md.UpdatedAt, nil
}

// readDB reads the DB's metadata from container id. A missing file means the DB is
// absent; every other failure means it is unknown (D-19a), because a probe that
// could not look must not say the DB is gone.
func (s *Service) readDB(ctx context.Context, id string) dbFacts {
	rc, err := s.eng.CopyFromContainer(ctx, id, metadataPath)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			// The engine answers not found for the path and for the container alike.
			if _, ierr := s.eng.ContainerInspect(ctx, id); ierr == nil {
				return dbAbsent
			}
		}
		s.log.Warn("scan facts: could not read the DB metadata", "error", err)
		return dbUnknown
	}
	defer func() { _ = rc.Close() }()
	schema, at, err := parseMetadata(rc)
	if err != nil {
		s.log.Warn("scan facts: the DB metadata is not usable", "error", err)
		return dbUnknown
	}
	return dbFacts{state: wire.ScanDBPresent, schema: schema, updatedAt: at.UTC().Format(time.RFC3339)}
}

// probeSpec is the probe container: made from the scanner image with the scanner
// volume mounted read-only, and never started. It carries the scanner's labels so
// the startup sweep finds one a killed agent left.
func probeSpec(name, ref string) ContainerSpec {
	return ContainerSpec{
		Name: name,
		Config: &container.Config{
			Image: ref,
			User:  scannerUser,
			Labels: map[string]string{
				scanwire.RoleLabel: scanwire.RoleScanner,
				scanwire.KeepLabel: "true",
			},
		},
		HostConfig: &container.HostConfig{
			NetworkMode:    "none",
			ReadonlyRootfs: true,
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{noNewPrivs},
			Mounts: []mount.Mount{{
				Type:     mount.TypeVolume,
				Source:   scanwire.VolumeName,
				Target:   scannerData,
				ReadOnly: true,
			}},
		},
	}
}

// probeStopped reads the DB of a volume no running container holds, through a
// probe container that is created, read with CopyFromContainer and removed, and
// never started. It pulls no image: an image that is not on the host leaves the DB
// unknown.
func (s *Service) probeStopped(ctx context.Context) dbFacts {
	choice, err := pin.Select(s.pin, s.cfg.Version, s.cfg.Override)
	if err != nil {
		return dbUnknown
	}
	img, err := s.eng.ImageInspect(ctx, choice.Ref)
	if err != nil {
		return dbUnknown
	}
	if !pin.AcceptsChoice(choice, s.pin, pin.ImageFacts{ID: img.ID, RepoDigests: img.RepoDigests}, s.cfg.Arch) {
		return dbUnknown
	}
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return dbUnknown
	}
	name := scanwire.ProbeNamePrefix + hex.EncodeToString(suffix[:])
	id, _, err := s.eng.ContainerCreate(ctx, probeSpec(name, choice.Ref))
	if err != nil {
		s.log.Warn("scan facts: could not create the probe container", "container", name, "error", err)
		s.removeFailedProbe(ctx, name, err)
		return dbUnknown
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeCleanupTimeout)
		defer cancel()
		if err := s.eng.ContainerRemove(rctx, id, true); err != nil && !errors.Is(err, ErrNotFound) {
			s.log.Warn("scan facts: could not remove the probe container; the next sweep removes it", "container", id, "error", err)
		}
	}()
	return s.readDB(ctx, id)
}

// removeFailedProbe removes the probe container a failed create may have left. A
// create that fails on the client's deadline can still be finished by the engine,
// which leaves a container the agent never got an ID for, so the removal goes by
// the exact name the create asked for. It runs on a context that the probe's own
// end cannot cancel, bounded by probeCleanupTimeout.
//
// When the outcome of the create is unknown (the probe's context ended, or the
// create's error is a deadline or a cancellation) the engine may still be
// working, so a not-found answer is tried again up to probeLateCreateTries times,
// with probeLateCreatePause between the tries. An engine that answered the create
// with an error left nothing in flight, so it gets one try. Not found on the last
// try is success: nothing is left that the agent can see, and the next refresh
// sweeps what a slower engine makes later.
func (s *Service) removeFailedProbe(ctx context.Context, name string, createErr error) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeCleanupTimeout)
	defer cancel()
	tries := 1
	if ctx.Err() != nil || errors.Is(createErr, context.DeadlineExceeded) || errors.Is(createErr, context.Canceled) {
		tries = probeLateCreateTries
	}
	for try := 1; ; try++ {
		err := s.eng.ContainerRemove(rctx, name, true)
		if err == nil {
			s.log.Info("scan facts: removed the probe container a failed create left", "container", name)
			return
		}
		if !errors.Is(err, ErrNotFound) {
			s.log.Warn("scan facts: could not remove the probe container a failed create may have left; a later refresh or the next start-up sweep removes it", "container", name, "error", err)
			return
		}
		if try >= tries {
			return
		}
		select {
		case <-s.clk.After(probeLateCreatePause):
		case <-rctx.Done():
			return
		}
	}
}

// sweepStaleProbes removes the probe containers an earlier probe left. It runs
// under probeMu and the life slot, so no probe of this process is in flight and
// every probe-named scanner container is a leftover: a create that the engine
// finished after the agent gave up, or one from an earlier process. It makes one
// cheap list call filtered by the scanner's role label and matches the names in
// process. A container goes only when it carries the label and has a probe's name
// (scanwire.IsProbeName), the rule Sweep and the uninstall use (SV-01); the scanner
// container is never touched. A read-only agent removes nothing (IN-01). Failures
// are logged and the refresh goes on.
func (s *Service) sweepStaleProbes(ctx context.Context) {
	if s.cfg.ReadOnly {
		return
	}
	refs, err := s.eng.ContainerList(ctx, scanwire.RoleLabel+"="+scanwire.RoleScanner)
	if err != nil {
		s.log.Warn("scan facts: could not list the scanner containers to remove a leftover probe", "error", err)
		return
	}
	for _, ref := range refs {
		if !scanwire.IsProbeName(ref.Name) {
			continue
		}
		err := s.eng.ContainerRemove(ctx, ref.ID, true)
		switch {
		case err == nil:
			s.log.Info("scan facts: removed a probe container an earlier probe left", "container", ref.Name, "id", ref.ID)
		case errors.Is(err, ErrNotFound):
		default:
			s.log.Warn("scan facts: could not remove a probe container an earlier probe left", "container", ref.Name, "error", err)
		}
	}
}

// probeDB looks at the scanner's container and volume and says what is there
// (D-19a). With no volume the DB is absent and nothing is created; with the
// container running its file is read from it; otherwise a probe container reads
// the volume, unless light is set, which keeps what the cache already says about
// the DB (db is nil then). An engine error leaves the DB unknown.
func (s *Service) probeDB(ctx context.Context, light bool) (db *dbFacts, haveContainer, haveVolume bool, err error) {
	var running bool
	var runningID string
	in, err := s.eng.ContainerInspect(ctx, scanwire.ContainerName)
	switch {
	case err == nil:
		haveContainer = true
		running = in.State != nil && in.State.Running
		runningID = in.ID
	case errors.Is(err, ErrNotFound):
	default:
		return &dbUnknown, false, false, fmt.Errorf("inspect the scanner container: %w", err)
	}

	// Inspecting the volume first keeps the probe from making it: a container that
	// mounts a missing named volume creates it.
	if _, err := s.eng.VolumeInspect(ctx, scanwire.VolumeName); err != nil {
		if errors.Is(err, ErrNotFound) {
			return &dbAbsent, haveContainer, false, nil
		}
		return &dbUnknown, false, false, fmt.Errorf("inspect the scanner volume: %w", err)
	}
	haveVolume = true

	switch {
	case running:
		got := s.readDB(ctx, runningID)
		return &got, haveContainer, haveVolume, nil
	case !s.cfg.On:
		// Scanning is off on this host: look at nothing more than what exists.
		return &dbUnknown, haveContainer, haveVolume, nil
	case light:
		return nil, haveContainer, haveVolume, nil
	}
	got := s.probeStopped(ctx)
	return &got, haveContainer, haveVolume, nil
}

// Refresh probes the host and fills the cache Facts reads (D-19a): the engine's
// limits, whether the scanner container and volume exist, and the DB on the
// volume. The agent calls it at start, and the service calls it after Off, an
// idle stop and a container (re)creation. It takes the life slot, so a probe
// container never stands in the way of a volume removal. Before it probes, it
// removes the probe containers an earlier run left (sweepStaleProbes).
func (s *Service) Refresh(ctx context.Context) { s.refresh(ctx, false) }

// refresh is Refresh. A light one, which the service runs after its own state
// changes, brings the container and volume flags up to date and reads the DB from
// a running container, but makes no probe container for a stopped volume: the
// cache already holds what the last probe or trailer saw, and a change is not
// worth a container created and removed after every idle stop. Both kinds remove
// stale probe containers first.
func (s *Service) refresh(ctx context.Context, light bool) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if !s.acquireLife(ctx) {
		return
	}
	defer s.releaseLife()

	_, herr := s.limits(ctx)
	s.noteHost(herr)
	var se *scanError
	tooSmall := errors.As(herr, &se) && se.Reason == wire.ScanReasonHostTooSmall
	if herr != nil && !tooSmall {
		// The engine did not answer: the DB cannot be probed either.
		s.mu.Lock()
		s.facts.db = wire.ScanDBUnknown
		s.mu.Unlock()
		return
	}

	s.sweepStaleProbes(ctx)
	db, haveContainer, haveVolume, err := s.probeDB(ctx, light)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.log.Warn("scan facts: the probe failed", "error", err)
		s.facts.db = wire.ScanDBUnknown
		return
	}
	s.facts.container, s.facts.volume = haveContainer, haveVolume
	if db != nil {
		s.facts.db, s.facts.dbSchema, s.facts.dbUpdatedAt = db.state, db.schema, db.updatedAt
	}
}

// refreshAsync runs a light refresh in its own goroutine, unless the service is closing.
func (s *Service) refreshAsync() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.stopping {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.refresh(s.ctx, true)
	}()
}
