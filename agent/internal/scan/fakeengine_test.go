// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// fakeContainer is one container the fake holds.
type fakeContainer struct {
	id      string
	spec    ContainerSpec
	running bool
}

// fakeEngine is an in-memory Engine: images, containers and volumes, a count of
// every create, remove and pull, an injectable error per method and a hook that
// corrupts the next inspect.
type fakeEngine struct {
	mu sync.Mutex

	memTotal int64
	ncpu     int

	images     map[string]ImageInfo // by reference
	pullable   map[string]ImageInfo // appears in images when pulled
	containers map[string]*fakeContainer
	volumes    map[string]map[string]string
	nextID     int

	creates, starts, removes, pulls int
	// removed receives the ID of each container removed, without blocking, so a test
	// can wait for a removal the agent makes on its own.
	removed chan string
	// volumeRemoves are the names VolumeRemove was called with, whatever the answer.
	volumeRemoves []string
	pullRefs      []string
	lastSpec      ContainerSpec
	warnings      []string

	// errs makes a method fail: the key is the method name.
	errs map[string]error
	// inspectErrs makes ContainerInspect of one ID or name fail.
	inspectErrs map[string]error
	// mutate edits the next mutateLeft ContainerInspect answers of a container that
	// exists.
	mutate     func(*container.InspectResponse)
	mutateLeft int

	// apiVersion is what Ping answers; empty means 1.56.
	apiVersion string
	// saves holds the tar an ImageSave of a name returns; saveCalls records the
	// calls.
	saves     map[string][]byte
	saveCalls []saveCall
	// script is the far side of every exec; nil means wrapper.
	script func(x *execRun) int
	execs  []*fakeExec
	// oomKill is what the stats command prints.
	oomKill int64
	// events records kills, exec inspects and removes, in order.
	events []string
	// stillRunning makes the next that many ExecInspect calls answer "running, exit
	// 0" even for an exec that has ended, as an engine that has not yet recorded the
	// exit does.
	stillRunning int
	// volumeFiles are the files on each volume, by volume name and then by path
	// relative to the volume's root: what a container that mounts it can copy out.
	volumeFiles map[string]map[string][]byte
	// onCopy, when set, runs at the start of every CopyFromContainer; removeCtxErrs
	// records the error of the context each ContainerRemove ran with.
	onCopy        func()
	removeCtxErrs []error
	// onPull, when set, runs at the start of every ImagePull, without the lock; an
	// error it returns is the pull's.
	onPull func(ctx context.Context) error
	// onKill, when set, runs at the start of every ContainerKill, without the lock.
	onKill func()
	// onCreate, when set, runs at the start of every ContainerCreate, without the lock.
	onCreate func()
	// onRemove, when set, runs at the start of every ContainerRemove with the ID or
	// name it was called with, without the lock.
	onRemove func(idOrName string)
	// lateCreateErr, when set, makes ContainerCreate store the container exactly as a
	// normal create does and then answer with this error and no ID. It models an
	// engine that finishes a create the client gave up on.
	lateCreateErr error
	// copies records the container ID of every CopyFromContainer call.
	copies []string
	// calls records the name of each method called, in order (not every method:
	// the ones that consult errs).
	calls []string
	// db is the vulnerability DB on the scanner volume, as the wrapper's three DB
	// subcommands see it.
	db fakeDB
}

// fakeDB is the DB side of the scanner volume: the .part files by digest, the
// installed DB and the space left, and a count of each wrapper subcommand run.
type fakeDB struct {
	parts map[string][]byte
	// schema and builtAt are the installed DB; a zero builtAt means none.
	schema  int
	builtAt time.Time
	// unpacked and free are what db-status reports.
	unpacked, free int64
	// installBuiltAt is the build time a db-install of a matching blob installs.
	installBuiltAt time.Time
	// statusExecs, receiveExecs and installExecs count the subcommands started.
	statusExecs, receiveExecs, installExecs int
	// scansRunning and installsRunning count the scan and db-install execs between
	// their start and their end; overlap is set when either starts while the other
	// runs, which the gate in the scheduler must never allow (D-10).
	scansRunning, installsRunning int
	overlap                       bool
	// installStarted, when set, gets a value as a db-install starts, which then waits
	// for installHold to close (or for the container's kill).
	installStarted chan struct{}
	installHold    chan struct{}
}

