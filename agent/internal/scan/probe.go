// SPDX-License-Identifier: AGPL-3.0-or-later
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
	// probeNamePrefix names a probe container; the random suffix keeps two apart.
	probeNamePrefix = "tierplan-scanner-probe-"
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
	id, _, err := s.eng.ContainerCreate(ctx, probeSpec(probeNamePrefix+hex.EncodeToString(suffix[:]), choice.Ref))
	if err != nil {
		s.log.Warn("scan facts: could not create the probe container", "error", err)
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
// container never stands in the way of a volume removal.
func (s *Service) Refresh(ctx context.Context) { s.refresh(ctx, false) }

// refresh is Refresh. A light one, which the service runs after its own state
// changes, brings the container and volume flags up to date and reads the DB from
// a running container, but makes no probe container for a stopped volume: the
// cache already holds what the last probe or trailer saw, and a change is not
// worth a container created and removed after every idle stop.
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
