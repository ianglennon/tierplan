// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package state is the agent's identity on its volume: the key it generated, the
// certificate TierPlan issued for it, and the IDs that name it. With these the
// agent reconnects in hello mode and no longer needs its join token (D-01, D-03).
//
// Every file is private to the agent user (0600) and is replaced atomically, so
// a crash in the middle of a save leaves the previous identity usable.
package state

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// File names inside the state directory.
const (
	KeyFile       = "key.pem"
	CertFile      = "cert.der"
	IdentityFile  = "identity.json"
	ConnectedFile = "connected"
	// ConnectedVersionFile holds the version of the agent that last completed a
	// handshake on this host. The image's health check compares it with the version
	// of its own binary (D-41).
	ConnectedVersionFile = "connected-version"
	// PinsFile holds the server certificate pins the agent keeps (D-06).
	PinsFile = "pins.json"
	// URLsFile holds the addresses the agent dials, newest first (D-19).
	URLsFile = "urls.json"
	// EnvURLFile holds the TIERPLAN_AGENT_URL the agent last started with, so a
	// different one on the next start is noticed (G-02-4b).
	EnvURLFile = "env-url.json"
	// EnrolTokenFile holds the SHA-256 of the join token the current identity was
	// enrolled with, or last accepted with, never the token, so an agent started with
	// a different token is noticed. An identity enrolled before the file existed has
	// none.
	EnrolTokenFile = "enrol-token.json" //nolint:gosec // G101: a file name, not a credential
	// TriedTokenFile holds the SHA-256 of a join token the agent tried, with the
	// current identity set aside, and that TierPlan refused auth_rejected, never the
	// token, with the ID of that identity. The agent does not try that token again for
	// that identity (review 17-2 WR-04). It is removed and set aside with the identity.
	TriedTokenFile = "tried-token.json" //nolint:gosec // G101: a file name, not a credential
	// StashDir is the subdirectory an identity is set aside in while the agent tries
	// a join token after TierPlan rejected the identity (Stash). It is empty, or
	// absent, at every other time.
	StashDir = "previous"

	// maxVersionFile bounds what ConnectedVersion takes from its file.
	maxVersionFile = 256

	fileMode  = 0o600
	dirMode   = 0o700
	tmpSuffix = ".tmp"
)

// State is an enrolled agent's identity.
type State struct {
	AgentID, EnvID string
	// Key is the agent's Ed25519 private key. It never leaves the host.
	Key ed25519.PrivateKey
	// Cert is the DER certificate TierPlan issued for Key.
	Cert []byte
}

// identity is the content of identity.json.
type identity struct {
	AgentID string `json:"agentId"`
	EnvID   string `json:"envId"`
}

// Load reads the identity in dir. The bool is false, with a nil error, when the
// agent has not enrolled yet: identity.json is the marker, so a directory that
// does not exist and an empty one read the same. An identity whose key or
// certificate is missing or unreadable is an error, because it cannot be used
// and must not be silently replaced by a second enrolment.
func Load(dir string) (State, bool, error) {
	raw, err := os.ReadFile(filepath.Join(dir, IdentityFile)) //nolint:gosec // the name is a constant joined to the agent's own state directory
	if errors.Is(err, fs.ErrNotExist) {
		return State{}, false, nil
	}
	if err != nil {
		return State{}, false, fmt.Errorf("read the agent identity: %w", err)
	}
	var id identity
	if err := json.Unmarshal(raw, &id); err != nil || id.AgentID == "" || id.EnvID == "" {
		return State{}, false, fmt.Errorf("the agent identity in %s is damaged", filepath.Join(dir, IdentityFile))
	}

	keyPEM, err := os.ReadFile(filepath.Join(dir, KeyFile)) //nolint:gosec // the name is a constant joined to the agent's own state directory
	if err != nil {
		return State{}, false, fmt.Errorf("the agent is enrolled but its key cannot be read: %w", err)
	}
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return State{}, false, fmt.Errorf("%s is not a PEM file", filepath.Join(dir, KeyFile))
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return State{}, false, fmt.Errorf("parse %s: %w", filepath.Join(dir, KeyFile), err)
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return State{}, false, fmt.Errorf("%s is not an Ed25519 key", filepath.Join(dir, KeyFile))
	}

	cert, err := os.ReadFile(filepath.Join(dir, CertFile)) //nolint:gosec // the name is a constant joined to the agent's own state directory
	if err != nil {
		return State{}, false, fmt.Errorf("the agent is enrolled but its certificate cannot be read: %w", err)
	}
	if len(cert) == 0 {
		return State{}, false, fmt.Errorf("%s is empty", filepath.Join(dir, CertFile))
	}
	return State{AgentID: id.AgentID, EnvID: id.EnvID, Key: key, Cert: cert}, true, nil
}

