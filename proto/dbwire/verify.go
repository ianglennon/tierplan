// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dbwire

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
	"time"
)

// The two files a Trivy DB layer holds, and the caps that keep a hostile blob from
// costing more than the DB itself.
const (
	// DBFileName is the bbolt database inside the layer.
	DBFileName = "trivy.db"
	// MetadataFileName is the DB's build metadata inside the layer.
	MetadataFileName = "metadata.json"

	// maxMetadataBytes caps metadata.json; the real one is about 150 bytes.
	maxMetadataBytes = 64 << 10
	// maxTarPadding caps what may follow the last tar entry before the gzip member ends.
	maxTarPadding = 1 << 20
)

// Want is what the caller expects of the blob. A zero field is not checked, except
// Schema, which is always compared with the metadata's Version.
type Want struct {
	// Digest is the layer digest "sha256:<64 hex>" (a bare 64 hex digits is accepted),
	// which is the sha256 of the compressed blob. Empty skips the check.
	Digest string
	// Size is the size in bytes of the compressed blob. Zero skips the check.
	Size int64
	// Schema is the DB schema the reader needs, compared with metadata.json's Version.
	Schema int
}

// Limits bounds the unpacked trivy.db. The caller picks them: the agent and the
// mirror use AgentLimits and MirrorLimits, and a test that verifies the 64 KiB fixture
// passes small ones.
type Limits struct {
	// MinUnpacked and MaxUnpacked are the smallest and largest size of trivy.db, from
	// its tar header, in bytes.
	MinUnpacked, MaxUnpacked int64
}

// The production limits. The agent has no lower bound, because the server already
// applied the band; both cap trivy.db at 8 GiB (D-09). The mirror also refuses a DB
// under 0.5 GiB (D-15 check 3).
var (
	AgentLimits  = Limits{MinUnpacked: 0, MaxUnpacked: 8 << 30}
	MirrorLimits = Limits{MinUnpacked: 512 << 20, MaxUnpacked: 8 << 30}
)

// Result is what Verify learned from a valid blob.
type Result struct {
	// Schema, UpdatedAt and NextUpdate come from metadata.json.
	Schema     int
	UpdatedAt  time.Time
	NextUpdate time.Time
	// UnpackedBytes is the size of trivy.db.
	UnpackedBytes int64
	// Compressed is the byte count of the blob and SHA256 its sha256 in hex.
	Compressed int64
	SHA256     string
	// Bolt is what the DB file's meta pages say.
	Bolt BoltInfo
}

// VerifyError is a blob the verifier refuses. Code is one of the dbwire error codes
// (bad_layout, size_out_of_band, bad_db_file, wrong_schema, truncated or
// digest_mismatch) and Detail a short reason for an operator.
type VerifyError struct {
	Code   string
	Detail string
}

func (e *VerifyError) Error() string {
	if e.Detail == "" {
		return e.Code
	}
	return e.Code + ": " + e.Detail
}

func refuse(code, format string, a ...any) *VerifyError {
	return &VerifyError{Code: code, Detail: fmt.Sprintf(format, a...)}
}

// Extractor receives each file of a valid layout while it streams: name is
// DBFileName or MetadataFileName, never a path from the archive, and size is the
// file's size. It may read less than all of r, and the verifier reads the rest. An
// Extractor that fails stops Verify with that error; the files it already wrote are
// the caller's to remove, because the verdict is not in until Verify returns.
type Extractor func(name string, size int64, r io.Reader) error

// source counts and hashes the compressed bytes, and remembers a read error that is
// the reader's own (a closed connection, a cancelled context) as opposed to the end of
// the stream, so it is never reported as a bad blob.
type source struct {
	r   io.Reader
	sum hash.Hash
	n   int64
	err error
}

func (s *source) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		_, _ = s.sum.Write(p[:n]) // hash.Hash.Write never returns an error
		s.n += int64(n)
	}
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && s.err == nil {
		s.err = err
	}
	return n, err
}

// tracked counts what flows through to an Extractor and keeps the stream's error, so a
// failure of the archive under the extractor is told from the extractor's own.
type tracked struct {
	r   io.Reader
	n   int64
	err error
}

