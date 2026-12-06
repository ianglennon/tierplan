// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"sync"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/agent/internal/scan/pin"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/wire"
)

// The scanner container's fixed isolation settings (D-14).
const (
	scannerUser  = "65532:65532"
	scannerHome  = "/home/nonroot"
	scannerData  = "/data"
	homeTmpfs    = "rw,size=8m,mode=1777"
	noNewPrivs   = "no-new-privileges"
	profileTries = 2
)

// Config is what New needs.
type Config struct {
	// SocketPath is the engine's Unix socket; used when Engine is nil.
	SocketPath string
	// Version is the agent's version: "dev" or a snapshot build may use Override.
	Version string
	// Override is TIERPLAN_AGENT_SCANNER_IMAGE; a release build ignores it.
	Override string
	// On says whether scanning is allowed on this host; OffReason says why not.
	On        bool
	OffReason string
	// ReadOnly is TIERPLAN_AGENT_READ_ONLY: the agent never removes Docker objects,
	// so the start-up sweep removes nothing and a scan_off ends the scans but leaves
	// the scanner's container and volume (IN-01).
	ReadOnly bool
	Ceilings Ceilings
	// Arch is the CPU architecture the pin is checked for; empty means this
	// process's.
	Arch string
	Log  *slog.Logger
	// Engine and Pin are injected by tests; nil means the real engine and the
	// compiled-in pin.
	Engine Engine
	Pin    *pin.Pin
	// Clock drives every wait of the scan code (the hard deadline, the exit-code
	// poll); nil means the real clock, so tests never wait on real time.
	Clock Clock
}

// Service owns the scanner container of this host and the queue of scans that run
// in it. Its scheduler goroutine is the only caller of ensureContainer.
type Service struct {
	cfg Config
	eng Engine
	pin pin.Pin
	log *slog.Logger
	clk Clock

	// ctx ends when the Service is closed; the scheduler and every job run under it.
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// wake tells the scheduler that the queue or the running set changed.
	wake chan struct{}

	// mu guards q, closed, host, apiVersion, hostSet, containerID, haveContainer,
	// contEff, discarded, killing, onKillWait, off, stopping, facts, dbBusy, dbWant,
	// dbCancel, installWant and installing.
	mu     sync.Mutex
	q      queue
	closed bool
	// host are the host's effective limits and apiVersion the engine's, both read
	// once (limits); hostMu keeps two first requests from reading them twice.
	host       Effective
	apiVersion string
	hostSet    bool
	hostMu     sync.Mutex
	// containerID is the scanner container the last started job ran in.
	containerID string
	// haveContainer says the agent made or reused the scanner container and has not
	// removed it since; contEff are the limits it was made with. A job whose limits
	// differ waits until no job runs and gets a new container (lifecycle.go).
	haveContainer bool
	contEff       Effective
	// discarded are the best-effort controls the engine dropped at the last create
	// (profile.go): a reuse of that container accepts the same.
	discarded discarded
	// killing counts the kills of the container at a job's deadline that are in
	// flight; no job starts while it is above zero. onKillWait, set only by tests,
	// runs when the scheduler holds a job back for that reason.
	killing    int
	onKillWait func()
	// off is set by Off and cleared by the next request; stopping is set by Stop
	// and cleared only by Resume, after an uninstall that failed.
	off      bool
	stopping bool
	// facts is the scan facts the hello reports (facts.go); probeMu keeps two
	// Refresh calls from probing at once.
	facts   factsCache
	probeMu sync.Mutex
	// dbBusy says a DB sync runs: there is one at a time. dbWant is that sync's
	// request for the scanner container, which the scheduler goroutine serves, as it
	// is the only caller of ensureContainer (dbsync.go).
	dbBusy bool
	dbWant *dbWant
	// dbCancel ends the running sync with a reason (dbwire.CancelScanOff or
	// CancelStopped); Off and Stop call it. It is set while dbBusy.
	dbCancel func(reason string)
	// installWant is the pending install request of a sync whose blob arrived: the
	// scheduler closes it once no job runs, and from then until the sync clears
	// installing. While installWant is pending or installing is true no queued job
	// starts, so a swap never overlaps a scan (D-10): the wrapper repairs a cut swap
	// when a scan starts, and that must not undo the first rename of a running one.
	installWant chan struct{}
	installing  bool
	// onInstallWait, set only by tests, runs once a sync has registered its install
	// request and before it waits for the grant.
	onInstallWait func()
	// onInstallHold, set only by tests, runs when the scheduler holds the head of
	// the queue back because an install is pending or running.
	onInstallHold func()
	// life serialises the changes to the container and the volume (ensure, idle
	// stop, off, stop): a channel with one slot, so a waiter can give up.
	life chan struct{}

	closeOnce sync.Once
	closeErr  error
}

