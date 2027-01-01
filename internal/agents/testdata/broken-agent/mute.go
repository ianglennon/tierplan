// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Command mute is the entry point of the two broken agent images of the swarm tests
// (internal/agents, TestAgentServiceRollback). `make agent-release-images` builds it,
// no part of TierPlan does.
//
//	mute exit   ends at once with status 1: a new version that dies.
//	mute        runs the image's real agent where it can never connect: a new version
//	            that runs, and only its health check says that something is wrong.
package main

import (
	"fmt"
	"os"
	"syscall"
)

const agent = "/usr/local/bin/tierplan-agent"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "exit" {
		os.Exit(1)
	}
	// An address nothing answers at (TEST-NET-1). The address alone is not enough: the
	// state volume holds the addresses the old agent learned (urls.json), and the new one
	// would dial those, so it gets a state directory of its own. The health check is not
	// started by this program, so it still reads the real state directory, where the proof
	// is the old version's.
	for name, value := range map[string]string{
		"TIERPLAN_AGENT_URL":       "wss://192.0.2.1:7480/agent/connect",
		"TIERPLAN_AGENT_STATE_DIR": "/var/lib/tierplan-mute",
	} {
		if err := os.Setenv(name, value); err != nil {
			fail(err)
		}
	}
	// The agent replaces this process, so it is the container's first process and gets the
	// engine's signals as it does in the real image.
	fail(syscall.Exec(agent, []string{agent}, os.Environ()))
}

func fail(err error) {
	_, _ = fmt.Fprintln(os.Stderr, "mute:", err)
	os.Exit(1)
}
