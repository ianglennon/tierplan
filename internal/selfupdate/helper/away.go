// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
)

// An engine that is away has refused nothing. With live-restore its containers, the helper's among them, live through a
// restart of it, so the helper has to tell the two apart: a refusal ends a step, and an absence is waited out. After
// answerLimit without a word the run ends with errEngineAway and WITHOUT a result. The restart policy starts the helper
// again, also when the engine comes back only later, and it goes on from the journal. A new start is needed besides:
// the socket is mounted as a file, so when the engine has made a new one, a helper that runs never reaches it.
//
// A server that waits for the helper ends the update meanwhile by its own rule (D-74): the helper gives signs for as
// long as it waits, and none once it has ended.

// errEngineAway is that the engine has given no answer for answerLimit. It is no failure of the update (passes).
var errEngineAway = errors.New("the engine does not answer")

// silent says that err is no word of the engine's: it gave none, or it is a manager of a swarm that can decide nothing
// meanwhile (D-50). Such a manager answers some lists only once its own time has run out, and then with the last of
// these (measured, Engines 24 and 29).
func silent(err error) bool {
	return errors.Is(err, errNoAnswer) || dockerx.IsUnreachable(err) || errors.Is(err, dockerx.ErrNoLeader) ||
		err != nil && strings.Contains(err.Error(), "code = DeadlineExceeded")
}

// away says that a change ended with err because the engine is away. One change that does not return is not that yet:
// the engine is asked for something else.
func (r *run) away(ctx context.Context, err error) bool {
	if errors.Is(err, errNoAnswer) {
		err = r.wait(ctx, callTimeout, func(ctx context.Context) error {
			_, err := r.Engine.Probe(ctx)
			return err
		})
	}
	return silent(err)
}

// waitOut is asked by a loop after a call that began at began and ended with err. It says whether the engine is away,
// so that the call does not count, and returns errEngineAway once it has been for answerLimit. since is when the
// absence began, zero while there is none.
func (r *run) waitOut(ctx context.Context, since *time.Time, began time.Time, err error) (bool, error) {
	if !r.away(ctx, err) {
		*since = time.Time{}
		return false, nil
	}
	if since.IsZero() {
		*since = began
		r.Log.Warn("the engine does not answer; nothing is decided until it does", "error", err)
	}
	if r.now().Sub(*since) >= answerLimit {
		return true, engineAway(err)
	}
	return true, nil
}

func engineAway(err error) error { return fmt.Errorf("%w for %s: %w", errEngineAway, answerLimit, err) }

// sign is the beat of a helper that waits. One that was started again and has not heard from the engine since gives
// none: a server that is up would wait for it without end, and may end the update instead (D-74). A change is always
// preceded by a beat of its own (look).
func (r *run) sign() {
	if !r.unheard.Load() {
		r.beat()
	}
}
