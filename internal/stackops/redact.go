// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops

import (
	"bytes"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/ianglennon/tierplan/internal/redact"
	"github.com/ianglennon/tierplan/internal/stacks"
)

// RedactChanges returns copies of changes for a reader who may not reveal secrets (D-47, AUTH-07). The spec of a
// change holds the values of a running service, which the secret masker of the stack does not know: the values of
// its environment, its command line, the command of its health check, the values of its log options and the values
// of the volume driver options of its mounts. They are the fields redact.MaskServiceSpec withholds, and each is
// replaced here by redact.Placeholder in Current and in Next: an environment entry keeps its NAME, a command or
// arguments list becomes one Placeholder, a health check keeps its mode (CMD, CMD-SHELL, NONE) and a log option or
// a volume driver option keeps its key. A compose service of a standalone stack holds no volume driver options:
// those belong to the file's volumes, which no change lists the settings of.
//
// Whether two sides differ was decided before the values were withheld, so a setting that differed only in such a
// value reads alike on both sides now; its path is added to HiddenChanges (sorted, once), the way the review lists a
// setting that differs in a secret of the stack. Settings is not touched. A shape the engine would not send (an
// environment that is not a list or a map) is withheld whole rather than passed through. The input is not modified.
func RedactChanges(changes []stacks.ServiceChange, target stacks.Target) []stacks.ServiceChange {
	out := make([]stacks.ServiceChange, len(changes))
	for i, c := range changes {
		out[i] = c
		out[i].HiddenChanges = slices.Clone(c.HiddenChanges)
		cur, curSlots := redactSpec(c.Current, target)
		next, nextSlots := redactSpec(c.Next, target)
		out[i].Current, out[i].Next = cur, next
		out[i].HiddenChanges = mergePaths(out[i].HiddenChanges, differingSlots(curSlots, nextSlots))
	}
	return out
}

// withheldPaths are the paths of the settings RedactChanges withholds, by target, as stacks.ChangedPaths names them:
// the leaves under them (Env[NAME], Command[0], Options.key ...) are withheld too.
var withheldPaths = map[stacks.Target][]string{
	stacks.TargetSwarm: {
		"TaskTemplate.ContainerSpec.Env", "TaskTemplate.ContainerSpec.Command", "TaskTemplate.ContainerSpec.Args",
		"TaskTemplate.ContainerSpec.Healthcheck.Test", "TaskTemplate.LogDriver.Options",
	},
	stacks.TargetStandalone: {"environment", "command", "entrypoint", "healthcheck.test", "logging.options"},
}

// RedactReverts withholds the values of the rows of a review's "reverts drift" part that sit at a path RedactChanges
// withholds (an environment value, a command line, a health check command, a log option, a volume driver option):
// Live and Desired are replaced by redact.Placeholder, a side that is empty (one the deploy or the engine does not have) stays empty, and the
// path, the service and the cause stay. It is for a caller who may not reveal secrets (D-47). The input is not modified.
func RedactReverts(rows []DriftRevert, target stacks.Target) []DriftRevert {
	prefixes := withheldPaths[stacks.TargetSwarm]
	if target == stacks.TargetStandalone {
		prefixes = withheldPaths[stacks.TargetStandalone]
	}
	out := slices.Clone(rows)
	for i, r := range out {
		driverOption := target != stacks.TargetStandalone && underDriverOptions(r.Path)
		if r.Change != RevertChanged || !underAny(r.Path, prefixes) && !driverOption {
			continue
		}
		if r.Live != "" {
			out[i].Live = redact.Placeholder
		}
		if r.Desired != "" {
			out[i].Desired = redact.Placeholder
		}
	}
	return out
}

// underAny reports whether path is one of prefixes or a leaf below one of them.
func underAny(path string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(p string) bool {
		return path == p || strings.HasPrefix(path, p+".") || strings.HasPrefix(path, p+"[")
	})
}

// mountsOfSpec and driverOptionsOfMount bound the path of a volume driver option of a swarm service: the mounts are a
// list, so the path reads TaskTemplate.ContainerSpec.Mounts[<target>].VolumeOptions.DriverConfig.Options.<name>, which
// no prefix of withheldPaths reaches.
const (
	mountsOfSpec         = "TaskTemplate.ContainerSpec.Mounts"
	driverOptionsOfMount = ".VolumeOptions.DriverConfig.Options"
)

