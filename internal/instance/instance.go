// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package instance holds the instance settings every request reads: the display
// name (D-03), the public URL that drives the Origin guard and the session
// cookie's name and Path (D-04; the cookie is always Secure), and the agent URL
// that tells agents where to dial when it is not the public one (D-18).
//
// The values live in the settings table. This package caches them in atomics so
// the Origin guard, which runs on every mutation, never touches the database,
// and so a change takes effect at once without a restart.
package instance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	neturl "net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// Settings keys.
const (
	SettingName      = "instance_name"
	SettingPublicURL = "public_url"
	SettingAgentURL  = "agent_url"

	// SettingShellIdleMinutes and SettingShellMaxPerUser bound the browser shells
	// (D-29, D-31): how long one may sit unused, and how many one person may hold.
	SettingShellIdleMinutes = "shell_idle_minutes"
	SettingShellMaxPerUser  = "shell_max_per_user"

	// SettingStackRevisionsKept is how many revisions of each stack TierPlan keeps (D-01): the
	// newest N, plus the deployed one and any still deploying.
	SettingStackRevisionsKept = "stack_revisions_kept"

	// SettingAPITokensEnabled is the server-wide API token switch (D-11): "off" turns tokens off,
	// anything else, or no row, reads as on.
	SettingAPITokensEnabled = "api_tokens_enabled" //nolint:gosec // G101: a setting key, not a credential

	// SettingAPITokenWritesEnabled is the server-wide write-tokens switch (D-14), separate from
	// SettingAPITokensEnabled: "off" makes a write token act as a read token, anything else, or no
	// row, reads as on.
	SettingAPITokenWritesEnabled = "api_token_writes_enabled" //nolint:gosec // G101: a setting key, not a credential

	// SettingReleaseCheckEnabled is the switch of TierPlan's check for new releases of itself (D-19):
	// "off" turns it off, anything else, or no row, reads as on.
	SettingReleaseCheckEnabled = "release_check_enabled"
)

// The browser-shell limits: the defaults, and the ranges a stored or submitted value
// must lie in. A stored value outside its range is read as the default.
const (
	DefaultShellIdleMinutes = 30
	MinShellIdleMinutes     = 5
	MaxShellIdleMinutes     = 240
	DefaultShellMaxPerUser  = 10
	MinShellMaxPerUser      = 1
	MaxShellMaxPerUser      = 50

	// The stack-history retention: how many revisions of each stack are kept.
	DefaultStackRevisionsKept = 20
	MinStackRevisionsKept     = 5
	MaxStackRevisionsKept     = 200
)

// ErrPublicURLLocked is returned by SetTx when TIERPLAN_PUBLIC_URL fixes the
// public URL and the caller asks for a different one (D-04).
var ErrPublicURLLocked = errors.New("the public URL is fixed by TIERPLAN_PUBLIC_URL")

// ErrAgentURLLocked is returned by SetAgentURLTx when TIERPLAN_AGENT_URL fixes the
// agent URL and the caller asks for a different one (D-18).
var ErrAgentURLLocked = errors.New("the agent URL is fixed by TIERPLAN_AGENT_URL")

// Instance caches the instance name, the public URL and the agent URL.
type Instance struct {
	name     atomic.Pointer[string]
	url      atomic.Pointer[string]
	agentURL atomic.Pointer[string]
	locked   bool
	// agentLocked is separate from locked: each URL is fixed, or not, by its own
	// environment variable.
	agentLocked bool

	shellIdle atomic.Int64 // minutes
	shellCap  atomic.Int64

	revisionsKept atomic.Int64

	// The API token switch (D-11). The flags hold "off" so that a zero Instance reads the default,
	// on. apiTokensOff is the effective value requests read; apiTokensStoredOff is what the settings
	// table holds, which differs from it only while TIERPLAN_API_TOKENS locks the switch.
	apiTokensOff       atomic.Bool
	apiTokensStoredOff atomic.Bool
	apiTokensLocked    bool

	// The write-tokens switch (D-14), the same shape as the block above and independent of it.
	// apiTokenWritesOff is the effective value requests read; apiTokenWritesStoredOff is what the
	// settings table holds, which differs from it only while TIERPLAN_API_TOKEN_WRITES locks the
	// switch. Nothing here reads or writes an api_tokens row (D-16).
	apiTokenWritesOff       atomic.Bool
	apiTokenWritesStoredOff atomic.Bool
	apiTokenWritesLocked    bool

	// The switch of the check for new releases (D-19), the same shape again. releaseCheckOff is the
	// effective value the check reads; releaseCheckStoredOff is what the settings table holds, which
	// differs from it only while TIERPLAN_RELEASE_CHECK locks the switch.
	releaseCheckOff       atomic.Bool
	releaseCheckStoredOff atomic.Bool
	releaseCheckLocked    bool
	// releaseCheckApplied counts the calls of ApplyReleaseCheck, so that Reload can tell that the row it
	// read is older than the value in memory. releaseCheckMu keeps the count and the two flags in step
	// for those who write them, and is never held while the database is asked.
	releaseCheckMu      sync.Mutex
	releaseCheckApplied uint64
}