// Save writes the identity to dir. All three files are written to temporary
// names first and renamed into place afterwards, so a failure while writing
// changes nothing. The directory must exist: the image creates it with the
// right owner and Save never makes one.
func Save(dir string, s State) error {
	if s.AgentID == "" || s.EnvID == "" || len(s.Key) != ed25519.PrivateKeySize || len(s.Cert) == 0 {
		return errors.New("state: an identity needs an agent ID, an environment ID, a key and a certificate")
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(s.Key)
	if err != nil {
		return fmt.Errorf("marshal the agent key: %w", err)
	}
	idJSON, err := json.Marshal(identity{AgentID: s.AgentID, EnvID: s.EnvID})
	if err != nil {
		return fmt.Errorf("marshal the agent identity: %w", err)
	}
	// The certificate goes first: if its rename fails nothing has changed. The
	// identity goes last, because it is the marker Load looks for.
	files := []struct {
		name string
		data []byte
	}{
		{CertFile, s.Cert},
		{KeyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})},
		{IdentityFile, append(idJSON, '\n')},
	}

	var written []string
	cleanup := func() {
		for _, tmp := range written {
			_ = os.Remove(tmp)
		}
	}
	for _, f := range files {
		tmp := filepath.Join(dir, f.name+tmpSuffix)
		if err := writeFile(tmp, f.data); err != nil {
			cleanup()
			return fmt.Errorf("save %s: %w", f.name, err)
		}
		written = append(written, tmp)
	}
	for i, f := range files {
		if err := os.Rename(written[i], filepath.Join(dir, f.name)); err != nil {
			cleanup()
			return fmt.Errorf("save %s: %w", f.name, err)
		}
	}
	return nil
}

// Discard removes the agent's identity from dir: identity.json, the key, the
// certificate, the record of the join token it was enrolled with, the record of a
// token it tried and was refused, and the connected marker, and any temporary
// leftover of a save.
// Nothing else in the directory is touched, and no path is built from anything
// but the constant names above, so a directory that holds other files (the pins,
// an operator's own) keeps them.
//
// identity.json goes first and on its own: it is the marker Load looks for, so
// a crash or a failure after it leaves a directory that reads as "not enrolled"
// (a key or certificate without it is ignored and replaced by the next Save),
// never the half-identity that Load refuses. If the marker cannot be removed
// nothing has changed and the error says so. A failure on one of the remaining
// files is reported after the others were tried; the identity is gone by then.
func Discard(dir string) error {
	if err := os.Remove(filepath.Join(dir, IdentityFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("discard the agent identity: %w", err)
	}
	var first error
	for _, name := range []string{
		CertFile, KeyFile, EnrolTokenFile, TriedTokenFile, ConnectedFile,
		IdentityFile + tmpSuffix, CertFile + tmpSuffix, KeyFile + tmpSuffix, EnrolTokenFile + tmpSuffix, TriedTokenFile + tmpSuffix,
		ConnectedFile + tmpSuffix,
	} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) && first == nil {
			first = fmt.Errorf("discard %s: %w", name, err)
		}
	}
	syncDir(dir) // best effort: the removals are as durable as the platform makes them
	return first
}

