// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package config reads the agent's settings from its environment.
//
// Load runs while the process is still root (before privdrop.Drop), because a
// Docker secret is mounted root-owned with mode 0400 and the dropped user could
// not read it (D-03, D-22, Pitfall 9). It reads that token and nothing in the
// state directory: the install commands drop every capability but SETUID and
// SETGID, so root there has no CAP_DAC_OVERRIDE and cannot open the 0700
// directory that belongs to UID 1000. CheckEnrolled does that part, after the
// drop (G-02-5). Later plans add their keys here.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/distribution/reference"

	"github.com/ianglennon/tierplan/agent/internal/hostnet"
	"github.com/ianglennon/tierplan/agent/internal/state"
)

const (
	// DefaultSocket is the Docker socket path inside the image.
	DefaultSocket = "/var/run/docker.sock"
	// DefaultStateDir is the agent's state directory; the image pre-creates it
	// owned by UID and GID 1000.
	DefaultStateDir = "/var/lib/tierplan-agent"

	// DefaultBackoffMin and DefaultBackoffMax bound the reconnect delay (D-41).
	DefaultBackoffMin = time.Second
	DefaultBackoffMax = time.Minute

	// envReadOnly makes the agent refuse every Docker call that is not a GET or
	// HEAD, whatever the server's allowlist says (D-28). The default is false.
	envReadOnly = "TIERPLAN_AGENT_READ_ONLY"
	// envSelfUpdate says whether the agent may update or uninstall itself when the
	// server asks (D-28). The default is true; a later plan implements what it gates.
	envSelfUpdate = "TIERPLAN_AGENT_SELF_UPDATE"
	// envAllowPrivilegedServices lets a manager's agent forward service specs that
	// give tasks host access: a bind of the Docker socket or of a host path outside
	// the data roots, an added capability, a lowered sandbox, the host network
	// (D-36). The default is false. On managers it covers service writes,
	// including the volumes they name; on every agent-managed host it also covers
	// volume creates (a worker's agent forwards no service write).
	envAllowPrivilegedServices = "TIERPLAN_AGENT_ALLOW_PRIVILEGED_SERVICES"
	// envHostRouteFile is where the agent reads its host's routes. No install mounts
	// them: the host's owner turns the check on by mounting /proc/1/net read-only at
	// /host/net and setting this to /host/net/route. The default stays
	// hostnet.DefaultRouteFile (/host/route), where installs up to 0.4.0 mounted the
	// file alone. The file being absent is a state the agent reports, not an error, so
	// the setting only names a place.
	envHostRouteFile = "TIERPLAN_AGENT_HOST_ROUTE_FILE"

	// removedAllowInsecureVar is the switch that once let the agent dial a plain
	// ws:// address. It was removed (D-09): the agent connects only over wss://. The
	// name stays here so that an old compose file or install command still starts,
	// with one warning; no code reads its value as a switch.
	removedAllowInsecureVar = "TIERPLAN_AGENT_ALLOW_INSECURE"

	// envPin is the pin of the server's certificate, or several separated by
	// commas, as "sha256/" and a base64 SPKI hash. The install command carries it
	// when TierPlan serves its own certificate; a pin on a certificate authority of
	// a private proxy works too (D-06). Without it the server must present a
	// certificate the system trusts.
	envPin = "TIERPLAN_AGENT_PIN"

	// envScan is the host owner's switch for image scanning: "on" or "off" (D-07).
	// The default is on, except that TIERPLAN_AGENT_READ_ONLY=true turns scanning
	// off unless this is set to "on" explicitly (D-07a): a scan pulls an image and
	// creates a volume and a container.
	envScan = "TIERPLAN_AGENT_SCAN"
	// envScanMemory is the host owner's ceiling on the scanner container's memory,
	// as a size such as 512MiB or 2GiB. Unset means the host-size default (D-06).
	envScanMemory = "TIERPLAN_AGENT_SCAN_MEMORY"
	// envScanCPUs is the host owner's ceiling on the scanner's CPUs, as a number of
	// cores such as 0.5 or 2. Unset means the host-size default (D-06).
	envScanCPUs = "TIERPLAN_AGENT_SCAN_CPUS"
	// envScanConcurrency is how many scans may run at once on this host, 1 to 4.
	// Unset means 1 (D-06).
	envScanConcurrency = "TIERPLAN_AGENT_SCAN_CONCURRENCY"
	// envScanMaxImage is the host owner's ceiling on the streamed size of an image
	// to scan, as a size such as 2GiB. Unset means the default in the scan package
	// (D-13).
	envScanMaxImage = "TIERPLAN_AGENT_SCAN_MAX_IMAGE"
	// envScannerImage overrides the scanner image reference. It is honoured by
	// development builds only; the scan pin package decides that, not this package
	// (D-17). Here it is only checked to be a reference.
	envScannerImage = "TIERPLAN_AGENT_SCANNER_IMAGE"

	// ScanReasonHostOff and ScanReasonReadOnly are the reasons Config.Scan gives
	// when scanning is off. They are the strings of wire.ScanReasonHostOff and
	// wire.ScanReasonReadOnly; a test holds them equal.
	ScanReasonHostOff  = "host_off"
	ScanReasonReadOnly = "read_only"
)

