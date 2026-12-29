// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package updates

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/internal/selfid"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stacks"
)

// defaultStaleAfter is how old the last successful check may be before an unchanged digest reads
// check_stale while no schedule feeds the bound: the design's bound for "schedule off".
const defaultStaleAfter = 24 * time.Hour

// Service answers what is known about the images of an environment: it matches the stored checks to
// what Docker runs, live.
type Service struct {
	Store    Store
	Resolver *registry.Resolver
	Clusters *envs.Clusters
	// Aggregator reads the nodes and containers of an environment; the per-platform judgement and
	// the container checks use it. Nil means every service is judged by index digest.
	Aggregator Snapshotter
	Checker    *Checker
	// Runs remembers the platforms of the indexes workloads run. Nil means each is read when needed.
	Runs *RunIndex
	// ImageTexts remembers the image a container was created with when its list row shows an image ID.
	// Nil means such a container reads not_checked.
	ImageTexts *ImageTextCache
	Now        func() time.Time
	// Ignores holds the skips and ignores people set (D-15, D-16). Nil means only the tierplan.updates=ignore
	// label hides anything.
	Ignores *IgnoreStore
	// StaleAfter is how old a successful check may be before an unchanged digest reads check_stale, per
	// environment. Nil means 24 hours.
	StaleAfter func(envID string) time.Duration
	// NextCheck is when the schedule will check an environment next, and false when it will not (the
	// scheduler's Next). Nil means no workload is told when it will be checked.
	NextCheck func(envID string) (time.Time, bool)
	// Locks and UpdateRuns say what is happening on an environment now: who holds its operation lock and which image updates run
	// (IMG-06). With them a workload reads updating or busy; nil means neither is ever read.
	Locks      stackops.OperationLock
	UpdateRuns *RunStore
	// Failures holds the digest an update last failed with, per workload (IMG-07, D-14). A workload whose newest version is that
	// digest reads rolled_back or rollback_failed instead of update_available. Nil means no failure is remembered.
	Failures *FailureStore
	// Self is what TierPlan knows of the container it runs in. Its service, and the stack that holds it, get no image update
	// (NotUpdatableOwn). Nil means nothing is known, and nothing is refused.
	Self *selfid.Source
}

// Snapshotter reads what an environment runs, node by node. *envs.Aggregator is one.
type Snapshotter interface {
	Snapshot(ctx context.Context, envID string) (envs.Aggregate, envs.Health, error)
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) staleAfter(envID string) time.Duration {
	if s.StaleAfter != nil {
		if d := s.StaleAfter(envID); d > 0 {
			return d
		}
	}
	return defaultStaleAfter
}

// markOwn sets Own on the workloads TierPlan runs in and OwnStack on those of a stack that holds one, and answers them.
func (s *Service) markOwn(ws []Workload) []Workload {
	if s.Self == nil {
		return ws
	}
	id := s.Self.Identity()
	for i := range ws {
		switch ws[i].Kind {
		case "service":
			ws[i].Own = id.OwnsService(ws[i].ID)
		case "container":
			ws[i].Own = id.OwnsContainer(ws[i].ID)
		}
	}
	// The services and the containers of a swarm are marked apart, so a Compose project is not taken for a stack of the swarm.
	for i := range ws {
		ws[i].OwnStack = ws[i].Stack != "" && holdsOwn(ws, ws[i].Stack, false)
	}
	return ws
}

// RunsInStack says whether the stack of that name in the environment is the one TierPlan runs in, from what the environment's
// caches hold. Nothing is read for a name that is neither the own swarm stack nor the own Compose project.
func (s *Service) RunsInStack(ctx context.Context, envID, stack string) (bool, error) {
	if s.Self == nil || stack == "" {
		return false, nil
	}
	if id := s.Self.Identity(); stack != id.StackNamespace && stack != id.ComposeProject {
		return false, nil
	}
	swarm, err := s.isSwarm(ctx, envID)
	if err != nil {
		return false, err
	}
	ws, err := s.Workloads(ctx, envID)
	if err != nil {
		return false, err
	}
	return holdsOwn(ws, stack, swarm), nil
}

// MarkedServiceWorkloads is ServiceWorkloads with TierPlan's own service and stack marked. rows are all the services of the
// environment: the stack of the own service is known only from the row of that service.
func (s *Service) MarkedServiceWorkloads(rows []dockerx.ServiceRow) []Workload {
	return s.markOwn(ServiceWorkloads(rows))
}

