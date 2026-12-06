// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dbwire_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/scantest"
)

// fixtureLimits lets the 64 KiB fixture DB through the size band (Pitfall 8).
var fixtureLimits = dbwire.Limits{MinUnpacked: 1, MaxUnpacked: 1 << 20}

// TestVerifyTheFixtureBlob verifies the fixture layer in one pass and reads its build
// time, schema and bbolt facts off the stream.
func TestVerifyTheFixtureBlob(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	meta, err := scantest.FixtureDBMetadata()
	if err != nil {
		t.Fatal(err)
	}
	res, err := dbwire.Verify(bytes.NewReader(blob.Bytes), dbwire.Want{Digest: blob.Digest, Size: blob.Size, Schema: scantest.TrivyDBSchemaVersion}, fixtureLimits, nil)
	if err != nil {
		t.Fatalf("Verify the fixture blob: %v", err)
	}
	if res.Schema != 2 {
		t.Errorf("Schema = %d, want 2", res.Schema)
	}
	if !res.UpdatedAt.Equal(meta.UpdatedAt) || !res.NextUpdate.Equal(meta.NextUpdate) {
		t.Errorf("times = %v and %v, want %v and %v", res.UpdatedAt, res.NextUpdate, meta.UpdatedAt, meta.NextUpdate)
	}
	if res.Bolt.PageSize != 4096 {
		t.Errorf("Bolt.PageSize = %d, want 4096", res.Bolt.PageSize)
	}
	if res.Bolt.PgID == 0 || res.Bolt.TxID == 0 {
		t.Errorf("Bolt = %+v, want a page count and a txid", res.Bolt)
	}
	if res.UnpackedBytes != blob.UnpackedBytes || res.UnpackedBytes != 65536 {
		t.Errorf("UnpackedBytes = %d, want %d (65536)", res.UnpackedBytes, blob.UnpackedBytes)
	}
	if res.Compressed != blob.Size || "sha256:"+res.SHA256 != blob.Digest {
		t.Errorf("Compressed = %d and SHA256 = %s, want %d and %s", res.Compressed, res.SHA256, blob.Size, blob.Digest)
	}
}

// TestVerifyExtractsExactlyTheTwoFiles hands the extractor trivy.db and metadata.json,
// each once and with its exact bytes.
func TestVerifyExtractsExactlyTheTwoFiles(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	db, meta := dbwiretest.FixtureDB(t)
	got := map[string][]byte{}
	var order []string
	x := func(name string, size int64, r io.Reader) error {
		b, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		if int64(len(b)) != size {
			t.Errorf("%s: the size argument is %d but %d bytes came", name, size, len(b))
		}
		got[name] = b
		order = append(order, name)
		return nil
	}
	if _, err := dbwire.Verify(bytes.NewReader(blob.Bytes), dbwire.Want{Digest: blob.Digest, Size: blob.Size, Schema: 2}, fixtureLimits, x); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if len(order) != 2 || order[0] != "trivy.db" || order[1] != "metadata.json" {
		t.Fatalf("the extractor saw %v, want trivy.db then metadata.json", order)
	}
	if !bytes.Equal(got["trivy.db"], db) {
		t.Error("trivy.db arrived with other bytes")
	}
	if !bytes.Equal(got["metadata.json"], meta) {
		t.Error("metadata.json arrived with other bytes")
	}
}

// countingReader counts the bytes it hands out.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// refusal is one way a blob can be wrong and the code that names it.
type refusal struct {
	name string
	opts dbwiretest.Options
	// mutate changes the finished blob's bytes, for damage the builder has no option for.
	mutate func([]byte) []byte
	want   func(testing.TB, dbwiretest.Blob) dbwire.Want
	lim    dbwire.Limits
	code   string
	// maxHanded, when set, is the most the source may hand out before Verify stops.
	maxHanded int64
}

// onlySchema leaves every check but the schema off, so the rule under test is the only
// one that can fire.
func onlySchema(dbwiretest.Blob) dbwire.Want { return dbwire.Want{Schema: 2} }

