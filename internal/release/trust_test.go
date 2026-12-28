// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/theupdateframework/go-tuf/v2/metadata"

	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// namedRoot is the frozen public root with the address of its transparency log replaced, so that a
// test can tell which root it was given.
func namedRoot(name string) []byte {
	return bytes.ReplaceAll(releasetest.TrustedRoot(), []byte("https://rekor.sigstore.dev"), []byte("https://"+name+".test"))
}

// rootName is the name namedRoot gave tm.
func rootName(t *testing.T, tm root.TrustedMaterial) string {
	t.Helper()
	for _, log := range tm.RekorLogs() {
		if name, ok := strings.CutSuffix(log.BaseURL, ".test"); ok {
			return strings.TrimPrefix(name, "https://")
		}
	}
	t.Fatal("the trusted root is none of the test's")
	return ""
}

// trustRig is the loader of a v0.3.0 server over a mirror made in the test, whose root is named
// "mirror", with a built-in root named "builtin".
type trustRig struct {
	mirror   *releasetest.TUF
	recorder *releasetest.Recorder
	trust    *tufTrust
	dir      string
	log      bytes.Buffer
	// hang, when set, leaves every request unanswered: each sends on arrived, and on ended what
	// ended its context.
	hang    bool
	arrived chan struct{}
	ended   chan error
}

// newTrustRig is a rig whose mirror has metadata that is good for that long.
func newTrustRig(t *testing.T, good time.Duration) *trustRig {
	t.Helper()
	r := &trustRig{
		mirror: releasetest.NewTUF(namedRoot("mirror"), time.Now().Add(good)),
		dir:    t.TempDir(), arrived: make(chan struct{}, 8), ended: make(chan error, 8),
	}
	r.recorder = releasetest.NewRecorder(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if !r.hang {
			return r.mirror.RoundTrip(req)
		}
		r.arrived <- struct{}{}
		<-req.Context().Done()
		r.ended <- req.Context().Err()
		return nil, req.Context().Err()
	}))
	guard := NewGuard(r.recorder, "v0.3.0", func() bool { return true }, wallClock{})
	r.trust = newTrust(r.dir, newClient(guard), userAgentOf("v0.3.0"), namedRoot("builtin"), slog.New(slog.NewTextHandler(&r.log, nil)))
	r.trust.anchor = r.mirror.Root()
	return r
}

// load loads the trusted root and names it.
func (r *trustRig) load(t *testing.T) string {
	t.Helper()
	tm, err := r.trust.Load(t.Context())
	if err != nil {
		t.Fatalf("load the trusted root: %v", err)
	}
	return rootName(t, tm)
}

func (r *trustRig) asked() int { return len(r.recorder.Requests()) }

func (r *trustRig) warnings() int { return strings.Count(r.log.String(), "level=WARN") }

// cache is the path of a file of the cache.
func (r *trustRig) cache(parts ...string) string {
	return filepath.Join(append([]string{r.dir, "sigstore-tuf"}, parts...)...)
}

// cached is the path of a file of what the cache holds of the mirror.
func (r *trustRig) cached(parts ...string) string {
	return r.cache(append([]string{"tuf-repo-cdn.sigstore.dev"}, parts...)...)
}

// keeps says that the cache holds the root of that name.
func (r *trustRig) keeps(t *testing.T, name string) {
	t.Helper()
	got, err := os.ReadFile(r.cached("targets", "trusted_root.json"))
	if err != nil || !bytes.Equal(got, namedRoot(name)) {
		t.Errorf("the cache does not hold the %q root: %v", name, err)
	}
}