// containerWorkloads is ContainerWorkloads with TierPlan's own container marked.
func (s *Service) containerWorkloads(ctx context.Context, envID string, agg envs.Aggregate) []Workload {
	return s.markOwn(ContainerWorkloads(agg, s.textFunc(ctx, envID, agg)))
}

// ServiceVerdicts judges every checkable service of rows by the check stored for its tag under the
// credential the environment resolves for it (D-19), keyed by service ID. The agent service and the job
// modes are not in the answer. A multi-platform image is judged platform by platform (D-02): the
// platforms of the index a service runs come from memory, else from one read of that index by digest
// from its registry, at most one for each distinct running digest. Nothing else is sent to a registry.
func (s *Service) ServiceVerdicts(ctx context.Context, envID string, rows []dockerx.ServiceRow) (map[string]Verdict, error) {
	return s.judge(ctx, envID, s.withPlatforms(ctx, envID, s.MarkedServiceWorkloads(rows)))
}

// judge matches the stored checks to the workloads and judges each, keyed by workload ID. The verdicts are live: a workload with
// an update running reads updating, and one an update is offered for reads busy while the environment's lock is held by another
// operation.
func (s *Service) judge(ctx context.Context, envID string, ws []Workload) (map[string]Verdict, error) {
	return s.judgeWith(ctx, envID, ws, true)
}

// noLiveKey marks a context under which verdicts leave out what is happening now.
type noLiveKey struct{}

// WithoutLiveState returns a context under which the verdicts of a Service say only what the checks found: no workload reads
// updating, queued or busy. A bulk update judges its items at their turn under it (plan 12-30): it holds the environment's lock and has
// every item queued, so the live state would hide what the check found (a failed check, a version that failed before) behind the
// bulk update's own queue.
func WithoutLiveState(ctx context.Context) context.Context {
	return context.WithValue(ctx, noLiveKey{}, true)
}

// liveState is what is happening on an environment now, read once for a set of verdicts: the holder of its operation lock and the
// image updates that run. A run list that cannot be read leaves no workload updating: the badge then shows what the check found.
func (s *Service) liveState(ctx context.Context, envID string) (*stackops.Holder, []Run) {
	var holder *stackops.Holder
	if s.Locks != nil {
		if h, held := s.Locks.Held(envID); held {
			holder = &h
		}
	}
	var runs []Run
	if s.UpdateRuns != nil {
		if r, err := s.UpdateRuns.Running(ctx, envID); err == nil {
			runs = r
		}
	}
	return holder, runs
}

// runningJob is the job of the image update that is running for w: a run of the service or container itself, or of the stack it
// belongs to. Empty when none is.
func runningJob(runs []Run, w Workload) string { return jobOfRun(runs, w, RunRunning) }

// queuedJob is the job of the bulk update w waits in: a run in state queued for the service or container itself, or for the stack
// it belongs to. Empty when none is.
func queuedJob(runs []Run, w Workload) string { return jobOfRun(runs, w, RunQueued) }

// jobOfRun is the job of the first run in state st that is about w.
func jobOfRun(runs []Run, w Workload, st RunState) string {
	name := strings.TrimPrefix(w.Name, "/")
	for _, r := range runs {
		if r.JobID == "" || r.State != st {
			continue
		}
		switch {
		case r.Kind == "stack" && w.Stack != "" && r.Workload == w.Stack:
			return r.JobID
		case r.Kind == w.Kind && r.Workload == name:
			return r.JobID
		}
	}
	return ""
}