// Config is what the agent needs to start.
type Config struct {
	// URL is the server's agent endpoint (wss:// only).
	URL string
	// JoinToken is the one-time enrolment secret. It is never logged.
	JoinToken string
	// SocketPath is the Docker socket.
	SocketPath string
	// StateDir is the agent's persistent state directory.
	StateDir string
	// DockerGID overrides the group detected from the Docker socket.
	DockerGID *int
	// BackoffMin and BackoffMax bound the reconnect delay (D-41).
	BackoffMin, BackoffMax time.Duration
	// Enrolled is set by CheckEnrolled when the state directory already holds an
	// identity, so a join token is not required.
	Enrolled bool
	// ReadOnly refuses every Docker call that is not a read, and SelfUpdate says
	// whether the agent may update itself (D-28).
	ReadOnly, SelfUpdate bool
	// AllowPrivilegedServices is TIERPLAN_AGENT_ALLOW_PRIVILEGED_SERVICES: on a
	// manager it lets the agent forward service specs that give tasks host access,
	// and on every agent-managed host it also covers volume creates.
	AllowPrivilegedServices bool
	// Pins are the server certificate pins from the install command, validated.
	Pins []string
	// HostRouteFile is TIERPLAN_AGENT_HOST_ROUTE_FILE: an absolute path, by default
	// /host/route.
	HostRouteFile string
	// Scan is the host owner's scan settings (D-07, D-07a).
	Scan ScanConfig
}

// ScanConfig is what the host owner allows for image scanning. The agent clamps
// every scan to these ceilings, so the server can never raise a limit above them.
// A numeric field of zero means the host-size default of D-06 (or, for
// MaxImageBytes, the default of the scan package) applies.
type ScanConfig struct {
	// On says whether scanning is allowed on this host.
	On bool
	// Reason is why scanning is off: ScanReasonHostOff or ScanReasonReadOnly. It is
	// empty when On is true.
	Reason string
	// MemoryBytes is the ceiling on the scanner container's memory; zero means the
	// host-size default.
	MemoryBytes int64
	// NanoCPUs is the ceiling on the scanner's CPUs in billionths of a core; zero
	// means the host-size default.
	NanoCPUs int64
	// Concurrency is how many scans may run at once, 1 to 4; zero means 1.
	Concurrency int
	// MaxImageBytes is the ceiling on the streamed size of one image; zero means
	// the scan package's default.
	MaxImageBytes int64
	// ScannerImage is TIERPLAN_AGENT_SCANNER_IMAGE, a valid image reference or "".
	// Whether it is used is decided by the scan pin package: development builds only.
	ScannerImage string
}