func (t *tracked) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	t.n += int64(n)
	if err != nil && !errors.Is(err, io.EOF) {
		t.err = err
	}
	return n, err
}

// Verify reads a Trivy DB layer blob (tar.gz) once and checks it against want and lim.
// The blob is never unpacked to disk by Verify; x, when set, receives the two files as
// they stream. See D-09 and D-15.
//
// A refused blob is a *VerifyError. Any other error is the reader's own, or the
// extractor's, wrapped. The tar must hold exactly two regular files, trivy.db and
// metadata.json, once each, and nothing may follow the gzip member.
func Verify(r io.Reader, want Want, lim Limits, x Extractor) (Result, error) {
	src := &source{r: r, sum: sha256.New()}
	br := bufio.NewReader(src)
	v := &verifier{src: src, lim: lim, x: x}
	res, err := v.run(br)
	if err != nil {
		return Result{}, err
	}
	if res.Schema != want.Schema {
		return Result{}, refuse(ErrWrongSchema, "the DB has schema %d, the reader needs %d", res.Schema, want.Schema)
	}
	res.Compressed = src.n
	res.SHA256 = hex.EncodeToString(src.sum.Sum(nil))
	if want.Size > 0 {
		switch {
		case res.Compressed < want.Size:
			return Result{}, refuse(ErrTruncated, "the blob is %d bytes, %d were expected", res.Compressed, want.Size)
		case res.Compressed > want.Size:
			return Result{}, refuse(ErrDigestMismatch, "the blob is %d bytes, %d were expected", res.Compressed, want.Size)
		}
	}
	if want.Digest != "" && !strings.EqualFold(strings.TrimPrefix(want.Digest, "sha256:"), res.SHA256) {
		return Result{}, refuse(ErrDigestMismatch, "the blob's sha256 is %s, %s was expected", res.SHA256, want.Digest)
	}
	return res, nil
}

type verifier struct {
	src *source
	lim Limits
	x   Extractor
}

// streamErr turns an error of the gzip or tar layer into the verdict it means: the
// reader's own error is returned as it is, a stream that ended early is truncated, and
// anything else the decoders object to is a bad layout.
func (v *verifier) streamErr(err error, where string) error {
	if v.src.err != nil {
		return fmt.Errorf("dbwire: read the blob: %w", v.src.err)
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return refuse(ErrTruncated, "the blob ends inside %s", where)
	}
	return refuse(ErrBadLayout, "%s is not a valid tar.gz: %v", where, err)
}

// newGzip opens the one gzip member of the blob. Nothing may follow it, so it does not
// look for a second member.
func newGzip(br *bufio.Reader) (*gzip.Reader, error) {
	gz, err := gzip.NewReader(br)
	if err != nil {
		return nil, err
	}
	gz.Multistream(false)
	return gz, nil
}

func (v *verifier) run(br *bufio.Reader) (Result, error) {
	gz, err := newGzip(br)
	if err != nil {
		return Result{}, v.streamErr(err, "the gzip header")
	}
	tr := tar.NewReader(gz)
	var res Result
	var sawDB, sawMeta bool
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Result{}, v.streamErr(err, "the tar")
		}
		if hdr.Typeflag != tar.TypeReg {
			return Result{}, refuse(ErrBadLayout, "the entry %.64q is not a regular file", hdr.Name)
		}
		switch hdr.Name {
		case DBFileName:
			if sawDB {
				return Result{}, refuse(ErrBadLayout, "the layer holds %s twice", DBFileName)
			}
			sawDB = true
			if err := v.readDB(tr, hdr, &res); err != nil {
				return Result{}, err
			}
		case MetadataFileName:
			if sawMeta {
				return Result{}, refuse(ErrBadLayout, "the layer holds %s twice", MetadataFileName)
			}
			sawMeta = true
			if err := v.readMetadata(tr, hdr, &res); err != nil {
				return Result{}, err
			}
		default:
			return Result{}, refuse(ErrBadLayout, "the layer holds the unexpected entry %.64q", hdr.Name)
		}
	}
	if !sawDB || !sawMeta {
		missing := DBFileName
		if sawDB {
			missing = MetadataFileName
		}
		return Result{}, refuse(ErrBadLayout, "the layer has no %s", missing)
	}
	// The tar is over: what is left of the gzip member is padding, bounded.
	n, err := io.Copy(io.Discard, io.LimitReader(gz, maxTarPadding+1))
	if err != nil {
		return Result{}, v.streamErr(err, "the gzip stream")
	}
	if n > maxTarPadding {
		return Result{}, refuse(ErrBadLayout, "more than %d bytes follow the last tar entry", maxTarPadding)
	}
	if _, err := br.Peek(1); err == nil {
		return Result{}, refuse(ErrBadLayout, "bytes follow the gzip stream")
	} else if !errors.Is(err, io.EOF) {
		return Result{}, v.streamErr(err, "the blob")
	}
	return res, nil
}