// New builds a Service. It makes no request of the engine.
func New(cfg Config) (*Service, error) {
	s := &Service{cfg: cfg, eng: cfg.Engine, log: cfg.Log, clk: cfg.Clock}
	if s.eng == nil {
		e, err := newDockerEngine(cfg.SocketPath)
		if err != nil {
			return nil, err
		}
		s.eng = e
	}
	if cfg.Pin != nil {
		s.pin = *cfg.Pin
	} else {
		p, err := pin.Load()
		if err != nil {
			return nil, err
		}
		s.pin = p
	}
	if s.cfg.Arch == "" {
		s.cfg.Arch = runtime.GOARCH
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.clk == nil {
		s.clk = realClock{}
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.wake = make(chan struct{}, 1)
	s.q = newQueue()
	s.life = make(chan struct{}, 1)
	s.wg.Add(1)
	go s.schedule()
	return s, nil
}

// scanError is a refusal that carries its scan error code. Reason is the
// ScanFacts reason when the refusal also makes the host's scan state unavailable.
type scanError struct {
	Code   string
	Reason string
	Detail string
}

func (e *scanError) Error() string {
	if e.Detail == "" {
		return e.Code
	}
	return e.Code + ": " + e.Detail
}

// containerSpec is the scanner container for image ref under the limits eff (D-14):
// no network, a read-only root, no capabilities, no new privileges, an unprivileged
// user, HOME on a small tmpfs, the one scanner volume at /data, and no Docker
// socket or host path. Memory equals swap so the container cannot swap.
func containerSpec(ref string, eff Effective) ContainerSpec {
	labels := map[string]string{
		scanwire.RoleLabel: scanwire.RoleScanner,
		scanwire.KeepLabel: "true",
	}
	pids := int64(PidsLimit)
	return ContainerSpec{
		Name: scanwire.ContainerName,
		Config: &container.Config{
			Image:  ref,
			User:   scannerUser,
			Env:    []string{"HOME=" + scannerHome},
			Labels: labels,
		},
		HostConfig: &container.HostConfig{
			NetworkMode:    "none",
			ReadonlyRootfs: true,
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{noNewPrivs},
			Tmpfs:          map[string]string{scannerHome: homeTmpfs},
			Mounts: []mount.Mount{{
				Type:   mount.TypeVolume,
				Source: scanwire.VolumeName,
				Target: scannerData,
				VolumeOptions: &mount.VolumeOptions{
					Labels: map[string]string{
						scanwire.RoleLabel: scanwire.RoleScanner,
						scanwire.KeepLabel: "true",
					},
				},
			}},
			Resources: container.Resources{
				Memory:      eff.ContainerMemory,
				MemorySwap:  eff.ContainerMemory,
				PidsLimit:   &pids,
				NanoCPUs:    eff.NanoCPUs,
				CPUShares:   CPUShares,
				BlkioWeight: BlkioWeight,
			},
		},
	}
}

// image makes sure the local scanner image is the one the pin allows: it checks
// the local image, pulls it by the pinned reference when it is missing, and
// refuses an image that is not the pinned one (D-15, D-16).
func (s *Service) image(ctx context.Context, choice pin.Choice) (ImageInfo, error) {
	img, err := s.eng.ImageInspect(ctx, choice.Ref)
	if errors.Is(err, ErrNotFound) {
		s.log.Info("scanner image is not on this host, pulling it", "ref", choice.Ref)
		if perr := s.eng.ImagePull(ctx, choice.Ref); perr != nil {
			return ImageInfo{}, &scanError{
				Code:   scanwire.ErrScannerUnavailable,
				Reason: wire.ScanReasonScannerUnavailable,
				Detail: fmt.Sprintf("pull %s: %v", choice.Ref, perr),
			}
		}
		img, err = s.eng.ImageInspect(ctx, choice.Ref)
	}
	if err != nil {
		return ImageInfo{}, fmt.Errorf("scan: inspect the scanner image %s: %w", choice.Ref, err)
	}
	facts := pin.ImageFacts{ID: img.ID, RepoDigests: img.RepoDigests}
	if !pin.AcceptsChoice(choice, s.pin, facts, s.cfg.Arch) {
		return ImageInfo{}, &scanError{
			Code:   scanwire.ErrScannerDigestMismatch,
			Reason: wire.ScanReasonScannerUnavailable,
			Detail: fmt.Sprintf("the local image %s (ID %s) is not the pinned scanner; accepted: repository@%s in RepoDigests, or an image ID equal to that index digest or to the %s config digest",
				choice.Ref, img.ID, s.pin.IndexDigest, s.cfg.Arch),
		}
	}
	return img, nil
}

// ensureContainer makes sure the one scanner container exists, runs from the
// pinned image under eff, and passes the isolation read-back, and returns its ID.
// A running container whose read-back is right is reused; any other is removed. A
// new container that fails the read-back is removed and created once more; a second
// failure is sandbox_mismatch (D-09a).
func (s *Service) ensureContainer(ctx context.Context, eff Effective) (string, error) {
	choice, err := pin.Select(s.pin, s.cfg.Version, s.cfg.Override)
	if err != nil {
		if errors.Is(err, pin.ErrUnpublished) {
			return "", &scanError{
				Code:   scanwire.ErrScannerUnavailable,
				Reason: wire.ScanReasonScannerUnpublished,
				Detail: "the scanner image is not published for this agent version",
			}
		}
		return "", &scanError{Code: scanwire.ErrScannerUnavailable, Detail: err.Error()}
	}
	if choice.Warning != "" {
		s.log.Warn("scanner image", "warning", choice.Warning)
	}
	img, err := s.image(ctx, choice)
	if err != nil {
		return "", err
	}
	want := containerSpec(choice.Ref, eff)

	if id, ok, err := s.reuse(ctx, want, img.ID); err != nil || ok {
		return id, err
	}
	// The new container mounts the volume by its fixed name: one that is somebody
	// else's must not be mounted into the scanner, or later removed with it.
	if labels, err := s.eng.VolumeInspect(ctx, scanwire.VolumeName); err == nil && !isScanner(labels) {
		return "", errNotScanners("volume", scanwire.VolumeName)
	} else if err != nil && !errors.Is(err, ErrNotFound) {
		return "", fmt.Errorf("scan: inspect the scanner volume: %w", err)
	}

	var last error
	for range profileTries {
		id, warnings, err := s.eng.ContainerCreate(ctx, want)
		if err != nil {
			return "", fmt.Errorf("scan: create the scanner container: %w", err)
		}
		disc := discardedBy(warnings)
		if len(warnings) > 0 {
			// One line per create: what the engine said, and which best-effort
			// controls the read-back accepts as dropped by this host's kernel.
			s.log.Warn("the engine warned while creating the scanner container", "warnings", warnings, "discarded", disc.names())
		}
		s.mu.Lock()
		s.discarded = disc
		s.mu.Unlock()
		// From here every error return removes the container just made, so nothing
		// is left running that the agent does not track (AG-09).
		if err := s.eng.ContainerStart(ctx, id); err != nil {
			_ = s.discardContainer(ctx, id) // logged; the start or inspect error is the one returned
			return "", fmt.Errorf("scan: start the scanner container: %w", err)
		}
		in, err := s.eng.ContainerInspect(ctx, id)
		if err != nil {
			_ = s.discardContainer(ctx, id) // logged; the start or inspect error is the one returned
			return "", fmt.Errorf("scan: inspect the scanner container: %w", err)
		}
		if last = checkProfile(in, want, img.ID, disc); last == nil {
			return id, nil
		}
		s.log.Warn("scanner container profile is wrong, recreating it", "error", last)
		if err := s.discardContainer(ctx, id); err != nil {
			return "", fmt.Errorf("scan: remove the drifted scanner container: %w", err)
		}
	}
	return "", &scanError{Code: scanwire.ErrSandboxMismatch, Reason: wire.ScanReasonScannerUnavailable, Detail: last.Error()}
}

// discardContainer removes a container the agent has just created and will not
// use. It runs on a context of its own, so a job cancelled during the ensure still
// cleans up. A container already gone counts as removed; a failure is logged.
func (s *Service) discardContainer(ctx context.Context, id string) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), idleRemoveTimeout)
	defer cancel()
	if err := s.eng.ContainerRemove(rctx, id, true); err != nil && !errors.Is(err, ErrNotFound) {
		s.log.Warn("could not remove a scanner container the agent created and does not use", "container", id, "error", err)
		return err
	}
	return nil
}

