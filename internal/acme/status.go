// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package acme

import (
	"context"
	"slices"
	"time"
)

// The reasons Let's Encrypt is paused, as Status.PausedReason reports them.
const (
	// PausedCertFiles is the pause certificate files cause (D-13): derived, never stored.
	PausedCertFiles = "cert_files"
)

// Status is everything the Let's Encrypt page shows, read from what is stored and never from the CA.
type Status struct {
	DirectoryURL        string
	DirectoryOverridden bool
	// Mode is ModeOff or ModeActive, as it applies now: ModeOff while TIERPLAN_ACME=off, whatever is stored.
	Mode string
	// Locks are the settings the environment fixes.
	Locks Locks
	// PausedReason is "" when renewals run, PausedRestore after a restore, or PausedCertFiles when
	// certificate files are set and Let's Encrypt state is kept.
	PausedReason string
	CertFiles    bool
	// HasState is whether a stored certificate or an open order exists.
	HasState bool
	Account  *AccountView
	// ChallengeType is the validation method in use now: TIERPLAN_ACME_CHALLENGE when it is set, else
	// the saved one (http-01 when none is saved).
	ChallengeType string
	// Names and Refusals are what the URLs say today; Refusals is empty when an order could start.
	Names    []string
	Refusals []Refusal
	// Certificate is the stored Let's Encrypt certificate, whether or not it is being served.
	Certificate *CertView
	// NamesMismatch is true when the certificate's names are not the names wanted today.
	NamesMismatch bool
	// Profile is the profile orders ask for now: TIERPLAN_ACME_PROFILE when set, else the saved one.
	Profile string
	// RenewAt and RenewBasis are when and why the certificate is next renewed; zero unless Mode is
	// active.
	RenewAt    time.Time
	RenewBasis RenewBasis
	// Fallback is true when Let's Encrypt is in use but the certificate it served has expired, so the
	// self-signed one is served in its place (D-15), from the scheduler's next round at the latest;
	// ExpiredAt is when it expired. It is judged on the certificate being served, not the stored one,
	// and is never set while certificate files are served.
	Fallback      bool
	ExpiredAt     time.Time
	LastError     *ErrorView
	Failures      int
	NextAttemptAt time.Time
	// Block is set while a manual attempt is refused.
	Block     *BlockView
	ActiveRun *RunView
	LastRun   *RunView
	// DNS is the DNS-01 settings and the left-over TXT records. It never carries the token.
	DNS DNSView
	// ValidationUntested is true when the saved challenge type has not been proved by a run yet; it is
	// false while a run is active.
	ValidationUntested bool
	// SuggestDNS01 is set when HTTP-01 is saved and the public host resolves to a private address.
	SuggestDNS01 *Suggestion
	// ClockOff is set exactly when the latest measurement of the host clock against the CA's shows it
	// more than five minutes out and is no older than 48 hours (D-29). It follows that sample whatever
	// the mode, the pause or the certificate files, so a failed first Issue while Let's Encrypt is off
	// still carries it beside LastError. Samples come only from CA responses: every run makes them, and
	// the active-mode start-up probe does (Client.ProbeClock); nothing measures in the background
	// otherwise. It is nil with no sample, and it changes no decision (D-07).
	ClockOff *ClockSample
}

// AccountView is the registered account, without its key.
type AccountView struct {
	RegisteredAt   time.Time
	Contact        string
	TermsOfService string
}

// CertView is the stored certificate.
type CertView struct {
	Names                         []string
	NotBefore, NotAfter, IssuedAt time.Time
	// Renewed is whether the newest issue was a renewal.
	Renewed bool
}

// ErrorView is the last failure: its class, the facts the headline needs, and the raw detail for the
// Details disclosure.
type ErrorView struct {
	Class, Host, Profile, TermsURL, Detail string
	// Zone, Target and Resolvers are what a DNS failure was about: the zone, the delegation target and
	// the resolvers asked.
	Zone, Target string
	Resolvers    []string
	At           time.Time
}

// BlockView says until when a manual attempt is refused, and why (BlockToldToWait, BlockFailureGuard).
type BlockView struct {
	Until  time.Time
	Reason string
}

// RunView is one run.
type RunView struct {
	JobID, Kind, Trigger, Outcome string
	// Challenge is the challenge type the run used.
	Challenge             string
	StartedAt, FinishedAt time.Time
}

// HTTP01InUse is whether TierPlan's own certificate really renews over the HTTP-01 challenge, so it needs port 80 (A-04).
// ChallengeType alone cannot say: challengeOf answers HTTP-01 when nothing is saved (RESEARCH F4), so a self-signed install
// that never set Let's Encrypt up reads HTTP-01 too. Only an active Let's Encrypt configuration counts: not off, not
// paused, not served from certificate files, with an account or a stored certificate or order, and on HTTP-01.
func HTTP01InUse(st Status) bool {
	return st.Mode == ModeActive && !st.CertFiles && st.PausedReason == "" &&
		(st.HasState || st.Account != nil) && st.ChallengeType == ChallengeHTTP01
}

