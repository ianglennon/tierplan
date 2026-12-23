// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"cmp"
	"container/list"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/janitor"
)

// The images list says of every copy whether a bulk delete of scope unused would remove it, and why
// not (CLEAN-02, D-13). It asks the delete's own judge, over facts the delete's own builder makes
// (D-11), so the page and the server cannot disagree. Two inputs differ, because a list is read on
// every page view: the services are the cluster cache's and not read live, and the first-seen times
// are stamped here, which a delete never does (D-04). Nor does the list read a node's clock, which a
// delete does before it trusts a tag time (nodeClockAgrees): a node whose clock is out has its images
// shown by that time and kept by the delete. What the list says is advice: the delete judges again.

const (
	// tagTimeTTL is how long the list keeps an engine's answer for when an image was tagged, and
	// tagTimeEntries how many it keeps.
	tagTimeTTL     = 5 * time.Minute
	tagTimeEntries = 5000
	// tagTimesTimeout bounds the inspects of one request. An image not reached by then is told as
	// cannot_tell until a later read.
	tagTimesTimeout = 10 * time.Second
)

// tagKey names an answer of the cache. The names are part of it, so a retag asks the engine again.
type tagKey struct{ envID, nodeID, imageID, names string }

// tagTime is one answer: when it was read, and the engine's tag time, zero when it has none.
type tagTime struct {
	key    tagKey
	read   time.Time
	tagged time.Time
}

// tagTimes is the cache of the engines' tag times, which only an inspect of each image gives. A
// server has one for all its environments. A nil one keeps nothing.
type tagTimes struct {
	max   int
	mu    sync.Mutex
	byKey map[tagKey]*list.Element
	// order holds each tagTime, the oldest read first.
	order *list.List
}

func newTagTimes(max int) *tagTimes {
	return &tagTimes{max: max, byKey: map[tagKey]*list.Element{}, order: list.New()}
}

