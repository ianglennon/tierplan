// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package svcspec reads and patches the spec of a swarm service as the engine answers it, for the self-update of a
// server that is a task of one (D-05). It works on the raw JSON, never on the typed spec, so that no field this program
// does not know is lost and every number stays as it is written. Each patch changes its own fields and no other (D-11),
// but for the switch, which also takes the host's route file mount away (package routemount).
package svcspec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/internal/selfupdate/routemount"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// Forward is spec changed for the switch to image: the image and three update settings. Stop-first, so that the old
// server has gone before the new one opens the database, one task at a time, and pause, so that swarm does not roll back
// on its own over a database that has been migrated (D-03, D-09). The mount of the host's route file is taken out,
// since newer kernels refuse it (package routemount). Zero, Back and SettingsBack work on the spec made here, so the
// way back does not put the mount back: the old version runs without it.
func Forward(spec json.RawMessage, image string) (json.RawMessage, error) {
	s, err := open(spec)
	if err != nil {
		return nil, err
	}
	s.switchTo(image)
	s.dropRouteMount()
	return encode(s.spec)
}

// HasRouteMount says whether spec mounts the host's route file. What cannot be read does not.
func HasRouteMount(spec json.RawMessage) bool {
	s, err := open(spec)
	return err == nil && s.dropRouteMount()
}

// Zero is spec with no replica, and nothing else changed.
func Zero(spec json.RawMessage) (json.RawMessage, error) {
	s, err := open(spec)
	if err != nil {
		return nil, err
	}
	s.replicated["Replicas"] = json.Number("0")
	return encode(s.spec)
}

// Back is spec changed for the way back: the old image and one replica. The update settings stay those of the switch, so
// that swarm does not act on its own until the old server has been watched (D-04, D-08).
func Back(spec json.RawMessage, image string) (json.RawMessage, error) {
	s, err := open(spec)
	if err != nil {
		return nil, err
	}
	s.switchTo(image)
	s.replicated["Replicas"] = json.Number("1")
	return encode(s.spec)
}

// SettingsBack is spec with the three update settings original, those of before the switch. A setting that was not named
// is not named, and with original nil the spec has no update settings, as before (D-08).
func SettingsBack(spec json.RawMessage, original *selfupdatewire.UpdateSettings) (json.RawMessage, error) {
	s, err := open(spec)
	if err != nil {
		return nil, err
	}
	if original == nil {
		delete(s.spec, "UpdateConfig")
		return encode(s.spec)
	}
	u := s.update()
	u["Parallelism"] = json.Number(strconv.FormatUint(original.Parallelism, 10))
	for key, value := range map[string]string{"FailureAction": original.FailureAction, "Order": original.Order} {
		if value == "" {
			delete(u, key)
		} else {
			u[key] = value
		}
	}
	return encode(s.spec)
}

// Settings are the update settings of spec, nil for a spec that has none.
func Settings(spec json.RawMessage) (*selfupdatewire.UpdateSettings, error) {
	var doc struct {
		UpdateConfig *selfupdatewire.UpdateSettings
	}
	// The names of the engine differ from those of the files only in their case, which the decoder does not mind.
	if err := json.Unmarshal(spec, &doc); err != nil {
		return nil, fmt.Errorf("read the service's update settings: %w", err)
	}
	return doc.UpdateConfig, nil
}

// Read is the image and the replica count of spec.
func Read(spec json.RawMessage) (image string, replicas uint64, err error) {
	s, err := open(spec)
	if err != nil {
		return "", 0, err
	}
	image, _ = s.container["Image"].(string)
	switch n := s.replicated["Replicas"].(type) {
	case nil:
		// A replicated service that names no count has one.
		return image, 1, nil
	case json.Number:
		if replicas, err = strconv.ParseUint(n.String(), 10, 64); err == nil {
			return image, replicas, nil
		}
	}
	return "", 0, errors.New("the service's spec has a replica count that is no number")
}

var (
	pinned = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	digits = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// RollbackImage is the reference by which the old image is started again: service, the image of the spec as it was
// written there, when it carries a digest, and else from, the ID of the image that ran. It is never a bare tag, which
// could name another image by now (D-10, D-51).
func RollbackImage(service, from string) (string, error) {
	if pinned.MatchString(service) {
		return service, nil
	}
	if id := strings.TrimPrefix(from, "sha256:"); digits.MatchString(id) {
		return "sha256:" + id, nil
	}
	return "", errors.New("neither the service's image nor the running one names the old image by a digest")
}

// Same says whether a and b are the same spec, whatever the order of their keys and their spacing. What cannot be read
// is the same as nothing.
func Same(a, b json.RawMessage) bool {
	ca, errA := canonical(a)
	cb, errB := canonical(b)
	return errA == nil && errB == nil && bytes.Equal(ca, cb)
}

// parts are the parts of a spec that the patches change.
type parts struct {
	spec, container, replicated map[string]any
}

// open reads a spec and finds its container spec and replicated mode, which every spec of TierPlan's service has.
func open(raw json.RawMessage) (parts, error) {
	var p parts
	doc, err := decode(raw)
	if err != nil {
		return p, err
	}
	p.spec, _ = doc.(map[string]any)
	task, _ := p.spec["TaskTemplate"].(map[string]any)
	mode, _ := p.spec["Mode"].(map[string]any)
	p.container, _ = task["ContainerSpec"].(map[string]any)
	p.replicated, _ = mode["Replicated"].(map[string]any)
	switch {
	case p.spec == nil:
		return p, errors.New("the service has no spec")
	case p.container == nil:
		return p, errors.New("the service's spec names no container")
	case p.replicated == nil:
		return p, errors.New("the service is not a replicated one")
	}
	return p, nil
}

// dropRouteMount takes the bind of the host's route file out of the container spec's mounts, and says whether there
// was one. The other mounts stay as they were read, and an emptied list stays as an empty one, which swarm reads as
// none.
func (p parts) dropRouteMount() bool {
	mounts, _ := p.container["Mounts"].([]any)
	kept := slices.DeleteFunc(slices.Clone(mounts), func(v any) bool {
		m, _ := v.(map[string]any)
		kind, _ := m["Type"].(string)
		source, _ := m["Source"].(string)
		return routemount.Is(mount.Type(kind), source)
	})
	if len(kept) == len(mounts) {
		return false
	}
	p.container["Mounts"] = kept
	return true
}

// update are the spec's update settings, made when it has none.
func (p parts) update() map[string]any {
	u, ok := p.spec["UpdateConfig"].(map[string]any)
	if !ok {
		u = map[string]any{}
		p.spec["UpdateConfig"] = u
	}
	return u
}

func (p parts) switchTo(image string) {
	p.container["Image"] = image
	u := p.update()
	u["Order"], u["Parallelism"], u["FailureAction"] = "stop-first", json.Number("1"), "pause"
}

// decode reads one JSON value with its numbers as they are written.
func decode(raw json.RawMessage) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("read the service's spec: %w", err)
	}
	return out, nil
}

// encode writes a value with its keys in the order of their names and its strings as they are.
func encode(v any) (json.RawMessage, error) {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("write the service's spec: %w", err)
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}

func canonical(raw json.RawMessage) (json.RawMessage, error) {
	v, err := decode(raw)
	if err != nil {
		return nil, err
	}
	return encode(v)
}