// Load reads the stored settings. When TIERPLAN_PUBLIC_URL is set it wins over
// any stored value and the instance is locked: the stored value is neither read
// nor written, so removing the variable later falls back to what was stored.
// TIERPLAN_AGENT_URL locks the agent URL the same way. Load records the locks,
// then fills every value through Reload, so a later Reload keeps them.
func Load(ctx context.Context, s *store.Store, cfg config.Config) (*Instance, error) {
	i := &Instance{locked: cfg.PublicURL != "", agentLocked: cfg.AgentURL != "", apiTokensLocked: cfg.APITokens != nil,
		apiTokenWritesLocked: cfg.APITokenWrites != nil, releaseCheckLocked: cfg.ReleaseCheck != nil}
	if cfg.APITokens != nil {
		i.apiTokensOff.Store(!*cfg.APITokens)
	}
	if cfg.APITokenWrites != nil {
		i.apiTokenWritesOff.Store(!*cfg.APITokenWrites)
	}
	if cfg.ReleaseCheck != nil {
		i.releaseCheckOff.Store(!*cfg.ReleaseCheck)
	}
	if i.locked {
		url := cfg.PublicURL
		i.url.Store(&url)
	}
	if i.agentLocked {
		agent := cfg.AgentURL
		i.agentURL.Store(&agent)
	}
	if _, err := i.Reload(ctx, s); err != nil {
		return nil, err
	}
	return i, nil
}

