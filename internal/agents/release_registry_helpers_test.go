// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build integration || swarm

package agents_test

import (
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/ingressrender/traefiktest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	// releaseRegistry is the registry TierPlan's images are published to, releaseFixture the host's container that plays it.
	releaseRegistry = "ghcr.io"
	releaseFixture  = "tp-release-registry"
	releaseDir      = "/tmp/tp-release"
)

// startReleaseRegistry makes the host's engine find a registry under the release registry's name. The dind host maps that
// name to its own loopback, which would send the lookup of an image's digest and the pull nowhere, so the registry here is
// a container of the host on its default bridge listening on 443 over TLS with a certificate of a test CA the engine is told
// to trust, and the host's hosts file points the name at it. It holds nothing until pushRelease puts an image there, and the
// engine reads its hosts file again on its own schedule, so the first push is also what says that the name leads here.
func startReleaseRegistry(t *testing.T, host *dockertest.Node) {
	t.Helper()
	dockertest.LoadImage(t, dockertest.RegistryImage, host)
	ca := traefiktest.NewCA(t)
	chain, key := ca.Leaf(t, releaseRegistry)
	sh(t, host, "mkdir -p "+releaseDir+" /etc/docker/certs.d/"+releaseRegistry)
	for path, data := range map[string][]byte{
		releaseDir + "/tls.crt": chain, releaseDir + "/tls.key": key, "/etc/docker/certs.d/" + releaseRegistry + "/ca.crt": ca.PEM(),
	} {
		if err := host.WriteFile(testsupport.Context(t), path, data); err != nil {
			t.Fatalf("write %s on the host: %v", path, err)
		}
	}
	sh(t, host, "docker run -d --name "+releaseFixture+" -e REGISTRY_HTTP_ADDR=0.0.0.0:443 "+
		"-e REGISTRY_HTTP_TLS_CERTIFICATE=/certs/tls.crt -e REGISTRY_HTTP_TLS_KEY=/certs/tls.key "+
		"-v "+releaseDir+"/tls.crt:/certs/tls.crt:ro -v "+releaseDir+"/tls.key:/certs/tls.key:ro "+dockertest.RegistryImage)
	ip := strings.TrimSpace(sh(t, host, "docker inspect -f '{{(index .NetworkSettings.Networks \"bridge\").IPAddress}}' "+releaseFixture))
	dockertest.Wait(t, 90*time.Second, "the release registry fixture to listen on 443", func() (bool, string) {
		out, err := host.Sh(testsupport.Context(t), "nc -z "+ip+" 443")
		return err == nil, strings.TrimSpace(out)
	})
	sh(t, host, "grep -v '"+releaseRegistry+"' /etc/hosts > /tmp/hosts.new; echo '"+ip+" "+releaseRegistry+"' >> /tmp/hosts.new; cat /tmp/hosts.new > /etc/hosts")
}

// pushRelease pushes an image the host holds under a name of the release registry to the fixture.
func pushRelease(t *testing.T, host *dockertest.Node, image string) {
	t.Helper()
	dockertest.Wait(t, 2*time.Minute, "the engine to push "+image+" to the release registry fixture", func() (bool, string) {
		out, err := host.Sh(testsupport.Context(t), "docker push "+image)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		return err == nil, strings.TrimSpace(lines[len(lines)-1])
	})
}