// judgeWith is judge with the live state left out when live is false: the verdicts then say only what the checks found, which is
// what a count of updates needs.
func (s *Service) judgeWith(ctx context.Context, envID string, ws []Workload, live bool) (map[string]Verdict, error) {
	creds := map[hostRepo]string{}
	keyOf := make([]Key, len(ws))
	var keys []Key
	for i, w := range ws {
		if !w.Checkable() {
			continue
		}
		hr := hostRepo{w.Ref.Domain, w.Ref.Path}
		id, ok := creds[hr]
		if !ok {
			var err error
			if id, err = s.Resolver.CredentialFor(ctx, envID, w.Ref); err != nil {
				return nil, fmt.Errorf("choose the registry credential for %s: %w", w.Ref.Repo(), err)
			}
			creds[hr] = id
		}
		keyOf[i] = Key{Host: hr.host, Repo: hr.repo, Tag: w.Ref.Tag, CredID: id}
		keys = append(keys, keyOf[i])
	}
	stored, err := s.Store.Checks(ctx, keys)
	if err != nil {
		return nil, err
	}
	now, stale := s.now(), s.staleAfter(envID)
	var nextCheck time.Time
	if s.NextCheck != nil {
		if at, ok := s.NextCheck(envID); ok {
			nextCheck = at
		}
	}
	var held Ignores
	if s.Ignores != nil {
		if held, err = s.Ignores.List(ctx, envID); err != nil {
			return nil, err
		}
	}
	var failures map[string]Failure
	if s.Failures != nil {
		if failures, err = s.Failures.ForEnv(ctx, envID); err != nil {
			return nil, err
		}
	}
	var holder *stackops.Holder
	var running []Run
	if live && ctx.Value(noLiveKey{}) == nil {
		holder, running = s.liveState(ctx, envID)
	}
	out := make(map[string]Verdict, len(ws))
	runs := map[runKey]runRead{}
	for i, w := range ws {
		w.EnvID = envID
		var chk *Check
		if c, ok := stored[keyOf[i]]; ok && w.Checkable() {
			chk = &c
		}
		in := JudgeInput{Workload: w, Check: chk, Now: now, StaleAfter: stale, NextCheckAt: nextCheck}
		remote := ""
		if chk != nil {
			remote = chk.Digest
		}
		in.Ignore = held.Match(w, remote)
		in.Holder, in.RunningJob, in.QueuedJob = holder, runningJob(running, w), queuedJob(running, w)
		if f, ok := failures[FailureKey(w.Kind, strings.TrimPrefix(w.Name, "/"))]; ok {
			in.Failure = &f
		}
		if chk != nil {
			in.RunPlatforms, in.RunIndexGone = s.runPlatforms(ctx, envID, w, chk, runs)
		}
		v := Judge(in)
		if v.Failure != nil {
			v.FailureJob = s.failureJob(ctx, v.Failure.RunID)
		}
		out[w.ID] = v
	}
	return out, nil
}

// failureJob is the job of the update run that failed, empty when it cannot be told. The hub forgets old jobs, so the ID is only a
// way to the console while it is kept.
func (s *Service) failureJob(ctx context.Context, runID string) string {
	if s.UpdateRuns == nil || runID == "" {
		return ""
	}
	run, err := s.UpdateRuns.Get(ctx, runID)
	if err != nil {
		return ""
	}
	return run.JobID
}

// ContainerJudgement is what is known about the image of each container of an environment: its verdict
// and the workload the verdict is for, keyed by container ID.
type ContainerJudgement struct {
	Verdicts  map[string]Verdict
	Workloads map[string]Workload
}

// ContainerVerdicts judges the image of every container of agg (not the TierPlan agent's or the update
// helper's), by the check stored for the tag it was created from, under the credential the environment resolves
// for it. It reads the digest a container runs from the repo digests of its image on its own node, never from the image
// ID (D-02, RESEARCH Pitfall 1). A container whose list row shows an image ID is named by a bounded
// inspect, or reads not_checked (RESEARCH Pitfall 7). Nothing is sent to a registry but, as for a
// service, the read of an index a workload still runs.
func (s *Service) ContainerVerdicts(ctx context.Context, envID string, agg envs.Aggregate) (map[string]Verdict, error) {
	j, err := s.ContainerJudgements(ctx, envID, agg)
	return j.Verdicts, err
}

// ContainerJudgements is ContainerVerdicts with the workload each verdict is for, which names the image
// that is followed.
func (s *Service) ContainerJudgements(ctx context.Context, envID string, agg envs.Aggregate) (ContainerJudgement, error) {
	return s.containerJudgements(ctx, envID, agg, true)
}

