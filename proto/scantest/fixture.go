// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scantest

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"
)

const (
	// FixtureRef is the repository tag the fixture's manifest.json carries.
	FixtureRef = "tierplan-scan-fixture:1"
	// FixtureCVE is a vulnerability the canned report lists for the fixture's
	// zlib 1.2.12-r0.
	FixtureCVE = "CVE-2022-37434"
)

// alpineRelease and apkInstalled are the two files the scanner reads: the
// first names the operating system, the second is apk's package database in
// its P:/V:/A: record format.
const (
	alpineRelease = "3.12.12\n"
	apkInstalled  = "P:zlib\nV:1.2.12-r0\nA:x86_64\nS:54188\nI:106496\nT:A compression/decompression Library\nL:Zlib\no:zlib\n\n"
)

type fixture struct {
	tar      []byte
	identity string
}

var buildFixture = sync.OnceValue(func() fixture {
	layer := tarOf([]entry{
		{"etc/alpine-release", []byte(alpineRelease)},
		{"lib/apk/db/installed", []byte(apkInstalled)},
	})
	diffID := hex.EncodeToString(sum(layer))

	config, err := json.Marshal(map[string]any{
		"architecture": "amd64",
		"os":           "linux",
		"config":       map[string]any{},
		"rootfs": map[string]any{
			"type":     "layers",
			"diff_ids": []string{"sha256:" + diffID},
		},
	})
	if err != nil {
		panic("scantest: marshal fixture config: " + err.Error())
	}
	configHex := hex.EncodeToString(sum(config))
	configName := configHex + ".json"
	layerName := diffID + "/layer.tar"

	manifest, err := json.Marshal([]map[string]any{{
		"Config":   configName,
		"RepoTags": []string{FixtureRef},
		"Layers":   []string{layerName},
	}})
	if err != nil {
		panic("scantest: marshal fixture manifest: " + err.Error())
	}

	return fixture{
		tar: tarOf([]entry{
			{configName, config},
			{layerName, layer},
			{"manifest.json", manifest},
		}),
		identity: "sha256:" + configHex,
	}
})

// FixtureTar returns the fixture image as a docker-archive. The bytes are the
// same on every call: all headers carry fixed times, owners and modes.
func FixtureTar() []byte {
	return append([]byte(nil), buildFixture().tar...)
}

// FixtureIdentity returns the fixture's identity key, "sha256:" followed by the
// config digest that manifest.json[0].Config names.
func FixtureIdentity() string {
	return buildFixture().identity
}

type entry struct {
	name string
	data []byte
}

// tarOf writes the entries, in order, as a tar with fixed headers.
func tarOf(entries []entry) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     e.name,
			Mode:     0o644,
			Size:     int64(len(e.data)),
			ModTime:  time.Unix(0, 0),
			Format:   tar.FormatUSTAR,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			panic("scantest: write tar header: " + err.Error())
		}
		if _, err := tw.Write(e.data); err != nil {
			panic("scantest: write tar entry: " + err.Error())
		}
	}
	if err := tw.Close(); err != nil {
		panic("scantest: close tar: " + err.Error())
	}
	return buf.Bytes()
}

// FixtureInventory returns the canned CycloneDX inventory the fake Trivy writes
// for the fixture image: the bytes of testdata/trivy-inventory.cdx.json. The
// caller owns the slice.
func FixtureInventory() []byte {
	return append([]byte(nil), trivyInventory...)
}

// ReportForInventory returns the canned Trivy report the fake's sbom step writes
// for an inventory and whether there is one. Only the canned inventory has one.
func ReportForInventory(inventory []byte) ([]byte, bool) {
	if !bytes.Equal(inventory, trivyInventory) {
		return nil, false
	}
	return append([]byte(nil), trivyReport...), true
}

func sum(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}