// Reload re-reads the stored settings and applies the ones that differ from the
// cache, so a change another process made (the CLI, a restore) reaches a running
// server without a restart (D-05). It returns the keys that changed, in the fixed
// order instance_name, public_url, agent_url, shell_idle_minutes,
// shell_max_per_user, stack_revisions_kept, api_tokens_enabled, api_token_writes_enabled,
// release_check_enabled.
//
// A value fixed by TIERPLAN_PUBLIC_URL or TIERPLAN_AGENT_URL is neither read nor
// replaced: the locks were recorded by Load and last the life of the process. Every
// value is read before any is applied, so a failed read applies nothing. A cache
// that is still empty counts as different, so Reload fills a fresh Instance. The
// stored shell limits and revision count are read as Load always has: a value that
// is missing or out of range reads as its default. A value fixed by TIERPLAN_API_TOKENS is never
// replaced either (D-11): Reload still refreshes what the store holds, which APITokensStored reports.
// TIERPLAN_API_TOKEN_WRITES locks the write-tokens switch the same way (D-14), with
// APITokenWritesStored reporting what the store holds, and TIERPLAN_RELEASE_CHECK the release check
// switch (D-19), with ReleaseCheckStored. That one alone is left as it is when ApplyReleaseCheck was called
// since Reload read it: it may have read the row before that change, and the next call reads it again.
func (i *Instance) Reload(ctx context.Context, s *store.Store) (changed []string, err error) {
	name, err := read(ctx, s, SettingName)
	if err != nil {
		return nil, err
	}
	var url, agent string
	if !i.locked {
		if url, err = read(ctx, s, SettingPublicURL); err != nil {
			return nil, err
		}
	}
	if !i.agentLocked {
		if agent, err = read(ctx, s, SettingAgentURL); err != nil {
			return nil, err
		}
	}
	idle, err := readInt(ctx, s, SettingShellIdleMinutes, DefaultShellIdleMinutes, MinShellIdleMinutes, MaxShellIdleMinutes)
	if err != nil {
		return nil, err
	}
	capN, err := readInt(ctx, s, SettingShellMaxPerUser, DefaultShellMaxPerUser, MinShellMaxPerUser, MaxShellMaxPerUser)
	if err != nil {
		return nil, err
	}
	kept, err := readInt(ctx, s, SettingStackRevisionsKept, DefaultStackRevisionsKept, MinStackRevisionsKept, MaxStackRevisionsKept)
	if err != nil {
		return nil, err
	}
	tokens, err := read(ctx, s, SettingAPITokensEnabled)
	if err != nil {
		return nil, err
	}
	tokensOff := strings.TrimSpace(tokens) == "off"
	writes, err := read(ctx, s, SettingAPITokenWritesEnabled)
	if err != nil {
		return nil, err
	}
	writesOff := strings.TrimSpace(writes) == "off"
	i.releaseCheckMu.Lock()
	applied := i.releaseCheckApplied
	i.releaseCheckMu.Unlock()
	releases, err := read(ctx, s, SettingReleaseCheckEnabled)
	if err != nil {
		return nil, err
	}

	if differs(&i.name, name) {
		i.name.Store(&name)
		changed = append(changed, SettingName)
	}
	if !i.locked && differs(&i.url, url) {
		i.url.Store(&url)
		changed = append(changed, SettingPublicURL)
	}
	if !i.agentLocked && differs(&i.agentURL, agent) {
		i.agentURL.Store(&agent)
		changed = append(changed, SettingAgentURL)
	}
	if i.shellIdle.Load() != int64(idle) {
		i.shellIdle.Store(int64(idle))
		changed = append(changed, SettingShellIdleMinutes)
	}
	if i.shellCap.Load() != int64(capN) {
		i.shellCap.Store(int64(capN))
		changed = append(changed, SettingShellMaxPerUser)
	}
	if i.revisionsKept.Load() != int64(kept) {
		i.revisionsKept.Store(int64(kept))
		changed = append(changed, SettingStackRevisionsKept)
	}
	i.apiTokensStoredOff.Store(tokensOff)
	if !i.apiTokensLocked && i.apiTokensOff.Load() != tokensOff {
		i.apiTokensOff.Store(tokensOff)
		changed = append(changed, SettingAPITokensEnabled)
	}
	i.apiTokenWritesStoredOff.Store(writesOff)
	if !i.apiTokenWritesLocked && i.apiTokenWritesOff.Load() != writesOff {
		i.apiTokenWritesOff.Store(writesOff)
		changed = append(changed, SettingAPITokenWritesEnabled)
	}
	i.releaseCheckMu.Lock()
	defer i.releaseCheckMu.Unlock()
	if i.releaseCheckApplied == applied && i.putReleaseCheck(releaseCheckOn(releases)) {
		changed = append(changed, SettingReleaseCheckEnabled)
	}
	return changed, nil
}

// differs reports whether the cached string is not v. A pointer that was never
// stored counts as different.
func differs(p *atomic.Pointer[string], v string) bool {
	cur := p.Load()
	return cur == nil || *cur != v
}

// readInt reads a whole-number setting, and gives def when it is not stored, is not
// a number, or lies outside lo..hi.
func readInt(ctx context.Context, s *store.Store, key string, def, lo, hi int) (int, error) {
	v, err := read(ctx, s, key)
	if err != nil {
		return 0, err
	}
	n, convErr := strconv.Atoi(strings.TrimSpace(v))
	if convErr != nil || n < lo || n > hi {
		return def, nil
	}
	return n, nil
}

func read(ctx context.Context, s *store.Store, key string) (string, error) {
	v, err := s.RQ.GetSetting(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read setting %s: %w", key, err)
	}
	return v, nil
}

// Name is the display name, empty before setup completes.
func (i *Instance) Name() string { return *i.name.Load() }

// PublicURL is the normalised public URL, empty when none is set.
func (i *Instance) PublicURL() string { return *i.url.Load() }

