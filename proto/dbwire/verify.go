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
	// maxTarHeaderBytes caps what one tar.Reader.Next may consume of the decompressed
	// stream: the end of the entry before, its padding and the headers of this one. A
	// real header block is 512 bytes and a PAX or GNU long-name record a few hundred
	// more, so this allows a few of them and no chain of millions (B-WR-04).
	maxTarHeaderBytes = 64 << 10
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

// errTarOverhead is why the tar reader was stopped: it consumed more of the decompressed
// stream than the DB and a few headers can account for.
var errTarOverhead = errors.New("the tar consumed more than its entries can account for")

// capReader counts the decompressed bytes beneath the tar reader. tar.Reader.Next
// swallows PAX and GNU long-name headers in a loop of its own, each up to 1 MiB, and a
// chain of them compresses about a thousand to one, so without a cap a small blob costs
// hours of CPU. total bounds the whole stream, and while inNext is set one Next may
// take only window bytes of it.
type capReader struct {
	r      io.Reader
	total  int64 // what may still be read in all
	window int64 // what one Next may still read
	inNext bool
}

func (c *capReader) Read(p []byte) (int, error) {
	// Hand out one byte more than is allowed, so that the overrun is seen and nothing
	// beyond it is read.
	room := c.total + 1
	if c.inNext {
		room = min(room, c.window+1)
	}
	if int64(len(p)) > room {
		p = p[:room]
	}
	n, err := c.r.Read(p)
	c.total -= int64(n)
	if c.inNext {
		c.window -= int64(n)
	}
	if c.total < 0 || (c.inNext && c.window < 0) {
		return n, errTarOverhead
	}
	return n, err
}

// next is tr.Next with a fresh allowance for the headers it reads.
func (c *capReader) next(tr *tar.Reader) (*tar.Header, error) {
	c.inNext, c.window = true, maxTarHeaderBytes
	defer func() { c.inNext = false }()
	return tr.Next()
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
		return Result{}, v.blame(err, want)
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
	if want.Digest != "" && !digestMatches(want.Digest, res.SHA256) {
		return Result{}, refuse(ErrDigestMismatch, "the blob's sha256 is sha256:%s, %s was expected", res.SHA256, want.Digest)
	}
	return res, nil
}

// digestMatches reports whether want, "sha256:<hex>" or bare hex, names the digest got.
func digestMatches(want, got string) bool {
	return strings.EqualFold(strings.TrimPrefix(want, "sha256:"), got)
}

// maxDrainBytes bounds how much of a blob of no declared size is read to finish its
// digest: the largest blob the mirror accepts.
const maxDrainBytes = 8 << 30

// blame decides what a structural refusal of the blob really is. A flipped bit in
// transit reaches the layout checks first, as a flate or CRC error, a header that no
// longer parses or a DB whose pages are wrong, and would be reported as bad_layout,
// truncated or bad_db_file though the cause is a blob that does not match its digest.
// D-09 puts the digest first, so the rest of the compressed bytes, which cost nothing
// to hash, are read to finish it, and a blob of the declared length whose digest does
// not match is a digest_mismatch (D-07: the sender retries it once from zero). A blob
// that is shorter than declared stays what the layout check said, and an error of the
// reader's own is not a verdict on the blob.
func (v *verifier) blame(err error, want Want) error {
	var ve *VerifyError
	if !errors.As(err, &ve) || v.src.err != nil || (want.Digest == "" && want.Size <= 0) {
		return err
	}
	switch ve.Code {
	case ErrBadLayout, ErrBadDBFile:
	case ErrTruncated:
		// Without a declared length a cut blob cannot be told from a damaged one.
		if want.Size <= 0 {
			return err
		}
	default:
		return err
	}
	limit := int64(maxDrainBytes)
	if want.Size > 0 {
		// One byte past the declared size is enough to know the blob is longer.
		limit = max(want.Size+1-v.src.n, 0)
	}
	if _, derr := io.Copy(io.Discard, io.LimitReader(v.src, limit)); derr != nil && v.src.err != nil {
		return fmt.Errorf("dbwire: read the blob: %w", v.src.err)
	}
	switch {
	case want.Size > 0 && v.src.n > want.Size:
		return refuse(ErrDigestMismatch, "the blob is more than %d bytes, %d were expected", want.Size, want.Size)
	case want.Size > 0 && v.src.n < want.Size:
		return err
	case want.Digest != "":
		if got := hex.EncodeToString(v.src.sum.Sum(nil)); !digestMatches(want.Digest, got) {
			return refuse(ErrDigestMismatch, "the blob's sha256 is sha256:%s, %s was expected (the layout check had said %s)", got, want.Digest, ve.Code)
		}
	}
	return err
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
	return refuse(ErrBadLayout, "%s is malformed: %v", where, err)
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
	// What the tar may read in all: the DB, metadata.json, and a header allowance for
	// each of the three Next calls that read an entry or the end of the archive.
	cr := &capReader{r: gz, total: v.lim.MaxUnpacked + maxMetadataBytes + 3*maxTarHeaderBytes}
	tr := tar.NewReader(cr)
	var res Result
	var sawDB, sawMeta bool
	for {
		hdr, err := cr.next(tr)
		if errors.Is(err, io.EOF) {
			break
		}
		if errors.Is(err, errTarOverhead) {
			return Result{}, refuse(ErrBadLayout, "the tar holds more than its entries account for")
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
