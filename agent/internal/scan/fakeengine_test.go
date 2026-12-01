// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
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
	pullRefs                        []string
	lastSpec                        ContainerSpec
	warnings                        []string

	// errs makes a method fail: the key is the method name.
	errs map[string]error
	// mutate edits the next mutateLeft ContainerInspect answers of a container that
	// exists.
	mutate     func(*container.InspectResponse)
	mutateLeft int
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{
		memTotal:   8 << 30,
		ncpu:       4,
		images:     map[string]ImageInfo{},
		pullable:   map[string]ImageInfo{},
		containers: map[string]*fakeContainer{},
		volumes:    map[string]map[string]string{},
		errs:       map[string]error{},
	}
}

var _ Engine = (*fakeEngine)(nil)

func (f *fakeEngine) fail(method string) error { return f.errs[method] }

func (f *fakeEngine) Ping(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("Ping"); err != nil {
		return "", err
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

func (f *fakeEngine) ImagePull(_ context.Context, ref string) error {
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
	f.containers[id] = &fakeContainer{id: id, spec: spec}
	for _, m := range spec.HostConfig.Mounts {
		if m.Type == mount.TypeVolume && m.VolumeOptions != nil {
			f.volumes[m.Source] = m.VolumeOptions.Labels
		}
	}
	f.creates++
	f.lastSpec = spec
	return id, slices.Clone(f.warnings), nil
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

func (f *fakeEngine) ContainerList(context.Context, string) ([]ContainerRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("ContainerList"); err != nil {
		return nil, err
	}
	var refs []ContainerRef
	for _, c := range f.containers {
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
	defer f.mu.Unlock()
	c := f.find(id)
	if c == nil {
		return fmt.Errorf("%w: container %s", ErrNotFound, id)
	}
	c.running = false
	return nil
}

func (f *fakeEngine) ContainerRemove(_ context.Context, id string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("ContainerRemove"); err != nil {
		return err
	}
	c := f.find(id)
	if c == nil {
		return fmt.Errorf("%w: container %s", ErrNotFound, id)
	}
	delete(f.containers, c.id)
	f.removes++
	return nil
}

func (f *fakeEngine) VolumeInspect(_ context.Context, name string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok := f.volumes[name]
	if !ok {
		return nil, fmt.Errorf("%w: volume %s", ErrNotFound, name)
	}
	return l, nil
}

func (f *fakeEngine) VolumeList(context.Context, string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	for n := range f.volumes {
		names = append(names, n)
	}
	slices.Sort(names)
	return names, nil
}

func (f *fakeEngine) VolumeRemove(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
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
