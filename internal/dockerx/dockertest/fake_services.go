// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/types/swarm"
)

var _ = registerFakeHandler((*Fake).serveServiceInspect)
var _ = registerFakeHandler((*Fake).serveServiceUpdate)
var _ = registerFakeHandler((*Fake).serveServiceCreate)
var _ = registerFakeHandler((*Fake).serveServiceRemove)

// FakeServiceUpdate is one update the fake daemon accepted: the service it was for, the
// version and query it came with, the X-Registry-Auth header and the spec it carried.
type FakeServiceUpdate struct {
	ServiceID string
	Version   string
	Query     url.Values
	Auth      string
	Spec      swarm.ServiceSpec
	// Raw is the body as it was sent, with what the decoding into Spec drops.
	Raw []byte
}

// FakeServiceCreate is one service create the fake daemon accepted: the query and the
// X-Registry-Auth header it came with and the spec it carried.
type FakeServiceCreate struct {
	Query url.Values
	Auth  string
	Spec  swarm.ServiceSpec
}

// fakeServiceState is what accepted updates left a service with: its version, its spec, the
// spec before the last update and the update status a rollback left.
type fakeServiceState struct {
	version  uint64
	spec     swarm.ServiceSpec
	previous *swarm.ServiceSpec
	// noPrevious is set when the service has no previous spec any more: the swarm's own rollback takes it.
	noPrevious bool
	// updateState and updateMessage are the UpdateStatus a rollback started, empty for none, and updateAt the time it carries.
	updateState, updateMessage string
	updateAt                   time.Time
}

// rollbackMessage is the message a manager gives the update status of a rollback an operator
// asked for.
const rollbackMessage = "manually requested rollback"

// previousSpecRefusal is what a manager answers a rollback of a service that has never been
// updated.
const previousSpecRefusal = "service does not have a previous spec"

// outOfSequenceRefusal is the message a real manager gives an update whose version is
// not the service's current one (RESEARCH E8).
const outOfSequenceRefusal = "rpc error: code = Unknown desc = update out of sequence"

var (
	servicePath       = regexp.MustCompile(`^/services/([^/]+)$`)
	serviceUpdatePath = regexp.MustCompile(`^/services/([^/]+)/update$`)
)

// withServices returns c with each service the daemon accepted an update for showing the
// spec and version that update left. A replicated service's task counts follow its new
// replica count at once, where a real swarm converges over seconds. The slice is copied,
// so the Fake's own configuration is not touched.
func (c FakeConfig) withServices(state map[string]fakeServiceState) FakeConfig {
	if len(state) == 0 {
		return c
	}
	rows := slices.Clone(c.ServiceRows)
	for i, fs := range rows {
		st, ok := state[fs.ID]
		if !ok {
			continue
		}
		spec := st.spec
		fs.Spec, fs.Version = &spec, st.version
		if st.previous != nil {
			prev := *st.previous
			fs.PreviousSpec = &prev
		} else if st.noPrevious {
			fs.PreviousSpec = nil
		}
		if st.updateState != "" {
			fs.UpdateState, fs.UpdateMessage = st.updateState, st.updateMessage
			// The time is the start of every state and the end of a finished one.
			fs.UpdateStartedAt = st.updateAt
			if st.updateState == "rollback_completed" {
				fs.UpdateCompletedAt = st.updateAt
			}
		}
		if r := spec.Mode.Replicated; r != nil && r.Replicas != nil {
			fs.Desired, fs.Running = *r.Replicas, *r.Replicas
		}
		rows[i] = fs
	}
	c.ServiceRows = rows
	return c
}

// virtualIPs gives the listed service s its endpoint's virtual IPs: the networks ServiceVIPNetworks
// names for it, else the ones the row set itself (FakeService.VirtualIPs), else one per network its
// current spec names, as a manager does for a service in virtual-IP mode. The ID of a network a
// spec names by name is the daemon's.
func (c FakeConfig) virtualIPs(fs FakeService, s *swarm.Service) {
	ids, ok := c.ServiceVIPNetworks[fs.Name]
	if !ok {
		ids, ok = c.ServiceVIPNetworks[fs.ID]
	}
	if ok {
		s.Endpoint.VirtualIPs = nil
	} else if len(fs.VirtualIPs) > 0 {
		return
	} else {
		for _, a := range s.Spec.TaskTemplate.Networks {
			id := a.Target
			if n, found := c.resolveNetwork(id); found {
				id = n.ID
			}
			if id != "" {
				ids = append(ids, id)
			}
		}
	}
	for _, id := range ids {
		if !slices.ContainsFunc(s.Endpoint.VirtualIPs, func(v swarm.EndpointVirtualIP) bool { return v.NetworkID == id }) {
			s.Endpoint.VirtualIPs = append(s.Endpoint.VirtualIPs, swarm.EndpointVirtualIP{NetworkID: id})
		}
	}
}

