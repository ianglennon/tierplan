// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/types"

	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/internal/stacks/rebuild"
)

// markDeadline bounds all the loads that place the marks.
const markDeadline = 15 * time.Second

// newerSecrets are the secret variables that have another value in the draft or in a revision after the deployed one
// than the deployed one gave them. A deploy that failed part-way leaves services that run with such a value.
func newerSecrets(ctx context.Context, repo Repo, stackID string, deployed, draft Snapshot) ([]rebuild.Secret, error) {
	was := map[string]bool{}
	for _, v := range deployed.Copy.Vars {
		if v.Secret {
			was[v.Value] = true
		}
	}
	var out []rebuild.Secret
	add := func(vars []stacks.Var) {
		for _, v := range vars {
			s := rebuild.Secret{Name: v.Name, Value: v.Value}
			if v.Secret && v.Value != "" && !was[v.Value] && !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}
	add(draft.Copy.Vars)
	last, err := repo.Store.RQ.LatestAttemptSeq(ctx, stackID)
	if err != nil {
		return nil, fmt.Errorf("stackops: read the last revision: %w", err)
	}
	for seq := deployed.Seq + 1; seq <= last; seq++ {
		rev, err := repo.Revision(ctx, stackID, seq)
		if errors.Is(err, ErrRevisionNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		add(rev.Copy.Vars)
	}
	return out, nil
}

// markSecrets loads the revision once more with a mark in the place of each secret variable's value, which tells the
// rebuild where the file used the variable. A mark has the shape of the value it stands for, since a place can take
// only a path or only a number. A variable that no mark can stand for is a *RebuildError: without its places the
// rebuilt file could hold its value.
func markSecrets(ctx context.Context, st Stack, copy stacks.WorkingCopy) (*types.Project, map[string]rebuild.Secret, error) {
	ctx, cancel := context.WithTimeout(ctx, markDeadline)
	defer cancel()
	m := marker{ctx: ctx, st: st, copy: copy, mark: map[int]string{}}
	var all []int
	for i, v := range copy.Vars {
		if v.Secret && v.Value != "" {
			all = append(all, i)
			m.mark[i] = m.shaped(i, shapesOf(v.Value)[0])
		}
	}
	if len(all) == 0 {
		return nil, nil, nil
	}
	p := m.load(all)
	if p == nil {
		for _, i := range m.refused(all) {
			if !m.reshape(i) {
				return nil, nil, m.failure(copy.Vars[i].Name)
			}
		}
		if p = m.load(all); p == nil {
			return nil, nil, m.failure("")
		}
	}
	marks := map[string]rebuild.Secret{}
	for _, i := range all {
		marks[m.mark[i]] = rebuild.Secret{Name: copy.Vars[i].Name, Value: copy.Vars[i].Value}
	}
	return p, marks, nil
}

type shape int

const (
	shapeText shape = iota
	shapePath
	shapePort
	shapeNumber
)

// shapesOf are the shapes a mark for the value can have, the likely one first.
func shapesOf(v string) []shape {
	n, err := strconv.ParseUint(v, 10, 63)
	switch {
	case err == nil && n <= 65535:
		return []shape{shapePort, shapeText, shapePath}
	case err == nil:
		return []shape{shapeNumber, shapeText, shapePath}
	case strings.HasPrefix(v, "/"):
		return []shape{shapePath, shapeText}
	}
	return []shape{shapeText, shapePath}
}

type marker struct {
	ctx  context.Context
	st   Stack
	copy stacks.WorkingCopy
	// mark is the mark of each secret variable, by its place in the copy's variables.
	mark map[int]string
}

// shaped is a mark for variable i that nothing of the stack holds. The marks of one shape have one length, so none is
// a part of another.
func (m *marker) shaped(i int, s shape) string {
	switch s {
	case shapePath:
		return fmt.Sprintf("/tierplan-secret-path-%06d", i)
	case shapePort:
		return m.unused(20000, 65535, i)
	case shapeNumber:
		return m.unused(700000000, 799999999, i)
	}
	return fmt.Sprintf("tierplan-secret-mark-%06d", i)
}

// unused is a number in the range that no file, variable or other mark holds, "" for none.
func (m *marker) unused(from, to, i int) string {
	for n := from + i; n <= to; n++ {
		s := strconv.Itoa(n)
		taken := slices.ContainsFunc(m.copy.Files, func(f stacks.File) bool { return bytes.Contains(f.Content, []byte(s)) }) ||
			slices.ContainsFunc(m.copy.Vars, func(v stacks.Var) bool { return strings.Contains(v.Value, s) })
		for _, other := range m.mark {
			taken = taken || strings.Contains(other, s)
		}
		if !taken {
			return s
		}
	}
	return ""
}

// load is the project with the marks of the variables given and the values of the others, nil when it does not load.
func (m *marker) load(vars []int) *types.Project {
	if m.ctx.Err() != nil {
		return nil
	}
	marked := m.copy
	marked.Vars = slices.Clone(m.copy.Vars)
	for _, i := range vars {
		if m.mark[i] == "" {
			return nil
		}
		marked.Vars[i].Value = m.mark[i]
	}
	// ingress: unattached, as the base's own load is
	res := stacks.Check(m.ctx, stacks.CheckInput{Name: m.st.Name, Target: m.st.Target, Copy: marked})
	if res.Loaded == nil {
		return nil
	}
	return res.Loaded.Project
}

// refused are the variables whose marks keep the file from loading, found by halves.
func (m *marker) refused(vars []int) []int {
	if len(vars) == 0 || m.ctx.Err() != nil || m.load(vars) != nil {
		return nil
	}
	if len(vars) == 1 {
		return vars
	}
	half := len(vars) / 2
	return append(m.refused(vars[:half]), m.refused(vars[half:])...)
}

// reshape gives variable i the first mark of another shape that loads.
func (m *marker) reshape(i int) bool {
	for _, s := range shapesOf(m.copy.Vars[i].Value)[1:] {
		m.mark[i] = m.shaped(i, s)
		if m.load([]int{i}) != nil {
			return true
		}
	}
	return false
}

func (m *marker) failure(name string) error {
	if err := m.ctx.Err(); err != nil {
		return &RebuildError{Reason: "it took too long to find where the compose file uses its secret variables. Try again, or change the file in the editor"}
	}
	what := "its secret variables"
	if name != "" {
		what = "the secret variable " + name
	}
	return &RebuildError{Reason: "TierPlan can't tell where the compose file uses " + what +
		", so the draft could show the value. Change the file in the editor, or make it a plain variable if it's no secret"}
}
