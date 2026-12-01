// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build integration

package dockerx_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The two image stores, chosen with the daemon's config file so a test means the same
// on every engine (as internal/agents/updates_store_swarm_test.go does).
const (
	classicStoreConfig    = `{"features":{"containerd-snapshotter":false}}`
	containerdStoreConfig = `{"features":{"containerd-snapshotter":true}}`
)

// TestScanFixtureLoadsWithItsIdentity: the scan fixture loads with ImageLoad (no pull,
// no registry), and the engine saves it back with the identity the fake scanner keys
// its report on, on the classic and on the containerd image store (CONTEXT D-19). The
// image ID is not compared: on the containerd store it is the index digest, not the
// config digest a scanner reports.
func TestScanFixtureLoadsWithItsIdentity(t *testing.T) {
	for _, store := range []struct{ name, config string }{
		{"classic", classicStoreConfig},
		{"containerd", containerdStoreConfig},
	} {
		t.Run(store.name, func(t *testing.T) {
			node := dockertest.StartHostWith(t, dockertest.EngineFromEnv(), store.config)
			id := dockertest.LoadScanFixture(t, node)
			if id == "" {
				t.Fatal("LoadScanFixture returned an empty image ID")
			}
			t.Logf("%s store: %s loaded as image ID %s", store.name, scantest.FixtureRef, id)

			saved, err := node.Client(t).ImageSave(testsupport.Context(t), []string{scantest.FixtureRef})
			if err != nil {
				t.Fatalf("save %s: %v", scantest.FixtureRef, err)
			}
			cfg, err := manifestConfig(saved)
			if cerr := saved.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				t.Fatalf("read manifest.json from the save of %s: %v", scantest.FixtureRef, err)
			}
			if got, want := configIdentity(cfg), scantest.FixtureIdentity(); got != want {
				t.Errorf("%s store: the re-export's manifest.json[0].Config is %q (identity %s), want identity %s",
					store.name, cfg, got, want)
			}
		})
	}
}

// manifestConfig reads a docker save stream and returns manifest.json[0].Config. Both
// the legacy layout and the OCI layout an Engine 29 save writes carry manifest.json.
func manifestConfig(r io.Reader) (string, error) {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return "", errors.New("the archive has no manifest.json")
		}
		if err != nil {
			return "", err
		}
		if path.Clean(hdr.Name) != "manifest.json" {
			continue
		}
		var manifest []struct {
			Config string `json:"Config"`
		}
		if err := json.NewDecoder(tr).Decode(&manifest); err != nil {
			return "", err
		}
		if len(manifest) == 0 || manifest[0].Config == "" {
			return "", errors.New("manifest.json names no image config")
		}
		return manifest[0].Config, nil
	}
}

// configIdentity turns a manifest.json Config path into an identity key: the OCI layout
// names "blobs/sha256/<hex>", the legacy layout "<hex>.json".
func configIdentity(cfg string) string {
	if hex, ok := strings.CutPrefix(cfg, "blobs/sha256/"); ok {
		return "sha256:" + hex
	}
	if hex, ok := strings.CutSuffix(cfg, ".json"); ok {
		return "sha256:" + hex
	}
	return cfg
}