// Load reads the configuration. env looks up an environment variable and
// readFile reads a file; both are injected so tests need neither. Error text
// names variables and paths, never the token's value.
//
// Load reads the join token file and nothing under the state directory; whether
// an agent with no token has an identity is decided by CheckEnrolled once the
// process has dropped its privileges.
//
//	TIERPLAN_AGENT_URL              required, wss:// for every host; a ws:// address stops the agent
//	TIERPLAN_AGENT_JOIN_TOKEN_FILE  path of a Docker secret holding the token; wins over the variable
//	TIERPLAN_AGENT_JOIN_TOKEN       the token itself
//	TIERPLAN_AGENT_SOCKET           default /var/run/docker.sock
//	TIERPLAN_AGENT_STATE_DIR        default /var/lib/tierplan-agent
//	TIERPLAN_AGENT_DOCKER_GID       non-negative integer; overrides the socket's group
//	TIERPLAN_AGENT_BACKOFF_MIN      first reconnect delay, default 1s
//	TIERPLAN_AGENT_BACKOFF_MAX      longest reconnect delay, default 60s; at least the minimum
//	TIERPLAN_AGENT_HOST_ROUTE_FILE  absolute, clean path of the host's route file, default /host/route
//	TIERPLAN_AGENT_SCAN             on or off, default on; off when TIERPLAN_AGENT_READ_ONLY is true unless set to on
//	TIERPLAN_AGENT_SCAN_MEMORY      scanner memory ceiling, 256MiB to 64GiB, default by host size
//	TIERPLAN_AGENT_SCAN_CPUS        scanner CPU ceiling, 0.1 to 256 cores, default by host size
//	TIERPLAN_AGENT_SCAN_CONCURRENCY scans at once, 1 to 4, default 1
//	TIERPLAN_AGENT_SCAN_MAX_IMAGE   largest image to scan, 64MiB to 64GiB, default 4GiB (2GiB on small hosts)
//	TIERPLAN_AGENT_SCANNER_IMAGE    scanner image reference; development builds only, release builds ignore it
//
// The host policy flags (envReadOnly, envSelfUpdate and envAllowPrivilegedServices) are
// true or false; a value that is neither stops the agent, so that a restriction is
// never dropped because it was misspelled. The scan settings are strict in the same
// way: a value that is not valid stops the agent with a message naming the variable.
func Load(env func(string) string, readFile func(string) ([]byte, error)) (Config, error) {
	cfg := Config{
		URL:        env("TIERPLAN_AGENT_URL"),
		SocketPath: env("TIERPLAN_AGENT_SOCKET"),
		StateDir:   env("TIERPLAN_AGENT_STATE_DIR"),
	}
	if cfg.SocketPath == "" {
		cfg.SocketPath = DefaultSocket
	}
	if cfg.StateDir == "" {
		cfg.StateDir = DefaultStateDir
	}

	if err := checkURL(cfg.URL); err != nil {
		return Config{}, err
	}

	var err error

	gid, err := parseGID(env("TIERPLAN_AGENT_DOCKER_GID"))
	if err != nil {
		return Config{}, err
	}
	cfg.DockerGID = gid

	cfg.BackoffMin, cfg.BackoffMax, err = parseBackoff(env("TIERPLAN_AGENT_BACKOFF_MIN"), env("TIERPLAN_AGENT_BACKOFF_MAX"))
	if err != nil {
		return Config{}, err
	}

	if cfg.ReadOnly, err = parseFlag(env, envReadOnly, false); err != nil {
		return Config{}, err
	}
	if cfg.SelfUpdate, err = parseFlag(env, envSelfUpdate, true); err != nil {
		return Config{}, err
	}
	if cfg.AllowPrivilegedServices, err = parseFlag(env, envAllowPrivilegedServices, false); err != nil {
		return Config{}, err
	}

	if cfg.Scan, err = parseScan(env, cfg.ReadOnly); err != nil {
		return Config{}, err
	}

	if cfg.HostRouteFile, err = parseRouteFile(env(envHostRouteFile)); err != nil {
		return Config{}, err
	}

	if cfg.Pins, err = parsePins(env(envPin)); err != nil {
		return Config{}, err
	}

	token, err := readToken(env, readFile)
	if err != nil {
		return Config{}, err
	}
	cfg.JoinToken = token

	return cfg, nil
}