// stashFiles are the files Stash moves, in the order it moves them: identity.json
// first, so that from the first rename on the state directory reads as "not
// enrolled" (a key or certificate without it is ignored), and the stash holds the
// marker that says an identity is set aside. Restore moves them back in the reverse
// order, so identity.json reappears in the state directory last, once the files it
// needs are there.
var stashFiles = []string{IdentityFile, CertFile, KeyFile, EnrolTokenFile, TriedTokenFile}

// optionalStashFile reports whether name is a file of an identity that it may not have.
func optionalStashFile(name string) bool { return name == EnrolTokenFile || name == TriedTokenFile }

// Stash sets the identity in dir aside: identity.json, the key, the certificate, the
// record of the join token it was enrolled with and the record of a token it tried
// and was refused move into dir/previous by rename, so they keep their content and
// their 0600 modes, and nothing is ever written in between. A crash at any point
// leaves either the identity in dir or its marker in the stash, and ResolveStash at
// the next start puts it back. On an error Stash tries to put back what it moved; the
// identity is in dir again unless that failed too, which Load tells.
//
// The stash is for an attempt to enrol with a join token that may be refused: the
// agent keeps the identity it set aside until the new one is accepted (then
// DiscardStash), and takes it back if it is not (Restore).
func Stash(dir string) error {
	if _, ok, err := Load(dir); err != nil || !ok {
		if err == nil {
			err = errors.New("there is no identity to set aside")
		}
		return fmt.Errorf("set the agent identity aside: %w", err)
	}
	// What a stash left over holds is not trusted: ResolveStash dealt with it at the
	// start, so anything here now is debris.
	if err := DiscardStash(dir); err != nil {
		return fmt.Errorf("set the agent identity aside: %w", err)
	}
	stash := filepath.Join(dir, StashDir)
	if err := os.Mkdir(stash, dirMode); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("set the agent identity aside: %w", err)
	}
	for _, name := range stashFiles {
		err := os.Rename(filepath.Join(dir, name), filepath.Join(stash, name))
		if err == nil || (errors.Is(err, fs.ErrNotExist) && optionalStashFile(name)) {
			continue // an identity enrolled before the record existed has none, and most never tried a token
		}
		// Put back what moved; Restore moves only what the stash holds.
		if _, rerr := Restore(dir); rerr != nil {
			return fmt.Errorf("set the agent identity aside: %w (and putting it back failed: %v)", err, rerr)
		}
		return fmt.Errorf("set the agent identity aside: %w", err)
	}
	syncDir(stash)
	syncDir(dir)
	return nil
}

// Restore moves an identity Stash set aside back into dir, the files the stash holds
// first and identity.json last, and removes the empty stash directory. It reports
// whether there was one to move: a stash with no identity.json in it holds no
// identity, and Restore leaves it alone. A file of the identity that the stash does
// not hold is still in dir, where a Stash that was interrupted left it, and stays.
func Restore(dir string) (bool, error) {
	stash := filepath.Join(dir, StashDir)
	if _, err := os.Stat(filepath.Join(stash, IdentityFile)); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("restore the agent identity: %w", err)
	}
	for i := len(stashFiles) - 1; i >= 0; i-- {
		name := stashFiles[i]
		if err := os.Rename(filepath.Join(stash, name), filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("restore the agent identity: %w", err)
		}
	}
	syncDir(dir)
	_ = os.Remove(stash) // only when empty; an operator's own file keeps it
	return true, nil
}