// saveCall is one ImageSave the fake answered.
type saveCall struct {
	ref      string
	platform *ocispec.Platform
}

// fakeExec is one exec created in the fake.
type fakeExec struct {
	id     string
	cmd    []string
	env    []string
	done   chan struct{}
	exit   int
	killed chan struct{}
	once   sync.Once
}

// execRun is what the far side of an exec gets: its command line and the three
// streams, and a channel that closes when the container is killed.
type execRun struct {
	Cmd    []string
	Env    []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	Killed <-chan struct{}
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{
		memTotal:    8 << 30,
		ncpu:        4,
		images:      map[string]ImageInfo{},
		pullable:    map[string]ImageInfo{},
		containers:  map[string]*fakeContainer{},
		volumes:     map[string]map[string]string{},
		errs:        map[string]error{},
		saves:       map[string][]byte{},
		volumeFiles: map[string]map[string][]byte{},
		removed:     make(chan string, 64),
		db:          fakeDB{parts: map[string][]byte{}, free: 1 << 40},
	}
}

var _ Engine = (*fakeEngine)(nil)

func (f *fakeEngine) fail(method string) error {
	f.calls = append(f.calls, method)
	return f.errs[method]
}

func (f *fakeEngine) Ping(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("Ping"); err != nil {
		return "", err
	}
	if f.apiVersion != "" {
		return f.apiVersion, nil
	}
	return "1.56", nil
}

func (f *fakeEngine) Info(context.Context) (int64, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("Info"); err != nil {
		return 0, 0, err
	}
	return f.memTotal, f.ncpu, nil
}

func (f *fakeEngine) ImageInspect(_ context.Context, ref string) (ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("ImageInspect"); err != nil {
		return ImageInfo{}, err
	}
	img, ok := f.images[ref]
	if !ok {
		return ImageInfo{}, fmt.Errorf("%w: image %s", ErrNotFound, ref)
	}
	return img, nil
}

func (f *fakeEngine) ImagePull(ctx context.Context, ref string) error {
	f.mu.Lock()
	hook := f.onPull
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulls++
	f.pullRefs = append(f.pullRefs, ref)
	if err := f.fail("ImagePull"); err != nil {
		return err
	}
	img, ok := f.pullable[ref]
	if !ok {
		return fmt.Errorf("manifest for %s not found", ref)
	}
	f.images[ref] = img
	return nil
}

func (f *fakeEngine) ContainerCreate(_ context.Context, spec ContainerSpec) (string, []string, error) {
	f.mu.Lock()
	hook := f.onCreate
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("ContainerCreate"); err != nil {
		return "", nil, err
	}
	for _, c := range f.containers {
		if c.spec.Name == spec.Name {
			return "", nil, fmt.Errorf("name %s is already in use", spec.Name)
		}
	}
	if _, ok := f.images[spec.Config.Image]; !ok {
		return "", nil, fmt.Errorf("%w: image %s", ErrNotFound, spec.Config.Image)
	}
	f.nextID++
	id := fmt.Sprintf("c%063d", f.nextID)
	f.containers[id] = &fakeContainer{id: id, spec: f.applyDiscards(spec)}
	for _, m := range spec.HostConfig.Mounts {
		if m.Type == mount.TypeVolume && m.VolumeOptions != nil {
			f.volumes[m.Source] = m.VolumeOptions.Labels
		}
	}
	f.creates++
	f.lastSpec = spec
	if f.lateCreateErr != nil {
		return "", nil, f.lateCreateErr
	}
	return id, slices.Clone(f.warnings), nil
}

