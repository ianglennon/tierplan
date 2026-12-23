// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The limits of the images list that its route cannot show (plan 48-09, T-48-26): the size of the
// cache of tag times, and how many inspects run at once.

func TestTagTimesKeepsAnAnswerForItsTimeAndDropsTheOldestOverItsBound(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tagged := start.Add(-time.Hour)
	key := func(image string) tagKey { return tagKey{envID: "env", nodeID: "node", imageID: image} }
	c := newTagTimes(2)
	c.put(key("a"), tagged, start)
	c.put(key("b"), time.Time{}, start)
	if got, ok := c.get(key("a"), start.Add(tagTimeTTL-time.Second)); !ok || !got.Equal(tagged) {
		t.Errorf("a = %v, %v inside its time", got, ok)
	}
	// An engine with no tag time answers that, and it is kept like any other answer.
	if got, ok := c.get(key("b"), start); !ok || !got.IsZero() {
		t.Errorf("b = %v, %v", got, ok)
	}
	if _, ok := c.get(key("a"), start.Add(tagTimeTTL)); ok {
		t.Error("a is still answered once its time is over")
	}
	// a was read again, so b is now the oldest, and the one a third answer drops.
	c.put(key("a"), tagged, start.Add(time.Minute))
	c.put(key("c"), tagged, start.Add(2*time.Minute))
	for image, want := range map[string]bool{"a": true, "b": false, "c": true} {
		if _, ok := c.get(key(image), start.Add(2*time.Minute)); ok != want {
			t.Errorf("%s answered = %v, want %v", image, ok, want)
		}
	}
	if len(c.byKey) != 2 || c.order.Len() != 2 {
		t.Errorf("the cache holds %d and %d entries, want 2", len(c.byKey), c.order.Len())
	}
	var none *tagTimes
	none.put(key("a"), tagged, start)
	if _, ok := none.get(key("a"), start); ok {
		t.Error("a nil cache answered")
	}
}

// A node whose engine never answers holds its own share of the calls and no more, so the other nodes
// are still read, and the request's time ends the wait.
func TestEachByNodeBoundsTheCallsOfANodeAndOfAll(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	defer cancel()

	var mu sync.Mutex
	running := map[string]int{}
	total, mostAll, done := 0, 0, 0
	mostNode := map[string]int{}
	full := make(chan struct{})
	var once sync.Once

	byNode := map[string][]string{}
	// Six nodes that never answer until the context ends: more of them than there are calls in all.
	for n := range 6 {
		node := fmt.Sprintf("node-%d", n)
		for range 10 {
			byNode[node] = append(byNode[node], node)
		}
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		eachByNode(ctx, byNode, func(node string) {
			mu.Lock()
			running[node]++
			total++
			done++
			mostNode[node] = max(mostNode[node], running[node])
			mostAll = max(mostAll, total)
			if total == bulkParallel {
				once.Do(func() { close(full) })
			}
			mu.Unlock()
			<-ctx.Done()
			mu.Lock()
			running[node]--
			total--
			mu.Unlock()
		})
	}()
	testsupport.Await(t, "every call there may be to be under way", full)
	cancel()
	testsupport.Await(t, "the calls to end with the context", finished)

	mu.Lock()
	defer mu.Unlock()
	if mostAll != bulkParallel {
		t.Errorf("%d calls ran at once, want %d", mostAll, bulkParallel)
	}
	for node, most := range mostNode {
		if most > perNodeCalls {
			t.Errorf("%s had %d calls at once, want at most %d", node, most, perNodeCalls)
		}
	}
	// Nothing is started once the context has ended.
	if done != bulkParallel {
		t.Errorf("%d calls were started, want %d", done, bulkParallel)
	}
}

func TestEachByNodeRunsEveryItemOnce(t *testing.T) {
	t.Parallel()
	byNode := map[string][]int{"a": {1, 2, 3, 4, 5, 6, 7, 8, 9}, "b": {10}, "c": {}}
	var mu sync.Mutex
	seen := map[int]int{}
	eachByNode(testsupport.Context(t), byNode, func(i int) {
		mu.Lock()
		defer mu.Unlock()
		seen[i]++
	})
	for i := 1; i <= 10; i++ {
		if seen[i] != 1 {
			t.Errorf("item %d ran %d times", i, seen[i])
		}
	}
}
