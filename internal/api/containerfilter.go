// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

// The labels the container list reads. They are the only labels that reach a
// browser, and only as the project, stack and service fields of a row (T-04-29).
const (
	labelProject = "com.docker.compose.project"
	labelStack   = "com.docker.stack.namespace"
	labelService = "com.docker.swarm.service.name"
	// labelAgent marks a TierPlan agent's own container (install.go labelPair).
	labelAgent = "tierplan.agent"
)

// The values of the status filter. Unhealthy is a health, the others are states.
const (
	statusRunning    = "running"
	statusExited     = "exited"
	statusPaused     = "paused"
	statusRestarting = "restarting"
	statusUnhealthy  = "unhealthy"
)

// stateDead is the state of a container the engine could not remove whole. No chip counts it.
const stateDead = "dead"

// containerStatuses are the values status= takes.
var containerStatuses = []string{statusRunning, statusExited, statusPaused, statusRestarting, statusUnhealthy}

// problemInvalidStatus is the 422 for a status value that is not one of the five.
const problemInvalidStatus = "invalid_status"

// StatusCountsBody is how many containers each chip of the list counts. A running
// container that is unhealthy is in both running and unhealthy.
type StatusCountsBody struct {
	Running    int `json:"running" doc:"Containers in state running"`
	Exited     int `json:"exited" doc:"Containers in state exited"`
	Paused     int `json:"paused" doc:"Containers in state paused"`
	Restarting int `json:"restarting" doc:"Containers in state restarting"`
	Unhealthy  int `json:"unhealthy" doc:"Containers whose health is unhealthy, whatever their state"`
}

// parseStatuses reads the comma list of status=. An empty list means no filter and
// an unknown value is a 422 (T-04-31).
func parseStatuses(raw string) ([]string, error) {
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if part == "" {
			continue
		}
		if !slices.Contains(containerStatuses, part) {
			return nil, httpx.Problem(http.StatusUnprocessableEntity, problemInvalidStatus,
				fmt.Sprintf("status %q is not one of %s.", part, strings.Join(containerStatuses, ", ")))
		}
		if !slices.Contains(out, part) {
			out = append(out, part)
		}
	}
	return out, nil
}

// hasStatus says whether the row counts under one status value.
func hasStatus(row envs.ContainerRow, status string) bool {
	if status == statusUnhealthy {
		return row.Health == dockerx.HealthUnhealthy
	}
	return row.State == status
}

// statusCounts counts the rows by status. It is called on the rows after the node
// filter and before the search and the status filter, so the numbers on the chips
// never shrink with what the caller typed.
func statusCounts(rows []envs.ContainerRow) StatusCountsBody {
	var c StatusCountsBody
	for _, r := range rows {
		switch r.State {
		case statusRunning:
			c.Running++
		case statusExited:
			c.Exited++
		case statusPaused:
			c.Paused++
		case statusRestarting:
			c.Restarting++
		}
		if r.Health == dockerx.HealthUnhealthy {
			c.Unhealthy++
		}
	}
	return c
}

// countStopped is how many of the rows are stopped and not TierPlan's own, the number "Select all stopped" shows.
// Stopped is exited or dead. A created container is left out: a deploy may be about to start it (D-18).
func countStopped(rows []envs.ContainerRow, isSelf func(string) bool) int {
	n := 0
	for _, r := range rows {
		if (r.State == statusExited || r.State == stateDead) && selfKindOf(isSelf(r.ID), r.Name, r.Labels) == "" {
			n++
		}
	}
	return n
}

// selfKindOf says whether a container is TierPlan's own server ("server"), one of
// its agents ("agent"), a task of its swarm ingress proxy or its standalone proxy
// container ("ingress"), a task of its virtual IP service ("ingress_vip"), the vulnerability scanner container
// its agent runs on a host ("scanner"), the update helper ("update_helper") or none of them (""). name is the
// container's name without its leading slash. A label can be set by anyone, so this only adds care in the UI; the
// action endpoint decides ownership again from a fresh inspect (T-04-32).
func selfKindOf(isSelf bool, name string, labels map[string]string) string {
	switch {
	case isSelf:
		return "server"
	case labels[labelAgent] == "true":
		return "agent"
	case isIngressTask(labels), isIngressStandalone(labels):
		return "ingress"
	case isKeepalivedTask(labels):
		return "ingress_vip"
	case isScanner(name, labels):
		return "scanner"
	case isUpdateHelper(name, labels):
		return ownUpdateHelper
	}
	return ""
}

