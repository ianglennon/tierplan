// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import "time"

// The time limits of a rollout (D-22), all on the injected clock. None is a setting. The times named as measured are the
// longest that the rollout run saw on a dev swarm of four nodes and a standalone host (make rollout-smoke, on Engine 29);
// TestLimitsFitWhatWasMeasured holds each limit to at least four times its own.
const (
	// SettleAfterStart is how long after the process started no time limit is applied: after a restart, which is what an
	// update of the server is, the agents and proxies connect one after another, each within its longest reconnect delay of a
	// minute, and a host that has not yet is not one that is gone. The limits of what was under way then run from the start
	// of the process (limitPassed).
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
	// connects in seconds, and it is the server that takes it back, so a broken one is not left down for long. Measured:
	// 15 s from the write.
	ProxyStandalone = 5 * time.Minute

	// KeepalivedBefore is how long keepalived waits for a node that could take the virtual IP over, which is time for a node
	// that has just been restarted by the proxies' update to come back. Measured: one was there at once.
	KeepalivedBefore = 5 * time.Minute
	// KeepalivedAfter and KeepalivedPerNode are the limit after the write, the second once per row: a helper starts in
	// seconds and an election settles in a few, and the reader reads the logs every 2 seconds, but swarm rolls the service
	// node by node. Measured: 76 s from the write to one holder and one standby on four nodes.
	KeepalivedAfter   = 3 * time.Minute
	KeepalivedPerNode = 45 * time.Second

	// AgentStandalone is the limit of the agent of one host: longer than the 150 seconds the updater gives the new container
	// to be confirmed, so that the updater's own word comes first. Measured: 3 s from the message to the agent back.
	AgentStandalone = 150*time.Second + time.Minute
	// AgentSwarm and AgentPerNode are the limit of a swarm's agent service, the second once per row: longer than the 15
	// minutes the updater waits. Measured: 83 s from the message to all back on four nodes, a restart of the server among
	// them.
	AgentSwarm   = 15 * time.Minute
	AgentPerNode = 30 * time.Second
)

// counted is from, or born when that is later: time in which no server ran counts against nothing (D-29).
func counted(born, from time.Time) time.Time {
	if born.After(from) {
		return born
	}
	return from
}

// limitPassed reports whether limit has passed since since, as a process that was started at born may hold it against a
// host: the limit runs from the later of the two, and not within SettleAfterStart. A time that is not on record has not.
func limitPassed(now, born, since time.Time, limit time.Duration) bool {
	return !since.IsZero() && now.Sub(counted(born, since)) >= limit && now.Sub(born) >= SettleAfterStart
}
