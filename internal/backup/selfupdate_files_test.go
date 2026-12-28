// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package backup_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// A backup is the manifest and the database. Nothing of an update goes with it, to wherever it is carried (D-25).
func TestBackupHasNoUpdateFiles(t *testing.T) {
	t.Parallel()
	f := newExportFixture(t)
	dataDir := filepath.Dir(f.st.Path)
	const marker, inDatabase = "only-in-the-files-of-an-update", "only-in-the-database"
	f.exec(t, `INSERT INTO teams (id, name, created_at, updated_at) VALUES ('t2', ?, 1, 1)`, inDatabase)

	files := []string{
		filepath.Join("backups", backup.PreUpdateName("v0.5.0", time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC))),
		selfupdatewire.FailedLogFile,
	}
	for _, name := range []string{
		selfupdatewire.PlanFile, selfupdatewire.ClaimFile, selfupdatewire.JournalFile, selfupdatewire.ReadyFile,
		selfupdatewire.ResultFile, selfupdatewire.RolledBackFile, selfupdatewire.FailedLogFile, exchange.SignaturesFile, "reserve",
	} {
		files = append(files, filepath.Join(selfupdatewire.Dir, name))
	}
	for _, name := range files {
		path := filepath.Join(dataDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(marker), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var file bytes.Buffer
	if _, err := backup.Export(context.Background(), f.st, f.live, dataDir, &file, []byte(exportPass), testOptions); err != nil {
		t.Fatal(err)
	}
	// openBackup fails on a third entry.
	o := openBackup(t, file.Bytes(), exportPass)
	manifest, err := json.Marshal(o.manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(o.dbBytes, []byte(inDatabase)) {
		t.Fatal("the database of the backup does not hold the row, so the search proves nothing")
	}
	for name, body := range map[string][]byte{backup.EntryManifest: manifest, backup.EntryDB: o.dbBytes} {
		if bytes.Contains(body, []byte(marker)) {
			t.Errorf("%s of the backup holds what a file of an update holds", name)
		}
	}
}