// readDB checks trivy.db: its declared size against the limits before a byte of it is
// read, both bbolt meta pages from its first bytes, and the size against the file's own
// high-water mark; the rest streams past, to the extractor or nowhere.
func (v *verifier) readDB(tr *tar.Reader, hdr *tar.Header, res *Result) error {
	if hdr.Size < v.lim.MinUnpacked || hdr.Size > v.lim.MaxUnpacked {
		return refuse(ErrSizeOutOfBand, "%s is %d bytes, outside %d to %d", DBFileName, hdr.Size, v.lim.MinUnpacked, v.lim.MaxUnpacked)
	}
	body := io.LimitReader(tr, v.lim.MaxUnpacked+1)
	head, err := HeadBytes(body)
	if err != nil {
		return v.streamErr(err, DBFileName)
	}
	info, err := CheckBolt(head)
	if err != nil {
		return err
	}
	// hdr.Size is not negative (a tar header cannot carry one) and PageSize is not zero.
	if info.PgID > uint64(hdr.Size)/uint64(info.PageSize) { //nolint:gosec // G115: both operands are non-negative, as the comment above says
		return refuse(ErrBadDBFile, "%s is %d bytes but its meta page counts %d pages of %d bytes", DBFileName, hdr.Size, info.PgID, info.PageSize)
	}
	ent := &tracked{r: io.MultiReader(bytes.NewReader(head), body)}
	if v.x != nil {
		if err := v.x(DBFileName, hdr.Size, ent); err != nil {
			if ent.err != nil {
				return v.streamErr(ent.err, DBFileName)
			}
			return fmt.Errorf("dbwire: extract %s: %w", DBFileName, err)
		}
	}
	if _, err := io.Copy(io.Discard, ent); err != nil {
		return v.streamErr(err, DBFileName)
	}
	if ent.n > v.lim.MaxUnpacked {
		return refuse(ErrSizeOutOfBand, "%s is larger than %d bytes", DBFileName, v.lim.MaxUnpacked)
	}
	res.UnpackedBytes = hdr.Size
	res.Bolt = info
	return nil
}

// readMetadata reads metadata.json whole, under its cap, and takes the schema and the
// times from it.
func (v *verifier) readMetadata(tr *tar.Reader, hdr *tar.Header, res *Result) error {
	if hdr.Size > maxMetadataBytes {
		return refuse(ErrBadLayout, "%s is %d bytes, over %d", MetadataFileName, hdr.Size, maxMetadataBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(tr, maxMetadataBytes+1))
	if err != nil {
		return v.streamErr(err, MetadataFileName)
	}
	var meta struct {
		Version    int       `json:"Version"`
		UpdatedAt  time.Time `json:"UpdatedAt"`
		NextUpdate time.Time `json:"NextUpdate"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return refuse(ErrBadLayout, "%s does not parse: %v", MetadataFileName, err)
	}
	if meta.Version == 0 || meta.UpdatedAt.IsZero() {
		return refuse(ErrBadLayout, "%s lacks its version or build time", MetadataFileName)
	}
	if v.x != nil {
		if err := v.x(MetadataFileName, hdr.Size, bytes.NewReader(raw)); err != nil {
			return fmt.Errorf("dbwire: extract %s: %w", MetadataFileName, err)
		}
	}
	res.Schema = meta.Version
	res.UpdatedAt = meta.UpdatedAt
	res.NextUpdate = meta.NextUpdate
	return nil
}