func TestTrustOrder(t *testing.T) {
	t.Run("from the mirror, and kept", func(t *testing.T) {
		r := newTrustRig(t, time.Hour)
		if got := r.load(t); got != "mirror" {
			t.Fatalf("the %q root, want the mirror's", got)
		}
		r.recorder.Check(t, "v0.3.0")
		if hosts := r.recorder.Hosts(); !slices.Equal(hosts, []string{trustRootHost}) {
			t.Errorf("hosts asked: %v, want the mirror alone", hosts)
		}
		// The next version of the root is asked for and is not there, which is no failure.
		if !slices.ContainsFunc(r.recorder.Requests(), func(q releasetest.Recorded) bool { return q.Path == "/2.root.json" }) {
			t.Error("the next version of the root was not asked for")
		}
		if r.warnings() != 0 {
			t.Errorf("warnings for a load that worked:\n%s", &r.log)
		}
		r.keeps(t, "mirror")
		info, err := os.Stat(r.cache())
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("the cache directory: %v %v, want mode 0700", info, err)
		}
	})

	t.Run("mirror down, from the cache", func(t *testing.T) {
		r := newTrustRig(t, time.Hour)
		r.load(t)
		r.mirror.SetDown(true)
		before := r.asked()
		if got := r.load(t); got != "mirror" {
			t.Errorf("the %q root, want the cached one", got)
		}
		// The one request is that of the first step, which found the mirror down.
		if n := r.asked() - before; n != 1 {
			t.Errorf("%d requests, want the first step's one", n)
		}
		if r.warnings() != 1 {
			t.Errorf("%d warnings, want one:\n%s", r.warnings(), &r.log)
		}
	})

	t.Run("mirror down, cache expired", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newTrustRig(t, time.Hour)
			r.load(t)
			r.mirror.SetDown(true)
			<-time.After(2 * time.Hour) // wall-clock: synctest's fake clock, so the cache expires and no real time passes
			before := r.asked()
			if got := r.load(t); got != "builtin" {
				t.Errorf("the %q root, want the built-in one", got)
			}
			if n := r.asked() - before; n != 1 {
				t.Errorf("%d requests, want the first step's one: an expired cache is not refreshed from the second", n)
			}
			if r.warnings() != 2 {
				t.Errorf("%d warnings, want one for each step that failed:\n%s", r.warnings(), &r.log)
			}
		})
	})

	t.Run("mirror down, no cache", func(t *testing.T) {
		r := newTrustRig(t, time.Hour)
		r.mirror.SetDown(true)
		if got := r.load(t); got != "builtin" {
			t.Errorf("the %q root, want the built-in one", got)
		}
		if r.asked() != 1 || r.warnings() != 2 {
			t.Errorf("%d requests and %d warnings, want 1 and 2:\n%s", r.asked(), r.warnings(), &r.log)
		}
	})

	t.Run("mirror down, no cache, built-in file damaged", func(t *testing.T) {
		r := newTrustRig(t, time.Hour)
		r.mirror.SetDown(true)
		r.trust.embedded = []byte("{")
		tm, err := r.trust.Load(t.Context())
		if !errors.Is(err, ErrNoTrustRoot) || tm != nil {
			t.Errorf("Load: %v, %v, want no root and ErrNoTrustRoot", tm, err)
		}
	})
}

// unasked loads the trusted root as an update does before it starts, and holds it to be the root of
// that name, had without a request.
func (r *trustRig) unasked(t *testing.T, name string) {
	t.Helper()
	before := r.asked()
	tm, err := r.trust.LoadLocal(t.Context())
	if err != nil {
		t.Fatalf("load the trusted root: %v", err)
	}
	if got := rootName(t, tm); got != name {
		t.Errorf("the %q root, want the %q one", got, name)
	}
	if n := r.asked() - before; n != 0 {
		t.Errorf("%d requests, want none", n)
	}
}

