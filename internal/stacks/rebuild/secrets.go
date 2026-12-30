// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rebuild

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	"go.yaml.in/yaml/v3"
)

// minHiddenPart is the shortest secret value that is looked for inside a value the base's file does not explain. It
// is the masker's shortest too: a shorter one is found by chance in half of all values.
const minHiddenPart = 4

// SecretError is a file that would hold the value of a secret variable, in a place where TierPlan cannot write the
// variable. No file is written. Its text names the place and never the value.
type SecretError struct {
	// Variable is the variable, "" when more than one can be meant.
	Variable string
	// Place is where in the file, services.web.command.
	Place string
	// Other says the value is the variable's in another revision than the deployed one.
	Other bool
	// File is the secret file the value comes from, "" for a variable's.
	File string
}

func (e *SecretError) Error() string {
	what := "a secret variable"
	if e.Variable != "" {
		what = "the secret variable " + e.Variable
	}
	switch {
	case e.File != "":
		return "the value from the secret file " + e.File + " would be readable at " + e.Place + ". Change the file in the editor instead"
	case e.Other:
		return "what runs at " + e.Place + " holds a value that " + what +
			" has in another revision, not in the deployed one. Deploy the stack again or restore it first"
	}
	return "the value of " + what + " would be readable at " + e.Place +
		", because TierPlan can't write the variable there. Change the file in the editor instead"
}

// known is what the base's file says of its values, read from the project beside the same project loaded with a mark
// in the place of each secret variable's value. The keys are made by place, once with the position in a list and once
// without it, so that an item that moved is still found.
type known struct {
	// text is a value that a secret variable is in, as the file writes it. plain is one that no secret variable is in.
	text  map[string]string
	plain map[string]bool
	// broken is a value or a key that a secret variable is in, but not as the file wrote it: a command string whose
	// quotes and spaces were read, for one.
	broken map[string]bool
	// anywhere is text by the value alone, and keys are the keys that no secret variable is in.
	anywhere map[string]string
	keys     map[string]bool
}

func place(path []string, value string) string {
	return strings.Join(path, "\x00") + "\x00\x00" + value
}

// loose is a path without the positions in lists.
func loose(path []string) []string {
	out := slices.Clone(path)
	for i, p := range out {
		if strings.HasPrefix(p, "\x01") {
			out[i] = "\x01"
		}
	}
	return out
}

func item(i int) string { return "\x01" + strconv.Itoa(i) }

// shown is a path as a person reads it, positions left out.
func shown(path []string) string {
	return strings.Join(slices.DeleteFunc(slices.Clone(path), func(p string) bool { return strings.HasPrefix(p, "\x01") }), ".")
}

// valuePlaces are the parts of a compose file that hold a person's own values, where a value changed outside TierPlan
// is searched for the secret variables' values. Names, images, ports and mounts are not among them: there a common
// word would be taken for a secret. A * is any key.
var valuePlaces = [][]string{
	{"services", "*", "environment"}, {"services", "*", "command"}, {"services", "*", "entrypoint"},
	{"services", "*", "healthcheck", "test"}, {"services", "*", "logging", "options"},
	{"services", "*", "labels"}, {"services", "*", "annotations"}, {"services", "*", "deploy", "labels"},
	{"services", "*", "networks", "*", "driver_opts"},
	{"services", "*", "hostname"}, {"services", "*", "domainname"}, {"services", "*", "user"},
	{"services", "*", "working_dir"}, {"services", "*", "extra_hosts"}, {"services", "*", "sysctls"},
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

func rootOf(doc *yaml.Node) *yaml.Node {
	if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 {
		return doc.Content[0]
	}
	return doc
}

// walk calls onKey for every key of a tree and onValue for every single value that is not null.
func walk(n *yaml.Node, path []string, onKey, onValue func(path []string, n *yaml.Node)) {
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			onKey(path, n.Content[i])
			walk(n.Content[i+1], append(slices.Clone(path), n.Content[i].Value), onKey, onValue)
		}
	case yaml.SequenceNode:
		for i, c := range n.Content {
			walk(c, append(slices.Clone(path), item(i)), onKey, onValue)
		}
	case yaml.ScalarNode:
		if n.Tag != "!!null" && n.Value != "" {
			onValue(path, n)
		}
	}
}