// TestVerifyRefuses drives every way a blob can be wrong to the D-15 code that names it.
func TestVerifyRefuses(t *testing.T) {
	t.Parallel()
	const mib = 1 << 20
	cut := func(n int) func([]byte) []byte { return func(b []byte) []byte { return b[:len(b)-n] } }
	flip := func(b []byte) []byte { b[len(b)/2] ^= 0xff; return b }
	rows := []refusal{
		// bad_layout
		{name: "an extra entry", opts: dbwiretest.Options{Extra: "README"}, code: dbwire.ErrBadLayout},
		{name: "trivy.db as a symlink", opts: dbwiretest.Options{Symlink: true}, code: dbwire.ErrBadLayout},
		{name: "../trivy.db", opts: dbwiretest.Options{DBName: "../trivy.db"}, code: dbwire.ErrBadLayout},
		{name: "./trivy.db", opts: dbwiretest.Options{DBName: "./trivy.db"}, code: dbwire.ErrBadLayout},
		{name: "../metadata.json", opts: dbwiretest.Options{MetadataName: "../metadata.json"}, code: dbwire.ErrBadLayout},
		{name: "./metadata.json", opts: dbwiretest.Options{MetadataName: "./metadata.json"}, code: dbwire.ErrBadLayout},
		{name: "a directory entry", opts: dbwiretest.Options{Directory: true}, code: dbwire.ErrBadLayout},
		{name: "trivy.db twice", opts: dbwiretest.Options{DuplicateDB: true}, code: dbwire.ErrBadLayout},
		{name: "metadata.json missing", opts: dbwiretest.Options{OmitMetadata: true}, code: dbwire.ErrBadLayout},
		{name: "metadata.json that is not JSON", opts: dbwiretest.Options{MetadataRaw: []byte("not json")}, code: dbwire.ErrBadLayout},
		{name: "metadata.json without a version", opts: dbwiretest.Options{MetadataRaw: []byte(`{"UpdatedAt":"2026-11-30T18:59:40Z"}`)}, code: dbwire.ErrBadLayout},
		{name: "metadata.json over its cap", opts: dbwiretest.Options{MetadataRaw: append([]byte(`{"Version":2,"UpdatedAt":"2026-11-30T18:59:40Z","x":"`), append(bytes.Repeat([]byte("a"), 70<<10), '"', '}')...)}, code: dbwire.ErrBadLayout},
		{name: "trailing bytes after the gzip member", opts: dbwiretest.Options{TrailingBytes: []byte("junk")}, code: dbwire.ErrBadLayout},
		{name: "a second gzip member", opts: dbwiretest.Options{TrailingBytes: []byte{0x1f, 0x8b, 8, 0, 0, 0, 0, 0, 0, 0xff}}, code: dbwire.ErrBadLayout},
		{name: "a stream that is not gzip", mutate: func([]byte) []byte { return []byte("this is not a gzip stream at all") }, code: dbwire.ErrBadLayout},
		{name: "a corrupted deflate stream", mutate: flip, code: dbwire.ErrBadLayout},

		// size_out_of_band
		{name: "trivy.db over MaxUnpacked", opts: dbwiretest.Options{PadDBTo: 2 * mib}, lim: dbwire.Limits{MaxUnpacked: mib}, code: dbwire.ErrSizeOutOfBand},
		{name: "trivy.db under MinUnpacked", lim: dbwire.Limits{MinUnpacked: mib, MaxUnpacked: 8 * mib}, code: dbwire.ErrSizeOutOfBand},
		{name: "a decompression bomb", opts: dbwiretest.Options{PadDBTo: 32 * mib}, lim: dbwire.Limits{MaxUnpacked: mib}, code: dbwire.ErrSizeOutOfBand, maxHanded: 2 * mib},

		// wrong_schema
		{name: "schema 3 against 2", opts: dbwiretest.Options{Version: 3}, code: dbwire.ErrWrongSchema},

		// bad_db_file
		{name: "both meta checksums flipped", opts: dbwiretest.Options{FlipMetaChecksums: true}, code: dbwire.ErrBadDBFile},
		{name: "trivy.db cut below its page count", opts: dbwiretest.Options{CutDBTo: 3 * 4096}, code: dbwire.ErrBadDBFile},
		{name: "trivy.db cut inside its meta pages", opts: dbwiretest.Options{CutDBTo: 4096 + 100}, code: dbwire.ErrBadDBFile},

		// truncated
		{name: "the blob cut inside the gzip stream", opts: dbwiretest.Options{CutBlobAt: 100}, code: dbwire.ErrTruncated},
		{name: "the blob cut inside the gzip trailer", mutate: cut(3), code: dbwire.ErrTruncated},
		{name: "an empty blob", mutate: func([]byte) []byte { return nil }, code: dbwire.ErrTruncated},
		{name: "fewer bytes than the descriptor says", want: func(_ testing.TB, b dbwiretest.Blob) dbwire.Want {
			return dbwire.Want{Size: b.Size + 1, Schema: 2}
		}, code: dbwire.ErrTruncated},

		// digest_mismatch
		{name: "the digest of another blob", want: func(t testing.TB, _ dbwiretest.Blob) dbwire.Want {
			return dbwire.Want{Digest: dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}).Digest, Schema: 2}
		}, code: dbwire.ErrDigestMismatch},
		{name: "more bytes than the descriptor says", want: func(_ testing.TB, b dbwiretest.Blob) dbwire.Want {
			return dbwire.Want{Size: b.Size - 1, Schema: 2}
		}, code: dbwire.ErrDigestMismatch},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			blob := dbwiretest.BuildBlob(t, row.opts)
			b := blob.Bytes
			if row.mutate != nil {
				b = row.mutate(append([]byte(nil), b...))
			}
			want := onlySchema(blob)
			if row.want != nil {
				want = row.want(t, blob)
			}
			lim := row.lim
			if lim == (dbwire.Limits{}) {
				lim = fixtureLimits
			}
			src := &countingReader{r: bytes.NewReader(b)}
			_, err := dbwire.Verify(src, want, lim, nil)
			var ve *dbwire.VerifyError
			if !errors.As(err, &ve) {
				t.Fatalf("Verify = %v, want a *VerifyError with code %s", err, row.code)
			}
			if ve.Code != row.code {
				t.Errorf("code = %s (%s), want %s", ve.Code, ve.Detail, row.code)
			}
			if ve.Detail == "" {
				t.Error("the VerifyError has no detail")
			}
			if row.maxHanded > 0 {
				if src.n > row.maxHanded {
					t.Errorf("the source handed out %d bytes, over %d: the cap did not stop the read", src.n, row.maxHanded)
				}
				if src.n >= int64(len(b)) {
					t.Errorf("the source was drained (%d of %d bytes): the bomb was read to its end", src.n, len(b))
				}
			}
		})
	}
}