// resolveService finds a service by its ID or its name.
func (c FakeConfig) resolveService(ref string) (FakeService, bool) {
	for _, fs := range c.ServiceRows {
		if fs.ID == ref {
			return fs, true
		}
	}
	for _, fs := range c.ServiceRows {
		if fs.Name == ref {
			return fs, true
		}
	}
	return FakeService{}, false
}

// clusterRefused answers the refusals a node that is not a manager, or whose swarm lost
// quorum, gives a cluster question, and reports whether it did.
func clusterRefused(w http.ResponseWriter, cfg FakeConfig) bool {
	if !cfg.swarmManager() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"message": workerRefusal})
		return true
	}
	if cfg.QuorumLost {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": quorumRefusal})
		return true
	}
	return false
}

// serveServiceInspect answers GET /services/{id}, by ID or by name. A service the swarm
// does not know is the 404 a real manager gives.
func (f *Fake) serveServiceInspect(w http.ResponseWriter, r *http.Request, p string, cfg FakeConfig) bool {
	if r.Method != http.MethodGet {
		return false
	}
	m := servicePath.FindStringSubmatch(p)
	if m == nil {
		return false
	}
	if clusterRefused(w, cfg) {
		return true
	}
	fs, ok := cfg.resolveService(m[1])
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "service " + m[1] + " not found"})
		return true
	}
	for _, s := range cfg.serviceList(true) {
		if s.ID == fs.ID {
			writeJSON(w, http.StatusOK, s)
			return true
		}
	}
	return true
}

// serveServiceUpdate answers POST /services/{id}/update. An unknown service is the 404 a
// real manager gives, a version that is not the service's current one the 500 "update out
// of sequence". Otherwise the spec in the body becomes the service's, its version goes up
// by one and the update is kept for ServiceUpdates. The write is recorded whatever the
// answer.
func (f *Fake) serveServiceUpdate(w http.ResponseWriter, r *http.Request, p string, cfg FakeConfig) bool {
	if r.Method != http.MethodPost {
		return false
	}
	m := serviceUpdatePath.FindStringSubmatch(p)
	if m == nil {
		return false
	}
	f.recordWrite(r)
	defer f.beginWrite(cfg.WriteDelay)()
	// A held write is judged against the service as it is when the hold ends, as a real
	// manager judges the version when it gets to the update.
	cfg = f.config()
	if (cfg.DropWrites || cfg.DropServiceWrites) && dropConnection(w) {
		return true
	}
	if cfg.PolicyDeny {
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "agent_policy_denied: " + r.Method + " " + r.URL.Path})
		return true
	}
	if cfg.WriteError != "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": cfg.WriteError})
		return true
	}
	if clusterRefused(w, cfg) {
		return true
	}
	fs, ok := cfg.resolveService(m[1])
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "service " + m[1] + " not found"})
		return true
	}
	f.mu.Lock()
	taken, lost := f.svcLost[fs.ID]
	f.mu.Unlock()
	if lost && !taken && dropConnection(w) {
		return true
	}
	raw, err := io.ReadAll(r.Body)
	var spec swarm.ServiceSpec
	if err == nil {
		err = json.NewDecoder(bytes.NewReader(raw)).Decode(&spec)
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "invalid request body: " + err.Error()})
		return true
	}
	current := max(fs.Version, 1)
	q := r.URL.Query()
	if q.Get("version") != strconv.FormatUint(current, 10) {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": outOfSequenceRefusal})
		return true
	}
	if fs.UpdateError != "" && q.Get("rollback") != "previous" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": fs.UpdateError})
		return true
	}
	f.mu.Lock()
	refused := f.svcRefuse[fs.ID]
	f.mu.Unlock()
	if refused != "" && q.Get("rollback") != "previous" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": refused})
		return true
	}
	var now swarm.ServiceSpec
	for _, s := range cfg.serviceList(false) {
		if s.ID == fs.ID {
			now = s.Spec
		}
	}
	stored := spec
	if cfg.NetworkTargetsByID {
		stored.TaskTemplate.Networks = cfg.networkTargetsByID(spec.TaskTemplate.Networks)
	}
	next := fakeServiceState{version: current + 1, spec: stored, previous: &now}
	if q.Get("rollback") == "previous" {
		// A rollback ignores the spec in the body: the previous spec becomes the service's and
		// the one it replaces becomes the previous one, so a second rollback toggles back.
		switch {
		case fs.RollbackError != "":
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": fs.RollbackError})
			return true
		case fs.PreviousSpec == nil:
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": previousSpecRefusal})
			return true
		}
		next.spec = *fs.PreviousSpec
		next.updateState, next.updateMessage, next.updateAt = "rollback_started", rollbackMessage, time.Now()
	}
	f.mu.Lock()
	if f.svcState == nil {
		f.svcState = map[string]fakeServiceState{}
	}
	f.svcState[fs.ID] = next
	f.svcUpdates = append(f.svcUpdates, FakeServiceUpdate{
		ServiceID: fs.ID, Version: q.Get("version"), Query: q, Auth: r.Header.Get("X-Registry-Auth"), Spec: spec, Raw: raw,
	})
	f.mu.Unlock()
	f.serviceWritten(fs.ID)
	if lost && dropConnection(w) {
		return true
	}
	writeJSON(w, http.StatusOK, swarm.ServiceUpdateResponse{Warnings: fs.UpdateWarnings})
	return true
}