// DiscardStash removes an identity Stash set aside, identity.json first so that a
// crash part way leaves no marker, and then the stash directory if it is empty.
// Nothing but the constant names of an identity is removed. A stash that does not
// exist is no error.
func DiscardStash(dir string) error {
	stash := filepath.Join(dir, StashDir)
	var first error
	for _, name := range stashFiles {
		if err := os.Remove(filepath.Join(stash, name)); err != nil && !errors.Is(err, fs.ErrNotExist) && first == nil {
			first = fmt.Errorf("discard the identity set aside: %s: %w", name, err)
		}
	}
	_ = os.Remove(stash) // only when empty; an operator's own file keeps it
	syncDir(dir)
	return first
}

// ResolveStash settles a stash an earlier run left behind, before the identity is
// loaded. A stash is left only when the agent stopped while it was trying a join
// token with its identity set aside, so:
//
//   - with no identity in dir, the attempt never finished: the identity is put back
//     (restored is true) and the agent goes on with it;
//   - with an identity in dir, the new enrolment was saved before the stop, and the
//     stash is the old identity that it replaced: it is removed;
//   - a stash without identity.json holds no identity and its leftovers are removed.
func ResolveStash(dir string) (restored bool, err error) {
	if _, err := os.Stat(filepath.Join(dir, StashDir)); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if _, err := os.Stat(filepath.Join(dir, IdentityFile)); err == nil {
		return false, DiscardStash(dir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("read the agent identity: %w", err)
	}
	restored, err = Restore(dir)
	if err != nil || restored {
		return restored, err
	}
	return false, DiscardStash(dir)
}

// syncDir flushes the directory entry changes of dir to disk, ignoring failures.
func syncDir(dir string) {
	d, err := os.Open(dir) //nolint:gosec // the agent's own state directory
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// MarkConnected records that the agent completed a handshake just now. The
// self-update helper reads it to learn that a new version came up healthy.
func MarkConnected(dir string) error {
	tmp := filepath.Join(dir, ConnectedFile+tmpSuffix)
	if err := writeFile(tmp, []byte(time.Now().UTC().Format(time.RFC3339)+"\n")); err != nil {
		return fmt.Errorf("mark connected: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, ConnectedFile)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("mark connected: %w", err)
	}
	return nil
}

// MarkConnectedVersion records that this version of the agent completed a
// handshake. It is a file of its own: the self-update helper reads the time of the
// connected marker, and the health check reads this one (D-41).
func MarkConnectedVersion(dir, version string) error {
	tmp := filepath.Join(dir, ConnectedVersionFile+tmpSuffix)
	if err := writeFile(tmp, []byte(version+"\n")); err != nil {
		return fmt.Errorf("mark the connected version: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, ConnectedVersionFile)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("mark the connected version: %w", err)
	}
	return nil
}

// ConnectedVersion is the version MarkConnectedVersion recorded in dir, without
// its newline. A missing or unreadable file is an error, and so is one of more than
// 256 bytes, which no version is.
func ConnectedVersion(dir string) (string, error) {
	f, err := os.Open(filepath.Join(dir, ConnectedVersionFile)) //nolint:gosec // a constant name joined to the agent state directory
	if err != nil {
		return "", fmt.Errorf("read the connected version: %w", err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxVersionFile+1))
	if err != nil {
		return "", fmt.Errorf("read the connected version: %w", err)
	}
	if len(b) > maxVersionFile {
		return "", fmt.Errorf("read the connected version: %s is longer than %d bytes", ConnectedVersionFile, maxVersionFile)
	}
	return strings.TrimSuffix(string(b), "\n"), nil
}

// writeFile creates a file that did not exist, with mode 0600 from the first
// byte, writes data and flushes it to disk.
func writeFile(path string, data []byte) error {
	_ = os.Remove(path)                                                      // a leftover from a crash, never trusted
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode) //nolint:gosec // path is a constant name joined to the agent state directory
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	return f.Close()
}

// PinOverlap is how long a pin that the server stopped listing stays valid. A
// server that changes its key therefore does not cut off an agent that has not
// yet heard about the new one (D-06).
const PinOverlap = 30 * 24 * time.Hour

// MaxPins bounds the pins kept. A server lists one or two; the cap keeps a
// misbehaving one from growing the file.
const MaxPins = 16

// PinEntry is one server certificate pin. ExpiresAt is zero while the server
// lists the pin, and is the end of its overlap window once it stopped.
type PinEntry struct {
	Pin       string    `json:"pin"`
	ExpiresAt time.Time `json:"expiresAt,omitzero"`
}

// ValidPin reports whether s is a pin as authn.SPKIPin writes it: "sha256/" and
// the standard base64 of a 32-byte hash.
func ValidPin(s string) bool {
	rest, ok := strings.CutPrefix(s, "sha256/")
	if !ok || len(rest) != 44 {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(rest)
	return err == nil && len(raw) == 32
}

// DialableURL reports whether the agent may dial s: it passes ValidURL and it is
// wss. A plain ws:// address would send the join token, the proof and every Docker
// answer unencrypted to a peer that was never authenticated, so it is never dialed,
// whether it came from the environment, the stored list or the server (D-09,
// T-13.1-39).
func DialableURL(s string) bool {
	if !ValidURL(s) {
		return false
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	return u.Scheme == "wss"
}

// live reports whether e still counts at now.
func (e PinEntry) live(now time.Time) bool {
	return e.ExpiresAt.IsZero() || now.Before(e.ExpiresAt)
}

// MergePins is the pins to keep after a welcome that listed fromServer, given
// the current ones. Every well-formed pin the server lists is kept with no
// expiry. A current pin it no longer lists stays until PinOverlap after the first
// welcome that left it out, and is then dropped; later welcomes do not extend that
// deadline. Malformed entries are ignored and the result is capped at MaxPins,
// the server's own pins first.
func MergePins(current []PinEntry, fromServer []string, now time.Time) []PinEntry {
	var out []PinEntry
	listed := map[string]bool{}
	for _, p := range fromServer {
		if !ValidPin(p) || listed[p] {
			continue
		}
		listed[p] = true
		out = append(out, PinEntry{Pin: p})
	}
	for _, e := range current {
		if listed[e.Pin] || !ValidPin(e.Pin) || !e.live(now) {
			continue
		}
		listed[e.Pin] = true
		if e.ExpiresAt.IsZero() {
			e.ExpiresAt = now.Add(PinOverlap)
		}
		out = append(out, e)
	}
	if len(out) > MaxPins {
		out = out[:MaxPins]
	}
	return out
}

// ActivePins is the pins that count at now, in order.
func ActivePins(entries []PinEntry, now time.Time) []string {
	var out []string
	for _, e := range entries {
		if e.live(now) {
			out = append(out, e.Pin)
		}
	}
	return out
}

// EqualPins reports whether two lists hold the same pins and deadlines.
func EqualPins(a, b []PinEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Pin != b[i].Pin || !a[i].ExpiresAt.Equal(b[i].ExpiresAt) {
			return false
		}
	}
	return true
}

// LoadPins reads the pins in dir. A directory with no pins.json has none.
func LoadPins(dir string) ([]PinEntry, error) {
	raw, err := os.ReadFile(filepath.Join(dir, PinsFile)) //nolint:gosec // the name is a constant joined to the agent's own state directory
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", PinsFile, err)
	}
	var entries []PinEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("%s is damaged: %w", filepath.Join(dir, PinsFile), err)
	}
	return entries, nil
}

// SavePins replaces pins.json with entries, atomically and private to the agent.
func SavePins(dir string, entries []PinEntry) error {
	if entries == nil {
		entries = []PinEntry{}
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal the pins: %w", err)
	}
	tmp := filepath.Join(dir, PinsFile+tmpSuffix)
	if err := writeFile(tmp, append(data, '\n')); err != nil {
		return fmt.Errorf("save %s: %w", PinsFile, err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, PinsFile)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("save %s: %w", PinsFile, err)
	}
	return nil
}

// URLOverlap is how long an address that the server stopped listing stays in the
// dial list (D-19). The server accepts only its current host and port, so the
// entry helps only if the change is reverted.
const URLOverlap = 30 * 24 * time.Hour

// MaxURLs bounds the addresses kept. A server lists one; the cap keeps a
// misbehaving one from growing the file.
const MaxURLs = 8

// MaxURLLen is the longest address the agent keeps.
const MaxURLLen = 2048

// URLEntry is one address the agent may dial. ExpiresAt is zero while the server
// lists it, and is the end of its overlap window once it stopped.
type URLEntry struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expiresAt,omitzero"`
}

// ValidURL reports whether s is an address the agent would dial: a ws or wss URL
// with a host, no user name, query or fragment, no control characters and at most
// MaxURLLen bytes.
func ValidURL(s string) bool {
	if s == "" || len(s) > MaxURLLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f { // control characters and spaces
			return false
		}
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "wss" && u.Scheme != "ws") {
		return false
	}
	return u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && !u.ForceQuery
}

