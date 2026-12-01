// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package scantest is the offline foundation for tests of the image scan
// feature: a synthetic fixture image, a fake scanner that answers the real
// Trivy report for it, and the helpers that let a test run that fake in
// process or as a real subprocess.
//
// FixtureTar builds, byte for byte the same on every call, a docker-archive of
// a tiny Alpine 3.12 image whose package database lists zlib 1.2.12-r0.
// FixtureIdentity is the image identity key of that archive: the sha256 config
// digest that manifest.json[0].Config names (the key the SC3 spike confirmed
// equals the scanner's Metadata.ImageID). The canned report in testdata is
// real Trivy v0.76.2 output for that archive, with only the report id and the
// creation time replaced by fixed values, and lists FixtureCVE for zlib.
//
// Run is the fake scanner. It is called the way the real wrapper calls Trivy
// ("image --input PATH", or the tar on stdin), reads the tar's manifest.json,
// and writes the canned report for the image it names. Nothing here touches
// the network or a registry.
//
// The package imports only the standard library, like the rest of proto. It
// lives in proto, not under agent/internal, because proto is the one module
// both the agent (the scan runner) and the server (the scan service) already
// require, so both can import it in their tests (CONTEXT D-18a). Only test
// files and the test helper packages may import it: a fake scanner that
// always answers "clean" must never be linked into a shipped binary, and the
// depguard rule testsupport-tests-only in .golangci.yml enforces that.
package scantest
