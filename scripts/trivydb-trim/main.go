// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Command trivydbtrim builds the small Trivy database the offline scan tests
// use (D-20). It is run by hand through scripts/scan-fixture-db.sh, never by
// CI, and ships in no binary.
//
// Subcommands:
//
//	trim        copy the advisories of chosen packages out of a full Trivy DB
//	javastub    write an empty Trivy Java DB (Trivy refuses --skip-java-db-update without one)
//	fixture-tar write the scan fixture image as a docker-archive
//	normalise   rewrite a Trivy JSON report on stdin into the canned report's form
package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	bolt "go.etcd.io/bbolt"
	_ "modernc.org/sqlite"

	"github.com/ianglennon/tierplan/proto/scantest"
)

const (
	dataSourceBucket    = "data-source"
	vulnerabilityBucket = "vulnerability"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: trivydbtrim trim|javastub|fixture-tar|normalise [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "trim":
		err = runTrim(os.Args[2:])
	case "javastub":
		err = runJavaStub(os.Args[2:])
	case "fixture-tar":
		err = runFixtureTar(os.Args[2:])
	case "normalise":
		err = runNormalise(os.Stdin, os.Stdout)
	default:
		err = fmt.Errorf("unknown subcommand %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "trivydbtrim:", err)
		os.Exit(1)
	}
}

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

// sourceMeta is the part of Trivy's metadata.json the trimmed DB keeps. The
// field order is the file's order; DownloadedAt is left out on purpose so a
// rerun writes the same bytes.
type sourceMeta struct {
	Version    int
	NextUpdate string
	UpdatedAt  string
}

type provenance struct {
	SourceUpdatedAt     string
	SourceNextUpdate    string
	SchemaVersion       int
	TrivyVersion        string
	TrivyImage          string
	Bucket              string
	Packages            []string
	VulnerabilityIDs    []string
	MissingVulnRecords  []string
	DataSources         []json.RawMessage
	Generator           string
	RegenerateWhenStale string
}

func runTrim(args []string) error {
	fs := flag.NewFlagSet("trim", flag.ContinueOnError)
	src := fs.String("src", "", "source Trivy DB (trivy.db)")
	srcMeta := fs.String("src-meta", "", "source metadata.json")
	out := fs.String("out", "", "output directory")
	bucket := fs.String("bucket", "", "OS bucket to copy from, e.g. \"alpine 3.12\"")
	trivyVersion := fs.String("trivy-version", "", "Trivy version that downloaded the source DB")
	trivyImage := fs.String("trivy-image", "", "Trivy image (with digest) that downloaded the source DB")
	generator := fs.String("generator", "scripts/scan-fixture-db.sh", "command that regenerates the output")
	var pkgs listFlag
	fs.Var(&pkgs, "pkg", "package name to keep (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *src == "" || *srcMeta == "" || *out == "" || *bucket == "" || len(pkgs) == 0 {
		return errors.New("trim: -src, -src-meta, -out, -bucket and at least one -pkg are required")
	}
	sort.Strings(pkgs)

	rawMeta, err := os.ReadFile(*srcMeta)
	if err != nil {
		return err
	}
	var meta sourceMeta
	if err := json.Unmarshal(rawMeta, &meta); err != nil {
		return fmt.Errorf("parse %s: %w", *srcMeta, err)
	}
	if meta.Version == 0 || meta.UpdatedAt == "" || meta.NextUpdate == "" {
		return fmt.Errorf("%s lacks Version, UpdatedAt or NextUpdate", *srcMeta)
	}

	dbDir := filepath.Join(*out, "trivy-db")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(dbDir, 0o755); err != nil {
		return err
	}
	dbPath := filepath.Join(dbDir, "trivy.db")
	if err := os.Remove(dbPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	in, err := bolt.Open(*src, 0o400, &bolt.Options{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("open source DB: %w", err)
	}
	defer in.Close()
	dst, err := bolt.Open(dbPath, 0o644, nil)
	if err != nil {
		return fmt.Errorf("create %s: %w", dbPath, err)
	}

	prov := provenance{
		SourceUpdatedAt:  meta.UpdatedAt,
		SourceNextUpdate: meta.NextUpdate,
		SchemaVersion:    meta.Version,
		TrivyVersion:     *trivyVersion,
		TrivyImage:       *trivyImage,
		Bucket:           *bucket,
		Packages:         pkgs,
		Generator:        *generator,
		RegenerateWhenStale: "the guard in proto/scantest names this command when the DB nears its " +
			"maximum age or the pinned Trivy's schema version changes",
	}
	if err := copyTrimmed(in, dst, *bucket, pkgs, &prov); err != nil {
		_ = dst.Close()
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	if err := os.Chmod(dbPath, 0o644); err != nil {
		return err
	}

	keep := sourceMeta{Version: meta.Version, NextUpdate: meta.NextUpdate, UpdatedAt: meta.UpdatedAt}
	if err := writeJSON(filepath.Join(dbDir, "metadata.json"), keep, false); err != nil {
		return err
	}
	return writeJSON(filepath.Join(*out, "fixture-db.provenance.json"), prov, true)
}

// copyTrimmed copies the named package sub-buckets of the OS bucket, that
// bucket's data-source entry and the vulnerability records of the IDs found
// into dst, in key order.
//
// Every bucket is written in its own transaction. bbolt spills the child
// buckets a transaction touched in Go map order, so one transaction touching
// two buckets lays their pages out in a random order and two runs on the same
// source would differ. One bucket per transaction keeps the file byte-identical.
func copyTrimmed(in, dst *bolt.DB, osBucket string, pkgs []string, prov *provenance) error {
	return in.View(func(rtx *bolt.Tx) error {
		srcOS := rtx.Bucket([]byte(osBucket))
		if srcOS == nil {
			return fmt.Errorf("source DB has no bucket %q", osBucket)
		}
		srcVuln := rtx.Bucket([]byte(vulnerabilityBucket))
		srcDS := rtx.Bucket([]byte(dataSourceBucket))
		if srcVuln == nil || srcDS == nil {
			return fmt.Errorf("source DB lacks the %q or %q bucket", vulnerabilityBucket, dataSourceBucket)
		}

		ids := map[string]struct{}{}
		for _, p := range pkgs {
			sp := srcOS.Bucket([]byte(p))
			if sp == nil {
				return fmt.Errorf("bucket %q has no package %q", osBucket, p)
			}
			err := dst.Update(func(wtx *bolt.Tx) error {
				dstOS, err := wtx.CreateBucketIfNotExists([]byte(osBucket))
				if err != nil {
					return err
				}
				dp, err := dstOS.CreateBucket([]byte(p))
				if err != nil {
					return err
				}
				return copyBucket(dp, sp)
			})
			if err != nil {
				return err
			}
			if err := sp.ForEach(func(k, v []byte) error {
				if v != nil {
					ids[string(k)] = struct{}{}
				}
				return nil
			}); err != nil {
				return err
			}
		}

		ds := srcDS.Get([]byte(osBucket))
		if ds == nil {
			return fmt.Errorf("source DB has no data-source entry for %q", osBucket)
		}
		err := dst.Update(func(wtx *bolt.Tx) error {
			b, err := wtx.CreateBucket([]byte(dataSourceBucket))
			if err != nil {
				return err
			}
			return b.Put([]byte(osBucket), append([]byte(nil), ds...))
		})
		if err != nil {
			return err
		}
		prov.DataSources = []json.RawMessage{append(json.RawMessage(nil), ds...)}

		sorted := make([]string, 0, len(ids))
		for id := range ids {
			sorted = append(sorted, id)
		}
		sort.Strings(sorted)
		prov.VulnerabilityIDs = sorted
		prov.MissingVulnRecords = []string{}
		return dst.Update(func(wtx *bolt.Tx) error {
			b, err := wtx.CreateBucket([]byte(vulnerabilityBucket))
			if err != nil {
				return err
			}
			for _, id := range sorted {
				rec := srcVuln.Get([]byte(id))
				if rec == nil {
					prov.MissingVulnRecords = append(prov.MissingVulnRecords, id)
					continue
				}
				if err := b.Put([]byte(id), append([]byte(nil), rec...)); err != nil {
					return err
				}
			}
			return nil
		})
	})
}

func copyBucket(dst, src *bolt.Bucket) error {
	return src.ForEach(func(k, v []byte) error {
		if v == nil {
			nb, err := dst.CreateBucket(append([]byte(nil), k...))
			if err != nil {
				return err
			}
			return copyBucket(nb, src.Bucket(k))
		}
		return dst.Put(append([]byte(nil), k...), append([]byte(nil), v...))
	})
}

// writeJSON writes v with a trailing newline and mode 0644. indent selects the
// readable form for the provenance file; metadata.json stays compact like
// Trivy's own.
func writeJSON(path string, v any, indent bool) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		return err
	}
	return writeFile(path, buf.Bytes())
}

func writeFile(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return err
	}
	return os.Chmod(path, 0o644)
}

// javaSchema is trivy-java-db's pkg/db Init at the revision Trivy v0.76.2 pins
// (SchemaVersion 1), as the SC4 spike measured it.
var javaSchema = []string{
	"CREATE TABLE artifacts(id INTEGER PRIMARY KEY, group_id TEXT, artifact_id TEXT)",
	"CREATE TABLE indices(artifact_id INTEGER, version TEXT, sha1 BLOB, archive_type TEXT, " +
		"foreign key (artifact_id) references artifacts(id))",
	"CREATE UNIQUE INDEX artifacts_idx ON artifacts(artifact_id, group_id)",
	"CREATE INDEX indices_artifact_idx ON indices(artifact_id)",
	"CREATE UNIQUE INDEX indices_sha1_idx ON indices(sha1)",
}

func runJavaStub(args []string) error {
	fs := flag.NewFlagSet("javastub", flag.ContinueOnError)
	out := fs.String("out", "", "output directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("javastub: -out is required")
	}
	dir := filepath.Join(*out, "java-db")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return err
	}
	dbPath := filepath.Join(dir, "trivy-java.db")
	for _, p := range []string{dbPath, dbPath + "-journal"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	for _, stmt := range javaSchema {
		if _, err := db.Exec(stmt); err != nil {
			_ = db.Close()
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	if _, err := db.Exec("VACUUM"); err != nil {
		_ = db.Close()
		return err
	}
	if err := db.Close(); err != nil {
		return err
	}
	if err := os.Chmod(dbPath, 0o644); err != nil {
		return err
	}
	// Version is trivy-java-db's SchemaVersion; the dates are fixed so a rerun
	// is byte-identical (Trivy does not read an age from this file when told not
	// to update it).
	meta := []byte(`{"Version":1,"NextUpdate":"2099-01-01T00:00:00Z","UpdatedAt":"2026-11-30T00:00:00Z","DownloadedAt":"2026-11-30T00:00:00Z"}` + "\n")
	return writeFile(filepath.Join(dir, "metadata.json"), meta)
}

func runFixtureTar(args []string) error {
	fs := flag.NewFlagSet("fixture-tar", flag.ContinueOnError)
	o := fs.String("o", "", "output file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *o == "" {
		return errors.New("fixture-tar: -o is required")
	}
	return writeFile(*o, scantest.FixtureTar())
}

func runNormalise(r io.Reader, w io.Writer) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	n, err := scantest.NormaliseReport(b)
	if err != nil {
		return err
	}
	_, err = w.Write(n)
	return err
}