// RefuseServiceUpdates makes the service of that name refuse every update from now on with this message, as a swarm does a spec it
// will not take; "" takes the refusal away. A test uses it to refuse the write that puts a previous version back after the
// write of the new one was accepted.
func (f *Fake) RefuseServiceUpdates(service, message string) bool {
	fs, ok := f.config().resolveService(service)
	if !ok {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.svcRefuse == nil {
		f.svcRefuse = map[string]string{}
	}
	if message == "" {
		delete(f.svcRefuse, fs.ID)
	} else {
		f.svcRefuse[fs.ID] = message
	}
	return true
}

// LoseServiceUpdateAnswers makes every update of the service of that name end with a dropped connection from now on, so that
// the caller cannot tell what became of it. taken says that the swarm takes the update all the same, and lists it in
// ServiceUpdates; else nothing is changed, as when the request never arrives.
func (f *Fake) LoseServiceUpdateAnswers(service string, taken bool) bool {
	fs, ok := f.config().resolveService(service)
	if !ok {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.svcLost == nil {
		f.svcLost = map[string]bool{}
	}
	f.svcLost[fs.ID] = taken
	return true
}

// AnswerServiceUpdates undoes LoseServiceUpdateAnswers.
func (f *Fake) AnswerServiceUpdates(service string) bool {
	fs, ok := f.config().resolveService(service)
	if !ok {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.svcLost, fs.ID)
	return true
}

// RollBackService makes the swarm roll the service back by itself, as its own update_config failure action does: the previous spec
// becomes the service's, the service has no previous spec any more (a manual rollback, by the API, swaps the two instead), and its
// update status reads rollback_completed, stamped now. It answers false for a service never updated.
func (f *Fake) RollBackService(service string) bool {
	cfg := f.config()
	fs, ok := cfg.resolveService(service)
	if !ok || fs.PreviousSpec == nil {
		return false
	}
	f.mu.Lock()
	if f.svcState == nil {
		f.svcState = map[string]fakeServiceState{}
	}
	f.svcState[fs.ID] = fakeServiceState{
		version: max(fs.Version, 1) + 1, spec: *fs.PreviousSpec, noPrevious: true,
		updateState: "rollback_completed", updateMessage: "rollback completed", updateAt: time.Now(),
	}
	f.mu.Unlock()
	f.serviceWritten(fs.ID)
	return true
}

// ReplaceServiceSpec makes somebody else's write to the service of that name: the spec becomes this one and the version goes up by
// one, without the write being kept for ServiceUpdates. A test uses it to change a service between two writes of the code under
// test. It answers false for a service the swarm does not know.
func (f *Fake) ReplaceServiceSpec(service string, spec swarm.ServiceSpec) bool {
	cfg := f.config()
	fs, ok := cfg.resolveService(service)
	if !ok {
		return false
	}
	var now swarm.ServiceSpec
	for _, s := range cfg.serviceList(false) {
		if s.ID == fs.ID {
			now = s.Spec
		}
	}
	f.mu.Lock()
	if f.svcState == nil {
		f.svcState = map[string]fakeServiceState{}
	}
	f.svcState[fs.ID] = fakeServiceState{version: max(fs.Version, 1) + 1, spec: spec, previous: &now}
	f.mu.Unlock()
	f.serviceWritten(fs.ID)
	return true
}

// ServiceUpdates returns every service update the daemon accepted, in order.
func (f *Fake) ServiceUpdates() []FakeServiceUpdate {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.svcUpdates)
}

// BumpService makes the service look changed by somebody else: its version goes up by one
// without an update, so the next write that carries the old version is refused as out of
// sequence.
func (f *Fake) BumpService(ref string) bool {
	cfg := f.config()
	fs, ok := cfg.resolveService(ref)
	if !ok {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	st, had := f.svcState[fs.ID]
	if !had {
		spec := swarm.ServiceSpec{}
		for _, s := range cfg.serviceList(false) {
			if s.ID == fs.ID {
				spec = s.Spec
			}
		}
		st = fakeServiceState{version: max(fs.Version, 1), spec: spec}
	}
	st.version++
	if f.svcState == nil {
		f.svcState = map[string]fakeServiceState{}
	}
	f.svcState[fs.ID] = st
	return true
}

// withoutServices returns c without the services removed through the daemon. The slice is
// copied, so the Fake's own configuration is not touched.
func (c FakeConfig) withoutServices(gone map[string]bool) FakeConfig {
	if len(gone) == 0 {
		return c
	}
	kept := make([]FakeService, 0, len(c.ServiceRows))
	c.removedServices = map[string]bool{}
	for _, fs := range c.ServiceRows {
		if !gone[fs.ID] {
			kept = append(kept, fs)
			continue
		}
		c.removedServices[fs.ID], c.removedServices[fs.Name] = true, true
	}
	c.ServiceRows = kept
	return c
}

// removedService is a service that the filters of a task list name and that was removed through the daemon, with no
// service of that ID or name since.
func (c FakeConfig) removedService(rawFilters string) (string, bool) {
	var f map[string]map[string]bool
	if len(c.removedServices) == 0 || json.Unmarshal([]byte(rawFilters), &f) != nil {
		return "", false
	}
	for _, ref := range slices.Sorted(maps.Keys(f["service"])) {
		if _, there := c.resolveService(ref); !there && c.removedServices[ref] {
			return ref, true
		}
	}
	return "", false
}

// serveServiceRemove answers DELETE /services/{id}, by ID or by name. A service the swarm
// does not know is the 404 a real manager gives; otherwise it leaves every list. The write is
// recorded whatever the answer.
func (f *Fake) serveServiceRemove(w http.ResponseWriter, r *http.Request, p string, cfg FakeConfig) bool {
	if r.Method != http.MethodDelete {
		return false
	}
	m := servicePath.FindStringSubmatch(p)
	if m == nil {
		return false
	}
	f.recordWrite(r)
	defer f.beginWrite(cfg.WriteDelay)()
	cfg = f.config()
	if cfg.DropWrites && dropConnection(w) {
		return true
	}
	if cfg.PolicyDeny {
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "agent_policy_denied: " + r.Method + " " + r.URL.Path})
		return true
	}
	if cfg.WriteError != "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": cfg.WriteError})
		return true
	}
	if clusterRefused(w, cfg) {
		return true
	}
	fs, ok := cfg.resolveService(m[1])
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "service " + m[1] + " not found"})
		return true
	}
	f.mu.Lock()
	if msg, bad := f.svcRemoveErr[fs.Name]; bad {
		f.mu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": msg})
		return true
	}
	if f.svcGone == nil {
		f.svcGone = map[string]bool{}
	}
	f.svcGone[fs.ID] = true
	f.mu.Unlock()
	f.followServices()
	w.WriteHeader(http.StatusOK)
	return true
}

