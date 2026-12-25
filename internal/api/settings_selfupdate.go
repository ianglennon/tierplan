// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/selfupdate"
)

// problemSelfUpdateUnavailable is the 409 of a server that has nothing to read its own install with.
const problemSelfUpdateUnavailable = "self_update_unavailable"

// SelfInstallNodeBody is the swarm node the server runs on.
type SelfInstallNodeBody struct {
	Name string `json:"name" doc:"The node's host name"`
	Role string `json:"role" doc:"The node's role in the swarm: manager or worker, or unknown when the node is not an active member"`
}

// InstallReasonBody is one reason why the install cannot be updated in one click, as a code with the values its
// sentence needs. A value the code does not use is empty.
type InstallReasonBody struct {
	Code string `json:"code" doc:"unmanaged, swarm_worker, swarm_replicas, swarm_not_pinned, auto_remove, data_not_mounted, data_tmpfs or data_anonymous"`
	Node string `json:"node" doc:"The swarm node's host name, for swarm_worker and swarm_not_pinned"`
	Dir  string `json:"dir" doc:"The configured data directory, for auto_remove, data_not_mounted, data_tmpfs and data_anonymous"`
	Path string `json:"path" doc:"The Docker socket, for unmanaged when there is no socket"`
}

// InstallCapabilityBody is whether the install can be updated in one click, and why not.
type InstallCapabilityBody struct {
	Verdict string              `json:"verdict" doc:"yes, no, or unknown when no reason against it is known but not everything could be read"`
	Reasons []InstallReasonBody `json:"reasons" nullable:"false" doc:"Every reason that applies, in a fixed order; empty unless the verdict is no"`
	Partial bool                `json:"partial" doc:"True when something could not be read, so that there may be more reasons"`
}

// ManualStepBody is one manual step. A field the kind does not use is empty.
type ManualStepBody struct {
	Kind    string   `json:"kind" doc:"backup, pull, stop, restart_off, rename, run, connect, logs, edit_image, compose_pull, compose_up, stack_deploy, service_update, new_install, restore or image_ref"`
	Command string   `json:"command" doc:"What is copied: a command for a POSIX shell, already quoted, or a line for a file; empty for restore"`
	Network string   `json:"network" doc:"The network that a connect step connects"`
	Files   []string `json:"files" nullable:"false" doc:"The files an edit_image step was read from"`
}

// ManualBody is how to update this install by hand to the offered release. No step removes a container, and no field
// holds the value of an environment variable (D-12).
type ManualBody struct {
	Version        string           `json:"version" doc:"The release the steps move to, with its v"`
	Skipped        bool             `json:"skipped" doc:"True when an admin skipped this version"`
	Block          string           `json:"block" doc:"update; fresh_install when a new container would not have the data, so that no step touches the old one; or image_only"`
	Steps          []ManualStepBody `json:"steps" nullable:"false" doc:"The steps in the order in which they are run"`
	OldName        string           `json:"oldName" doc:"What the docker run steps rename the old container to"`
	RestartPolicy  string           `json:"restartPolicy" doc:"The restart policy the container has, as docker run takes it, no when it has none; of the docker run steps only"`
	MissingEnv     []string         `json:"missingEnv" nullable:"false" doc:"The names of the environment variables that the run step needs a value for"`
	MissingOptions []string         `json:"missingOptions" nullable:"false" doc:"Everything else that the run step does not write"`
	DataDir        string           `json:"dataDir" doc:"The configured data directory"`
	FileService    string           `json:"fileService" doc:"The service's name in the compose or stack file; empty when no step edits one"`
}