// live reports whether e still counts at now.
func (e URLEntry) live(now time.Time) bool {
	return e.ExpiresAt.IsZero() || now.Before(e.ExpiresAt)
}

// MergeURLs is the addresses to keep after the server listed fromServer, given the
// current ones. Every valid address the server lists is kept in the server's order
// with no expiry, so the newest is dialed first. A current address it no longer
// lists stays after those for URLOverlap from the first time it was left out, and
// is then dropped; hearing the same list again does not extend that. Invalid
// entries are ignored and the result is capped at MaxURLs.
func MergeURLs(current []URLEntry, fromServer []string, now time.Time) []URLEntry {
	var out []URLEntry
	listed := map[string]bool{}
	for _, u := range fromServer {
		if !ValidURL(u) || listed[u] {
			continue
		}
		listed[u] = true
		out = append(out, URLEntry{URL: u})
	}
	for _, e := range current {
		if listed[e.URL] || !ValidURL(e.URL) || !e.live(now) {
			continue
		}
		listed[e.URL] = true
		if e.ExpiresAt.IsZero() {
			e.ExpiresAt = now.Add(URLOverlap)
		}
		out = append(out, e)
	}
	if len(out) > MaxURLs {
		out = out[:MaxURLs]
	}
	return out
}

// ActiveURLs is the addresses that count at now, in dial order.
func ActiveURLs(entries []URLEntry, now time.Time) []string {
	var out []string
	for _, e := range entries {
		if e.live(now) {
			out = append(out, e.URL)
		}
	}
	return out
}