// PublicOrigin is the scheme, host and port of the public URL, or "" when none
// is set. httpx.Options.PublicOrigin reads it on every request.
func (i *Instance) PublicOrigin() string { return httpx.OriginOf(i.PublicURL()) }

// BasePath is the escaped path of the public URL, for example "/tierplan" for
// https://example.com/tierplan, and "" when there is no public URL or it has no
// path. It is the single source of the base every link, asset URL and cookie
// scope derives from (D-50, D-51), and is read per request so a change takes
// effect at once. PublicURL is already free of a trailing slash.
func (i *Instance) BasePath() string {
	u, err := neturl.Parse(i.PublicURL())
	if err != nil {
		return ""
	}
	return strings.TrimRight(u.EscapedPath(), "/")
}

// CookieScope is the scope the session cookie is named and scoped for: the path
// the public URL is served under (D-50). The cookie is always Secure (TLS-11).
func (i *Instance) CookieScope() auth.CookieScope {
	return auth.CookieScope{BasePath: i.BasePath()}
}

// Locked reports whether TIERPLAN_PUBLIC_URL fixes the public URL.
func (i *Instance) Locked() bool { return i.locked }

// SetTx stores the name, and the public URL unless it is locked, inside the
// caller's write transaction. It does not touch the cache: call Apply after the
// transaction commits, so a rollback leaves the cache and the database in step.
// When the URL is locked, a publicURL other than the fixed one is refused with
// ErrPublicURLLocked and nothing is written.
func (i *Instance) SetTx(ctx context.Context, tx *sql.Tx, q *sqlc.Queries, name, publicURL string) error {
	if i.locked && publicURL != i.PublicURL() {
		return ErrPublicURLLocked
	}
	now := time.Now().UTC().UnixNano()
	qt := q.WithTx(tx)
	if err := qt.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: SettingName, Value: name, UpdatedAt: now}); err != nil {
		return fmt.Errorf("store %s: %w", SettingName, err)
	}
	if i.locked {
		return nil
	}
	if err := qt.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: SettingPublicURL, Value: publicURL, UpdatedAt: now}); err != nil {
		return fmt.Errorf("store %s: %w", SettingPublicURL, err)
	}
	return nil
}

// Apply updates the cache after the transaction that stored the values has
// committed. A locked public URL is left as it is.
func (i *Instance) Apply(name, publicURL string) {
	i.name.Store(&name)
	if !i.locked {
		i.url.Store(&publicURL)
	}
}

// AgentURL is the normalised agent URL, empty when none is set and agents dial the
// public URL.
func (i *Instance) AgentURL() string { return *i.agentURL.Load() }

// AgentURLLocked reports whether TIERPLAN_AGENT_URL fixes the agent URL.
func (i *Instance) AgentURLLocked() bool { return i.agentLocked }

// AgentBase is the URL agents are told to dial: the agent URL when one is set,
// else the public URL. The tunnel checks every handshake's audience against its
// host, so it must be the one the install commands point at.
func (i *Instance) AgentBase() string {
	if u := i.AgentURL(); u != "" {
		return u
	}
	return i.PublicURL()
}

// AgentEndpoint is the address an agent dials: wss:// (ws:// for an http URL), the
// host and path of AgentBase, and /agent/connect. It is "" when neither URL is
// set. It never reads a request header (D-51), so a forged Host cannot point an
// agent, and its join token, somewhere else.
func (i *Instance) AgentEndpoint() string {
	base := i.AgentBase()
	if base == "" {
		return ""
	}
	e, err := config.AgentEndpoint(base)
	if err != nil {
		return ""
	}
	return e
}

// IngressEndpoint is the address the ingress proxy dials: wss://, the host, port and path of AgentBase, and
// /ingress/connect. It is "" when neither URL is set. Like AgentEndpoint it never reads a request header, so a forged
// Host cannot point the proxy, and the join token it carries, somewhere else.
func (i *Instance) IngressEndpoint() string {
	base := i.AgentBase()
	if base == "" {
		return ""
	}
	e, err := config.IngressEndpoint(base)
	if err != nil {
		return ""
	}
	return e
}