// withCreatedServices returns c with the services created through the daemon listed after its own.
// The slice is copied, so the Fake's own configuration is not touched.
func (c FakeConfig) withCreatedServices(created []FakeService) FakeConfig {
	if len(created) == 0 {
		return c
	}
	c.ServiceRows = append(slices.Clone(c.ServiceRows), created...)
	return c
}

// serveServiceCreate answers POST /services/create. It refuses a name a service already has with
// the 409 a real manager gives (RESEARCH E16) and the configured ServiceCreateError with a 400. An
// accepted create joins the lists at version 1 and is kept for ServiceCreates. The write is recorded
// whatever the answer.
func (f *Fake) serveServiceCreate(w http.ResponseWriter, r *http.Request, p string, cfg FakeConfig) bool {
	if r.Method != http.MethodPost || p != "/services/create" {
		return false
	}
	f.recordWrite(r)
	defer f.beginWrite(cfg.WriteDelay)()
	cfg = f.config()
	if (cfg.DropWrites || cfg.DropServiceWrites) && dropConnection(w) {
		return true
	}
	if cfg.PolicyDeny {
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "agent_policy_denied: " + r.Method + " " + r.URL.Path})
		return true
	}
	if cfg.WriteError != "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": cfg.WriteError})
		return true
	}
	if clusterRefused(w, cfg) {
		return true
	}
	var spec swarm.ServiceSpec
	if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "invalid request body: " + err.Error()})
		return true
	}
	for _, fs := range cfg.ServiceRows {
		if fs.Name == spec.Name {
			writeJSON(w, http.StatusConflict, map[string]string{
				"message": "rpc error: code = AlreadyExists desc = name conflicts with an existing object: service " + spec.Name + " already exists"})
			return true
		}
	}
	if cfg.ServiceCreateError != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": cfg.ServiceCreateError})
		return true
	}
	stored := spec
	if cfg.NetworkTargetsByID {
		stored.TaskTemplate.Networks = cfg.networkTargetsByID(spec.TaskTemplate.Networks)
	}
	row := FakeService{Name: spec.Name, Version: 1, Spec: &stored}
	switch {
	case spec.Mode.Global != nil:
		row.Mode = "global"
	case spec.Mode.ReplicatedJob != nil:
		row.Mode = "replicated-job"
	case spec.Mode.GlobalJob != nil:
		row.Mode = "global-job"
	default:
		row.Mode = "replicated"
		if rep := spec.Mode.Replicated; rep != nil && rep.Replicas != nil {
			row.Desired, row.Running = *rep.Replicas, *rep.Replicas
		}
	}
	q := r.URL.Query()
	f.mu.Lock()
	row.ID = fmt.Sprintf("svcnew%02d", len(f.svcCreated)+1)
	f.svcCreated = append(f.svcCreated, row)
	f.svcCreates = append(f.svcCreates, FakeServiceCreate{Query: q, Auth: r.Header.Get("X-Registry-Auth"), Spec: spec})
	f.mu.Unlock()
	writeJSON(w, http.StatusCreated, swarm.ServiceCreateResponse{ID: row.ID, Warnings: cfg.ServiceCreateWarnings})
	return true
}