// EqualURLs reports whether two lists hold the same addresses and deadlines in the
// same order.
func EqualURLs(a, b []URLEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].URL != b[i].URL || !a[i].ExpiresAt.Equal(b[i].ExpiresAt) {
			return false
		}
	}
	return true
}

// LoadURLs reads the addresses in dir. A directory with no urls.json has none, and
// an entry that is not a valid address is dropped: the file is the agent's own, but
// an address is dialed with the join token, so nothing odd is kept.
func LoadURLs(dir string) ([]URLEntry, error) {
	raw, err := os.ReadFile(filepath.Join(dir, URLsFile)) //nolint:gosec // the name is a constant joined to the agent's own state directory
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", URLsFile, err)
	}
	var entries []URLEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("%s is damaged: %w", filepath.Join(dir, URLsFile), err)
	}
	out := entries[:0]
	for _, e := range entries {
		if ValidURL(e.URL) {
			out = append(out, e)
		}
	}
	if len(out) > MaxURLs {
		out = out[:MaxURLs]
	}
	return out, nil
}

// SaveURLs replaces urls.json with entries, atomically and private to the agent.
func SaveURLs(dir string, entries []URLEntry) error {
	if entries == nil {
		entries = []URLEntry{}
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal the addresses: %w", err)
	}
	tmp := filepath.Join(dir, URLsFile+tmpSuffix)
	if err := writeFile(tmp, append(data, '\n')); err != nil {
		return fmt.Errorf("save %s: %w", URLsFile, err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, URLsFile)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("save %s: %w", URLsFile, err)
	}
	return nil
}

