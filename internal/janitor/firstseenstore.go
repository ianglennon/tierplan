// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package janitor

import (
	"context"
	"fmt"
	"time"

	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// SeenImage names one image on one node.
type SeenImage struct{ NodeID, ImageID string }

// FirstSeenStore keeps when TierPlan first saw each image on each node (Phase 48, D-04). A bulk delete of unused
// images leaves alone an image that arrived less than an hour ago, and this is the time it goes by where the engine
// has none of its own. A time here may make an image look newer than it is, never older.
//
// Only reads call Stamp: the janitor's read and the images list. A delete request never does (D-04). It would start
// the clock of an image nobody had looked at and then refuse it, so the request reads the times with List, and an
// image without one has not been timed.
type FirstSeenStore struct {
	St *store.Store
}

// List gives the time of every image of one environment that has one. A FirstSeenStore with no store holds none.
func (f FirstSeenStore) List(ctx context.Context, envID string) (map[SeenImage]time.Time, error) {
	if f.St == nil {
		return nil, nil
	}
	rows, err := f.St.RQ.ListImageFirstSeen(ctx, envID)
	if err != nil {
		return nil, fmt.Errorf("read when the images were first seen: %w", err)
	}
	seen := make(map[SeenImage]time.Time, len(rows))
	for _, r := range rows {
		seen[SeenImage{r.NodeID, r.ImageID}] = time.Unix(0, r.FirstSeenAt).UTC()
	}
	return seen, nil
}

// Stamp records what a read of one environment found and gives the time of every image of it, starting the clock at
// now for an image seen on its node for the first time. reporting is the IDs of the nodes whose images were read:
// an image that is gone from one of them loses its time, so one that is pulled again starts again, and a node that
// is not among them keeps its times. An image with no ID is skipped.
//
// It writes, in one transaction, only when an image is new or gone, so a page that is refreshed does not take the
// database's one writer each time. A FirstSeenStore with no store keeps no time.
func (f FirstSeenStore) Stamp(ctx context.Context, envID string, images []SeenImage, reporting []string, now time.Time) (map[SeenImage]time.Time, error) {
	if f.St == nil {
		return nil, nil
	}
	seen, err := f.List(ctx, envID)
	if err != nil {
		return nil, err
	}
	now = now.UTC()
	times := make(map[SeenImage]time.Time, len(images))
	var fresh []SeenImage
	for _, img := range images {
		if _, done := times[img]; done || img.ImageID == "" {
			continue
		}
		at, ok := seen[img]
		if !ok {
			at = now
			fresh = append(fresh, img)
		}
		times[img] = at
	}
	reported := make(map[string]bool, len(reporting))
	for _, id := range reporting {
		reported[id] = true
	}
	var gone []SeenImage
	for img := range seen {
		if _, live := times[img]; !live && reported[img.NodeID] {
			gone = append(gone, img)
		}
	}
	if len(fresh) == 0 && len(gone) == 0 {
		return times, nil
	}
	if err := f.write(ctx, envID, now, fresh, gone); err != nil {
		return nil, fmt.Errorf("record when the images were first seen: %w", err)
	}
	return times, nil
}

// Forget drops the time of one image on one node, for an image TierPlan itself removed, so the same image pulled
// again starts a new hour. An image with no time is not an error.
func (f FirstSeenStore) Forget(ctx context.Context, envID, nodeID, imageID string) error {
	if f.St == nil {
		return nil
	}
	if err := f.St.Q.DeleteImageFirstSeen(ctx, sqlc.DeleteImageFirstSeenParams{
		EnvID: envID, NodeID: nodeID, ImageID: imageID,
	}); err != nil {
		return fmt.Errorf("forget when the image was first seen: %w", err)
	}
	return nil
}

// write starts the clocks of fresh and drops those of gone in one transaction.
func (f FirstSeenStore) write(ctx context.Context, envID string, now time.Time, fresh, gone []SeenImage) error {
	tx, err := f.St.Write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := f.St.Q.WithTx(tx)
	for _, img := range fresh {
		if err := q.InsertImageFirstSeen(ctx, sqlc.InsertImageFirstSeenParams{
			EnvID: envID, NodeID: img.NodeID, ImageID: img.ImageID, FirstSeenAt: now.UnixNano(),
		}); err != nil {
			return err
		}
	}
	for _, img := range gone {
		if err := q.DeleteImageFirstSeen(ctx, sqlc.DeleteImageFirstSeenParams{
			EnvID: envID, NodeID: img.NodeID, ImageID: img.ImageID,
		}); err != nil {
			return err
		}
	}
	return tx.Commit()
}