// The warnings dockerd returns from a create on a kernel that lacks a resource
// control (daemon/daemon_unix.go), each with what it does to the setting.
const (
	warnNoMemory = "Your kernel does not support memory limit capabilities or the cgroup is not mounted. Limitation discarded."
	warnNoSwap   = "Your kernel does not support swap limit capabilities or the cgroup is not mounted. Memory limited without swap."
	warnNoShares = "Your kernel does not support CPU shares or the cgroup is not mounted. Shares discarded."
	warnNoPids   = "Your kernel does not support PIDs limit capabilities or the cgroup is not mounted. PIDs limit discarded."
	warnNoBlkio  = "Your kernel does not support Block I/O weight or the cgroup is not mounted. Weight discarded."
)

// applyDiscards returns the spec as the engine stores it when it emits f.warnings:
// each warned control is reset as dockerd resets it. The caller's spec is not
// changed.
func (f *fakeEngine) applyDiscards(spec ContainerSpec) ContainerSpec {
	hc := *spec.HostConfig
	for _, w := range f.warnings {
		switch w {
		case warnNoMemory:
			hc.Memory, hc.MemorySwap = 0, -1
		case warnNoSwap:
			hc.MemorySwap = -1
		case warnNoShares:
			hc.CPUShares = 0
		case warnNoPids:
			hc.PidsLimit = nil
		case warnNoBlkio:
			hc.BlkioWeight = 0
		}
	}
	spec.HostConfig = &hc
	return spec
}

func (f *fakeEngine) ContainerStart(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("ContainerStart"); err != nil {
		return err
	}
	c, ok := f.containers[id]
	if !ok {
		return fmt.Errorf("%w: container %s", ErrNotFound, id)
	}
	c.running = true
	f.starts++
	return nil
}

func (f *fakeEngine) find(idOrName string) *fakeContainer {
	if c, ok := f.containers[idOrName]; ok {
		return c
	}
	for _, c := range f.containers {
		if c.spec.Name == strings.TrimPrefix(idOrName, "/") {
			return c
		}
	}
	return nil
}

// inspectOf builds the answer a real engine gives for a container created from a
// spec: the spec's own fields, the image ID and the volume mounts.
func (f *fakeEngine) inspectOf(c *fakeContainer) container.InspectResponse {
	hc := *c.spec.HostConfig
	cfg := *c.spec.Config
	var mounts []container.MountPoint
	for _, m := range hc.Mounts {
		mounts = append(mounts, container.MountPoint{Type: m.Type, Name: m.Source, Destination: m.Target})
	}
	status := container.StateCreated
	if c.running {
		status = container.StateRunning
	}
	return container.InspectResponse{
		ID:         c.id,
		Name:       "/" + c.spec.Name,
		State:      &container.State{Status: status, Running: c.running},
		Image:      f.images[cfg.Image].ID,
		Config:     &cfg,
		HostConfig: &hc,
		Mounts:     mounts,
	}
}

func (f *fakeEngine) ContainerInspect(_ context.Context, idOrName string) (container.InspectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("ContainerInspect"); err != nil {
		return container.InspectResponse{}, err
	}
	if err := f.inspectErrs[idOrName]; err != nil {
		return container.InspectResponse{}, err
	}
	c := f.find(idOrName)
	if c == nil {
		return container.InspectResponse{}, fmt.Errorf("%w: container %s", ErrNotFound, idOrName)
	}
	in := f.inspectOf(c)
	if f.mutateLeft > 0 {
		f.mutate(&in)
		f.mutateLeft--
	}
	return in, nil
}

// hasLabel says whether labels carry the label key=value.
func hasLabel(labels map[string]string, label string) bool {
	k, v, _ := strings.Cut(label, "=")
	got, ok := labels[k]
	return ok && got == v
}