// WarnRemoved logs one Warn when the environment still holds a setting that was
// removed and now has no effect, so an old compose file or install command starts
// instead of failing. It reports whether it warned. The value is never logged.
func WarnRemoved(env func(string) string, log *slog.Logger) bool {
	if strings.TrimSpace(env(removedAllowInsecureVar)) == "" {
		return false
	}
	log.Warn(removedAllowInsecureVar + " was removed and has no effect: the agent connects only over wss://. Remove it from the agent's configuration.")
	return true
}

// CheckEnrolled decides whether an agent without a join token may start: it may
// when its state directory holds an identity, which sets Enrolled. With a token it
// reads nothing. With neither it returns the "no join token" error, and an
// identity file that cannot be read returns an error naming the directory.
//
// It must run after privdrop.Drop. The install commands drop every capability but
// SETUID and SETGID (D-22), so before the drop the process is root without
// CAP_DAC_OVERRIDE or CAP_DAC_READ_SEARCH and cannot open the 0700 state
// directory or the 0600 identity file of UID 1000. Reading them there made every
// token-less restart of an enrolled agent exit 2 (G-02-5, D-03).
func (c *Config) CheckEnrolled(readFile func(string) ([]byte, error)) error {
	if c.JoinToken != "" {
		return nil
	}
	if _, err := readFile(filepath.Join(c.StateDir, state.IdentityFile)); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("read the enrolled state in %s: %w", c.StateDir, err)
		}
		return errors.New("no join token: set TIERPLAN_AGENT_JOIN_TOKEN_FILE (a Docker secret) or TIERPLAN_AGENT_JOIN_TOKEN; copy the install command from TierPlan's Add environment screen")
	}
	c.Enrolled = true
	return nil
}

// LoadHelper reads what the helper subcommand needs (D-24): the Docker socket, the
// state directory and the group override. A helper dials no server, so it needs
// neither the URL nor a join token, and Load's checks for them do not apply.
func LoadHelper(env func(string) string) (Config, error) {
	cfg := Config{SocketPath: env("TIERPLAN_AGENT_SOCKET"), StateDir: env("TIERPLAN_AGENT_STATE_DIR")}
	if cfg.SocketPath == "" {
		cfg.SocketPath = DefaultSocket
	}
	if cfg.StateDir == "" {
		cfg.StateDir = DefaultStateDir
	}
	gid, err := parseGID(env("TIERPLAN_AGENT_DOCKER_GID"))
	if err != nil {
		return Config{}, err
	}
	cfg.DockerGID = gid
	return cfg, nil
}

// checkURL requires an address the agent may dial: wss:// with a host and no user
// name, query or fragment, for every host, loopback included. The URL itself can
// hold no secret, because the token travels in the handshake, never in a URL
// (D-20); an error never repeats the value, since a mistaken one may carry a
// password. A plain ws:// address stops the agent here, before any dial, so a
// mistyped scheme cannot send the join token over the network unencrypted
// (T-02-31, D-09).
func checkURL(raw string) error {
	if raw == "" {
		return errors.New("TIERPLAN_AGENT_URL must be set to the server's agent address, for example wss://tierplan.example/agent/connect")
	}
	if !state.ValidURL(raw) {
		msg := "TIERPLAN_AGENT_URL must be a wss:// address with a host and no user name, query or fragment"
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			msg += " (the host is " + u.Hostname() + ")"
		}
		return errors.New(msg)
	}
	if u, err := url.Parse(raw); err != nil || !strings.EqualFold(u.Scheme, "wss") {
		return errors.New("TIERPLAN_AGENT_URL must start with wss://: the agent connects to TierPlan only over TLS")
	}
	return nil
}