// get is the answer for k, when one was read less than tagTimeTTL before now.
func (t *tagTimes) get(k tagKey, now time.Time) (time.Time, bool) {
	if t == nil {
		return time.Time{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.byKey[k]
	if !ok {
		return time.Time{}, false
	}
	v, ok := e.Value.(tagTime)
	if !ok || now.Sub(v.read) >= tagTimeTTL {
		return time.Time{}, false
	}
	return v.tagged, true
}

// put keeps the answer read at now, and drops the oldest ones over the bound.
func (t *tagTimes) put(k tagKey, tagged, now time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.byKey[k]; ok {
		t.order.Remove(e)
	}
	t.byKey[k] = t.order.PushBack(tagTime{key: k, read: now, tagged: tagged})
	for t.order.Len() > t.max {
		if oldest, ok := t.order.Remove(t.order.Front()).(tagTime); ok {
			delete(t.byKey, oldest.key)
		}
	}
}

// imageBlocks is what the list says of the copies of an environment.
type imageBlocks struct {
	// copies holds every copy judged, by node ID and image ID: nil is one that can be deleted.
	copies         map[[2]string]*janitor.ImageBlock
	servicesUnread bool
	// unreadable are the stacks whose images cannot be told, by name.
	unreadable []UnreadableStackBody
}

// blockOf is what holds the copy, and whether anything does. A copy that was not judged is held.
func (b imageBlocks) blockOf(nodeID, imageID string) (janitor.ImageBlock, bool) {
	block, judged := b.copies[[2]string{nodeID, imageID}]
	switch {
	case !judged:
		return janitor.ImageBlock{Code: janitor.UnusedCannotTell, Source: janitor.SourceRecords}, true
	case block == nil:
		return janitor.ImageBlock{}, false
	}
	return *block, true
}

// body is the block of the copy as a row carries it; nil for one that can be deleted.
func (b imageBlocks) body(nodeID, imageID string) *ImageBlockBody {
	block, held := b.blockOf(nodeID, imageID)
	if !held {
		return nil
	}
	body := blockBody(block)
	return &body
}

// tagMiss is a copy whose engine has to be asked when it was tagged.
type tagMiss struct {
	key  tagKey
	copy janitor.ImageCopy
	// read says that tagged is the engine's answer.
	read   bool
	tagged time.Time
}

// blocksOf judges every copy of the aggregate, whatever the page is narrowed to: the counts are over
// all of them, and the first-seen time of each starts here (D-04).
func blocksOf(ctx context.Context, d ImagesDeps, envID string, agg envs.Aggregate) imageBlocks {
	f := buildUnusedFacts(ctx, d, envID, agg, listSources(ctx, d, envID, agg))
	// Taken after the engine's read, so a time is never older than what was read.
	now := d.now()
	out := imageBlocks{
		copies: make(map[[2]string]*janitor.ImageBlock, len(agg.Images)), servicesUnread: f.servicesUnread,
		unreadable: []UnreadableStackBody{},
	}
	for _, s := range f.stacks {
		if s.Unreadable {
			out.unreadable = append(out.unreadable, UnreadableStackBody{ID: s.ID, Name: s.Name})
		}
	}
	slices.SortFunc(out.unreadable, func(a, b UnreadableStackBody) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
	})

	// A node's containers and images were one read, so they are never unread here: a node whose
	// containers could not be listed does not report, and none of its images is listed.
	// A container uses the image it was made from and every image it mounts, which the engine names
	// only as the mount was written, so that is matched as a service's spec is. The delete asks the
	// engine itself (dockerx.ImageUsers).
	containers := map[[2]string][]string{}
	mounts := map[string][]envs.ContainerRow{}
	for _, c := range agg.Containers {
		k := [2]string{c.NodeID, c.ImageID}
		containers[k] = append(containers[k], c.Name)
		if len(c.ImageMounts()) > 0 {
			mounts[c.NodeID] = append(mounts[c.NodeID], c)
		}
	}
	judge := func(c janitor.ImageCopy, tagTimeUnread bool) *janitor.ImageBlock {
		users := slices.Clone(containers[[2]string{c.NodeID, c.ID}])
		for _, m := range mounts[c.NodeID] {
			if slices.ContainsFunc(m.ImageMounts(), func(ref string) bool { return janitor.NamesImage(ref, c, f.heldDigests) }) {
				users = append(users, m.Name)
			}
		}
		judged, holds := f.holds(c, users, false, tagTimeUnread)
		if block, held := janitor.JudgeUnused(judged, holds, now); held {
			return &block
		}
		return nil
	}

	var misses []*tagMiss
	for _, row := range agg.Images {
		c := janitor.ImageCopy{
			NodeID: row.NodeID, ID: row.ID, Labels: row.Labels,
			Tags:    slices.DeleteFunc(slices.Clone(row.RepoTags), janitor.IsPlaceholder),
			Digests: slices.DeleteFunc(slices.Clone(row.RepoDigests), janitor.IsPlaceholder),
		}
		// With the tag time unread the copy is always held. Only where that is all that holds it does
		// the engine have to be asked, so an image something uses is never inspected.
		block := judge(c, true)
		out.copies[[2]string{c.NodeID, c.ID}] = block
		if block == nil || block.Code != janitor.UnusedCannotTell || block.Source != janitor.SourceRecords {
			continue
		}
		names := slices.Sorted(slices.Values(slices.Concat(c.Tags, c.Digests)))
		key := tagKey{envID: envID, nodeID: c.NodeID, imageID: c.ID, names: strings.Join(names, "\n")}
		if tagged, ok := d.tagTimes.get(key, now); ok {
			c.LastTagTime = tagged
			out.copies[[2]string{c.NodeID, c.ID}] = judge(c, false)
			continue
		}
		misses = append(misses, &tagMiss{key: key, copy: c})
	}

	readTagTimes(ctx, d, envID, misses)
	for _, m := range misses {
		if !m.read {
			continue
		}
		d.tagTimes.put(m.key, m.tagged, now)
		m.copy.LastTagTime = m.tagged
		out.copies[[2]string{m.copy.NodeID, m.copy.ID}] = judge(m.copy, false)
	}
	return out
}

// listSources are the two inputs of the guards that the list reads its own way: the services from
// the cluster cache, and the first-seen times, which it stamps.
func listSources(ctx context.Context, d ImagesDeps, envID string, agg envs.Aggregate) unusedSources {
	var src unusedSources
	if swarmAggregate(agg) {
		src.Services, src.ServicesUnread = cachedServiceRefs(ctx, d, envID)
	}

	images := make([]janitor.SeenImage, 0, len(agg.Images))
	for _, img := range agg.Images {
		images = append(images, janitor.SeenImage{NodeID: img.NodeID, ImageID: img.ID})
	}
	// The nodes of the aggregate are those whose images were read; one that did not answer keeps
	// its times.
	reporting := make([]string, 0, len(agg.Nodes))
	for _, n := range agg.Nodes {
		reporting = append(reporting, n.ID)
	}
	seen, err := (janitor.FirstSeenStore{St: d.Store}).Stamp(ctx, envID, images, reporting, d.now())
	if err != nil {
		d.Log.Warn("a source could not be read for the images list, so what it could hold is shown as kept",
			"environment", envID, "source", janitor.SourceRecords, "error", err)
		src.FirstSeenUnread = true
	}
	src.FirstSeen = seen
	return src
}

// cachedServiceRefs are the service specs of the last cluster read, or true when they are unread:
// never read, without a quorum, or not read again since a read failed. What an earlier read knew says
// nothing about what the services name now, and a delete, which reads them live, would say so.
func cachedServiceRefs(ctx context.Context, d ImagesDeps, envID string) ([]dockerx.ServiceRef, bool) {
	if d.Clusters == nil {
		return nil, true
	}
	st, err := d.Clusters.State(ctx, envID)
	if err != nil || !st.Known() || st.AttemptedAt.After(st.FetchedAt) {
		return nil, true
	}
	return st.ServiceRefs, false
}

// readTagTimes asks the engines when the missed images were tagged, for at most tagTimesTimeout. One
// that fails or is not reached stays unread.
func readTagTimes(ctx context.Context, d ImagesDeps, envID string, misses []*tagMiss) {
	if len(misses) == 0 {
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, tagTimesTimeout)
	defer cancel()
	byNode := map[string][]*tagMiss{}
	for _, m := range misses {
		byNode[m.copy.NodeID] = append(byNode[m.copy.NodeID], m)
	}
	eachByNode(readCtx, byNode, func(m *tagMiss) {
		err := d.Aggregator.OnNode(readCtx, envID, m.copy.NodeID, func(c *dockerx.Client) error {
			det, _, err := c.ImageDetail(readCtx, m.copy.ID)
			if err == nil {
				m.tagged, m.read = det.LastTagTime, true
			}
			return err
		})
		if err != nil {
			d.Log.Debug("could not inspect an image for the images list", "environment", envID, "node", m.copy.NodeID, "error", err)
		}
	})
	unread := 0
	for _, m := range misses {
		if !m.read {
			unread++
		}
	}
	if unread > 0 {
		d.Log.Warn("some images could not be inspected for the images list, so they are shown as kept",
			"environment", envID, "images", unread)
	}
}

// eachByNode runs do for every item, at most perNodeCalls at once for one node and bulkParallel in
// all, and starts nothing once ctx is done. Each node has its own workers, so a slow one holds no more
// than its own share of the calls.
func eachByNode[T any](ctx context.Context, byNode map[string][]T, do func(T)) {
	all := make(chan struct{}, bulkParallel)
	var wg sync.WaitGroup
	for _, items := range byNode {
		queue := make(chan T, len(items))
		for _, item := range items {
			queue <- item
		}
		close(queue)
		for range min(perNodeCalls, len(items)) {
			wg.Go(func() {
				for item := range queue {
					select {
					case all <- struct{}{}:
					case <-ctx.Done():
						return
					}
					// A free slot and a done context can both be ready, and select takes either.
					if ctx.Err() == nil {
						do(item)
					}
					<-all
				}
			})
		}
	}
	wg.Wait()
}