// reuse returns the existing scanner container when it is running and passes the
// read-back. Any other existing container is removed, so the caller creates a new
// one. ok is false when the caller must create.
func (s *Service) reuse(ctx context.Context, want ContainerSpec, imageID string) (id string, ok bool, err error) {
	in, err := s.eng.ContainerInspect(ctx, want.Name)
	if errors.Is(err, ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("scan: inspect the scanner container: %w", err)
	}
	if in.Config == nil || !isScanner(in.Config.Labels) {
		// Somebody else's container holds the name: neither reuse nor remove it.
		return "", false, errNotScanners("container", want.Name)
	}
	if in.State != nil && in.State.Running {
		// The controls the engine dropped at the last create on this host are dropped
		// in this container too: a reuse accepts what that create accepted.
		s.mu.Lock()
		disc := s.discarded
		s.mu.Unlock()
		perr := checkProfile(in, want, imageID, disc)
		if perr == nil {
			return in.ID, true, nil
		}
		s.log.Warn("the running scanner container drifted from its profile, removing it", "error", perr)
	}
	if err := s.eng.ContainerRemove(ctx, in.ID, true); err != nil && !errors.Is(err, ErrNotFound) {
		return "", false, fmt.Errorf("scan: remove the old scanner container: %w", err)
	}
	return "", false, nil
}
