// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	// LocalScannerImage is what `make scanner-image` builds on this machine's engine.
	// A development agent (version "dev") runs it when TIERPLAN_AGENT_SCANNER_IMAGE
	// names it, so a test never pulls the pinned image from a registry.
	LocalScannerImage = "tierplan-scanner:dev"

	// scannerUID is the user the scanner runs as; the DB files are owned by it.
	scannerUID = 65532
)

// LoadScannerImage streams `docker save tierplan-scanner:dev` from this machine's
// engine into `docker load` on every node, with no retag: the agent is told to run
// that name. When the image does not exist the test is skipped with the command
// that builds it.
func LoadScannerImage(t testing.TB, nodes ...*Node) {
	t.Helper()
	if _, err := hostClient(t).ImageInspect(context.Background(), LocalScannerImage); err != nil {
		t.Skipf("the scanner image %s is not on this machine's engine (%v): run `make scanner-image` first", LocalScannerImage, err)
	}
	loadImage(t, LocalScannerImage, "", nodes)
}

// SeedScannerDB places the fixture vulnerability DB into the tierplan-scanner volume
// of the node, the way a host owner does by hand in this release: it creates the
// labelled volume and a container of the scanner image that is never started, copies
// db/trivy/trivy.db and db/trivy/metadata.json into /data owned by the scanner's
// user, and removes the container. The volume stays. The scanner image must already
// be on the node (LoadScannerImage). Each engine call has its own context, so
// the slow ones do not share a deadline.
func SeedScannerDB(t testing.TB, n *Node) {
	t.Helper()
	cli := n.Client(t)
	labels := map[string]string{scanwire.RoleLabel: scanwire.RoleScanner, scanwire.KeepLabel: "true"}
	if _, err := cli.VolumeCreate(testsupport.Context(t), client.VolumeCreateOptions{Name: scanwire.VolumeName, Labels: labels}); err != nil {
		t.Fatalf("create the %s volume on %s: %v", scanwire.VolumeName, n.Hostname, err)
	}
	archive, err := scannerDBTar(t.TempDir())
	if err != nil {
		t.Fatalf("build the fixture DB archive: %v", err)
	}
	pids := int64(64)
	created, err := cli.ContainerCreate(testsupport.Context(t), client.ContainerCreateOptions{
		Config: &container.Config{Image: LocalScannerImage, User: fmt.Sprintf("%d:%d", scannerUID, scannerUID), Labels: labels},
		HostConfig: &container.HostConfig{
			NetworkMode:    "none",
			ReadonlyRootfs: true,
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges"},
			Resources:      container.Resources{PidsLimit: &pids},
			Mounts:         []mount.Mount{{Type: mount.TypeVolume, Source: scanwire.VolumeName, Target: "/data"}},
		},
	})
	if err != nil {
		t.Fatalf("create the DB seeding container on %s: %v", n.Hostname, err)
	}
	remove := func() {
		// A fresh context: the cleanup must run when the test's own has ended.
		_, _ = cli.ContainerRemove(context.Background(), created.ID, client.ContainerRemoveOptions{Force: true})
	}
	t.Cleanup(remove)
	if _, err := cli.CopyToContainer(testsupport.Context(t), created.ID, client.CopyToContainerOptions{DestinationPath: "/data", Content: bytes.NewReader(archive)}); err != nil {
		t.Fatalf("copy the fixture DB into the %s volume on %s: %v", scanwire.VolumeName, n.Hostname, err)
	}
	if _, err := cli.ContainerRemove(testsupport.Context(t), created.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
		t.Fatalf("remove the DB seeding container on %s: %v", n.Hostname, err)
	}
}

// scannerDBTar is the fixture DB laid out as the scanner volume holds it
// (db/trivy/trivy.db and db/trivy/metadata.json), every entry owned by the scanner's
// user: directories 0755, files 0644. dir is a scratch directory the embedded
// fixture is written to first.
func scannerDBTar(dir string) ([]byte, error) {
	if err := scantest.WriteScannerCache(dir); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, d := range []string{"db/", "db/trivy/"} {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d, Mode: 0o755, Uid: scannerUID, Gid: scannerUID}); err != nil {
			return nil, err
		}
	}
	for _, name := range []string{"trivy.db", "metadata.json"} {
		body, err := os.ReadFile(filepath.Join(dir, "db", name)) //nolint:gosec // G304: a file this function just wrote into a test's temporary directory
		if err != nil {
			return nil, err
		}
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "db/trivy/" + name, Mode: 0o644, Size: int64(len(body)), Uid: scannerUID, Gid: scannerUID}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(body); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DialClient is a moby client whose every connection comes from dial, such as the
// DialContext of a tunnel session's Transport: the way the server itself reaches an
// agent's Docker proxy. It is closed when the test ends. It exists so a test outside
// internal/dockerx can send a request through the proxy without importing the Docker
// client.
func DialClient(t testing.TB, dial func(ctx context.Context, network, addr string) (net.Conn, error)) *client.Client {
	t.Helper()
	cli, err := client.New(client.WithHost("unix:///var/run/docker.sock"), client.WithDialContext(dial))
	if err != nil {
		t.Fatalf("build a Docker client over the dial function: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

// noiseSeed is the fixed seed of the byte stream ImportNoiseImage writes, so the same
// call makes the same image every time.
var noiseSeed = [32]byte{'t', 'i', 'e', 'r', 'p', 'l', 'a', 'n', '-', 'n', 'o', 'i', 's', 'e'}

// ImportNoiseImage creates, with ImageImport, an image on the node that is one layer
// holding one file of size bytes of incompressible data: a seeded ChaCha8 stream, so it
// is the same every time, needs no registry and cannot be shrunk by compression. The tar
// is streamed through a pipe and never held in memory or written to disk. It is the large
// image of the constrained-scan test (30 D-10, D-11). ref is its name, such as
// tierplan-noise:1. The import has a context of its own, as loading an image does: it
// moves hundreds of megabytes, so it does not share the test's short one.
func ImportNoiseImage(t testing.TB, n *Node, ref string, size int64) {
	t.Helper()
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "noise.bin", Mode: 0o644, Size: size})
		if err == nil {
			_, err = io.CopyN(tw, rand.NewChaCha8(noiseSeed), size)
		}
		if err == nil {
			err = tw.Close()
		}
		_ = pw.CloseWithError(err)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	res, err := n.Client(t).ImageImport(ctx, client.ImageImportSource{Source: pr, SourceName: "-"}, ref, client.ImageImportOptions{Message: "tierplan test noise"})
	if err != nil {
		_ = pr.CloseWithError(err)
		t.Fatalf("import the %d-byte noise image %s into %s: %v", size, ref, n.Hostname, err)
	}
	if _, err := io.Copy(io.Discard, res); err != nil {
		_ = res.Close()
		t.Fatalf("read the answer to the import of %s into %s: %v", ref, n.Hostname, err)
	}
	_ = res.Close()
}