// SetAgentURLTx stores the agent URL inside the caller's write transaction, with
// "" clearing it. Like SetTx it leaves the cache alone: call ApplyAgentURL after
// the commit. When TIERPLAN_AGENT_URL fixes the URL a different value is refused
// with ErrAgentURLLocked, and the fixed one is never copied into the settings
// table, so removing the variable later falls back to what was stored.
func (i *Instance) SetAgentURLTx(ctx context.Context, tx *sql.Tx, q *sqlc.Queries, agentURL string) error {
	if i.agentLocked {
		if agentURL != i.AgentURL() {
			return ErrAgentURLLocked
		}
		return nil
	}
	err := q.WithTx(tx).UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key: SettingAgentURL, Value: agentURL, UpdatedAt: time.Now().UTC().UnixNano(),
	})
	if err != nil {
		return fmt.Errorf("store %s: %w", SettingAgentURL, err)
	}
	return nil
}

// ApplyAgentURL updates the cache after the transaction that stored the value has
// committed. A locked agent URL is left as it is.
func (i *Instance) ApplyAgentURL(agentURL string) {
	if !i.agentLocked {
		i.agentURL.Store(&agentURL)
	}
}

// ShellIdle is how long a browser shell may go without input or output before it is
// closed (D-29). It is read at every use, so a change applies to open shells at their
// next idle check.
func (i *Instance) ShellIdle() time.Duration {
	return time.Duration(i.shellIdle.Load()) * time.Minute
}

// ShellCap is the most open or pending shells one person may hold across all
// environments (D-31).
func (i *Instance) ShellCap() int { return int(i.shellCap.Load()) }

// SetShellLimitsTx stores the idle limit in minutes and the per-person cap inside the
// caller's write transaction. Like SetTx it leaves the cache alone: call
// ApplyShellLimits after the commit. A value outside its range is refused.
func (i *Instance) SetShellLimitsTx(ctx context.Context, tx *sql.Tx, q *sqlc.Queries, idleMinutes, maxPerUser int) error {
	if idleMinutes < MinShellIdleMinutes || idleMinutes > MaxShellIdleMinutes {
		return fmt.Errorf("shell idle minutes %d is outside %d to %d", idleMinutes, MinShellIdleMinutes, MaxShellIdleMinutes)
	}
	if maxPerUser < MinShellMaxPerUser || maxPerUser > MaxShellMaxPerUser {
		return fmt.Errorf("shells per user %d is outside %d to %d", maxPerUser, MinShellMaxPerUser, MaxShellMaxPerUser)
	}
	now := time.Now().UTC().UnixNano()
	qt := q.WithTx(tx)
	if err := qt.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: SettingShellIdleMinutes, Value: strconv.Itoa(idleMinutes), UpdatedAt: now}); err != nil {
		return fmt.Errorf("store %s: %w", SettingShellIdleMinutes, err)
	}
	if err := qt.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: SettingShellMaxPerUser, Value: strconv.Itoa(maxPerUser), UpdatedAt: now}); err != nil {
		return fmt.Errorf("store %s: %w", SettingShellMaxPerUser, err)
	}
	return nil
}

// ApplyShellLimits updates the cache after the transaction that stored the limits has
// committed. A value outside its range is ignored, so the cache never holds one.
func (i *Instance) ApplyShellLimits(idleMinutes, maxPerUser int) {
	if idleMinutes >= MinShellIdleMinutes && idleMinutes <= MaxShellIdleMinutes {
		i.shellIdle.Store(int64(idleMinutes))
	}
	if maxPerUser >= MinShellMaxPerUser && maxPerUser <= MaxShellMaxPerUser {
		i.shellCap.Store(int64(maxPerUser))
	}
}

// StackRevisionsKept is how many revisions of each stack are kept (D-01). It is read at every
// prune, so a change applies to the next deploy that ends. A zero Instance reads the default.
func (i *Instance) StackRevisionsKept() int {
	if n := int(i.revisionsKept.Load()); n != 0 {
		return n
	}
	return DefaultStackRevisionsKept
}