// containerJudgements is ContainerJudgements with the live state left out when live is false.
func (s *Service) containerJudgements(ctx context.Context, envID string, agg envs.Aggregate, live bool) (ContainerJudgement, error) {
	ws := s.containerWorkloads(ctx, envID, agg)
	verdicts, err := s.judgeWith(ctx, envID, ws, live)
	if err != nil {
		return ContainerJudgement{}, err
	}
	byID := make(map[string]Workload, len(ws))
	for _, w := range ws {
		w.EnvID = envID
		byID[w.ID] = w
	}
	return ContainerJudgement{Verdicts: verdicts, Workloads: byID}, nil
}

// Tally is what the verdicts of an environment's services and containers add up to.
type Tally struct {
	// Available is how many have an update available, Failed how many could not be checked and
	// NotChecked how many have not been checked yet.
	Available, Failed, NotChecked int
	// CheckedAt is the newest time any of them was checked, whatever came of it; zero when none was.
	CheckedAt time.Time
}

// Count is how many things in the environment have an update available: its swarm services, and its
// containers that are not task containers (a task's update is its service's). It counts verdicts, so a
// rebuild of a platform nobody runs, a skipped version or an ignored image is not counted (IMG-05). The verdicts are the
// checks' own, not the live ones: an update that is running or an operation that holds the lock does not make an update vanish
// from the count.
func (s *Service) Count(ctx context.Context, envID string) (int, error) {
	t, err := s.Tally(ctx, envID)
	return t.Available, err
}

// Tally adds up the verdicts Count counts: the same services and containers, judged the same way.
func (s *Service) Tally(ctx context.Context, envID string) (Tally, error) {
	var t Tally
	if s.Aggregator == nil {
		return t, errors.New("updates: no aggregator to read the containers with")
	}
	agg, _, err := s.Aggregator.Snapshot(ctx, envID)
	if err != nil {
		return t, err
	}
	add := func(v Verdict) {
		switch v.State {
		case StateUpdateAvailable:
			t.Available++
		case StateCheckFailed:
			t.Failed++
		case StateNotChecked:
			t.NotChecked++
		}
		if v.CheckedAt.After(t.CheckedAt) {
			t.CheckedAt = v.CheckedAt
		}
	}
	if agg.Counts.Services != nil && s.Clusters != nil {
		st, err := s.Clusters.State(ctx, envID)
		if err != nil && st.FetchedAt.IsZero() {
			return Tally{}, err
		}
		verdicts, err := s.judgeWith(ctx, envID, s.withPlatforms(ctx, envID, s.MarkedServiceWorkloads(st.Read.Services)), false)
		if err != nil {
			return Tally{}, err
		}
		for _, v := range verdicts {
			add(v)
		}
	}
	j, err := s.containerJudgements(ctx, envID, agg, false)
	if err != nil {
		return Tally{}, err
	}
	for id, v := range j.Verdicts {
		if !j.Workloads[id].Task {
			add(v)
		}
	}
	return t, nil
}

// WorkloadVerdict is the verdict of one workload with the workload it is for.
type WorkloadVerdict struct {
	Workload Workload
	Verdict  Verdict
}

// Coverage is how much of an environment's checkable workloads the checks have covered, which is what an
// honest "no updates" needs (UI-SPEC "Honest empty states").
type Coverage struct {
	// Checkable is how many workloads have a tag the registry can be asked about. Checked is how many of
	// them have been checked, whatever came of it, Failed how many read check_failed and NeverChecked how
	// many read not_checked.
	Checkable, Checked, Failed, NeverChecked int
	// LastCheckedAt is the newest check of any of them, zero when none was checked.
	LastCheckedAt time.Time
	// NextCheckAt is when the schedule checks the environment next, nil when it will not.
	NextCheckAt *time.Time
}