// envURLRecord is the content of env-url.json.
type envURLRecord struct {
	URL string `json:"url"`
}

// LoadEnvURL reads the TIERPLAN_AGENT_URL the agent last started with. A directory
// with no env-url.json, or one holding something that is not a valid address,
// has none: ok is false and the error nil. A file that cannot be read or parsed is
// an error.
func LoadEnvURL(dir string) (addr string, ok bool, err error) {
	raw, err := os.ReadFile(filepath.Join(dir, EnvURLFile)) //nolint:gosec // the name is a constant joined to the agent's own state directory
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read %s: %w", EnvURLFile, err)
	}
	var rec envURLRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return "", false, fmt.Errorf("%s is damaged: %w", filepath.Join(dir, EnvURLFile), err)
	}
	if !ValidURL(rec.URL) {
		return "", false, nil
	}
	return rec.URL, true, nil
}

// SaveEnvURL records the TIERPLAN_AGENT_URL the agent started with, atomically and
// private to the agent.
func SaveEnvURL(dir, addr string) error {
	data, err := json.MarshalIndent(envURLRecord{URL: addr}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal the start address: %w", err)
	}
	tmp := filepath.Join(dir, EnvURLFile+tmpSuffix)
	if err := writeFile(tmp, append(data, '\n')); err != nil {
		return fmt.Errorf("save %s: %w", EnvURLFile, err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, EnvURLFile)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("save %s: %w", EnvURLFile, err)
	}
	return nil
}

// enrolTokenRecord is the content of enrol-token.json.
type enrolTokenRecord struct {
	SHA256 string `json:"sha256"`
}

// TokenHash is the form in which enrol-token.json keeps a join token: the
// lower-case hex SHA-256 of it. A join token carries 32 random bytes, so the hash
// gives nothing away; it only tells two tokens apart.
func TokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// validTokenHash reports whether s is what TokenHash returns.
func validTokenHash(s string) bool {
	if len(s) != 2*sha256.Size || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// LoadEnrolToken reads the hash of the join token the identity in dir was enrolled
// with. A directory with no enrol-token.json, or one holding something that is not
// such a hash, has none: ok is false and the error nil. An identity enrolled
// before the record existed has none. A file that cannot be read or parsed is an
// error.
func LoadEnrolToken(dir string) (hash string, ok bool, err error) {
	raw, err := os.ReadFile(filepath.Join(dir, EnrolTokenFile)) //nolint:gosec // the name is a constant joined to the agent's own state directory
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read %s: %w", EnrolTokenFile, err)
	}
	var rec enrolTokenRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return "", false, fmt.Errorf("%s is damaged: %w", filepath.Join(dir, EnrolTokenFile), err)
	}
	if !validTokenHash(rec.SHA256) {
		return "", false, nil
	}
	return rec.SHA256, true, nil
}

// SaveEnrolToken records hash, a TokenHash of the join token the identity in dir
// was just enrolled with, or that the agent held when TierPlan last accepted the
// identity's hello, atomically and private to the agent. It is saved after the
// identity, so a crash in between leaves a record that does not match, which costs
// at most one attempt to enrol that the agent did not need (and it keeps its
// identity through that, see Stash); never one that matches an identity it does not
// belong to.
func SaveEnrolToken(dir, hash string) error {
	if !validTokenHash(hash) {
		return errors.New("state: the join token record needs a SHA-256 in hex")
	}
	data, err := json.MarshalIndent(enrolTokenRecord{SHA256: hash}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal the join token record: %w", err)
	}
	tmp := filepath.Join(dir, EnrolTokenFile+tmpSuffix)
	if err := writeFile(tmp, append(data, '\n')); err != nil {
		return fmt.Errorf("save %s: %w", EnrolTokenFile, err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, EnrolTokenFile)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("save %s: %w", EnrolTokenFile, err)
	}
	syncDir(dir)
	return nil
}

