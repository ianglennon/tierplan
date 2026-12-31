// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"database/sql"
	"errors"
)

// What a new process does with the parts that are under way (D-29). Everything a rollout goes by is in the database or is
// read anew from the hosts, so there is little: it wakes whatever does the work, and it gives back a claim whose write
// never happened. A way back that is claimed and has no answer is taken up by putBack, which tells its driver that it was
// claimed before. Time limits run from the start of the process (limitPassed).

// resumer is a driver that can tell from a host that the claimed write of a part was never made.
type resumer interface {
	// Unwritten reports whether the host shows that the write of p, which is claimed, did not happen. It reports false
	// where nothing can show it, and an error where the host cannot be asked yet.
	Unwritten(ctx context.Context, p part) (bool, error)
}

// wakeFirst wakes, in the first pass of the process, what does the work of the parts under way.
func (c *Coordinator) wakeFirst(ctx context.Context, parts []part) []error {
	if c.woken {
		return nil
	}
	c.woken = true
	var errs []error
	for _, p := range parts {
		if drv, ok := c.drivers[p.Key.Kind]; ok && p.underWay() {
			errs = append(errs, drv.Open(ctx, p))
		}
	}
	return errs
}

// resume gives back the claim of an earlier process whose write never happened, once for each part. A claim of this
// process is left alone: its write may still be on its way. The host is asked from the first pass on, but the claim is
// given back only after SettleAfterStart, when what has to be connected for the answer is, and a host that does not answer
// is asked again in later passes. It returns the parts that this pass does not judge: those it waits with, and those it
// gave back and has just woken the writer of.
func (c *Coordinator) resume(ctx context.Context, run Run, parts []part) (aside map[PartKey]bool, released bool, errs []error) {
	aside = map[PartKey]bool{}
	for _, p := range parts {
		drv, ok := c.drivers[p.Key.Kind].(resumer)
		if !ok || c.resumed[p.Key] || !p.underWay() || p.failed() {
			continue
		}
		if w := writeOf(p); !w.claimed || !w.since.Before(c.born) {
			continue
		}
		unwritten, err := drv.Unwritten(ctx, p)
		switch {
		case err != nil: // Look says what a host that cannot be read comes to
			continue
		case !unwritten:
			c.resumed[p.Key] = true
			continue
		}
		aside[p.Key] = true
		if c.clock.Now().Sub(c.born) < SettleAfterStart {
			continue
		}
		err = c.store.InTx(ctx, func(tx *sql.Tx) error {
			if err := c.unmoved(ctx, tx, run); err != nil {
				return err
			}
			return c.store.releaseWrite(ctx, tx, p.Key, stateOf(p.Rows).attempt)
		})
		switch {
		case errors.Is(err, ErrMovedOn):
			continue
		case err != nil:
			errs = append(errs, err)
			continue
		}
		c.resumed[p.Key], released = true, true
		c.log.Info("a write that was claimed before the restart was never made, and is made now",
			"environment_id", p.Key.EnvID, "kind", p.Key.Kind)
		errs = append(errs, c.drivers[p.Key.Kind].Open(ctx, p))
	}
	return aside, released, errs
}

// Unwritten answers for the proxy of a standalone host, which has no version index: the server itself drives its write,
// so a container that is not on the image after a restart was not written. A swarm's service is not answered for here: the
// gate tells its writer by the version index (Verdict.Unmade).
func (d ingressStage) Unwritten(ctx context.Context, p part) (bool, error) {
	if p.Key.Kind != KindProxy {
		return false, nil
	}
	alone, err := d.ingress.Standalone(ctx, p.Key.EnvID)
	if err != nil || !alone {
		return false, err
	}
	f, err := d.facts(ctx, p)
	if err != nil {
		return false, err
	}
	return !SameImage(f.Image, p.Rows[0].ToImage), nil
}

// Unwritten answers for the agents of a swarm: their service still at the version index on record, and not on the image,
// was not written. A standalone host's agent has no index, and one that was sent the message goes on by itself, so nothing
// shows that a claim of it was not sent: it stands, and the message is not sent a second time.
func (d agentStage) Unwritten(ctx context.Context, p part) (bool, error) {
	if p.Key.NodeID != "" {
		return false, nil
	}
	f, err := d.agents.AgentFacts(ctx, p.Key.EnvID)
	switch {
	case errors.Is(err, ErrRemoved):
		return false, nil
	case err != nil:
		return false, err
	case !f.ServiceKnown:
		return false, ErrUnreachable
	}
	w := writeOf(p)
	return w.version != 0 && f.Service.Version == w.version && !SameImage(f.Service.Image, p.Rows[0].ToImage), nil
}
