// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/dotenv"
	"github.com/compose-spec/compose-go/v2/types"

	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/internal/stacks/rebuild"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// markDeadline bounds all the loads that place the marks.
const markDeadline = 15 * time.Second

// otherSecrets are the secret variables that have another value in another kept revision than the deployed one gave
// them. A deploy that failed part-way leaves services that run with a later one, and docker service rollback brings an
// earlier one back.
func otherSecrets(ctx context.Context, repo Repo, stackID string, deployed Snapshot) ([]rebuild.Secret, error) {
	was := map[string]bool{}
	for _, v := range deployed.Copy.Vars {
		if v.Secret {
			was[v.Value] = true
		}
	}
	revs, err := repo.Store.RQ.ListRevisions(ctx, sqlc.ListRevisionsParams{StackID: stackID, Limit: math.MaxInt64})
	if err != nil {
		return nil, fmt.Errorf("stackops: read the revisions: %w", err)
	}
	var out []rebuild.Secret
	for _, row := range revs {
		if row.Seq == deployed.Seq {
			continue
		}
		rev, err := repo.Revision(ctx, stackID, row.Seq)
		if errors.Is(err, ErrRevisionNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, v := range rev.Copy.Vars {
			s := rebuild.Secret{Name: v.Name, Value: v.Value}
			if v.Secret && v.Value != "" && !was[v.Value] && !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}
	return out, nil
}

// secretFileEnv is the file of each KEY=value line of the secret files that a compose file can name as an env_file.
func secretFileEnv(copy stacks.WorkingCopy) map[string]string {
	uses := slices.ContainsFunc(copy.ComposeContents(), func(c stacks.ComposeContent) bool { return bytes.Contains(c.Content, []byte("env_file")) })
	if !uses {
		return nil
	}
	out := map[string]string{}
	for _, f := range copy.Files {
		if !f.Secret {
			continue
		}
		env, err := dotenv.UnmarshalBytesWithLookup(f.Content, func(name string) (string, bool) {
			i := slices.IndexFunc(copy.Vars, func(v stacks.Var) bool { return v.Name == name })
			if i < 0 {
				return "", false
			}
			return copy.Vars[i].Value, true
		})
		if err != nil {
			continue // a file that is no list of variables gives a service none
		}
		for k, v := range env {
			if v != "" {
				out[k+"="+v] = f.Path
			}
		}
	}
	return out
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
	for n := from + i; n <= to && m.ctx.Err() == nil; n++ {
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