// EnvVerdicts judges every checkable workload of the environment: its swarm services, and its containers
// that are not task containers (a task follows its service), sorted by kind and then name. The verdicts are
// the live ones, so a workload with an update running reads updating and one under another operation's lock
// reads busy. Coverage adds up how far the checks reach. A workload that cannot be checked (pinned in its
// file, built locally) is in neither.
func (s *Service) EnvVerdicts(ctx context.Context, envID string) ([]WorkloadVerdict, Coverage, error) {
	var cov Coverage
	if s.Aggregator == nil {
		return nil, cov, errors.New("updates: no aggregator to read the containers with")
	}
	agg, _, err := s.Aggregator.Snapshot(ctx, envID)
	if err != nil {
		return nil, cov, err
	}
	var out []WorkloadVerdict
	if agg.Counts.Services != nil && s.Clusters != nil {
		st, err := s.Clusters.State(ctx, envID)
		if err != nil && st.FetchedAt.IsZero() {
			return nil, cov, err
		}
		ws := s.withPlatforms(ctx, envID, s.MarkedServiceWorkloads(st.Read.Services))
		verdicts, err := s.judge(ctx, envID, ws)
		if err != nil {
			return nil, cov, err
		}
		for _, w := range ws {
			if v, ok := verdicts[w.ID]; ok && w.Checkable() {
				w.EnvID = envID
				out = append(out, WorkloadVerdict{Workload: w, Verdict: v})
			}
		}
	}
	j, err := s.ContainerJudgements(ctx, envID, agg)
	if err != nil {
		return nil, cov, err
	}
	for id, w := range j.Workloads {
		if w.Task || !w.Checkable() {
			continue
		}
		if v, ok := j.Verdicts[id]; ok {
			out = append(out, WorkloadVerdict{Workload: w, Verdict: v})
		}
	}
	slices.SortFunc(out, func(a, b WorkloadVerdict) int {
		return cmp.Or(strings.Compare(a.Workload.Kind, b.Workload.Kind),
			strings.Compare(strings.TrimPrefix(a.Workload.Name, "/"), strings.TrimPrefix(b.Workload.Name, "/")),
			strings.Compare(a.Workload.ID, b.Workload.ID))
	})
	for _, wv := range out {
		cov.Checkable++
		v := wv.Verdict
		if !v.CheckedAt.IsZero() {
			cov.Checked++
		}
		switch v.State {
		case StateCheckFailed:
			cov.Failed++
		case StateNotChecked:
			cov.NeverChecked++
		}
		if v.CheckedAt.After(cov.LastCheckedAt) {
			cov.LastCheckedAt = v.CheckedAt
		}
	}
	if s.NextCheck != nil {
		if at, ok := s.NextCheck(envID); ok {
			cov.NextCheckAt = &at
		}
	}
	return out, cov, nil
}

// ServiceVerdict is the verdict of one service of a stack with the workload it is for, which names the image
// that is followed.
type ServiceVerdict struct {
	Verdict  Verdict
	Workload Workload
}

// StackVerdicts judges the images of every stack of the environment and rolls each up (UI-SPEC "Stack
// aggregate"). The first answer is the aggregate by stack name: the swarm namespace or the Compose project. The
// second is the verdict of each service of each stack, keyed by stack name and then by swarm service ID (a
// swarm) or Compose service name (a standalone host): a standalone service's containers run one image, so its
// verdict is that of the one among them that needs a look most, and a service counts once however many
// containers it has. A task container is its service's and counts there. The stack aggregate is the roll-up of
// the services' verdicts, so a workload that cannot be checked only explains a stack that has nothing else.
func (s *Service) StackVerdicts(ctx context.Context, envID string) (map[string]StackVerdict, map[string]map[string]ServiceVerdict, error) {
	if s.Aggregator == nil {
		return nil, nil, errors.New("updates: no aggregator to read the containers with")
	}
	agg, _, err := s.Aggregator.Snapshot(ctx, envID)
	if err != nil {
		return nil, nil, err
	}
	perService := map[string]map[string]ServiceVerdict{}
	put := func(stack, service string, v ServiceVerdict) {
		if perService[stack] == nil {
			perService[stack] = map[string]ServiceVerdict{}
		}
		perService[stack][service] = v
	}
	if agg.Counts.Services != nil && s.Clusters != nil {
		st, err := s.Clusters.State(ctx, envID)
		if err != nil && st.FetchedAt.IsZero() {
			return nil, nil, err
		}
		ws := s.withPlatforms(ctx, envID, s.MarkedServiceWorkloads(st.Read.Services))
		verdicts, err := s.judge(ctx, envID, ws)
		if err != nil {
			return nil, nil, err
		}
		for _, w := range ws {
			if v, ok := verdicts[w.ID]; ok && w.Stack != "" {
				w.EnvID = envID
				put(w.Stack, w.ID, ServiceVerdict{Verdict: v, Workload: w})
			}
		}
	}
	j, err := s.ContainerJudgements(ctx, envID, agg)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]string, 0, len(j.Workloads))
	for id := range j.Workloads {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	type stackService struct{ stack, service string }
	group := map[stackService][]ServiceVerdict{}
	for _, id := range ids {
		w := j.Workloads[id]
		service := w.Labels[stacks.LabelComposeService]
		if w.Task || w.Stack == "" || service == "" {
			continue
		}
		k := stackService{w.Stack, service}
		group[k] = append(group[k], ServiceVerdict{Verdict: j.Verdicts[id], Workload: w})
	}
	for k, vs := range group {
		best := vs[0]
		for _, v := range vs[1:] {
			if rankOf(v.Verdict.State) < rankOf(best.Verdict.State) {
				best = v
			}
		}
		// Whichever container stands for the service, the service is TierPlan's own when one of them is.
		best.Workload.Own = slices.ContainsFunc(vs, func(v ServiceVerdict) bool { return v.Workload.Own })
		put(k.stack, k.service, best)
	}
	out := make(map[string]StackVerdict, len(perService))
	for stack, services := range perService {
		vs := make([]Verdict, 0, len(services))
		for _, v := range services {
			vs = append(vs, v.Verdict)
		}
		out[stack] = Aggregate(vs)
	}
	return out, perService, nil
}