// underDriverOptions reports whether path is the driver options of some mount, or a leaf below them.
func underDriverOptions(path string) bool {
	rest, ok := strings.CutPrefix(path, mountsOfSpec+"[")
	if !ok {
		return false
	}
	_, below, found := strings.Cut(rest, "]"+driverOptionsOfMount)
	return found && (below == "" || below[0] == '.' || below[0] == '[')
}

// withheldSlot is one value of a spec that was replaced: the JSON it held and the JSON that replaced it.
type withheldSlot struct{ was, now string }

// redactSpec returns spec with its withheld fields replaced, and each replaced field by its path. A spec that is
// empty, null or not an object is returned as it is: it holds no field to withhold.
func redactSpec(spec json.RawMessage, target stacks.Target) (json.RawMessage, map[string]withheldSlot) {
	if len(spec) == 0 {
		return spec, nil
	}
	dec := json.NewDecoder(bytes.NewReader(spec))
	dec.UseNumber()
	var tree map[string]any
	if err := dec.Decode(&tree); err != nil || tree == nil {
		return spec, nil
	}
	w := &withholder{slots: map[string]withheldSlot{}}
	if target == stacks.TargetStandalone {
		w.standalone(tree)
	} else {
		w.swarm(tree)
	}
	raw, err := json.Marshal(tree)
	if err != nil {
		// Never pass a spec on that could not be re-encoded: the values in it were not withheld.
		return json.RawMessage("null"), w.slots
	}
	return raw, w.slots
}

// withholder replaces the withheld fields of one spec tree in place and remembers what it replaced.
type withholder struct{ slots map[string]withheldSlot }

func (w *withholder) record(path string, was, now any) {
	w.slots[path] = withheldSlot{was: jsonOf(was), now: jsonOf(now)}
}

func jsonOf(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(raw)
}

// swarm withholds the fields of a swarm.ServiceSpec tree.
func (w *withholder) swarm(spec map[string]any) {
	tt, ok := spec["TaskTemplate"].(map[string]any)
	if !ok {
		return
	}
	if cs, ok := tt["ContainerSpec"].(map[string]any); ok {
		const base = "TaskTemplate.ContainerSpec"
		w.environment(cs, "Env", base+".Env")
		w.argv(cs, "Command", base+".Command")
		w.argv(cs, "Args", base+".Args")
		if hc, ok := cs["Healthcheck"].(map[string]any); ok {
			w.healthcheck(hc, base+".Healthcheck.Test", "Test")
		}
		w.mounts(cs)
	}
	if ld, ok := tt["LogDriver"].(map[string]any); ok {
		w.options(ld, "Options", "TaskTemplate.LogDriver.Options")
	}
}

// standalone withholds the fields of a compose service tree (stacks.ServiceJSON).
func (w *withholder) standalone(svc map[string]any) {
	w.environment(svc, "environment", "environment")
	w.argv(svc, "command", "command")
	w.argv(svc, "entrypoint", "entrypoint")
	if hc, ok := svc["healthcheck"].(map[string]any); ok {
		w.healthcheck(hc, "healthcheck.test", "test")
	}
	if lg, ok := svc["logging"].(map[string]any); ok {
		w.options(lg, "options", "logging.options")
	}
}

// environment withholds the values of an environment: a list of "NAME=value" (keyed in a path as the review's diff
// keys it, path[NAME]) or, for a compose service, a map from NAME to its value, where null is a variable that
// takes its value from the host and holds nothing to withhold.
func (w *withholder) environment(parent map[string]any, key, path string) {
	switch env := parent[key].(type) {
	case nil:
	case []any:
		for i, entry := range env {
			s, ok := entry.(string)
			if !ok {
				env[i] = redact.Placeholder
				w.record(path+"["+strconv.Itoa(i)+"]", entry, redact.Placeholder)
				continue
			}
			name, _, hasValue := strings.Cut(s, "=")
			if !hasValue {
				continue
			}
			env[i] = name + "=" + redact.Placeholder
			w.record(path+"["+name+"]", s, env[i])
		}
	case map[string]any:
		for name, value := range env {
			if value == nil {
				continue
			}
			env[name] = redact.Placeholder
			w.record(path+"."+name, value, redact.Placeholder)
		}
	default:
		parent[key] = redact.Placeholder
		w.record(path, env, redact.Placeholder)
	}
}