func (f *fakeEngine) ContainerList(_ context.Context, label string) ([]ContainerRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("ContainerList"); err != nil {
		return nil, err
	}
	var refs []ContainerRef
	for _, c := range f.containers {
		if !hasLabel(c.spec.Config.Labels, label) {
			continue
		}
		state := "created"
		if c.running {
			state = "running"
		}
		refs = append(refs, ContainerRef{ID: c.id, Name: c.spec.Name, State: state})
	}
	return refs, nil
}

func (f *fakeEngine) ContainerKill(_ context.Context, id string) error {
	f.mu.Lock()
	hook := f.onKill
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "kill")
	c := f.find(id)
	if c == nil {
		return fmt.Errorf("%w: container %s", ErrNotFound, id)
	}
	c.running = false
	for _, x := range f.execs {
		x.once.Do(func() { close(x.killed) })
	}
	return nil
}

func (f *fakeEngine) ContainerRemove(ctx context.Context, id string, _ bool) error {
	f.mu.Lock()
	hook := f.onRemove
	f.mu.Unlock()
	if hook != nil {
		hook(id)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeCtxErrs = append(f.removeCtxErrs, ctx.Err())
	f.events = append(f.events, "remove")
	if err := f.fail("ContainerRemove"); err != nil {
		return err
	}
	c := f.find(id)
	if c == nil {
		return fmt.Errorf("%w: container %s", ErrNotFound, id)
	}
	delete(f.containers, c.id)
	f.removes++
	select {
	case f.removed <- c.id:
	default:
	}
	return nil
}

func (f *fakeEngine) VolumeInspect(_ context.Context, name string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("VolumeInspect"); err != nil {
		return nil, err
	}
	l, ok := f.volumes[name]
	if !ok {
		return nil, fmt.Errorf("%w: volume %s", ErrNotFound, name)
	}
	return l, nil
}

func (f *fakeEngine) VolumeList(_ context.Context, label string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("VolumeList"); err != nil {
		return nil, err
	}
	var names []string
	for n, labels := range f.volumes {
		if hasLabel(labels, label) {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	return names, nil
}

func (f *fakeEngine) VolumeRemove(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "volume-remove")
	f.volumeRemoves = append(f.volumeRemoves, name)
	if err := f.fail("VolumeRemove"); err != nil {
		return err
	}
	if _, ok := f.volumes[name]; !ok {
		return fmt.Errorf("%w: volume %s", ErrNotFound, name)
	}
	delete(f.volumes, name)
	return nil
}

// corrupt makes the next times inspects of an existing container answer with fn
// applied, as an engine that did not honour a setting would.
func (f *fakeEngine) corrupt(times int, fn func(*container.InspectResponse)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mutate, f.mutateLeft = fn, times
}

// seed places a running container built from spec, as if an earlier agent had
// created it.
func (f *fakeEngine) seed(spec ContainerSpec, running bool) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	id := fmt.Sprintf("c%063d", f.nextID)
	f.containers[id] = &fakeContainer{id: id, spec: spec, running: running}
	return id
}

// errInjected is the error tests inject.
var errInjected = errors.New("injected engine failure")

func (f *fakeEngine) ImageSave(_ context.Context, ref string, platform *ocispec.Platform) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saveCalls = append(f.saveCalls, saveCall{ref: ref, platform: platform})
	if err := f.fail("ImageSave"); err != nil {
		return nil, err
	}
	b, ok := f.saves[ref]
	if !ok {
		return nil, fmt.Errorf("%w: image %s", ErrNotFound, ref)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

// putVolumeFile puts a file on a volume, which the fake registers when it is not
// there yet, labelled as make scanner-db-seed labels it.
func (f *fakeEngine) putVolumeFile(volume, rel string, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.volumes[volume]; !ok {
		f.volumes[volume] = map[string]string{scanwire.RoleLabel: scanwire.RoleScanner, scanwire.KeepLabel: "true"}
	}
	if f.volumeFiles[volume] == nil {
		f.volumeFiles[volume] = map[string][]byte{}
	}
	f.volumeFiles[volume][rel] = body
}

// CopyFromContainer answers as an engine does for a container, started or not: a
// tar of the file at path, read from the volume mounted at its directory, or
// not found for a container or a file that is not there.
func (f *fakeEngine) CopyFromContainer(_ context.Context, id, path string) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.onCopy != nil {
		f.onCopy()
	}
	f.copies = append(f.copies, id)
	if err := f.fail("CopyFromContainer"); err != nil {
		return nil, err
	}
	c := f.find(id)
	if c == nil {
		return nil, fmt.Errorf("%w: container %s", ErrNotFound, id)
	}
	for _, m := range c.spec.HostConfig.Mounts {
		rel, ok := strings.CutPrefix(path, m.Target+"/")
		if m.Type != mount.TypeVolume || !ok {
			continue
		}
		body, ok := f.volumeFiles[m.Source][rel]
		if !ok {
			break
		}
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		name := path[strings.LastIndex(path, "/")+1:]
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(body); err != nil {
			return nil, err
		}
		if err := tw.Close(); err != nil {
			return nil, err
		}
		return io.NopCloser(&buf), nil
	}
	return nil, fmt.Errorf("%w: path %s in container %s", ErrNotFound, path, id)
}

func (f *fakeEngine) ExecCreate(_ context.Context, _ string, cmd, env []string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("ExecCreate"); err != nil {
		return "", err
	}
	x := &fakeExec{
		id:     fmt.Sprintf("exec%d", len(f.execs)+1),
		cmd:    slices.Clone(cmd),
		env:    slices.Clone(env),
		done:   make(chan struct{}),
		killed: make(chan struct{}),
	}
	f.execs = append(f.execs, x)
	return x.id, nil
}

func (f *fakeEngine) execByID(id string) *fakeExec {
	for _, x := range f.execs {
		if x.id == id {
			return x
		}
	}
	return nil
}

// fakeConn is the agent's end of an exec: two pipes, one each way.
type fakeConn struct {
	out *io.PipeReader
	in  *io.PipeWriter
}

func (c *fakeConn) Read(p []byte) (int, error)  { return c.out.Read(p) }
func (c *fakeConn) Write(p []byte) (int, error) { return c.in.Write(p) }
func (c *fakeConn) CloseWrite() error           { return c.in.Close() }
func (c *fakeConn) Close() error {
	_ = c.in.Close()
	return c.out.Close()
}

func (f *fakeEngine) ExecAttach(_ context.Context, execID string) (ExecConn, error) {
	f.mu.Lock()
	if err := f.fail("ExecAttach"); err != nil {
		f.mu.Unlock()
		return nil, err
	}
	x := f.execByID(execID)
	script := f.script
	f.mu.Unlock()
	if x == nil {
		return nil, fmt.Errorf("%w: exec %s", ErrNotFound, execID)
	}
	if script == nil {
		script = f.wrapper
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() {
		kind := f.noteExecStart(x.cmd)
		defer f.noteExecEnd(kind)
		run := &execRun{
			Cmd:    x.cmd,
			Env:    x.env,
			Stdin:  inR,
			Stdout: &stdWriter{w: outW, stream: 1},
			Stderr: &stdWriter{w: outW, stream: 2},
			Killed: x.killed,
		}
		exit := script(run)
		f.mu.Lock()
		x.exit = exit
		f.mu.Unlock()
		close(x.done)
		// An exec that ends closes its stdin and its output.
		_ = inR.CloseWithError(io.ErrClosedPipe)
		_ = outW.Close()
	}()
	return &fakeConn{out: outR, in: inW}, nil
}

// noteExecStart counts a scan or db-install exec as running and notes an overlap
// of the two. It returns what it counted.
func (f *fakeEngine) noteExecStart(cmd []string) string {
	if len(cmd) < 2 || (cmd[1] != "scan" && cmd[1] != dbwire.CmdInstall) {
		return ""
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if cmd[1] == "scan" {
		f.db.scansRunning++
		f.db.overlap = f.db.overlap || f.db.installsRunning > 0
	} else {
		f.db.installsRunning++
		f.db.overlap = f.db.overlap || f.db.scansRunning > 0
	}
	return cmd[1]
}

func (f *fakeEngine) noteExecEnd(kind string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch kind {
	case "scan":
		f.db.scansRunning--
	case dbwire.CmdInstall:
		f.db.installsRunning--
	}
}

func (f *fakeEngine) ExecInspect(_ context.Context, execID string) (bool, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "exec-inspect")
	if err := f.fail("ExecInspect"); err != nil {
		return false, 0, err
	}
	x := f.execByID(execID)
	if x == nil {
		return false, 0, fmt.Errorf("%w: exec %s", ErrNotFound, execID)
	}
	if f.stillRunning > 0 {
		f.stillRunning--
		return true, 0, nil
	}
	select {
	case <-x.done:
		return false, x.exit, nil
	default:
		return true, 0, nil
	}
}

// stdWriter frames what is written to it as the engine's multiplexed stream: an
// 8-byte header (the stream, three zero bytes, the length big-endian) and the
// payload. (api v1.56 only has the reading half, stdcopy.StdCopy.)
type stdWriter struct {
	w      io.Writer
	stream byte
}

func (s *stdWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		chunk := p[:min(len(p), 1<<20)]
		frame := make([]byte, 8, 8+len(chunk))
		frame[0] = s.stream
		binary.BigEndian.PutUint32(frame[4:], uint32(len(chunk))) //nolint:gosec // chunk is at most 1 MiB
		if _, err := s.w.Write(append(frame, chunk...)); err != nil {
			return 0, err
		}
		p = p[len(chunk):]
	}
	return n, nil
}

// countReader counts what passes through it.
type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// wrapper is the default far side: the real wrapper's output over the fake
// scanner. A "stats" command prints the oom_kill count; a "scan" prints the start
// line, runs scantest.Run over stdin, and prints a trailer.
func (f *fakeEngine) wrapper(x *execRun) int {
	if len(x.Cmd) > 1 && strings.HasPrefix(x.Cmd[1], "db-") {
		return f.dbWrapper(x)
	}
	if len(x.Cmd) > 1 && x.Cmd[1] == "stats" {
		f.mu.Lock()
		n := f.oomKill
		f.mu.Unlock()
		_ = json.NewEncoder(x.Stdout).Encode(map[string]int64{"oomKill": n, "memoryCurrent": 0, "memoryPeak": 0})
		return 0
	}
	writeLine(x.Stderr, scanwire.StartPrefix, scanwire.Start{V: 1})
	// The scan reads the DB the volume holds: one a sync installed, else a fixed one.
	dbSchema, dbBuilt := 2, "2026-11-30T18:59:40Z"
	f.mu.Lock()
	if !f.db.builtAt.IsZero() {
		dbSchema, dbBuilt = f.db.schema, f.db.builtAt.UTC().Format(time.RFC3339)
	}
	f.mu.Unlock()
	in := &countReader{r: x.Stdin}
	exit := scantest.Run(in, []string{"image"}, x.Stdout, x.Stderr)
	// Take the rest of the input, as the real wrapper does before it exits.
	_, _ = io.Copy(io.Discard, in)
	writeLine(x.Stderr, scanwire.TrailerPrefix, scanwire.Trailer{
		V:           1,
		Bytes:       in.n,
		Exit:        exit,
		DBSchema:    dbSchema,
		DBUpdatedAt: dbBuilt,
	})
	return exit
}

// writeLine writes prefix, the JSON of v and a newline as one write.
func writeLine(w io.Writer, prefix string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	_, _ = w.Write(append([]byte(prefix), append(b, '\n')...))
}

// cmdFlag returns the value after name in a wrapper command line.
func cmdFlag(cmd []string, name string) string {
	i := slices.Index(cmd, name)
	if i < 0 || i+1 >= len(cmd) {
		return ""
	}
	return cmd[i+1]
}

// dbWrapper is the far side of the wrapper's three DB subcommands over f.db: it
// prints the one JSON line each prints.
func (f *fakeEngine) dbWrapper(x *execRun) int {
	digest := cmdFlag(x.Cmd, "--digest")
	switch x.Cmd[1] {
	case dbwire.CmdStatus:
		f.mu.Lock()
		f.db.statusExecs++
		st := dbwire.Status{V: dbwire.WrapperVersion, DB: dbwire.DBAbsent, UnpackedBytes: f.db.unpacked, FreeBytes: f.db.free}
		if !f.db.builtAt.IsZero() {
			t := f.db.builtAt
			st.DB, st.Schema, st.BuiltAt = dbwire.DBPresent, f.db.schema, &t
		}
		for d, b := range f.db.parts {
			st.Parts = append(st.Parts, dbwire.Part{Digest: d, Size: int64(len(b))})
		}
		f.mu.Unlock()
		_ = json.NewEncoder(x.Stdout).Encode(st)
		return 0
	case dbwire.CmdReceive:
		offset, _ := strconv.ParseInt(cmdFlag(x.Cmd, "--offset"), 10, 64)
		f.mu.Lock()
		f.db.receiveExecs++
		part := f.db.parts[digest]
		if offset > int64(len(part)) {
			f.mu.Unlock()
			_ = json.NewEncoder(x.Stdout).Encode(dbwire.ReceiveResult{V: dbwire.WrapperVersion, Error: dbwire.ErrInvalidOffer, Detail: "offset past the part"})
			return 1
		}
		f.db.parts[digest] = slices.Clone(part[:offset])
		f.mu.Unlock()
		buf := make([]byte, 64<<10)
		for {
			n, err := x.Stdin.Read(buf)
			if n > 0 {
				f.mu.Lock()
				f.db.parts[digest] = append(f.db.parts[digest], buf[:n]...)
				f.mu.Unlock()
			}
			if err != nil {
				break
			}
		}
		f.mu.Lock()
		size := int64(len(f.db.parts[digest]))
		f.mu.Unlock()
		_ = json.NewEncoder(x.Stdout).Encode(dbwire.ReceiveResult{V: dbwire.WrapperVersion, Size: size})
		return 0
	case dbwire.CmdInstall:
		schema, _ := strconv.Atoi(cmdFlag(x.Cmd, "--schema"))
		f.mu.Lock()
		started, hold := f.db.installStarted, f.db.installHold
		f.mu.Unlock()
		if started != nil {
			started <- struct{}{}
			select {
			case <-hold:
			case <-x.Killed:
			}
		}
		f.mu.Lock()
		f.db.installExecs++
		sum := sha256.Sum256(f.db.parts[digest])
		res := dbwire.InstallResult{V: dbwire.WrapperVersion}
		if "sha256:"+hex.EncodeToString(sum[:]) != digest {
			res.Error, res.Detail = dbwire.ErrDigestMismatch, "the part is not the offered blob"
		} else {
			t := f.db.installBuiltAt
			f.db.schema, f.db.builtAt = schema, t
			res.Schema, res.BuiltAt = schema, &t
		}
		delete(f.db.parts, digest)
		f.mu.Unlock()
		_ = json.NewEncoder(x.Stdout).Encode(res)
		return 0
	}
	return 2
}

// dbState is a copy of what the fake DB volume holds and how many of each
// subcommand ran.
type dbState struct {
	parts                                   map[string][]byte
	schema                                  int
	builtAt                                 time.Time
	statusExecs, receiveExecs, installExecs int
	overlap                                 bool
}

func (f *fakeEngine) dbState() dbState {
	f.mu.Lock()
	defer f.mu.Unlock()
	parts := map[string][]byte{}
	for d, b := range f.db.parts {
		parts[d] = slices.Clone(b)
	}
	return dbState{parts: parts, schema: f.db.schema, builtAt: f.db.builtAt,
		statusExecs: f.db.statusExecs, receiveExecs: f.db.receiveExecs, installExecs: f.db.installExecs,
		overlap: f.db.overlap}
}
