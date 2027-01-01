// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"sync"
	"time"
)

// The time limits of a rollout (D-22), all on the injected clock. None is a setting. The times named as measured are the
// longest that the rollout run saw on a dev swarm of four nodes and a standalone host (make rollout-smoke, on Engine 29);
// TestLimitsFitWhatWasMeasured holds each limit to at least four times its own.
const (
	// SettleAfterStart is how long after the hosts may connect again no time limit is applied: after a restart, which is what
	// an update of the server is, the agents and proxies connect one after another, each within its longest reconnect delay of
	// a minute, and a host that has not yet is not one that is gone. A server that was just updated refuses them until its
	// probation is over, so this does not count from the start of the process (reach). The limits of what was under way then
	// run from the same moment (limitPassed).
	SettleAfterStart = 90 * time.Second
	// NotWrittenFor is how long an opened part may stay unwritten before what the loop ran into stands as its outcome. The
	// loop passes every few seconds once woken, so two minutes leave room for many passes and a short outage. Measured:
	// written within a tenth of a second of the opening.
	NotWrittenFor = 2 * time.Minute
	// BusyFor is how long a part that something else holds (a lock, a paused environment) is waited for before it is skipped
	// as busy: a deploy of a large stack ends well within it.
	BusyFor = 10 * time.Minute
	// PutBackRetryFor is how long a way back that could not be sent, or whose outcome cannot be read, is tried again.
	PutBackRetryFor = 5 * time.Minute

	// ProxySwarm and ProxyPerNode are the limit of a swarm's proxies, the second once per row. Swarm gives a proxy up only
	// after its health check did (a start period of 10 minutes and 3 tries 30 seconds apart) and then takes it back, so the
	// limit for one node is well past that. Each further node adds one stop, start and reconnect. Measured: 119 s from the
	// write on four nodes.
	ProxySwarm   = 15 * time.Minute
	ProxyPerNode = 2 * time.Minute
	// ProxyStandalone is the limit of a standalone host's proxy: one container on a host whose network is up starts and
	// connects in seconds, and it is the server that takes it back, so a broken one is not left down for long. The deploy
	// that takes the claim pulls the image first, so the limit runs from the end of that deploy. Measured: 15 s from the
	// write.
	ProxyStandalone = 5 * time.Minute
	// ProxyPull is how long that deploy may pull (stackops). One that is not over after ProxyPull and the limit is not
	// waited for any more.
	ProxyPull = 30 * time.Minute

	// KeepalivedBefore is how long keepalived waits for a node that could take the virtual IP over, which is time for a node
	// that has just been restarted by the proxies' update to come back. Measured: one was there at once.
	KeepalivedBefore = 5 * time.Minute
	// KeepalivedAfter and KeepalivedPerNode are the limit after the write, the second once per row: a helper starts in
	// seconds and an election settles in a few, and the reader reads the logs every 2 seconds, but swarm rolls the service
	// node by node. Measured: 76 s from the write to one holder and one standby on four nodes.
	KeepalivedAfter   = 3 * time.Minute
	KeepalivedPerNode = 75 * time.Second

	// AgentStandalone is the limit of the agent of one host: the 10 minutes in which it may pull its image, which it does
	// before anything else and of which nothing is heard, and AgentStandaloneBack. Measured: 3 s from the message to the
	// agent back.
	AgentStandalone = 10*time.Minute + AgentStandaloneBack
	// AgentStandaloneBack is how long the way back of such an agent may take, which is its own helper's and pulls nothing:
	// longer than the 150 seconds the updater gives a new container to be confirmed, so that the updater's own word comes
	// first.
	AgentStandaloneBack = 150*time.Second + time.Minute
	// AgentSwarm and AgentPerNode are the limit of a swarm's agent service, the second once per row: longer than the 15
	// minutes the updater waits. Measured: 83 s from the message to all back on four nodes, a restart of the server among
	// them.
	AgentSwarm   = 15 * time.Minute
	AgentPerNode = 45 * time.Second
)

// reach is since when the agents and proxies may connect to this process. The coordinator and its drivers share one.
type reach struct {
	mu sync.Mutex
	at time.Time
}

func (r *reach) set(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.at = now
}

// since is when they may connect since, zero while they may not yet.
func (r *reach) since() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.at
}

// counted is from, or since when the hosts may connect when that is later: time in which no server ran, or in which it
// refused them, counts against nothing (D-29).
func (r *reach) counted(from time.Time) time.Time {
	if at := r.since(); at.After(from) {
		return at
	}
	return from
}

// settled reports whether the hosts have had SettleAfterStart to connect.
func (r *reach) settled(now time.Time) bool {
	at := r.since()
	return !at.IsZero() && now.Sub(at) >= SettleAfterStart
}

// limitPassed reports whether limit has passed since since, as this process may hold it against a host: the limit runs
// from when the hosts may connect at the earliest, and not before they are settled. A time that is not on record has not.
func (r *reach) limitPassed(now, since time.Time, limit time.Duration) bool {
	return !since.IsZero() && r.settled(now) && now.Sub(r.counted(since)) >= limit
}