// isScanner says whether a container is TierPlan's vulnerability scanner: the exact name the agent gives it
// (scanwire.ContainerName, here without its leading slash) and the role label with the scanner value together
// (D-20, SV-01), the same test the volume API makes of the scanner's volume (T-30-58). Anyone can set the label,
// on a container or through an image's LABEL, so the label alone, or the name alone, is a user's own container:
// it is neither marked, nor asked for a typed name, nor refused a shell. The action, network and shell paths
// decide from a fresh inspect, not from the list row. The scanner itself is given the own-container care: a
// typed name for a single action or a network change, a skip in a bulk, and no shell.
func isScanner(name string, labels map[string]string) bool {
	return name == scanwire.ContainerName && labels[scanwire.RoleLabel] == scanwire.RoleScanner
}

// isUpdateHelper says whether a container is TierPlan's update helper: the name prefix and the role label
// together (D-23, updatehelper.Is). The label alone is a user's to set, so it must not take a user's container out
// of a bulk action or refuse it a shell. Like the scanner, the helper gets the own-container care, and the action,
// network and shell paths decide it from a fresh inspect.
func isUpdateHelper(name string, labels map[string]string) bool {
	return updatehelper.Is(name, labels)
}

// isIngressStandalone says whether a container's labels are those of the standalone ingress proxy: the
// component label, the reserved compose project and the proxy's compose service (D-09, D-41). It is refused
// every write where a swarm task is only asked for a typed name, because a swarm replaces a stopped task and
// a standalone host has no orchestrator: a stop or a remove would keep ingress down until the next ensure
// pass. The component label alone is user-controlled, so a container that sets only it is not the proxy.
func isIngressStandalone(labels map[string]string) bool {
	return ingress.OwnsProxyContainer(labels)
}

// isIngressTask says whether a container's labels are those of a task of TierPlan's ingress proxy: the
// component label and the swarm's service-name label with the reserved name (D-41). The component label alone
// is user-controlled, so a container that sets only it is not taken for the proxy.
func isIngressTask(labels map[string]string) bool {
	return labels[ingress.LabelComponent] == ingress.ComponentIngress && labels[labelService] == ingress.ServiceName
}

// isKeepalivedTask says whether a container's labels are those of a task of TierPlan's virtual IP service: the
// keepalived component label and the swarm's service-name label with the reserved name (D-14). The component
// label alone is user-controlled, so a container that sets only it is not taken for the service, and a
// container that carries the keepalived label on the proxy's service name is not taken for either.
func isKeepalivedTask(labels map[string]string) bool {
	return labels[ingress.LabelComponent] == ingress.ComponentKeepalived && labels[labelService] == ingress.ServiceNameKeepalived
}

// matchesQuery says whether q (already lower-cased) occurs in the name, the image,
// the compose project, the stack namespace, the service name or any label key or
// value of the row. The match is a case-insensitive substring. An empty q matches
// every row.
func matchesQuery(row envs.ContainerRow, q string) bool {
	if q == "" {
		return true
	}
	has := func(s string) bool { return strings.Contains(strings.ToLower(s), q) }
	if has(row.Name) || has(row.Image) ||
		has(row.Labels[labelProject]) || has(row.Labels[labelStack]) || has(row.Labels[labelService]) {
		return true
	}
	for k, v := range row.Labels {
		if has(k) || has(v) {
			return true
		}
	}
	return false
}

// filterContainers keeps the rows that match q and any of statuses, in their order.
// An empty q and an empty statuses keep everything. It runs before the row cap, so
// the cap applies to what the caller asked for.
func filterContainers(rows []envs.ContainerRow, q string, statuses []string) []envs.ContainerRow {
	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" && len(statuses) == 0 {
		return rows
	}
	out := make([]envs.ContainerRow, 0, len(rows))
	for _, r := range rows {
		if !matchesQuery(r, q) {
			continue
		}
		if len(statuses) > 0 && !slices.ContainsFunc(statuses, func(s string) bool { return hasStatus(r, s) }) {
			continue
		}
		out = append(out, r)
	}
	return out
}