// withPlatforms fills the platforms of the workloads from the nodes their tasks run on. An environment
// whose nodes cannot be read leaves them empty.
func (s *Service) withPlatforms(ctx context.Context, envID string, ws []Workload) []Workload {
	if s.Aggregator == nil {
		return ws
	}
	agg, _, err := s.Aggregator.Snapshot(ctx, envID)
	if err != nil {
		return ws
	}
	return WithPlatforms(ws, agg)
}

// runRead is what one read of a running index answered, kept for the rest of the call.
type runRead struct {
	platforms map[string]string
	gone      bool
}

// runPlatforms reads the platforms of the index w runs, only when they decide the verdict: the stored
// check is an index with platforms, the workload's platforms are known, and the tag points at another
// digest than the one it runs. A read that fails leaves the platforms nil, which Judge reads as a
// change. Reads are remembered in runs, so a digest many services run is asked about once.
func (s *Service) runPlatforms(ctx context.Context, envID string, w Workload, chk *Check, runs map[runKey]runRead) (map[string]string, bool) {
	if chk.SuccessAt.IsZero() || chk.Error != "" && chk.CheckedAt.After(chk.SuccessAt) {
		return nil, false // Judge answers from the failure, or has no answer, before it compares digests
	}
	if !chk.Index || len(chk.Platforms) == 0 || len(w.Platforms) == 0 || w.RunningDigest == "" || chk.Digest == w.RunningDigest || s.Checker == nil {
		return nil, false
	}
	k := keyOf(w.Ref, w.RunningDigest)
	r, ok := runs[k]
	if !ok {
		p, err := s.Runs.Platforms(ctx, s.Checker.Heads, envID, w.Ref, w.RunningDigest)
		r = runRead{platforms: p, gone: errors.Is(err, ErrIndexGone)}
		runs[k] = r
	}
	return r.platforms, r.gone
}

// Find judges the one service or container of an environment that kind and name name, as the lists do. found is
// false when the environment has no such workload. A container is named without a leading slash. A container name that more than
// one node holds answers the first of them: Find is for reading, and an update goes through findForUpdate.
func (s *Service) Find(ctx context.Context, envID, kind, name string) (ServiceVerdict, bool, error) {
	return s.find(ctx, envID, kind, name, false)
}

// findForUpdate is Find for an update, which acts on what it finds: a container name that more than one node holds is refused with a
// *NotUpdatableError (NotUpdatableAmbiguousName) instead of answering one of them.
func (s *Service) findForUpdate(ctx context.Context, envID, kind, name string) (ServiceVerdict, bool, error) {
	return s.find(ctx, envID, kind, name, true)
}

