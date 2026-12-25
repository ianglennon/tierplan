// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

// The repositories of the images that make a release. The names are constants: no setting points
// the release check at another registry or another publisher. The scanner is not one of them: the
// agent pins it by digest (D-11).
const (
	ServerRepository     = "ghcr.io/ianglennon/tierplan"
	AgentRepository      = "ghcr.io/ianglennon/tierplan-agent"
	IngressRepository    = "ghcr.io/ianglennon/tierplan-ingress"
	KeepalivedRepository = "ghcr.io/ianglennon/tierplan-keepalived"
)

// The component each of those images is.
const (
	ComponentServer     = "server"
	ComponentAgent      = "agent"
	ComponentIngress    = "ingress"
	ComponentKeepalived = "keepalived"
)

// Image is one of the images of a release.
type Image struct {
	Component  string
	Repository string
}

// Images are the images a version must have, all of them, before it is offered (D-11). The server
// comes first: its tags say which versions there are.
var Images = [...]Image{
	{Component: ComponentServer, Repository: ServerRepository},
	{Component: ComponentAgent, Repository: AgentRepository},
	{Component: ComponentIngress, Repository: IngressRepository},
	{Component: ComponentKeepalived, Repository: KeepalivedRepository},
}