// endlessZeros reads as zero bytes for ever, counting what it hands out.
type endlessZeros struct{ n int64 }

func (e *endlessZeros) Read(p []byte) (int, error) {
	clear(p)
	e.n += int64(len(p))
	return len(p), nil
}

// TestVerifyReportsTransitCorruptionAsADigestMismatch: a blob of the right length whose
// bytes were damaged on the way fails a layout check first, but the digest comes first
// in D-09, so the verdict is digest_mismatch and the sender's retry-once rule fires
// (B-WR-03).
func TestVerifyReportsTransitCorruptionAsADigestMismatch(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	want := dbwire.Want{Digest: blob.Digest, Size: blob.Size, Schema: 2}
	for _, at := range []int{0, 1, 10, 20, 100, len(blob.Bytes) / 4, len(blob.Bytes) / 2, len(blob.Bytes) * 3 / 4, len(blob.Bytes) - 8, len(blob.Bytes) - 1} {
		b := append([]byte(nil), blob.Bytes...)
		b[at] ^= 0x55
		_, err := dbwire.Verify(bytes.NewReader(b), want, fixtureLimits, nil)
		var ve *dbwire.VerifyError
		if !errors.As(err, &ve) || ve.Code != dbwire.ErrDigestMismatch {
			t.Errorf("a byte flipped at %d of %d: Verify = %v, want digest_mismatch", at, len(b), err)
		}
	}
	// A digest alone, with no declared size, finishes the digest as well.
	b := append([]byte(nil), blob.Bytes...)
	b[len(b)/2] ^= 0xff
	_, err := dbwire.Verify(bytes.NewReader(b), dbwire.Want{Digest: blob.Digest, Schema: 2}, fixtureLimits, nil)
	var ve *dbwire.VerifyError
	if !errors.As(err, &ve) || ve.Code != dbwire.ErrDigestMismatch {
		t.Errorf("a digest and no size: Verify = %v, want digest_mismatch", err)
	}
}

// A blob that is shorter than declared is still truncated, and a blob that is bad in
// itself while its digest and size are right keeps the layout verdict: only a digest
// that does not match changes it.
func TestVerifyKeepsTheLayoutVerdictWhenTheDigestMatches(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	short := blob.Bytes[:len(blob.Bytes)/2]
	_, err := dbwire.Verify(bytes.NewReader(short), dbwire.Want{Digest: blob.Digest, Size: blob.Size, Schema: 2}, fixtureLimits, nil)
	var ve *dbwire.VerifyError
	if !errors.As(err, &ve) || ve.Code != dbwire.ErrTruncated {
		t.Errorf("a blob cut in half: Verify = %v, want truncated", err)
	}

	bad := dbwiretest.BuildBlob(t, dbwiretest.Options{Extra: "README"})
	_, err = dbwire.Verify(bytes.NewReader(bad.Bytes), dbwire.Want{Digest: bad.Digest, Size: bad.Size, Schema: 2}, fixtureLimits, nil)
	if !errors.As(err, &ve) || ve.Code != dbwire.ErrBadLayout {
		t.Errorf("a bad blob with its own digest: Verify = %v, want bad_layout", err)
	}
}