// Status reads the page's state. It makes no request to the CA.
//
// The state row, the run history and the failed-run count come from one read transaction, so a status
// taken as a run ends shows the run's outcome and its last error together or neither. The run in
// progress is read before that snapshot and dropped when the snapshot already shows it ended.
func (m *Manager) Status(ctx context.Context) (Status, error) {
	now := m.clock.Now()
	var active *RunView
	m.mu.Lock()
	// A run whose job is still being started has no ID yet and is not shown.
	if ar := m.active; ar != nil && ar.jobID != "" {
		active = &RunView{
			JobID: ar.jobID, Kind: ar.kind, Trigger: ar.trigger, Outcome: OutcomeRunning, Challenge: ar.challenge,
			StartedAt: ar.startedAt,
		}
	}
	m.mu.Unlock()
	snap, err := m.d.Store.ReadSnapshot(ctx, 5, now.Add(-FailureGuardWindow))
	if err != nil {
		return Status{}, err
	}
	st := snap.State
	mode := m.mode(st)
	dir := m.d.Client.Directory()
	ns, refusals := m.preflight(st)

	out := Status{
		DirectoryURL: dir.URL, DirectoryOverridden: dir.Overridden, Mode: mode, Locks: m.locks(st),
		CertFiles: m.d.CertFiles, ChallengeType: m.challenge(st), Profile: m.profile(st),
		Names: slices.Clone(ns.Names), Refusals: refusals,
		Failures: st.ConsecutiveFailures, NextAttemptAt: st.NextAttemptAt,
	}

	// The key is not opened: the page shows the account, and an unreadable key must not take the whole
	// page with it (the certificate, the pause and Resume are on it too). Issue and renew report it.
	acct, hasAcct, err := m.d.Store.AccountInfo(ctx, dir.URL)
	if err != nil {
		return Status{}, err
	}
	if hasAcct {
		out.Account = &AccountView{RegisteredAt: acct.CreatedAt, Contact: acct.Contact, TermsOfService: acct.TermsOfService}
	}

	leaf, hasCert, certErr := m.storedLeaf(ctx)
	if certErr != nil {
		// Something is stored but cannot be read: it counts as state, and there is nothing to show of it.
		m.log.Warn("the stored Let's Encrypt certificate cannot be read for the status", "error", certErr)
		hasCert = true
	}
	hasOrder := false
	if _, _, found, err := m.d.Store.OpenOrder(ctx); err != nil {
		m.log.Warn("the open ACME order cannot be read for the status", "error", err)
		hasOrder = true
	} else {
		hasOrder = found
	}
	out.HasState = hasCert || hasOrder

	switch {
	case m.d.CertFiles && out.HasState:
		out.PausedReason = PausedCertFiles
	case st.PausedReason != "":
		out.PausedReason = st.PausedReason
	}

	if leaf != nil {
		issuedAt := st.LastSuccessAt
		if issuedAt.IsZero() {
			issuedAt = leaf.NotBefore
		}
		out.Certificate = &CertView{
			Names: slices.Clone(leaf.DNSNames), NotBefore: leaf.NotBefore, NotAfter: leaf.NotAfter,
			IssuedAt: issuedAt, Renewed: st.LastSuccessKind == KindRenew,
		}
		out.NamesMismatch = !SameNames(leaf.DNSNames, ns.Names)
	}
	if mode == ModeActive && !m.d.CertFiles {
		out.Fallback, out.ExpiredAt = m.fallback(leaf, now)
	}
	if mode == ModeActive {
		out.RenewAt, out.RenewBasis = st.RenewAt, RenewBasis(st.RenewBasis)
	}

	if st.LastErrorClass != "" {
		d := decodeError(st.LastErrorDetail)
		out.LastError = &ErrorView{
			Class: st.LastErrorClass, Host: d.Host, Profile: d.Profile, TermsURL: d.TermsURL,
			Detail: d.Detail, Zone: d.Zone, Target: d.Target, Resolvers: slices.Clone(d.Resolvers), At: st.LastErrorAt,
		}
	}

	if until, reason := ManualBlock(ledgerOf(st), snap.FailedStarts, now); reason != "" {
		out.Block = &BlockView{Until: until, Reason: reason}
	}

	for _, r := range snap.Runs {
		if active != nil && r.ID == active.JobID && r.Outcome != OutcomeRunning {
			// The run ended between reading the slot and the snapshot.
			active = nil
		}
		if r.Outcome == OutcomeRunning {
			continue
		}
		if out.LastRun == nil {
			out.LastRun = &RunView{
				JobID: r.ID, Kind: r.Kind, Trigger: r.Trigger, Outcome: r.Outcome, Challenge: r.ChallengeType,
				StartedAt: r.StartedAt, FinishedAt: r.FinishedAt,
			}
		}
	}
	out.ActiveRun = active
	if cs := m.d.Client.ClockSample(); cs.Off(now) {
		out.ClockOff = &cs
	}
	out.ValidationUntested = st.ValidationUntested && active == nil
	out.SuggestDNS01 = m.suggestDNS01(ctx, st, canonicalHost(hostOf(m.publicURL())), dir.Overridden)

	// Left-over records are paused for the same reasons as the scheduler: certificate files, or a restore.
	paused := st.PausedReason
	if m.d.CertFiles {
		paused = PausedCertFiles
	}
	if out.DNS, err = m.dnsView(ctx, st, paused); err != nil {
		return Status{}, err
	}
	return out, nil
}
