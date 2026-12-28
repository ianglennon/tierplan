// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build !selfupdatetest

package server

import (
	"io"
	"log/slog"
	"reflect"
	"testing"

	"github.com/ianglennon/tierplan/internal/release"
)

// A build without the tag looks for no release file: what buildReleases calls leaves the service as New made it (D-56).
func TestUntaggedReleasesChangeNothing(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	o := release.Options{Version: "v0.5.0", SourceURL: "https://github.com/ianglennon/tierplan", Log: log}
	s := release.New(o)
	before := reflect.ValueOf(s).Elem().FieldByName("source").Pointer()
	verifier := reflect.ValueOf(s).Elem().FieldByName("verifier").Elem().Type()
	testReleases(s, log)
	if after := reflect.ValueOf(s).Elem().FieldByName("source").Pointer(); after != before {
		t.Error("the source of releases was replaced")
	}
	if after := reflect.ValueOf(s).Elem().FieldByName("verifier").Elem().Type(); after != verifier {
		t.Errorf("the verifier is a %v, want the %v of every build", after, verifier)
	}
}