// Finishing the digest reads no more than the declared size, and a reader that fails
// while it does is the reader's error, not a verdict on the blob.
func TestVerifyDrainIsBoundedAndKeepsTheReadersError(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	b := append([]byte(nil), blob.Bytes...)
	b[len(b)/2] ^= 0xff

	zeros := &endlessZeros{}
	_, err := dbwire.Verify(io.MultiReader(bytes.NewReader(b), zeros), dbwire.Want{Digest: blob.Digest, Size: blob.Size, Schema: 2}, fixtureLimits, nil)
	var ve *dbwire.VerifyError
	if !errors.As(err, &ve) || ve.Code != dbwire.ErrDigestMismatch {
		t.Fatalf("Verify = %v, want digest_mismatch", err)
	}
	// The bufio reader pulls up to 4 KiB at once, so the bound has that much slack.
	if over := zeros.n; over > 8192 {
		t.Errorf("%d bytes were read past the blob, want only what finishing a %d byte blob needs", over, blob.Size)
	}

	boom := errors.New("connection reset")
	_, err = dbwire.Verify(&failingReader{b: b[:len(b)-5], err: boom}, dbwire.Want{Digest: blob.Digest, Size: blob.Size, Schema: 2}, fixtureLimits, nil)
	if err == nil || errors.As(err, &ve) || !errors.Is(err, boom) {
		t.Errorf("a reader that fails while the digest is finished: Verify = %v, want its own error", err)
	}
}

// longNameHeader is a raw GNU long-name entry (typeflag 'L') that names the next entry
// name: a header the standard tar.Reader consumes inside Next without returning it, and
// which the tar.Writer cannot be asked to write.
func longNameHeader(name string) []byte {
	body := name + "\x00"
	var b [512]byte
	copy(b[:], "././@LongLink")
	copy(b[100:], "0000644\x00")
	copy(b[108:], "0000000\x00")
	copy(b[116:], "0000000\x00")
	copy(b[124:], fmt.Sprintf("%011o\x00", len(body)))
	copy(b[136:], "00000000000\x00")
	b[156] = 'L'
	copy(b[257:], "ustar \x00")
	for i := 148; i < 156; i++ {
		b[i] = ' '
	}
	sum := 0
	for _, c := range b {
		sum += int(c)
	}
	copy(b[148:], fmt.Sprintf("%06o\x00 ", sum))
	out := append([]byte(nil), b[:]...)
	data := make([]byte, 512)
	copy(data, body)
	return append(out, data...)
}