// learn compares the base's project with the marked one, place by place. A base with no secret variable has no marked
// project and is all plain. With secret variables and no marked project nothing is known, and every value is searched as
// one that was changed.
func (b *Base) learn() (*known, error) {
	k := &known{
		text: map[string]string{}, plain: map[string]bool{}, broken: map[string]bool{},
		anywhere: map[string]string{}, keys: map[string]bool{},
	}
	with := b.Marked
	if with == nil {
		if len(b.SecretValues) > 0 {
			return k, nil
		}
		with = b.Project
	}
	real, err := treeOf(b.Project)
	if err != nil {
		return nil, err
	}
	marked, err := treeOf(with)
	if err != nil {
		return nil, err
	}
	var values, texts []string
	for mark, v := range b.Marks {
		values = append(values, mark, v.Value)
		texts = append(texts, mark, "${"+v.Name+"}")
	}
	c := comparison{known: k, toValue: strings.NewReplacer(values...), toText: strings.NewReplacer(texts...)}
	c.compare(rootOf(real), rootOf(marked), nil)
	return k, nil
}

type comparison struct {
	*known
	toValue, toText *strings.Replacer
}

func (c comparison) compare(real, marked *yaml.Node, path []string) {
	switch {
	case real.Kind == yaml.MappingNode && marked.Kind == yaml.MappingNode:
		for i := 0; i+1 < len(real.Content); i += 2 {
			key := real.Content[i].Value
			at := append(slices.Clone(path), key)
			if m := mappingValue(marked, key); m != nil {
				c.keys[key] = true
				c.compare(real.Content[i+1], m, at)
				continue
			}
			c.broken[place(loose(path), key)] = true
			c.lost(real.Content[i+1], at)
		}
	case real.Kind == yaml.SequenceNode && marked.Kind == yaml.SequenceNode && len(real.Content) == len(marked.Content):
		to := c.sorted(real.Content, marked.Content)
		for i := range real.Content {
			c.compare(real.Content[i], marked.Content[to[i]], append(slices.Clone(path), item(i)))
		}
	case real.Kind == yaml.ScalarNode && marked.Kind == yaml.ScalarNode:
		c.value(real, marked, path)
	case real.Kind == yaml.SequenceNode && marked.Kind == yaml.SequenceNode:
		// A secret's value was taken apart. What the marked list has as well is no part of it.
		same := map[string]bool{}
		walk(marked, nil, func([]string, *yaml.Node) {}, func(_ []string, n *yaml.Node) { same[n.Value] = true })
		walk(real, path, func([]string, *yaml.Node) {}, func(p []string, n *yaml.Node) {
			if same[n.Value] {
				c.plain[place(p, n.Value)], c.plain[place(loose(p), n.Value)] = true, true
				return
			}
			c.broken[place(loose(p), n.Value)] = true
		})
	default:
		c.lost(real, path)
	}
}

// sorted is the marked item of each real one. The loader sorts some lists (extra_hosts), where a mark can stand in another
// place than its value. Where not every item has its own, they are taken as they stand.
func (c comparison) sorted(real, marked []*yaml.Node) []int {
	as, to := make([]int, len(real)), make([]int, len(real))
	used := make([]bool, len(marked))
	for i := range as {
		as[i], to[i] = i, -1
	}
	is := func(i, j int) bool {
		return !used[j] && real[i].Kind == yaml.ScalarNode && marked[j].Kind == yaml.ScalarNode &&
			c.toValue.Replace(marked[j].Value) == real[i].Value
	}
	for i := range real {
		if is(i, i) {
			to[i], used[i] = i, true
		}
	}
	for i := range real {
		for j := 0; j < len(marked) && to[i] < 0; j++ {
			if is(i, j) {
				to[i], used[j] = j, true
			}
		}
		if to[i] < 0 {
			return as
		}
	}
	return to
}

// lost is a part of the project that the marked one has nothing like.
func (c comparison) lost(n *yaml.Node, path []string) {
	walk(n, path,
		func(p []string, k *yaml.Node) { c.broken[place(loose(p), k.Value)] = true },
		func(p []string, v *yaml.Node) { c.broken[place(loose(p), v.Value)] = true })
}

func (c comparison) value(real, marked *yaml.Node, path []string) {
	if real.Value == "" {
		return
	}
	exact, any := place(path, real.Value), place(loose(path), real.Value)
	value := c.toValue.Replace(marked.Value)
	switch {
	case value == marked.Value && value == real.Value:
		c.plain[exact], c.plain[any] = true, true
	case value != marked.Value && (value == real.Value || sameNumber(value, real)):
		text := c.toText.Replace(strings.ReplaceAll(marked.Value, "$", "$$"))
		c.text[exact], c.text[any] = text, text
		if real.Tag == "!!str" {
			c.anywhere[real.Value] = text
		}
	default:
		c.broken[any] = true
	}
}