// TestRealScannerAgreesWithTheFakeOffline pins the fake scanner to the real one (CONTEXT
// D-18, D-22): the pinned Trivy, run in a dind engine with --network none and the
// production isolation flags on the fixture image with only the committed fixture DB and
// Java DB stub, writes the canned report after normalisation. When this fails after a
// Trivy pin move, regenerate the fixture DB and the canned report (scripts/scan-fixture-db.sh).
func TestRealScannerAgreesWithTheFakeOffline(t *testing.T) {
	node := dockertest.StartHostWith(t, dockertest.EngineFromEnv(), classicStoreConfig)
	// LoadImage pulls the scanner on this machine by its digest when it is missing, then
	// copies it into the node, which never reaches a registry.
	dockertest.LoadImage(t, scantest.TrivyImage, node)
	trivy := dockertest.NodeImage(scantest.TrivyImage)
	step := testsupport.Steps(t)

	// The DB and the stub, written with the modes the uid 65532 scanner needs, copied into
	// the node with the same modes.
	cache := t.TempDir()
	if err := scantest.WriteScannerCache(cache); err != nil {
		t.Fatal(err)
	}
	const scanDir = "/tmp/tp-scan"
	if out, err := node.Sh(step(), "mkdir -p "+scanDir+"/db "+scanDir+"/java-db && chmod 0755 "+scanDir+" "+scanDir+"/db "+scanDir+"/java-db"); err != nil {
		t.Fatalf("make %s in the node: %v: %s", scanDir, err, out)
	}
	copied := 0
	err := filepath.WalkDir(cache, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(cache, p)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: a file WriteScannerCache wrote under this test's t.TempDir
		if err != nil {
			return err
		}
		dst := scanDir + "/" + filepath.ToSlash(rel)
		if err := node.WriteFile(step(), dst, b); err != nil {
			return err
		}
		if out, err := node.Sh(step(), "chmod 0644 "+dst); err != nil {
			return errors.New(err.Error() + ": " + out)
		}
		copied++
		return nil
	})
	if err != nil {
		t.Fatalf("copy the scanner cache into the node: %v", err)
	}
	if copied != 4 {
		t.Fatalf("copied %d scanner cache files, want 4 (db/trivy.db, db/metadata.json, java-db/trivy-java.db, java-db/metadata.json)", copied)
	}
	if err := node.WriteFile(step(), scanDir+"/fixture.tar", scantest.FixtureTar()); err != nil {
		t.Fatal(err)
	}

	// The scanner's writable cache: a scratch volume owned by the scanner's uid, removed
	// at the end; the read-only DB and stub are mounted inside it.
	volume := "tp-scanfixture-" + strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-"))
	if out, err := node.Sh(step(), "docker volume create --label tierplan.test=scanfixture "+volume); err != nil {
		t.Fatalf("create the scratch volume: %v: %s", err, out)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testsupport.Deadline)
		defer cancel()
		if out, err := node.Sh(ctx, "docker volume rm -f "+volume); err != nil {
			t.Errorf("remove the scratch volume %s: %v: %s", volume, err, out)
		}
		out, err := node.Sh(ctx, "docker volume ls -q --filter label=tierplan.test=scanfixture")
		if err != nil {
			t.Errorf("list the scan fixture volumes: %v: %s", err, out)
		} else if strings.TrimSpace(out) != "" {
			t.Errorf("volumes labelled tierplan.test=scanfixture remain after the test: %s", strings.TrimSpace(out))
		}
	})
	if out, err := node.Sh(step(), "docker run --rm --pull never --network none --user 0:0 -v "+volume+":/v --entrypoint chown "+trivy+" 65532:65532 /v"); err != nil {
		t.Fatalf("chown the scratch volume to the scanner's uid: %v: %s", err, out)
	}

	// The production scan profile (research "Offline Trivy run"): no network, read-only
	// root, every capability dropped, no new privileges, memory and process limits, a
	// non-root uid. stdout and stderr go to files so the report is read on its own.
	run := "docker run --rm -i --pull never --network none --read-only --cap-drop ALL --security-opt no-new-privileges" +
		" --memory 2g --memory-swap 2g --pids-limit 256 --user 65532:65532" +
		" --tmpfs /tmp:rw,size=64m,mode=1777 -v " + volume + ":/tmp/c" +
		" --mount type=bind,src=" + scanDir + "/db,dst=/tmp/c/db,ro" +
		" --mount type=bind,src=" + scanDir + "/java-db,dst=/tmp/c/java-db,ro" +
		" -e HOME=/tmp --entrypoint sh " + trivy + " -c " +
		"'cat > /tmp/c/in.tar && trivy --cache-dir /tmp/c image --input /tmp/c/in.tar --skip-db-update --skip-java-db-update --offline-scan --scanners vuln --format json --quiet'" +
		" < " + scanDir + "/fixture.tar > " + scanDir + "/report.json 2> " + scanDir + "/stderr.txt; echo \"exit=$?\""
	status, err := node.Sh(step(), run)
	if err != nil {
		t.Fatalf("run the scanner: %v: %s", err, status)
	}
	stderr, err := node.Exec(step(), "cat", scanDir+"/stderr.txt")
	if err != nil {
		t.Fatalf("read the scanner's stderr: %v", err)
	}
	if strings.TrimSpace(status) != "exit=0" {
		t.Fatalf("the scanner exited with %q; stderr:\n%s", strings.TrimSpace(status), stderr)
	}
	if lower := strings.ToLower(stderr); strings.Contains(lower, "download") || strings.Contains(lower, "mirror") {
		t.Errorf("the offline scanner's stderr names a download or a mirror:\n%s", stderr)
	}
	if strings.TrimSpace(stderr) != "" {
		t.Logf("scanner stderr:\n%s", stderr)
	}

	report, err := node.Exec(step(), "cat", scanDir+"/report.json")
	if err != nil {
		t.Fatalf("read the scanner's report: %v", err)
	}
	got, err := scantest.NormaliseReport([]byte(report))
	if err != nil {
		t.Fatalf("normalise the real report: %v\n%s", err, report)
	}
	want, ok := scantest.ReportFor(scantest.FixtureIdentity())
	if !ok {
		t.Fatal("the fake has no canned report for the fixture identity")
	}
	if !bytes.Equal(got, want) {
		t.Errorf("the real Trivy report, normalised, differs from the fake's canned report; regenerate with %s.\nreal (normalised):\n%s\ncanned:\n%s",
			scantest.RegenerateCommand, got, want)
	}
}