// TestTrustOffline: an update that is about to start takes a root that is here already, and waits for
// no mirror (D-62).
func TestTrustOffline(t *testing.T) {
	t.Run("from the cache", func(t *testing.T) {
		r := newTrustRig(t, time.Hour)
		r.load(t)
		r.unasked(t, "mirror")
		if r.warnings() != 0 {
			t.Errorf("warnings for a load that worked:\n%s", &r.log)
		}
	})

	t.Run("cache expired", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newTrustRig(t, time.Hour)
			r.load(t)
			<-time.After(2 * time.Hour) // wall-clock: synctest's fake clock, so the cache expires and no real time passes
			r.unasked(t, "builtin")
		})
	})

	for name, damage := range map[string]func(r *trustRig) error{
		"cache cut off": func(r *trustRig) error { return os.Truncate(r.cached("timestamp.json"), 10) },
		"a file where the cache belongs": func(r *trustRig) error {
			if err := os.RemoveAll(r.cache()); err != nil {
				return err
			}
			return os.WriteFile(r.cache(), []byte("not a directory"), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTrustRig(t, time.Hour)
			r.load(t)
			if err := damage(r); err != nil {
				t.Fatal(err)
			}
			r.unasked(t, "builtin")
		})
	}

	t.Run("no cache", func(t *testing.T) {
		newTrustRig(t, time.Hour).unasked(t, "builtin")
	})

	t.Run("no data directory", func(t *testing.T) {
		r := newTrustRig(t, time.Hour)
		r.trust.dataDir = ""
		r.unasked(t, "builtin")
	})

	t.Run("neither is usable, so the mirror is asked", func(t *testing.T) {
		r := newTrustRig(t, time.Hour)
		r.trust.embedded = []byte("{")
		tm, err := r.trust.LoadLocal(t.Context())
		if err != nil {
			t.Fatalf("load the trusted root: %v", err)
		}
		if got := rootName(t, tm); got != "mirror" || r.asked() == 0 {
			t.Errorf("the %q root after %d requests, want the mirror's", got, r.asked())
		}
	})

	t.Run("none of the three", func(t *testing.T) {
		r := newTrustRig(t, time.Hour)
		r.mirror.SetDown(true)
		r.trust.embedded = []byte("{")
		tm, err := r.trust.LoadLocal(t.Context())
		if !errors.Is(err, ErrNoTrustRoot) || tm != nil {
			t.Errorf("LoadLocal: %v, %v, want no root and ErrNoTrustRoot", tm, err)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		r := newTrustRig(t, time.Hour)
		ctx, cancel := context.WithCancel(testsupport.Context(t))
		cancel()
		tm, err := r.trust.LoadLocal(ctx)
		if !errors.Is(err, context.Canceled) || tm != nil || r.asked() != 0 {
			t.Errorf("LoadLocal: %v, %v after %d requests, want no root and context.Canceled", tm, err, r.asked())
		}
	})
}

// TestTrustOfflineNewest: what was last read of the mirror counts for more than what was built in,
// so that a key that was withdrawn since the build stays withdrawn.
func TestTrustOfflineNewest(t *testing.T) {
	r := newTrustRig(t, time.Hour)
	r.mirror.Publish(2, namedRoot("newer"), time.Now().Add(time.Hour))
	r.load(t)
	r.mirror.Publish(3, namedRoot("unread"), time.Now().Add(time.Hour))
	r.unasked(t, "newer")
}