// parseFlag reads a true/false variable, or its default when it is unset.
func parseFlag(env func(string) string, name string, def bool) (bool, error) {
	raw := strings.TrimSpace(env(name))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false, got %q", name, raw)
	}
	return v, nil
}

// parseScan reads the host owner's scan settings (D-07, D-07a). Unknown values
// stop the agent: a restriction must not be dropped because it was misspelled.
func parseScan(env func(string) string, readOnly bool) (ScanConfig, error) {
	var sc ScanConfig
	switch raw := strings.TrimSpace(env(envScan)); raw {
	case "":
		// Read-only implies scanning off: a scan pulls an image and creates a
		// volume and a container (D-07a).
		sc.On = !readOnly
		if readOnly {
			sc.Reason = ScanReasonReadOnly
		}
	case "on":
		sc.On = true
	case "off":
		sc.Reason = ScanReasonHostOff
	default:
		return ScanConfig{}, fmt.Errorf("%s must be on or off, got %q", envScan, raw)
	}

	var err error
	if sc.MemoryBytes, err = parseSize(envScanMemory, env(envScanMemory), minScanMemory, maxScanSize); err != nil {
		return ScanConfig{}, err
	}
	if sc.NanoCPUs, err = parseCPUs(env(envScanCPUs)); err != nil {
		return ScanConfig{}, err
	}
	if sc.Concurrency, err = parseConcurrency(env(envScanConcurrency)); err != nil {
		return ScanConfig{}, err
	}
	if sc.MaxImageBytes, err = parseSize(envScanMaxImage, env(envScanMaxImage), minScanMaxImage, maxScanSize); err != nil {
		return ScanConfig{}, err
	}
	if sc.ScannerImage, err = parseScannerImage(env(envScannerImage)); err != nil {
		return ScanConfig{}, err
	}
	return sc, nil
}

// The bounds of the scan sizes (D-07): a memory ceiling below 256 MiB could not
// run the scanner at all, and none of the sizes is worth setting above 64 GiB.
const (
	minScanMemory   int64 = 256 << 20
	minScanMaxImage int64 = 64 << 20
	maxScanSize     int64 = 64 << 30
)

// parseSize reads a size for the variable name: whole digits, optionally followed
// by KiB, MiB or GiB (binary units, case-sensitive). Empty means 0, the default.
// A value outside [lo, hi] or in any other form is an error naming the variable.
func parseSize(name, raw string, lo, hi int64) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	fail := func() (int64, error) {
		return 0, fmt.Errorf("%s must be a size like 512MiB or 2GiB between %s and %s, got %q", name, sizeText(lo), sizeText(hi), raw)
	}
	digits, mult := raw, int64(1)
	for _, u := range []struct {
		suffix string
		mult   int64
	}{{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}} {
		if strings.HasSuffix(raw, u.suffix) {
			digits, mult = strings.TrimSuffix(raw, u.suffix), u.mult
			break
		}
	}
	if digits == "" || strings.Trim(digits, "0123456789") != "" {
		return fail()
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n > hi/mult {
		return fail()
	}
	if n*mult < lo {
		return fail()
	}
	return n * mult, nil
}

// sizeText writes a bound the way the variable is written.
func sizeText(n int64) string {
	switch {
	case n%(1<<30) == 0:
		return strconv.FormatInt(n>>30, 10) + "GiB"
	case n%(1<<20) == 0:
		return strconv.FormatInt(n>>20, 10) + "MiB"
	default:
		return strconv.FormatInt(n, 10)
	}
}

// parseCPUs reads the CPU ceiling as a number of cores from 0.1 to 256 and returns
// it in billionths of a core. Empty means 0, the default.
func parseCPUs(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	x, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(x) || math.IsInf(x, 0) || x < 0.1 || x > 256 {
		return 0, fmt.Errorf("%s must be a number of cores between 0.1 and 256, got %q", envScanCPUs, raw)
	}
	return int64(math.Round(x * 1e9)), nil
}

