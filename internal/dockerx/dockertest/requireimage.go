// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest

import (
	"context"
	"os"
	"testing"

	"github.com/moby/moby/client"
)

// EnvRequireImages makes a test fail, not skip, when an image built from this tree is
// missing. `make test-int` and `make test-swarm` build every such image and set it to 1,
// so a test cannot go unnoticed there; a plain `go test` still skips.
const EnvRequireImages = "TIERPLAN_TEST_REQUIRE_IMAGES"

// RequireLocalImage ends the test when this machine's engine does not have the image ref:
// it fails it when TIERPLAN_TEST_REQUIRE_IMAGES is 1, and otherwise skips it. Either way
// the message names build, the command that makes the image.
func RequireLocalImage(ctx context.Context, t testing.TB, cli *client.Client, ref, build string) {
	t.Helper()
	_, err := cli.ImageInspect(ctx, ref)
	if err == nil {
		return
	}
	end := t.Skipf
	if os.Getenv(EnvRequireImages) == "1" {
		end = t.Fatalf
	}
	end("the image %s is not on this machine's engine (%v): run `%s` first", ref, err, build)
}