func TestTrustDamagedCache(t *testing.T) {
	// A torn write. go-tuf takes a file it cannot read for one it has not got, so the mirror heals
	// it, and without the mirror the built-in root stands in.
	for _, file := range []string{"timestamp.json", "snapshot.json", "targets.json"} {
		t.Run("cut off "+file, func(t *testing.T) {
			r := newTrustRig(t, time.Hour)
			r.load(t)
			cut := func() {
				t.Helper()
				b, err := os.ReadFile(r.cached(file))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(r.cached(file), b[:len(b)/2], 0o600); err != nil { //nolint:gosec // a file of the test's own temporary directory
					t.Fatal(err)
				}
			}
			cut()
			if got := r.load(t); got != "mirror" {
				t.Errorf("with the mirror: the %q root, want the mirror's", got)
			}
			cut()
			r.mirror.SetDown(true)
			if got := r.load(t); got != "builtin" {
				t.Errorf("without the mirror: the %q root, want the built-in one", got)
			}
			r.mirror.SetDown(false)
			if got := r.load(t); got != "mirror" {
				t.Errorf("with the mirror back: the %q root, want the mirror's", got)
			}
		})
	}

	// What no refresh can write over: the directory is removed.
	for name, damage := range map[string]func(r *trustRig) error{
		"a directory where a file belongs": func(r *trustRig) error {
			if err := os.Remove(r.cached("timestamp.json")); err != nil {
				return err
			}
			return os.Mkdir(r.cached("timestamp.json"), 0o700)
		},
		"a file where the directory belongs": func(r *trustRig) error {
			if err := os.RemoveAll(r.cache()); err != nil {
				return err
			}
			return os.WriteFile(r.cache(), []byte("not a directory"), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTrustRig(t, time.Hour)
			r.load(t)
			if err := damage(r); err != nil {
				t.Fatal(err)
			}
			if got := r.load(t); got != "builtin" {
				t.Errorf("the %q root, want the built-in one", got)
			}
			if _, err := os.Lstat(r.cache()); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the damaged cache is still there: %v", err)
			}
			if got := r.load(t); got != "mirror" {
				t.Errorf("the next check: the %q root, want the mirror's", got)
			}
			r.keeps(t, "mirror")
		})
	}

	// What the mirror sends is never the cache's damage. The cache is what go-tuf refuses older
	// metadata by, so it stays.
	t.Run("older metadata from the mirror", func(t *testing.T) {
		r := newTrustRig(t, time.Hour)
		r.mirror.Publish(2, namedRoot("newer"), time.Now().Add(time.Hour))
		if got := r.load(t); got != "newer" {
			t.Fatalf("the %q root, want the newer one", got)
		}
		r.mirror.Publish(1, namedRoot("older"), time.Now().Add(time.Hour))
		for range 2 {
			if got := r.load(t); got != "newer" {
				t.Errorf("the %q root, want the newer one of the cache", got)
			}
		}
		r.keeps(t, "newer")
	})
	t.Run("expired metadata from the mirror", func(t *testing.T) {
		r := newTrustRig(t, time.Hour)
		r.load(t)
		r.mirror.Publish(2, namedRoot("stale"), time.Now().Add(-time.Hour))
		if got := r.load(t); got != "mirror" {
			t.Errorf("the %q root, want the cached one", got)
		}
		r.keeps(t, "mirror")
	})
}

func TestTrustCancel(t *testing.T) {
	// With a cache and without: in neither does the loader go on to another root.
	for name, cached := range map[string]bool{"no cache": false, "a cache": true} {
		t.Run(name, func(t *testing.T) {
			r := newTrustRig(t, time.Hour)
			if cached {
				r.load(t)
			}
			before := r.asked()
			r.hang = true
			ctx, cancel := context.WithCancel(testsupport.Context(t))
			defer cancel()
			type result struct {
				tm  root.TrustedMaterial
				err error
			}
			done := make(chan result, 1)
			go func() {
				tm, err := r.trust.Load(ctx)
				done <- result{tm, err}
			}()
			testsupport.Await(t, "the request to the mirror", r.arrived)
			cancel()
			got := testsupport.Await(t, "Load to return", done)
			if ended := testsupport.Await(t, "the request to end", r.ended); !errors.Is(ended, context.Canceled) {
				t.Errorf("the request ended with %v, want the check's cancellation", ended)
			}
			if !errors.Is(got.err, context.Canceled) || got.tm != nil {
				t.Errorf("Load: %v, %v, want no root and context.Canceled", got.tm, got.err)
			}
			if n := r.asked() - before; n != 1 {
				t.Errorf("%d requests, want the one that was cancelled", n)
			}
			if r.warnings() != 0 {
				t.Errorf("a cancelled load is not a failed one:\n%s", &r.log)
			}
		})
	}
}

// TestTrustLeavesNothingRunning holds Load to leaving no goroutine and no timer behind that could
// ask the mirror again (D-15).
func TestTrustLeavesNothingRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newTrustRig(t, 72*time.Hour)
		r.load(t)
		r.mirror.SetDown(true)
		r.load(t)
		r.mirror.SetDown(false)

		stacks := make([]byte, 1<<20)
		stacks = stacks[:runtime.Stack(stacks, true)]
		for _, library := range []string{"github.com/sigstore/sigstore-go", "github.com/theupdateframework/go-tuf"} {
			if strings.Contains(string(stacks), library) {
				t.Errorf("a goroutine of %s is running after Load:\n%s", library, stacks)
			}
		}

		before := r.asked()
		<-time.After(48 * time.Hour) // wall-clock: synctest's fake clock, two days in which a timer would fire
		synctest.Wait()
		if n := r.asked() - before; n != 0 {
			t.Errorf("%d requests were made after Load had returned", n)
		}
	})
}

