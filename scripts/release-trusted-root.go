// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build ignore

// release-trusted-root refreshes the sigstore trusted root that is built into the server, the one
// an install that cannot reach sigstore's mirror verifies releases against (plan 50-05, D-14).
//
//	go run scripts/release-trusted-root.go [-check]
//
// It reads trusted_root.json from the mirror, verified as a server verifies it, and writes
// internal/release/trusted_root.json when the two differ. It prints the sha256 of the mirror's file
// and whether the file here changed. With -check it writes nothing and exits 1 when the file is
// behind. Run it from the repository root, by hand, before a release. It needs the network: no test,
// make target or CI job runs it.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"os"
	"os/signal"

	"github.com/sigstore/sigstore-go/pkg/root"

	"github.com/ianglennon/tierplan/internal/release"
)

// file is the built-in trusted root.
const file = "internal/release/trusted_root.json"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "release-trusted-root:", err)
		os.Exit(1)
	}
}

func run() error {
	check := flag.Bool("check", false, "write nothing, and exit 1 when the file is behind the mirror")
	flag.Parse()
	// Read before the mirror is asked, so that a run from another directory fails at once.
	old, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("run this from the repository root: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	fresh, err := release.FetchTrustedRoot(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := root.NewTrustedRootFromJSON(fresh); err != nil {
		return fmt.Errorf("what the mirror has is no trusted root: %w", err)
	}
	fmt.Printf("sha256 %x\n", sha256.Sum256(fresh))
	switch {
	case bytes.Equal(old, fresh):
		fmt.Println(file, "is unchanged")
	case *check:
		return fmt.Errorf("%s is behind the mirror", file)
	default:
		if err := os.WriteFile(file, fresh, 0o644); err != nil {
			return err
		}
		fmt.Println(file, "changed")
	}
	return nil
}