// SetStackRevisionsKeptTx stores how many revisions of each stack are kept inside the caller's
// write transaction. Like SetTx it leaves the cache alone: call ApplyStackRevisionsKept after the
// commit. A value outside its range is refused.
func (i *Instance) SetStackRevisionsKeptTx(ctx context.Context, tx *sql.Tx, q *sqlc.Queries, n int) error {
	if n < MinStackRevisionsKept || n > MaxStackRevisionsKept {
		return fmt.Errorf("revisions kept %d is outside %d to %d", n, MinStackRevisionsKept, MaxStackRevisionsKept)
	}
	err := q.WithTx(tx).UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key: SettingStackRevisionsKept, Value: strconv.Itoa(n), UpdatedAt: time.Now().UTC().UnixNano(),
	})
	if err != nil {
		return fmt.Errorf("store %s: %w", SettingStackRevisionsKept, err)
	}
	return nil
}

// ApplyStackRevisionsKept updates the cache after the transaction that stored the value has
// committed. A value outside its range is ignored, so the cache never holds one.
func (i *Instance) ApplyStackRevisionsKept(n int) {
	if n >= MinStackRevisionsKept && n <= MaxStackRevisionsKept {
		i.revisionsKept.Store(int64(n))
	}
}

// APITokensEnabled is whether API tokens are on for the whole server (D-11): the value requests
// read, from memory. It is on unless TIERPLAN_API_TOKENS or the stored setting says off.
func (i *Instance) APITokensEnabled() bool { return !i.apiTokensOff.Load() }

// APITokensStored is what the settings table holds for the switch. It differs from
// APITokensEnabled only while APITokensLocked, and is what shows again once the variable is removed.
func (i *Instance) APITokensStored() bool { return !i.apiTokensStoredOff.Load() }

// APITokensLocked reports whether TIERPLAN_API_TOKENS fixes the switch for the life of the process.
func (i *Instance) APITokensLocked() bool { return i.apiTokensLocked }

// SetAPITokensTx stores the switch inside the caller's write transaction. Like
// SetStackRevisionsKeptTx it leaves the cache alone: the caller holds its settings lock across the
// transaction and calls ApplyAPITokens right after the commit. It never changes or deletes a token.
func (i *Instance) SetAPITokensTx(ctx context.Context, tx *sql.Tx, q *sqlc.Queries, on bool) error {
	value := "off"
	if on {
		value = "on"
	}
	err := q.WithTx(tx).UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key: SettingAPITokensEnabled, Value: value, UpdatedAt: time.Now().UTC().UnixNano(),
	})
	if err != nil {
		return fmt.Errorf("store %s: %w", SettingAPITokensEnabled, err)
	}
	return nil
}

// ApplyAPITokens updates the cache after the transaction that stored the switch has committed.
// While TIERPLAN_API_TOKENS locks the switch only the stored value moves; the effective one stays.
func (i *Instance) ApplyAPITokens(on bool) {
	i.apiTokensStoredOff.Store(!on)
	if !i.apiTokensLocked {
		i.apiTokensOff.Store(!on)
	}
}

// APITokenWritesEnabled is whether write tokens are on for the whole server (D-14): the value
// requests read, from memory. It is on unless TIERPLAN_API_TOKEN_WRITES or the stored setting says
// off. It is separate from APITokensEnabled and never touches a token row (D-16).
func (i *Instance) APITokenWritesEnabled() bool { return !i.apiTokenWritesOff.Load() }

// APITokenWritesStored is what the settings table holds for the write-tokens switch. It differs
// from APITokenWritesEnabled only while APITokenWritesLocked, and is what shows again once the
// variable is removed. It never touches a token row (D-16).
func (i *Instance) APITokenWritesStored() bool { return !i.apiTokenWritesStoredOff.Load() }

// APITokenWritesLocked reports whether TIERPLAN_API_TOKEN_WRITES fixes the switch for the life of
// the process.
func (i *Instance) APITokenWritesLocked() bool { return i.apiTokenWritesLocked }

