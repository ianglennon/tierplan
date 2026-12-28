// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// A server that is a task of a swarm service is updated by an update of the service, and its container is not touched:
// swarm stops the old task and starts the new one. The helper makes that one write and then watches the new task's
// container as it watches any new server.

// updateService goes on with the update of a swarm service from where it stands.
func (r *run) updateService(ctx context.Context, at standing) error {
	switch {
	case at.next == selfupdatewire.StepUpdated:
		// The new server has passed.
		return r.makeFinal(ctx)
	case !at.claimed:
		won, err := r.Folder.Claim(selfupdatewire.Claim{UpdateID: r.plan.UpdateID, By: selfupdatewire.PartyHelper, At: r.now()})
		if err != nil {
			return err
		}
		if !won {
			return errors.New("the update was claimed by someone else in this moment")
		}
	}
	if r.standsAt() == "" {
		if err := r.step(ctx, selfupdatewire.StepClaim); err != nil {
			return err
		}
	}
	// A run that was taken up again while it watched has nothing left to write, and the new server may have said long
	// ago that it was ready.
	r.again = at.next == selfupdatewire.StepObserving
	if !r.again {
		if err := r.step(ctx, selfupdatewire.StepStarted); err != nil {
			return err
		}
		sent, err := r.writeSpec(ctx, func(spec json.RawMessage) (json.RawMessage, error) {
			return forwardSpec(spec, r.plan.To.Image)
		})
		if err != nil {
			return r.fail(ctx, selfupdatewire.StepStarted, selfupdatewire.ReasonStateChanged, nil, !sent, err)
		}
		if err := r.step(ctx, selfupdatewire.StepObserving); err != nil {
			return err
		}
	}
	id, err := r.newTask(ctx)
	if err != nil {
		return r.fail(ctx, selfupdatewire.StepObserving, selfupdatewire.ReasonStateChanged, nil, false, err)
	}
	if err := r.record(func(j *selfupdatewire.Journal) { j.NewContainerID = id }); err != nil {
		r.Log.Warn("cannot write the new server's container into the journal", "error", err)
	}
	verdict, err := r.Observe(ctx, id)
	if err != nil {
		return err
	}
	if verdict != nil {
		return r.fail(ctx, selfupdatewire.StepObserving, selfupdatewire.ReasonStateChanged, verdict.ExitCode, false, verdict.Cause)
	}
	return r.makeFinal(ctx)
}

// writeSpec changes the spec of the plan's service with patch and sends it back against the version it was read at. It
// is the one function of the helper that writes a service (D-35). A spec that patch leaves as it was is not sent. sent
// says that the write went out, so that the service may have been changed.
func (r *run) writeSpec(ctx context.Context, patch func(json.RawMessage) (json.RawMessage, error)) (sent bool, err error) {
	id := r.plan.Server.Service.ID
	var raw []byte
	var gone error
	err = r.asked(ctx, func(ctx context.Context) (err error) {
		_, raw, err = r.Engine.ServiceInspect(ctx, id)
		// That there is no such service is an answer.
		if errors.Is(err, dockerx.ErrServiceNotFound) {
			gone, err = err, nil
		}
		return err
	})
	if err = errors.Join(err, gone); err != nil {
		return false, fmt.Errorf("read the service: %w", err)
	}
	var doc struct {
		Version struct{ Index uint64 }
		Spec    json.RawMessage
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false, fmt.Errorf("read the service: %w", err)
	}
	was, err := decodeSpec(doc.Spec)
	if err != nil {
		return false, err
	}
	before, err := encodeSpec(was)
	if err != nil {
		return false, err
	}
	want, err := patch(doc.Spec)
	if err != nil {
		return false, err
	}
	if bytes.Equal(want, before) {
		return false, nil
	}
	err = r.change(ctx, callTimeout, func(ctx context.Context) error {
		sent = true
		return r.Engine.ServiceSpecUpdate(ctx, id, doc.Version.Index, want)
	})
	if err != nil {
		return sent, fmt.Errorf("update the service: %w", err)
	}
	return sent, nil
}

// newTask waits until the service has a task on this node that runs the new image and whose container was started, and
// returns that container. It waits as long as the new server may take to be ready.
func (r *run) newTask(ctx context.Context) (string, error) {
	svc := r.plan.Server.Service
	filter := dockerx.TaskFilter{ServiceIDs: []string{svc.ID}, NodeIDs: []string{svc.NodeID}}
	for deadline := r.now().Add(time.Duration(r.plan.ReadyLimitSeconds) * time.Second); ; {
		if ended, err := r.Folder.EndedByOther(r.plan.UpdateID); err == nil && ended {
			return "", errEnded
		}
		var rows []dockerx.TaskRow
		if err := r.asked(ctx, func(ctx context.Context) (err error) {
			rows, err = r.Engine.Tasks(ctx, filter)
			return err
		}); err != nil {
			return "", fmt.Errorf("read the tasks of the service: %w", err)
		}
		// The newest comes first: it is the one that swarm made last.
		for _, t := range rows {
			if t.Image != r.plan.To.Image || t.ContainerID == "" {
				continue
			}
			// A task has a container before the engine has started it, which is no fault of the new server.
			switch in, err := r.read(ctx, t.ContainerID); {
			case dockerx.IsNotFound(err):
			case err != nil:
				return "", fmt.Errorf("read the new task's container: %w", err)
			case in.State != nil && in.State.Status != container.StateCreated:
				return t.ContainerID, nil
			}
			break
		}
		if !r.now().Before(deadline) {
			return "", errors.New("swarm started no task with the new image on this node in time")
		}
		if r.sinceBeat() >= r.Timing.BeatEvery {
			r.beat()
		}
		if err := r.pause(ctx); err != nil {
			return "", err
		}
	}
}

// decodeSpec reads a service's spec with every field it has and every number as it is written.
func decodeSpec(spec json.RawMessage) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(spec))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("read the service's spec: %w", err)
	}
	if out == nil {
		return nil, errors.New("the service has no spec")
	}
	return out, nil
}

// encodeSpec writes a spec, its strings as they are.
func encodeSpec(spec map[string]any) (json.RawMessage, error) {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(spec); err != nil {
		return nil, fmt.Errorf("write the service's spec: %w", err)
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}

// forwardSpec is spec, the spec of a service as the engine answers it, changed for the switch to image: the image and
// three update settings, and nothing else (D-09, D-11). Stop-first, so that the old server has gone before the new one
// opens the database, one task at a time, and pause, so that swarm does not roll back on its own over a database that
// has been migrated. It works on the raw JSON, so that no field this program does not know is lost.
func forwardSpec(spec json.RawMessage, image string) (json.RawMessage, error) {
	s, err := decodeSpec(spec)
	if err != nil {
		return nil, err
	}
	task, _ := s["TaskTemplate"].(map[string]any)
	cs, ok := task["ContainerSpec"].(map[string]any)
	if !ok {
		return nil, errors.New("the service's spec names no container")
	}
	cs["Image"] = image
	update, ok := s["UpdateConfig"].(map[string]any)
	if !ok {
		update = map[string]any{}
		s["UpdateConfig"] = update
	}
	update["Order"], update["Parallelism"], update["FailureAction"] = "stop-first", json.Number("1"), "pause"
	return encodeSpec(s)
}