func (s *Service) find(ctx context.Context, envID, kind, name string, unique bool) (ServiceVerdict, bool, error) {
	ws, err := s.Workloads(ctx, envID)
	if err != nil {
		return ServiceVerdict{}, false, err
	}
	name = strings.TrimPrefix(name, "/")
	if unique && kind == "container" {
		if _, _, err := containerNamed(ws, name); err != nil {
			return ServiceVerdict{}, false, err
		}
	}
	for _, w := range ws {
		if w.Kind != kind || strings.TrimPrefix(w.Name, "/") != name {
			continue
		}
		if w.Kind == "service" {
			w = s.withPlatforms(ctx, envID, []Workload{w})[0]
		}
		verdicts, err := s.judge(ctx, envID, []Workload{w})
		if err != nil {
			return ServiceVerdict{}, false, err
		}
		v, ok := verdicts[w.ID]
		if !ok {
			return ServiceVerdict{}, false, nil
		}
		return ServiceVerdict{Verdict: v, Workload: w}, true, nil
	}
	return ServiceVerdict{}, false, nil
}

// Workloads are the workloads of the environment's services and containers, with the environment set: what
// a check asks the registries about. An environment whose swarm cannot be read is an error; one whose
// containers cannot be read is an error unless it is a swarm, which the services still answer for.
func (s *Service) Workloads(ctx context.Context, envID string) ([]Workload, error) {
	var ws []Workload
	swarm, err := s.isSwarm(ctx, envID)
	if err != nil {
		return nil, err
	}
	if swarm {
		st, err := s.Clusters.State(ctx, envID)
		if err != nil {
			return nil, err
		}
		ws = s.MarkedServiceWorkloads(st.Read.Services)
	}
	if s.Aggregator != nil {
		agg, _, err := s.Aggregator.Snapshot(ctx, envID)
		switch {
		case err == nil:
			ws = append(ws, s.containerWorkloads(ctx, envID, agg)...)
		case !swarm:
			return nil, err
		}
	}
	for i := range ws {
		ws[i].EnvID = envID
	}
	return ws, nil
}

// isSwarm says whether the environment is a swarm. A Service without Clusters reads none.
func (s *Service) isSwarm(ctx context.Context, envID string) (bool, error) {
	if s.Clusters == nil {
		return false, nil
	}
	return s.Clusters.IsSwarm(ctx, envID)
}

// LastChecked is when the newest check of an image the environment runs was made, whatever came of it, and
// the zero time when none of them was checked yet. It reads the stored checks of the keys its workloads
// are judged by, so it asks no registry.
func (s *Service) LastChecked(ctx context.Context, envID string) (time.Time, error) {
	if s.Store == nil || s.Resolver == nil {
		return time.Time{}, errors.New("updates: the service has no store or resolver to read checks with")
	}
	ws, err := s.Workloads(ctx, envID)
	if err != nil {
		return time.Time{}, err
	}
	creds := map[hostRepo]string{}
	seen := map[Key]bool{}
	var keys []Key
	for _, w := range ws {
		if !w.Checkable() {
			continue
		}
		hr := hostRepo{w.Ref.Domain, w.Ref.Path}
		id, ok := creds[hr]
		if !ok {
			if id, err = s.Resolver.CredentialFor(ctx, envID, w.Ref); err != nil {
				return time.Time{}, fmt.Errorf("choose the registry credential for %s: %w", w.Ref.Repo(), err)
			}
			creds[hr] = id
		}
		k := Key{Host: hr.host, Repo: hr.repo, Tag: w.Ref.Tag, CredID: id}
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	stored, err := s.Store.Checks(ctx, keys)
	if err != nil {
		return time.Time{}, err
	}
	var newest time.Time
	for _, c := range stored {
		if c.CheckedAt.After(newest) {
			newest = c.CheckedAt
		}
	}
	return newest, nil
}

// CheckNow asks the registries about the images of the environment's services and containers now and
// stores the answers. A container and a service of one image are one request.
func (s *Service) CheckNow(ctx context.Context, envID string) (CheckResult, error) {
	ws, err := s.Workloads(ctx, envID)
	if err != nil {
		return CheckResult{}, err
	}
	return s.Checker.CheckEnv(ctx, envID, ws)
}

// CheckFleet asks the registries about the images of the given workloads of several environments now, as a person asked for
// it, and stores the answers: one request for each distinct image across all of them, and a key checked a moment ago by someone
// else is joined, not asked again. The result holds one CheckResult for each environment named. The workloads are
// the ones Workloads gives, keyed by environment ID.
func (s *Service) CheckFleet(ctx context.Context, workloads map[string][]Workload) (map[string]CheckResult, error) {
	ids := make([]string, 0, len(workloads))
	for id := range workloads {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return s.Checker.CheckFleet(ctx, ids, workloads, true)
}
