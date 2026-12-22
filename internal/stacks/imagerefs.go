// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stacks

import (
	"strings"

	"github.com/compose-spec/compose-go/v2/consts"
	"github.com/compose-spec/compose-go/v2/types"
	"go.yaml.in/yaml/v3"
)

// ImagesCertain reports whether every image a loaded working copy names can be worked out with certainty. p is the
// project Load made of c.
//
// compose-go fills a variable that has no value with a blank and carries on, so "app${SUFFIX}" loads as another image's
// name and "${IMAGE}" as no name at all, and the project alone cannot show either. Each image a compose file writes
// with a "$" is therefore judged on its own: it must come out whole, not empty, with no plain variable left unset. A
// caller that protects images must take false to mean that any image may be one this copy names.
func ImagesCertain(c WorkingCopy, p *types.Project) bool {
	if p == nil {
		return false
	}
	mounted := false
	for _, svc := range p.AllServices() {
		for _, v := range svc.Volumes {
			if v.Type != types.VolumeTypeImage {
				continue
			}
			if v.Source == "" {
				return false
			}
			mounted = true
		}
	}
	env, err := InterpolationEnv(c)
	if err != nil {
		return false
	}
	// compose-go gives a file its project's name, so a reference to it is never unset.
	if _, ok := env[consts.ComposeProjectName]; !ok {
		env[consts.ComposeProjectName] = p.Name
	}
	w := imageScalars{env: env, mounted: mounted}
	for _, cf := range c.ComposeContents() {
		ix, err := parseIndex(cf.Content)
		if err != nil {
			return false
		}
		for _, root := range ix.docs {
			if !w.certain(root, 0) {
				return false
			}
		}
	}
	return true
}

// imageScalars walks a compose file for the values that name an image.
type imageScalars struct {
	env map[string]string
	// mounted is true when the project mounts an image, whose name is the mount's source.
	mounted bool
}

// certain reports whether every image written under n can be worked out. Every "image" key is judged wherever it
// stands (and every "source" key when an image is mounted), so an anchor or a merged extension is judged where it is
// written. That can only refuse more than the project needs, never less. A tree too deep to walk is refused.
func (w imageScalars) certain(n *yaml.Node, depth int) bool {
	if n == nil {
		return true
	}
	if depth > maxRefDepth {
		return false
	}
	if n.Kind != yaml.MappingNode {
		// A document or a sequence. An alias has no content: what it names is judged where it is written.
		for _, c := range n.Content {
			if !w.certain(c, depth+1) {
				return false
			}
		}
		return true
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		key, val := resolveAlias(n.Content[i]), n.Content[i+1]
		// A key can be written as an alias too, and one that cannot be followed is refused.
		if key == nil {
			return false
		}
		if (key.Value == "image" || (w.mounted && key.Value == "source")) && !w.whole(val) {
			return false
		}
		if !w.certain(val, depth+1) {
			return false
		}
	}
	return true
}

// whole reports whether the scalar n names, through its aliases, comes out of interpolation with every plain variable
// set and not empty. A value with no "$" is what it says. It substitutes as Load does.
func (w imageScalars) whole(n *yaml.Node) bool {
	if n = resolveAlias(n); n == nil {
		return false
	}
	if n.Kind != yaml.ScalarNode || !strings.Contains(n.Value, "$") {
		return true
	}
	unset := &unsetNames{}
	out, err := unset.substitute(n.Value, func(name string) (string, bool) {
		v, ok := w.env[name]
		return v, ok
	})
	return err == nil && len(unset.sorted()) == 0 && strings.TrimSpace(out) != ""
}

// resolveAlias is the node n stands for, through its aliases, and nil when there is none to reach.
func resolveAlias(n *yaml.Node) *yaml.Node {
	for range maxRefDepth {
		if n == nil || n.Kind != yaml.AliasNode {
			return n
		}
		n = n.Alias
	}
	return nil
}