// ServiceCreates returns every service create the daemon accepted, in order.
func (f *Fake) ServiceCreates() []FakeServiceCreate {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.svcCreates)
}

// labelFilter reads the "label" terms of a list request's filters query (a JSON map of term to
// values, as the engine client encodes it) and returns a test of a label set: every term must
// match, a "key=value" term on both, a bare "key" on the key alone. Without a label term it
// accepts everything, as a daemon does.
func labelFilter(rawFilters string) func(map[string]string) bool {
	var f map[string]map[string]bool
	if rawFilters == "" || json.Unmarshal([]byte(rawFilters), &f) != nil || len(f["label"]) == 0 {
		return func(map[string]string) bool { return true }
	}
	terms := f["label"]
	return func(labels map[string]string) bool {
		for term, on := range terms {
			if !on {
				continue
			}
			key, value, hasValue := strings.Cut(term, "=")
			got, ok := labels[key]
			if !ok || (hasValue && got != value) {
				return false
			}
		}
		return true
	}
}

// filterServicesByLabel keeps the services whose own labels pass the request's label filter.
func filterServicesByLabel(in []swarm.Service, rawFilters string) []swarm.Service {
	keep := labelFilter(rawFilters)
	out := make([]swarm.Service, 0, len(in))
	for _, s := range in {
		if keep(s.Spec.Labels) {
			out = append(out, s)
		}
	}
	return out
}

// SetServiceRemoveError makes the removal of the service of that name answer 500 with the message, as a manager does
// when it cannot remove one. It can be set while a test runs, so a service the test created through a deploy can be
// the one that refuses. An empty message lifts it.
func (f *Fake) SetServiceRemoveError(name, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if message == "" {
		delete(f.svcRemoveErr, name)
		return
	}
	if f.svcRemoveErr == nil {
		f.svcRemoveErr = map[string]string{}
	}
	f.svcRemoveErr[name] = message
}