// argv withholds a command line: a list that holds anything becomes one Placeholder.
func (w *withholder) argv(parent map[string]any, key, path string) {
	switch v := parent[key].(type) {
	case nil:
	case []any:
		if len(v) == 0 {
			return
		}
		parent[key] = []any{redact.Placeholder}
		w.record(path, v, parent[key])
	default:
		parent[key] = redact.Placeholder
		w.record(path, v, redact.Placeholder)
	}
}

// healthcheck withholds the command of a health check; the first element is its mode and stays.
func (w *withholder) healthcheck(hc map[string]any, path, key string) {
	switch v := hc[key].(type) {
	case nil:
	case []any:
		if len(v) < 2 {
			return
		}
		hc[key] = []any{v[0], redact.Placeholder}
		w.record(path, v, hc[key])
	default:
		hc[key] = redact.Placeholder
		w.record(path, v, redact.Placeholder)
	}
}

// options withholds every value of the options of a driver; the keys stay.
func (w *withholder) options(parent map[string]any, key, path string) {
	switch opts := parent[key].(type) {
	case nil:
	case map[string]any:
		for name, value := range opts {
			opts[name] = redact.Placeholder
			w.record(path+"."+name, value, redact.Placeholder)
		}
	default:
		parent[key] = redact.Placeholder
		w.record(path, opts, redact.Placeholder)
	}
}

// mounts withholds every value of the volume driver options of the mounts; the keys stay.
func (w *withholder) mounts(cs map[string]any) {
	var mounts []any
	switch v := cs["Mounts"].(type) {
	case nil:
		return
	case []any:
		mounts = v
	default:
		cs["Mounts"] = redact.Placeholder
		w.record(mountsOfSpec, v, redact.Placeholder)
		return
	}
	names := mountNames(mounts)
	for i, entry := range mounts {
		path := mountsOfSpec + "[" + names[i] + "]"
		mount, ok := entry.(map[string]any)
		if !ok {
			if entry != nil {
				mounts[i] = redact.Placeholder
				w.record(path, entry, redact.Placeholder)
			}
			continue
		}
		volume := w.object(mount, "VolumeOptions", path+".VolumeOptions")
		driver := w.object(volume, "DriverConfig", path+".VolumeOptions.DriverConfig")
		if driver != nil {
			w.options(driver, "Options", path+driverOptionsOfMount)
		}
	}
}

// object is parent[key] as an object, nil when parent has none. A value that is not an object is not a shape the
// engine sends, so it is withheld whole.
func (w *withholder) object(parent map[string]any, key, path string) map[string]any {
	switch v := parent[key].(type) {
	case nil:
		return nil
	case map[string]any:
		return v
	default:
		parent[key] = redact.Placeholder
		w.record(path, v, redact.Placeholder)
		return nil
	}
}

// mountNames is how the review's diff names each mount of a list: by its target while every mount has one of its own,
// else by its place.
func mountNames(mounts []any) []string {
	names, seen := make([]string, len(mounts)), map[string]bool{}
	for i, entry := range mounts {
		mount, _ := entry.(map[string]any)
		target, _ := mount["Target"].(string)
		if target == "" || seen[target] {
			for i := range names {
				names[i] = strconv.Itoa(i)
			}
			return names
		}
		names[i], seen[target] = target, true
	}
	return names
}

// differingSlots are the paths replaced on both sides whose values differed and now read alike.
func differingSlots(cur, next map[string]withheldSlot) []string {
	var paths []string
	for path, c := range cur {
		n, ok := next[path]
		if ok && c.was != n.was && c.now == n.now {
			paths = append(paths, path)
		}
	}
	return paths
}

// mergePaths is the union of two lists of paths, sorted, each once. It is nil when both are empty.
func mergePaths(a, b []string) []string {
	all := append(slices.Clone(a), b...)
	if len(all) == 0 {
		return nil
	}
	sort.Strings(all)
	return slices.Compact(all)
}