// TestTrustIsLoadedOnlyWhenNeeded: a round asks the mirror only when it has something to verify.
func TestTrustIsLoadedOnlyWhenNeeded(t *testing.T) {
	for name, tc := range map[string]struct {
		version string
		missing bool
		asks    bool
	}{
		"no newer version":                     {version: "v0.4.0"},
		"a newer version with an image absent": {version: "v0.3.0", missing: true},
		"a newer version to verify":            {version: "v0.3.0", asks: true},
	} {
		t.Run(name, func(t *testing.T) {
			registry := releasetest.NewRegistry()
			if tc.missing {
				registry.Omit(Images[1].Repository, "v0.4.0")
			}
			recorder := releasetest.NewRecorder(registry)
			var outcome Outcome
			s := New(Options{
				Store: newTestStore(t), DataDir: t.TempDir(), Version: tc.version, SourceURL: repositoryURL,
				Transport: recorder, EmbeddedRoot: releasetest.TrustedRoot(), Log: slog.New(slog.DiscardHandler),
				Ended: func(o Outcome) { outcome = o },
			})
			s.round(testsupport.Context(t))
			if outcome.Err != nil {
				t.Fatalf("round: %+v", outcome)
			}
			if asked := slices.Contains(recorder.Hosts(), trustRootHost); asked != tc.asks {
				t.Errorf("the mirror was asked: %v, want %v", asked, tc.asks)
			}
		})
	}
}

// TestFetchTrustedRoot is the step the refresh tool runs: the mirror's file as it is signed, and
// nothing from a repository that another root signed or from anywhere but the mirror.
func TestFetchTrustedRoot(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	mirror := releasetest.NewTUF(namedRoot("mirror"), time.Now().Add(time.Hour))

	recorder := releasetest.NewRecorder(mirror)
	got, err := fetchTrustedRoot(testsupport.Context(t), recorder, mirror.Root())
	if err != nil || !bytes.Equal(got, namedRoot("mirror")) {
		t.Errorf("fetched %d bytes with %v, want the mirror's trusted root", len(got), err)
	}
	recorder.Check(t, buildinfo.Get().Version)

	// The exported function trusts sigstore's own root, which did not sign this repository.
	got, err = FetchTrustedRoot(testsupport.Context(t), mirror)
	var unsigned *metadata.ErrUnsignedMetadata
	if !errors.As(err, &unsigned) || got != nil {
		t.Errorf("another root's repository: %d bytes with %v, want none and unsigned metadata", len(got), err)
	}

	// There is no cache and no built-in file to fall back to.
	mirror.SetDown(true)
	if got, err = fetchTrustedRoot(testsupport.Context(t), mirror, mirror.Root()); err == nil || got != nil {
		t.Errorf("mirror down: %d bytes with %v, want none and an error", len(got), err)
	}

	if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
		t.Errorf("left behind in the temporary directory: %v %v", left, err)
	}
}

// TestEmbeddedRootParses holds the file a release is built with to being a trusted root that the
// verifier can use. scripts/release-trusted-root.go refreshes it.
func TestEmbeddedRootParses(t *testing.T) {
	r, err := root.NewTrustedRootFromJSON(builtInRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.FulcioCertificateAuthorities()) == 0 || len(r.RekorLogs()) == 0 || len(r.TimestampingAuthorities()) == 0 {
		t.Errorf("%d certificate authorities, %d transparency logs and %d timestamp authorities, want some of each",
			len(r.FulcioCertificateAuthorities()), len(r.RekorLogs()), len(r.TimestampingAuthorities()))
	}
}