// SelfInstallBody is how this TierPlan was installed. A field that does not apply to the shape is empty. It has no
// field for the value of an environment variable of the server's container (D-12).
type SelfInstallBody struct {
	Shape      string                        `json:"shape" doc:"How TierPlan was installed: swarm_stack, swarm_service, compose, docker_run, unmanaged or unreadable"`
	Reason     string                        `json:"reason" doc:"Why the shape is unmanaged (not_in_container, no_socket or container_unknown) or unreadable (engine_unreachable, socket_refused or read_failed); empty for every other shape"`
	SocketPath string                        `json:"socketPath" doc:"The Docker socket the server is configured to read its own host through"`
	Stack      string                        `json:"stack" doc:"The swarm stack; empty outside a stack"`
	Project    string                        `json:"project" doc:"The compose project; empty outside compose"`
	Service    string                        `json:"service" doc:"The swarm or compose service; empty for a plain container"`
	Container  string                        `json:"container" doc:"The name of the server's container, without a leading slash"`
	Node       Nullable[SelfInstallNodeBody] `json:"node" doc:"The swarm node the server runs on; null outside a swarm"`
	ProjectDir string                        `json:"projectDir" doc:"The directory the compose project was started from, on the host it was started on; empty outside compose"`
	Image      string                        `json:"image" doc:"The image reference the container was started from, as it was asked for"`
	Capability InstallCapabilityBody         `json:"capability" doc:"Whether this install can be updated in one click; it is about the install, not about this moment"`
	Manual     Nullable[ManualBody]          `json:"manual" doc:"How to update this install by hand; null while there is no release to name"`
	NoCommand  string                        `json:"noCommand" doc:"Why manual is null: up_to_date, none_offered, check_off, not_release, other_source, never_checked, never_succeeded or release_unreadable; empty when manual is there"`
}

// SelfInstallOutput wraps SelfInstallBody for huma.
type SelfInstallOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         SelfInstallBody
}

// RegisterSelfUpdateSettings registers GET /api/settings/install: how this TierPlan was installed (SELF-01). It needs
// a global settings permission, which no token ever holds (D-28), and it reads only, so it writes no audit entry
// (D-27). With no self-update service in the dependencies the route is there all the same, so that the document is
// complete, and answers 409.
func RegisterSelfUpdateSettings(r *httpx.Router, d SettingsDeps) {
	httpx.Register(r, huma.Operation{
		OperationID: "getInstall",
		Method:      http.MethodGet,
		Path:        "/api/settings/install",
		Summary:     "Get how this TierPlan was installed",
		Description: "The shape of the install, read from the server's own container through its own Docker socket at each request, with the names and the image reference of that container, " +
			"whether such an install can be updated in one click or every reason why not, and the steps to update it by hand to the offered release, or why there are none. " +
			"A read that fails is not an error: the shape is unreadable and reason says why. No value of an environment variable of the container is part of the answer. " +
			"409 " + problemSelfUpdateUnavailable + " when the server cannot read its own install. Needs settings.read; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsRead, Scope: rbac.ScopeGlobal}, func(ctx context.Context, _ *struct{}) (*SelfInstallOutput, error) {
		if d.SelfUpdate == nil {
			return nil, httpx.Problem(http.StatusConflict, problemSelfUpdateUnavailable, "This server cannot read how it was installed.")
		}
		in := d.SelfUpdate.Install(ctx)
		b := SelfInstallBody{
			Shape: string(in.Shape), Reason: string(in.Reason), SocketPath: in.SocketPath,
			Stack: in.Stack, Project: in.Project, Service: in.Service, Container: in.Container,
			ProjectDir: in.ProjectDir, Image: in.Image, NoCommand: string(in.NoCommand),
			Capability: InstallCapabilityBody{
				Verdict: string(in.Capability.Verdict), Reasons: []InstallReasonBody{}, Partial: in.Capability.Partial,
			},
		}
		for _, r := range in.Capability.Reasons {
			b.Capability.Reasons = append(b.Capability.Reasons, InstallReasonBody{Code: string(r.Code), Node: r.Node, Dir: r.Dir, Path: r.Path})
		}
		if in.Node != nil {
			b.Node = Some(SelfInstallNodeBody{Name: in.Node.Name, Role: in.Node.Role})
		}
		if in.Manual != nil {
			b.Manual = Some(manualBody(*in.Manual))
		}
		return &SelfInstallOutput{CacheControl: "no-store", Body: b}, nil
	})
}

func manualBody(m selfupdate.Manual) ManualBody {
	b := ManualBody{
		Version: m.Version, Skipped: m.Skipped, Block: string(m.Block), Steps: []ManualStepBody{},
		OldName: m.OldName, RestartPolicy: m.RestartPolicy, MissingEnv: m.MissingEnv, MissingOptions: m.MissingOptions,
		DataDir: m.DataDir, FileService: m.FileService,
	}
	for _, s := range m.Steps {
		b.Steps = append(b.Steps, ManualStepBody{Kind: string(s.Kind), Command: s.Command, Network: s.Network, Files: s.Files})
	}
	return b
}