// sameNumber says whether v, a secret variable's value, is the number the project holds.
func sameNumber(v string, real *yaml.Node) bool {
	if real.Tag != "!!int" {
		return false
	}
	a, errA := strconv.ParseInt(v, 10, 64)
	b, errB := strconv.ParseInt(real.Value, 10, 64)
	return errA == nil && errB == nil && a == b
}

// writeSecrets writes every value of the tree that holds a secret variable's value with ${NAME} in its place, or fails
// with a *SecretError where it cannot.
//
// A value that is still what the base's file gave is written as that file wrote it: with the variable, or as the plain
// text it was. In a place for a person's own values, one that was changed outside TierPlan has the parts that are a
// secret variable's value replaced.
func (b *Base) writeSecrets(doc *yaml.Node, subs *substitutions) error {
	if b == nil || b.Project == nil || len(b.SecretValues)+len(b.Others)+len(b.FileEnv) == 0 {
		return nil
	}
	k, err := b.learn()
	if err != nil {
		return err
	}
	var failed error
	fail := func(e *SecretError) {
		if failed == nil {
			failed = e
		}
	}
	onKey := func(path []string, n *yaml.Node) {
		_, secret := k.anywhere[n.Value]
		if k.broken[place(loose(path), n.Value)] || secret && !k.keys[n.Value] {
			fail(&SecretError{Place: cmp.Or(shown(path), "the top of the file")})
		}
	}
	walk(rootOf(doc), nil, onKey, func(path []string, n *yaml.Node) {
		if _, done := subs.text[n.Value]; done {
			return
		}
		text, ok, e := b.textOf(k, path, n)
		if e != nil {
			fail(e)
			return
		}
		if ok {
			n.Value, n.Tag, n.Style = subs.add(text), "!!str", 0
		}
	})
	return failed
}

// textOf is the text a value is written with, and false for one that is written as it is.
func (b *Base) textOf(k *known, path []string, n *yaml.Node) (string, bool, *SecretError) {
	exact, any := place(path, n.Value), place(loose(path), n.Value)
	if text, ok := k.text[exact]; ok {
		return text, true, nil
	}
	if len(path) == 4 && path[0] == "services" && path[2] == "environment" {
		if file := b.FileEnv[path[3]+"="+n.Value]; file != "" {
			return "", false, &SecretError{Place: shown(path), File: file}
		}
	}
	if k.plain[exact] {
		return "", false, nil
	}
	if text, ok := k.text[any]; ok {
		return text, true, nil
	}
	if k.broken[any] {
		return "", false, &SecretError{Place: shown(path)}
	}
	if k.plain[any] || n.Tag != "!!str" {
		return "", false, nil
	}
	image := len(path) == 3 && path[0] == "services" && path[2] == "image"
	if name := b.otherIn(n.Value); name != "" && !image {
		return "", false, &SecretError{Variable: name, Place: shown(path), Other: true}
	}
	named := len(path) > 0 && path[len(path)-1] == "name"
	if text, ok := k.anywhere[n.Value]; ok && (named || isValuePlace(path)) {
		return text, true, nil
	}
	if !isValuePlace(path) {
		return "", false, nil
	}
	if name := b.secretName(n.Value); name != "" {
		return "${" + name + "}", true, nil
	}
	return b.hideParts(path, n.Value)
}

// otherIn is the variable of Others whose value is in v, "" for none.
func (b *Base) otherIn(v string) string {
	for _, s := range b.Others {
		if s.Value != "" && (v == s.Value || len(s.Value) >= minHiddenPart && strings.Contains(v, s.Value)) {
			return s.Name
		}
	}
	return ""
}

// hideParts is v as a file writes it, with every part that is a secret variable's value as the variable. At each
// place the longest value counts. Two values that overlap cannot both be written.
func (b *Base) hideParts(path []string, v string) (string, bool, *SecretError) {
	secrets := slices.DeleteFunc(slices.Sorted(maps.Keys(b.SecretValues)), func(s string) bool { return len(s) < minHiddenPart })
	at := func(i int) string {
		best := ""
		for _, s := range secrets {
			if len(s) > len(best) && strings.HasPrefix(v[i:], s) {
				best = s
			}
		}
		return best
	}
	var out strings.Builder
	found := false
	for i := 0; i < len(v); {
		s := at(i)
		if s == "" {
			if v[i] == '$' {
				out.WriteByte('$')
			}
			out.WriteByte(v[i])
			i++
			continue
		}
		for j := i + 1; j < i+len(s); j++ {
			if j+len(at(j)) > i+len(s) {
				return "", false, &SecretError{Place: shown(path)}
			}
		}
		out.WriteString("${" + b.SecretValues[s] + "}")
		i, found = i+len(s), true
	}
	return out.String(), found, nil
}
