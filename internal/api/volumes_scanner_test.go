// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// The scanner's volume (plan 30-20, D-05, D-20, T-30-58): marked in the list and the detail, and refused every
// delete as scanner_owned from a fresh inspect, because only turning scanning off or removing the agent removes
// it. The exact name and the role label decide together, so a user's own volume with only one of them is never
// locked. Docker is a fake daemon behind the real monitor, snapshot cache and aggregator.

const scannerVolumeSentence = "This is TierPlan's scanner volume. Turning scanning off for the environment, or removing the agent, removes it."

// scannerFlag is the part of a volume row and detail the scanner flag is read from.
type scannerFlag struct {
	Name    string `json:"name"`
	Scanner bool   `json:"scanner"`
}

// scannerVolumeEngine is a node holding the scanner's volume (labelled or not), a volume that only carries the
// label, and a plain one.
func scannerVolumeEngine(labelled bool) dockertest.FakeConfig {
	var labels map[string]string
	if labelled {
		labels = scannerLabels()
	}
	return dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Volumes: []dockertest.FakeVolume{
			{Name: scanwire.VolumeName, Driver: "local", Labels: labels},
			{Name: "labelled-only", Driver: "local", Labels: scannerLabels()},
			{Name: "plain", Driver: "local"},
		},
	}
}

func TestScannerVolumeIsMarked(t *testing.T) {
	t.Parallel()
	f, e := dashEnv(t, scannerVolumeEngine(true))

	flags := map[string]bool{}
	for _, it := range decode[listBody[scannerFlag]](t, f.get(t, e, "volumes")).Items {
		flags[it.Name] = it.Scanner
	}
	want := map[string]bool{scanwire.VolumeName: true, "labelled-only": false, "plain": false}
	for name, scanner := range want {
		got, listed := flags[name]
		if !listed {
			t.Errorf("list: %s is missing from %v", name, flags)
		} else if got != scanner {
			t.Errorf("list: scanner of %s = %v, want %v", name, got, scanner)
		}
	}
	for name, scanner := range want {
		rec := f.get(t, e, "volumes/"+name)
		if rec.code != http.StatusOK {
			t.Fatalf("detail %s = %d %s", name, rec.code, rec.body)
		}
		if d := decode[scannerFlag](t, rec); d.Scanner != scanner {
			t.Errorf("detail: scanner of %s = %v, want %v", name, d.Scanner, scanner)
		}
	}
}

func TestScannerVolumeDeleteIsRefused(t *testing.T) {
	t.Parallel()
	f, e := dashEnv(t, scannerVolumeEngine(true))
	post := f.volumeDeleter(t, e, "trusted")

	// A batch with the scanner's volume and a plain one removes the plain one and refuses the other.
	rec := post(deleteVolumesJSON("delete 2 volumes", [2]string{e.ID, scanwire.VolumeName}, [2]string{e.ID, "plain"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("bulk delete = %d %s", rec.Code, rec.Body)
	}
	got := decode[volumeDeleted](t, &envRec{code: rec.Code, body: rec.Body.Bytes()})
	if len(got.Results) != 2 {
		t.Fatalf("results = %+v, want two", got.Results)
	}
	if r := got.Results[0]; r.Name != scanwire.VolumeName || r.Result != "failed" || r.Code != "scanner_owned" || r.Detail != scannerVolumeSentence {
		t.Errorf("scanner volume result = %+v, want failed scanner_owned with the sentence", r)
	}
	if r := got.Results[1]; r.Name != "plain" || r.Result != "done" {
		t.Errorf("plain volume result = %+v, want done", r)
	}
	if w := f.fake.Writes(); !slices.Equal(w, []string{"DELETE /volumes/plain"}) {
		t.Errorf("bulk writes = %v, want only the plain volume removed and VolumeRemove never called for the scanner's", w)
	}

	// The single-volume form is refused the same way, and nothing more is removed.
	rec = post(deleteVolumesJSON(scanwire.VolumeName, [2]string{e.ID, scanwire.VolumeName}))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"scanner_owned"`) {
		t.Errorf("single delete = %d %s, want a failed result with scanner_owned", rec.Code, rec.Body)
	}
	if w := f.fake.Writes(); !slices.Equal(w, []string{"DELETE /volumes/plain"}) {
		t.Errorf("writes after the single delete = %v, want no VolumeRemove for the scanner's volume", w)
	}
}

func TestAVolumeOnlyNamedLikeTheScannerIsNotProtected(t *testing.T) {
	t.Parallel()
	f, e := dashEnv(t, scannerVolumeEngine(false))
	post := f.volumeDeleter(t, e, "trusted")
	for _, it := range decode[listBody[scannerFlag]](t, f.get(t, e, "volumes")).Items {
		if it.Name == scanwire.VolumeName && it.Scanner {
			t.Errorf("list item %+v has the flag without the label", it)
		}
	}
	rec := post(deleteVolumesJSON(scanwire.VolumeName, [2]string{e.ID, scanwire.VolumeName}))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"done"`) {
		t.Fatalf("delete = %d %s, want it done", rec.Code, rec.Body)
	}
	if w := f.fake.Writes(); !slices.Equal(w, []string{"DELETE /volumes/" + scanwire.VolumeName}) {
		t.Errorf("writes = %v, want the volume removed", w)
	}
}
