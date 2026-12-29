// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rebuild

import (
	"fmt"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	"go.yaml.in/yaml/v3"
)

// minHiddenPart is the shortest secret value that is looked for inside a value the base's file does not explain. It
// is the masker's shortest too: a shorter one is found by chance in half of all values.
const minHiddenPart = 4

// written is where the base's file used a secret variable, read from the project beside the same project loaded with
// a mark in the place of each secret variable's value.
type written struct {
	// at is the text of a value by its place (see place) and what it loads as.
	at map[string]string
	// plain are the places and values that hold no secret variable, by the same key.
	plain map[string]bool
	// text is the text by the value alone, for a value that was moved.
	text map[string]string
}

// place is a value at a path of the file. Every item of a list has the same path, so one that moved is still found.
func place(path []string, value string) string {
	return strings.Join(path, "\x00") + "\x00\x00" + value
}

// valuePlaces are the parts of a compose file that hold a person's own values, the ones TierPlan masks for a caller
// who may not read secrets and the labels. A * is any key.
var valuePlaces = [][]string{
	{"services", "*", "environment"}, {"services", "*", "command"}, {"services", "*", "entrypoint"},
	{"services", "*", "healthcheck", "test"}, {"services", "*", "logging", "options"},
	{"services", "*", "labels"}, {"services", "*", "annotations"}, {"services", "*", "deploy", "labels"},
	{"services", "*", "networks", "*", "driver_opts"},
	{"volumes", "*", "driver_opts"}, {"volumes", "*", "labels"},
	{"networks", "*", "driver_opts"}, {"networks", "*", "labels"}, {"networks", "*", "ipam", "options"},
	{"configs", "*", "content"}, {"configs", "*", "labels"}, {"configs", "*", "driver_opts"},
	{"secrets", "*", "labels"}, {"secrets", "*", "driver_opts"},
}

func isValuePlace(path []string) bool {
	return slices.ContainsFunc(valuePlaces, func(p []string) bool {
		if len(path) < len(p) {
			return false
		}
		for i, k := range p {
			if k != "*" && k != path[i] {
				return false
			}
		}
		return true
	})
}

// eachString calls do for every text value of a tree, keys left out.
func eachString(n *yaml.Node, path []string, do func(path []string, n *yaml.Node)) {
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			eachString(c, path, do)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			eachString(n.Content[i+1], append(slices.Clone(path), n.Content[i].Value), do)
		}
	case yaml.SequenceNode:
		for _, c := range n.Content {
			eachString(c, append(slices.Clone(path), "[]"), do)
		}
	case yaml.ScalarNode:
		if n.Tag == "!!str" && n.Value != "" {
			do(path, n)
		}
	}
}

// treeOf is a project as the tree its file is made from.
func treeOf(p *types.Project) (*yaml.Node, error) {
	raw, err := p.MarshalYAML()
	if err != nil {
		return nil, fmt.Errorf("rebuild: marshal: %w", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("rebuild: read back: %w", err)
	}
	return &doc, nil
}

// readWritten compares the project with the marked one, place by place.
func (b *Base) readWritten() (written, error) {
	w := written{at: map[string]string{}, plain: map[string]bool{}, text: map[string]string{}}
	real, err := treeOf(b.Project)
	if err != nil {
		return w, err
	}
	eachString(real, nil, func(path []string, n *yaml.Node) { w.plain[place(path, n.Value)] = true })
	if b.Marked == nil {
		return w, nil
	}
	marked, err := treeOf(b.Marked)
	if err != nil {
		return w, err
	}
	var values, texts []string
	for mark, v := range b.Marks {
		values = append(values, mark, v.Value)
		texts = append(texts, mark, "${"+v.Name+"}")
	}
	toValue, toText := strings.NewReplacer(values...), strings.NewReplacer(texts...)
	eachString(marked, nil, func(path []string, n *yaml.Node) {
		value := toValue.Replace(n.Value)
		if value == n.Value {
			return
		}
		// A value the marks took apart (a command split at a space of the secret) is not at its place.
		key := place(path, value)
		if !w.plain[key] {
			return
		}
		text := toText.Replace(strings.ReplaceAll(n.Value, "$", "$$"))
		w.at[key], w.text[value] = text, text
	})
	for key := range w.at {
		delete(w.plain, key)
	}
	return w, nil
}

// writeSecrets writes every value of the tree that holds a secret variable's value with ${NAME} in its place. A value
// that is still what the base's file gave is written as that file wrote it, wherever it is. In a place for a person's
// own values, one that was changed outside TierPlan has the parts that are a secret variable's value replaced.
func (b *Base) writeSecrets(doc *yaml.Node, subs *substitutions) error {
	if b == nil || b.Project == nil || len(b.SecretValues) == 0 {
		return nil
	}
	w, err := b.readWritten()
	if err != nil {
		return err
	}
	// A variable with no mark can be in any value, so what looks like plain text is searched for it.
	marked := map[string]bool{}
	for _, m := range b.Marks {
		marked[m.Value] = true
	}
	mayHold := func(v string) bool {
		for secret := range b.SecretValues {
			if !marked[secret] && len(secret) >= minHiddenPart && strings.Contains(v, secret) {
				return true
			}
		}
		return false
	}
	eachString(doc, nil, func(path []string, n *yaml.Node) {
		if _, done := subs.text[n.Value]; done {
			return
		}
		key := place(path, n.Value)
		text, ok := w.at[key]
		if !ok && isValuePlace(path) && (!w.plain[key] || mayHold(n.Value)) {
			if text, ok = w.text[n.Value]; !ok {
				text, ok = b.hideParts(n.Value)
			}
		}
		if ok {
			n.Value = subs.add(text)
		}
	})
	return nil
}

// hideParts is v as a file writes it, with every part that is a secret variable's value as the variable. At each
// place the longest value counts.
func (b *Base) hideParts(v string) (string, bool) {
	var out strings.Builder
	found := false
	for i := 0; i < len(v); {
		best := ""
		for secret := range b.SecretValues {
			if len(secret) >= minHiddenPart && len(secret) > len(best) && strings.HasPrefix(v[i:], secret) {
				best = secret
			}
		}
		if best != "" {
			out.WriteString("${" + b.SecretValues[best] + "}")
			i, found = i+len(best), true
			continue
		}
		if v[i] == '$' {
			out.WriteByte('$')
		}
		out.WriteByte(v[i])
		i++
	}
	return out.String(), found
}
