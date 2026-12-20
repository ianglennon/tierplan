// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
)

// An open stream does not outlive the service account that opened it (plan 42-20, SVC-04, D-13).
// The stream is rechecked on every heartbeat through the same owner checks as a personal token.

func TestEventStreamEndsWhenTheServiceAccountIsDisabled(t *testing.T) {
	t.Parallel()
	const beat = 20 * time.Millisecond

	f := newEventsFix(t, dockertest.FakeConfig{}, beat, 0)
	f.addServiceAccount(t, "deploy-bot", "")
	f.addEnvRole(t, "deploy-bot", f.env.ID, "viewer")
	info, secret, err := f.access.CreateToken(context.Background(), tokenActor("admin"), "id-deploy-bot",
		access.CreateTokenInput{Name: "stream"}, access.ForServiceAccount())
	if err != nil {
		t.Fatalf("create the service account's token: %v", err)
	}
	if !strings.HasPrefix(secret, "tps_") {
		t.Fatalf("secret = %q, want a tps_ secret", secret)
	}

	c := openTokenStream(t, f, secret)
	if err := f.access.DisableUser(context.Background(), tokenActor("admin"), "id-deploy-bot", access.ForServiceAccount()); err != nil {
		t.Fatalf("disable the service account: %v", err)
	}
	c.endsWithinBeats(t, 1, "the service account was disabled")

	// The token row is untouched: disabling stops the token, only deleting revokes it (D-13).
	var revoked *int64
	if err := f.st.Read.QueryRow(`SELECT revoked_at FROM api_tokens WHERE id = ?`, info.ID).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	if revoked != nil {
		t.Fatal("disabling the service account revoked its token; only deleting it does")
	}
}
