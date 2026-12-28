// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package quiesce is the note by which a server says that it has stopped serving on purpose, while it carries out an
// update of TierPlan, and by which `tierplan healthcheck` in the same container tells that from a server that has hung
// or died (D-46).
//
// The note is a file of the exchange folder that names the server's container and the time it was written. The server
// writes it again and again, so it goes stale by itself when the server ends without removing it, and it never counts
// for another container. It is this build's own: only the build that wrote it reads it, so it is no part of the frozen
// format of proto/selfupdatewire, and its name stands here alone.
package quiesce

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
)

const (
	// file is the note in the exchange folder.
	file = "quiesced.json"
	// every is how often the note is written.
	every = 10 * time.Second
	// freshFor is how far the time of the note may be from now, behind or ahead, for the note to count.
	freshFor = 60 * time.Second
	// maxSize is the most that is read of the note.
	maxSize = 4 << 10
)

type note struct {
	ContainerID string    `json:"containerId"`
	At          time.Time `json:"at"`
}

// Clock dates the note and counts the time between two writes. A stackops.Clock is one.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

// Keep writes the note that the server of the container containerID is alive in dataDir: at once, before it returns, and
// then every 10 seconds until end is called or ctx ends. end removes the note; calling it again does nothing. A note
// that cannot be written is logged once and stops nothing. Without a containerID nothing is written, since no check
// could tell whose note it is.
func Keep(ctx context.Context, dataDir, containerID string, clock Clock, log *slog.Logger) (end func()) {
	if containerID == "" {
		return func() {}
	}
	folder := exchange.Open(dataDir)
	warned := false
	write := func() {
		raw, err := json.Marshal(note{ContainerID: containerID, At: clock.Now().UTC()})
		if err == nil {
			err = folder.WriteOwn(file, raw)
		}
		if err != nil && !warned {
			warned = true
			log.Warn("could not note that the server is alive while it does not serve, so the engine may take it for hung", "error", err)
		}
	}
	write()
	// Each wait is armed once the note before it is written.
	next := clock.After(every)
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-next:
			}
			write()
			next = clock.After(every)
		}
	}()
	return sync.OnceFunc(func() {
		close(stop)
		<-stopped // no write follows the removal
		if err := os.Remove(folder.Path(file)); err != nil && !errors.Is(err, fs.ErrNotExist) && !warned {
			log.Warn("could not remove the note that the server is alive; it goes stale by itself", "error", err)
		}
	})
}

// Fresh says whether dataDir holds the note of the container containerID, written within 60 seconds of now. A note that
// cannot be read, or that is not the plain file the server writes, is none. It changes nothing.
func Fresh(dataDir, containerID string, now time.Time) bool {
	if containerID == "" {
		return false
	}
	raw, there, err := exchange.Open(dataDir).ReadOwn(file, maxSize)
	if err != nil || !there {
		return false
	}
	var n note
	if json.Unmarshal(raw, &n) != nil || n.ContainerID != containerID {
		return false
	}
	age := now.Sub(n.At)
	return age >= -freshFor && age <= freshFor
}