// triedTokenRecord is the content of tried-token.json.
type triedTokenRecord struct {
	SHA256  string `json:"sha256"`
	AgentID string `json:"agentId"`
}

// LoadTriedToken reads the hash of the join token the agent tried with the identity
// agentID set aside, and that TierPlan refused. A directory with no tried-token.json,
// one holding something that is not such a hash, or a record of another identity
// (left by an identity that was replaced) has none: ok is false and the error nil. A
// file that cannot be read or parsed is an error.
func LoadTriedToken(dir, agentID string) (hash string, ok bool, err error) {
	raw, err := os.ReadFile(filepath.Join(dir, TriedTokenFile)) //nolint:gosec // the name is a constant joined to the agent's own state directory
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read %s: %w", TriedTokenFile, err)
	}
	var rec triedTokenRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return "", false, fmt.Errorf("%s is damaged: %w", filepath.Join(dir, TriedTokenFile), err)
	}
	if !validTokenHash(rec.SHA256) || rec.AgentID == "" || rec.AgentID != agentID {
		return "", false, nil
	}
	return rec.SHA256, true, nil
}

// SaveTriedToken records hash, a TokenHash of the join token the agent just tried
// with the identity agentID set aside and that TierPlan refused, atomically and
// private to the agent, so the agent does not try it again for that identity, also
// after a restart. It is saved after the identity was put back.
func SaveTriedToken(dir, agentID, hash string) error {
	if !validTokenHash(hash) || agentID == "" {
		return errors.New("state: the tried token record needs a SHA-256 in hex and an agent ID")
	}
	data, err := json.MarshalIndent(triedTokenRecord{SHA256: hash, AgentID: agentID}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal the tried token record: %w", err)
	}
	tmp := filepath.Join(dir, TriedTokenFile+tmpSuffix)
	if err := writeFile(tmp, append(data, '\n')); err != nil {
		return fmt.Errorf("save %s: %w", TriedTokenFile, err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, TriedTokenFile)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("save %s: %w", TriedTokenFile, err)
	}
	syncDir(dir)
	return nil
}

// StartURLs is the dial list an agent starts with, given the addresses it stored,
// the TIERPLAN_AGENT_URL it starts with now (envURL), the one it last started with
// (lastEnvURL) and whether it has a record of that (known). The bool is true when
// the list differs from stored because the operator changed TIERPLAN_AGENT_URL.
//
// With no live stored address the agent has only envURL. When the record exists
// and differs from envURL, the operator started the agent with a new address on
// purpose, most often to bring home an agent that was offline while TierPlan's
// agent address changed (G-02-4b), so envURL goes first with no expiry, and the
// live stored addresses follow with their expiries unchanged: if the new address
// cannot be reached at all, the old ones are still tried, and the next verified
// welcome reorders the list as usual (MergeURLs). Otherwise stored stays in charge:
// after TierPlan pushed an address the container still starts with its original
// TIERPLAN_AGENT_URL, and putting that first would dial an address the server now
// refuses (D-19). No record is read as unchanged, which keeps the behaviour of
// state written before the record existed.
func StartURLs(stored []URLEntry, envURL, lastEnvURL string, known bool, now time.Time) ([]URLEntry, bool) {
	var live []URLEntry
	for _, e := range stored {
		if e.live(now) {
			live = append(live, e)
		}
	}
	if len(live) == 0 {
		return []URLEntry{{URL: envURL}}, false
	}
	if !known || lastEnvURL == envURL {
		return stored, false
	}
	out := []URLEntry{{URL: envURL}}
	for _, e := range live {
		if e.URL != envURL {
			out = append(out, e)
		}
	}
	if len(out) > MaxURLs {
		out = out[:MaxURLs]
	}
	return out, true
}