// SetAPITokenWritesTx stores the write-tokens switch inside the caller's write transaction. Like
// SetAPITokensTx it leaves the cache alone: the caller holds its settings lock across the
// transaction and calls ApplyAPITokenWrites right after the commit. It never changes, deletes or
// rewrites a token row (D-16).
func (i *Instance) SetAPITokenWritesTx(ctx context.Context, tx *sql.Tx, q *sqlc.Queries, on bool) error {
	value := "off"
	if on {
		value = "on"
	}
	err := q.WithTx(tx).UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key: SettingAPITokenWritesEnabled, Value: value, UpdatedAt: time.Now().UTC().UnixNano(),
	})
	if err != nil {
		return fmt.Errorf("store %s: %w", SettingAPITokenWritesEnabled, err)
	}
	return nil
}

// ApplyAPITokenWrites updates the cache after the transaction that stored the switch has committed.
// While TIERPLAN_API_TOKEN_WRITES locks the switch only the stored value moves; the effective one
// stays. It never touches a token row (D-16).
func (i *Instance) ApplyAPITokenWrites(on bool) {
	i.apiTokenWritesStoredOff.Store(!on)
	if !i.apiTokenWritesLocked {
		i.apiTokenWritesOff.Store(!on)
	}
}

// ReleaseCheckEnabled is whether TierPlan's check for new releases of itself is switched on (D-19):
// the value the check asks before every request, from memory. It is on unless TIERPLAN_RELEASE_CHECK
// or the stored setting says off. It says nothing of the image update checks.
func (i *Instance) ReleaseCheckEnabled() bool { return !i.releaseCheckOff.Load() }

// ReleaseCheckStored is what the settings table holds for the release check switch. It differs from
// ReleaseCheckEnabled only while ReleaseCheckLocked, and is what shows again once the variable is
// removed.
func (i *Instance) ReleaseCheckStored() bool { return !i.releaseCheckStoredOff.Load() }

// ReleaseCheckLocked reports whether TIERPLAN_RELEASE_CHECK fixes the switch for the life of the
// process.
func (i *Instance) ReleaseCheckLocked() bool { return i.releaseCheckLocked }

// releaseCheckOn is what a stored value of the release check switch means. No row reads as the empty one.
func releaseCheckOn(value string) bool { return strings.TrimSpace(value) != "off" }

// ReleaseCheckStoredTx is what the settings table holds for the release check switch as the caller's
// write transaction sees it. ReleaseCheckStored can be behind that until the next Reload, when another
// process changed the row.
func (i *Instance) ReleaseCheckStoredTx(ctx context.Context, tx *sql.Tx, q *sqlc.Queries) (bool, error) {
	v, err := q.WithTx(tx).GetSetting(ctx, SettingReleaseCheckEnabled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("read setting %s: %w", SettingReleaseCheckEnabled, err)
	}
	return releaseCheckOn(v), nil
}

// SetReleaseCheck stores the release check switch inside the caller's write transaction. Like
// SetAPITokenWritesTx it leaves the cache alone: the caller holds its settings lock across the
// transaction and calls ApplyReleaseCheck right after the commit.
func (i *Instance) SetReleaseCheck(ctx context.Context, tx *sql.Tx, q *sqlc.Queries, on bool) error {
	value := "off"
	if on {
		value = "on"
	}
	err := q.WithTx(tx).UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key: SettingReleaseCheckEnabled, Value: value, UpdatedAt: time.Now().UTC().UnixNano(),
	})
	if err != nil {
		return fmt.Errorf("store %s: %w", SettingReleaseCheckEnabled, err)
	}
	return nil
}

// ApplyReleaseCheck updates the cache after the transaction that stored the switch has committed.
// While TIERPLAN_RELEASE_CHECK locks the switch only the stored value moves; the effective one stays.
// A Reload under way does not put back what it read before.
func (i *Instance) ApplyReleaseCheck(on bool) {
	i.releaseCheckMu.Lock()
	defer i.releaseCheckMu.Unlock()
	i.releaseCheckApplied++
	i.putReleaseCheck(on)
}

// putReleaseCheck puts the stored value in the cache and says whether the effective one moved. The caller
// holds releaseCheckMu.
func (i *Instance) putReleaseCheck(on bool) (moved bool) {
	i.releaseCheckStoredOff.Store(!on)
	if i.releaseCheckLocked || i.releaseCheckOff.Load() == !on {
		return false
	}
	i.releaseCheckOff.Store(!on)
	return true
}