// blobWithLongNames is the fixture DB with n long-name headers in front of trivy.db, the
// last of which names it, so a reader that takes them all in reads a valid layer.
func blobWithLongNames(t *testing.T, n int) []byte {
	t.Helper()
	db, meta := dbwiretest.FixtureDB(t)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	for range n {
		if _, err := gz.Write(longNameHeader(dbwire.DBFileName)); err != nil {
			t.Fatal(err)
		}
	}
	tw := tar.NewWriter(gz)
	for _, f := range []struct {
		name string
		body []byte
	}{{dbwire.DBFileName, db}, {dbwire.MetadataFileName, meta}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestVerifyBoundsTheTarHeadersItReadsPast: tar.Reader.Next consumes PAX and GNU
// long-name headers without returning them, so a chain of them compresses to almost
// nothing and costs a great deal to read. A few are fine; a long chain is refused
// before it is decompressed (B-WR-04).
func TestVerifyBoundsTheTarHeadersItReadsPast(t *testing.T) {
	t.Parallel()
	if _, err := dbwire.Verify(bytes.NewReader(blobWithLongNames(t, 3)), dbwire.Want{Schema: 2}, fixtureLimits, nil); err != nil {
		t.Fatalf("a layer with three long-name headers: Verify = %v, want it accepted", err)
	}

	b := blobWithLongNames(t, 20_000) // 20 MiB of headers in a few dozen KiB
	src := &countingReader{r: bytes.NewReader(b)}
	_, err := dbwire.Verify(src, dbwire.Want{Schema: 2}, fixtureLimits, nil)
	var ve *dbwire.VerifyError
	if !errors.As(err, &ve) || ve.Code != dbwire.ErrBadLayout {
		t.Fatalf("a layer with 20000 long-name headers: Verify = %v, want bad_layout", err)
	}
	// Only the first of the 20 MiB was decompressed, so only its few bytes were read.
	if src.n >= int64(len(b))/2 {
		t.Errorf("%d of %d compressed bytes were read: the chain was decompressed before it was refused", src.n, len(b))
	}
}

// TestVerifyTheDigestIsAcceptedBareOrPrefixed takes the digest as the offer carries it
// ("sha256:" and 64 hex digits) or as bare hex.
func TestVerifyTheDigestIsAcceptedBareOrPrefixed(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	for _, d := range []string{blob.Digest, strings.TrimPrefix(blob.Digest, "sha256:"), ""} {
		if _, err := dbwire.Verify(bytes.NewReader(blob.Bytes), dbwire.Want{Digest: d, Schema: 2}, fixtureLimits, nil); err != nil {
			t.Errorf("Verify with digest %q: %v", d, err)
		}
	}
}

// failingReader hands out its bytes and then fails with err.
type failingReader struct {
	b   []byte
	err error
}

func (f *failingReader) Read(p []byte) (int, error) {
	if len(f.b) == 0 {
		return 0, f.err
	}
	n := copy(p, f.b)
	f.b = f.b[n:]
	return n, nil
}

// TestVerifyReturnsTheReadersOwnError keeps a broken connection apart from a bad blob:
// the error is the reader's, not a verdict on the blob.
func TestVerifyReturnsTheReadersOwnError(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	boom := errors.New("connection reset")
	_, err := dbwire.Verify(&failingReader{b: blob.Bytes[:len(blob.Bytes)/2], err: boom}, dbwire.Want{Schema: 2}, fixtureLimits, nil)
	var ve *dbwire.VerifyError
	if err == nil || errors.As(err, &ve) || !errors.Is(err, boom) {
		t.Fatalf("Verify = %v, want the reader's own error and no VerifyError", err)
	}
}

// TestVerifyReturnsTheExtractorsError stops at an extractor that fails, with its error.
func TestVerifyReturnsTheExtractorsError(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	full := errors.New("no space left on device")
	for _, failOn := range []string{"trivy.db", "metadata.json"} {
		x := func(name string, _ int64, r io.Reader) error {
			if name == failOn {
				return full
			}
			_, err := io.Copy(io.Discard, r)
			return err
		}
		_, err := dbwire.Verify(bytes.NewReader(blob.Bytes), dbwire.Want{Schema: 2}, fixtureLimits, x)
		var ve *dbwire.VerifyError
		if err == nil || errors.As(err, &ve) || !errors.Is(err, full) {
			t.Errorf("an extractor failing on %s: Verify = %v, want its own error", failOn, err)
		}
	}
}

// TestVerifyReadsWhatTheExtractorLeaves reads the rest of a file the extractor stopped
// short of, so the digest still covers every byte.
func TestVerifyReadsWhatTheExtractorLeaves(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	x := func(name string, _ int64, r io.Reader) error {
		_, err := io.CopyN(io.Discard, r, 10)
		return err
	}
	if _, err := dbwire.Verify(bytes.NewReader(blob.Bytes), dbwire.Want{Digest: blob.Digest, Size: blob.Size, Schema: 2}, fixtureLimits, x); err != nil {
		t.Fatalf("Verify with an extractor that reads 10 bytes: %v", err)
	}
}

// TestProductionLimits pins the limits the agent and the mirror run with (D-09, D-15
// check 3), so a change to them is a deliberate edit of this test.
func TestProductionLimits(t *testing.T) {
	t.Parallel()
	if got, want := dbwire.AgentLimits, (dbwire.Limits{MinUnpacked: 0, MaxUnpacked: 8 << 30}); got != want {
		t.Errorf("AgentLimits = %+v, want %+v", got, want)
	}
	if got, want := dbwire.MirrorLimits, (dbwire.Limits{MinUnpacked: 512 << 20, MaxUnpacked: 8 << 30}); got != want {
		t.Errorf("MirrorLimits = %+v, want %+v", got, want)
	}
	// The fixture is far below the mirror's band, which is why tests pass their own limits.
	blob := dbwiretest.FixtureBlob(t)
	_, err := dbwire.Verify(bytes.NewReader(blob.Bytes), dbwire.Want{Schema: 2}, dbwire.MirrorLimits, nil)
	var ve *dbwire.VerifyError
	if !errors.As(err, &ve) || ve.Code != dbwire.ErrSizeOutOfBand {
		t.Errorf("the fixture against MirrorLimits: %v, want size_out_of_band", err)
	}
	if _, err := dbwire.Verify(bytes.NewReader(blob.Bytes), dbwire.Want{Schema: 2}, dbwire.AgentLimits, nil); err != nil {
		t.Errorf("the fixture against AgentLimits: %v, want it accepted", err)
	}
}