// parseConcurrency reads how many scans may run at once: 1 to 4. Empty means 0,
// which the scan service reads as 1.
func parseConcurrency(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 4 {
		return 0, fmt.Errorf("%s must be 1, 2, 3 or 4, got %q", envScanConcurrency, raw)
	}
	return n, nil
}

// parseScannerImage checks the development override is an image reference. It is
// a reference, not a secret, so an error may print it.
func parseScannerImage(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	// The grammar reads an upper-case first component such as UPPER/case as a
	// registry host, so a repository written with capitals would pass; refuse a host
	// that is not lower case, which is what such a mistake looks like.
	named, err := reference.ParseNormalizedNamed(raw)
	if err != nil || reference.Domain(named) != strings.ToLower(reference.Domain(named)) {
		return "", fmt.Errorf("%s must be an image reference with a lower-case name, got %q", envScannerImage, raw)
	}
	return raw, nil
}

// parseRouteFile is the route file path: empty means the default, anything else
// must be absolute and already clean, so what is read is what was written.
func parseRouteFile(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return hostnet.DefaultRouteFile, nil
	}
	if !filepath.IsAbs(raw) || filepath.Clean(raw) != raw {
		return "", fmt.Errorf("%s must be an absolute, clean path, got %q", envHostRouteFile, raw)
	}
	return raw, nil
}

// parsePins reads a comma-separated list of pins. Each must be well formed, so
// a mistyped pin stops the agent instead of leaving it unable to trust anything.
func parsePins(raw string) ([]string, error) {
	var pins []string
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !state.ValidPin(p) {
			return nil, fmt.Errorf("%s must be sha256/ followed by the 44-character base64 hash, as TierPlan's install command shows it; got %q", envPin, p)
		}
		pins = append(pins, p)
	}
	return pins, nil
}

func parseGID(raw string) (*int, error) {
	if raw == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return nil, fmt.Errorf("TIERPLAN_AGENT_DOCKER_GID must be a non-negative integer, got %q", raw)
	}
	return &n, nil
}

// parseBackoff reads the two reconnect bounds. Both must be positive durations
// and the minimum may not exceed the maximum, whichever of them was defaulted.
func parseBackoff(rawMin, rawMax string) (lo, hi time.Duration, err error) {
	lo, hi = DefaultBackoffMin, DefaultBackoffMax
	if rawMin != "" {
		if lo, err = time.ParseDuration(rawMin); err != nil || lo <= 0 {
			return 0, 0, fmt.Errorf("TIERPLAN_AGENT_BACKOFF_MIN must be a positive duration such as 1s, got %q", rawMin)
		}
	}
	if rawMax != "" {
		if hi, err = time.ParseDuration(rawMax); err != nil || hi <= 0 {
			return 0, 0, fmt.Errorf("TIERPLAN_AGENT_BACKOFF_MAX must be a positive duration such as 60s, got %q", rawMax)
		}
	}
	if lo > hi {
		return 0, 0, fmt.Errorf("TIERPLAN_AGENT_BACKOFF_MIN (%s) must not be longer than TIERPLAN_AGENT_BACKOFF_MAX (%s)", lo, hi)
	}
	return lo, hi, nil
}

// readToken returns the token from the file when one is named, else from the
// variable, else "". A named file that cannot give a token is an error rather
// than a silent fall back to the variable.
func readToken(env func(string) string, readFile func(string) ([]byte, error)) (string, error) {
	if path := env("TIERPLAN_AGENT_JOIN_TOKEN_FILE"); path != "" {
		b, err := readFile(path)
		if err != nil {
			return "", fmt.Errorf("TIERPLAN_AGENT_JOIN_TOKEN_FILE: %w", err)
		}
		token := strings.TrimSpace(string(b))
		if token == "" {
			return "", fmt.Errorf("TIERPLAN_AGENT_JOIN_TOKEN_FILE: %s is empty", path)
		}
		return token, nil
	}
	return strings.TrimSpace(env("TIERPLAN_AGENT_JOIN_TOKEN")), nil
}
