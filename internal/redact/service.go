// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package redact

import (
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"
)

// A swarm service's spec carries the same secrets a container does (D-39, AUTH-07): the values
// of its environment, its command line (Command and Args), the command of its health check, the
// values of its log driver's options and the values of the volume driver options of its mounts,
// which for a remote share can hold its password. MaskServiceSpec masks the typed spec and
// MaskServiceInspect the raw document, wherever the service is read, with Placeholder
// ("<hidden>") as the one sentinel, exactly as the container's inspect does.

// MaskServiceSpec returns spec as a caller sees it. With reveal true the spec is returned as it
// is and masked is false. Otherwise the value of every Env entry ("NAME=value" becomes
// "NAME=<hidden>", an entry with no "=" has nothing to hide), the Command and the Args (one
// Placeholder each when they are not empty), the command of Healthcheck.Test (the mode, CMD,
// CMD-SHELL or NONE, stays), every value of the log driver's options and every value of the
// volume driver options of the mounts are replaced; the option names stay. masked is true when
// something was replaced. The slices and maps it changes are copied; spec is not modified.
func MaskServiceSpec(spec swarm.ServiceSpec, reveal bool) (out swarm.ServiceSpec, masked bool) {
	if reveal {
		return spec, false
	}
	out = spec
	if cs := spec.TaskTemplate.ContainerSpec; cs != nil {
		masked = maskContainerSpec(&out, cs) || masked
	}
	if ld := spec.TaskTemplate.LogDriver; ld != nil && len(ld.Options) > 0 {
		opts := maps.Clone(ld.Options)
		for name := range opts {
			opts[name] = Placeholder
		}
		out.TaskTemplate.LogDriver = &swarm.Driver{Name: ld.Name, Options: opts}
		masked = true
	}
	return out, masked
}

// maskContainerSpec puts a masked copy of cs into out and reports whether it replaced anything.
func maskContainerSpec(out *swarm.ServiceSpec, cs *swarm.ContainerSpec) (masked bool) {
	c := *cs
	if len(c.Env) > 0 {
		env := slices.Clone(c.Env)
		for i, kv := range env {
			if name, _, hasValue := strings.Cut(kv, "="); hasValue {
				env[i] = name + "=" + Placeholder
				masked = true
			}
		}
		c.Env = env
	}
	var m bool
	if c.Command, m = Argv(c.Command, false); m {
		masked = true
	}
	if c.Args, m = Argv(c.Args, false); m {
		masked = true
	}
	if hc := c.Healthcheck; hc != nil && len(hc.Test) > 1 {
		// The first element is the mode, not a secret; the rest is the command.
		h := *hc
		h.Test = []string{hc.Test[0], Placeholder}
		c.Healthcheck = &h
		masked = true
	}
	if c.Mounts, m = maskMounts(c.Mounts); m {
		masked = true
	}
	if masked {
		out.TaskTemplate.ContainerSpec = &c
	}
	return masked
}

// MaskServiceInspect prepares the raw inspect document of a service for a browser. With reveal
// true the document is returned as it is and masked is false. Otherwise the same fields
// MaskServiceSpec withholds are replaced under Spec and under PreviousSpec (the spec before the
// last update, which holds the same kinds of secret), and the rest of the document is kept as it
// was, re-encoded with two-space indentation; numbers keep their exact digits. A spec, a
// container spec, an environment, a command, a set of log options, or a mount or its volume
// driver options of a shape the engine does not send is withheld whole rather than passed
// through. masked is true when anything was
// replaced. A document that is not a JSON object is an error, never passed through, so a
// malformed answer cannot carry a value past the mask.
func MaskServiceInspect(raw []byte, reveal bool) (out []byte, masked bool, err error) {
	if reveal {
		return raw, false, nil
	}
	doc, err := decodeObject(raw, "service inspect")
	if err != nil {
		return nil, false, err
	}
	for _, key := range []string{"Spec", "PreviousSpec"} {
		spec, withheld := objectAt(doc, key)
		masked = masked || withheld
		if spec != nil && maskServiceSpecDoc(spec) {
			masked = true
		}
	}
	out, err = encodeObject(doc, "service inspect")
	return out, masked, err
}

// maskServiceSpecDoc masks one spec of an inspect document in place and reports whether it
// replaced something.
func maskServiceSpecDoc(spec map[string]any) (masked bool) {
	tt, withheld := objectAt(spec, "TaskTemplate")
	masked = withheld
	if tt == nil {
		return masked
	}
	if cs, withheld := objectAt(tt, "ContainerSpec"); withheld {
		masked = true
	} else if cs != nil {
		switch env := cs["Env"].(type) {
		case []any:
			if maskEnvEntries(env) {
				masked = true
			}
		case nil:
		default:
			cs["Env"] = Placeholder
			masked = true
		}
		for _, key := range []string{"Command", "Args"} {
			if maskArgv(cs, key) {
				masked = true
			}
		}
		if hc, withheld := objectAt(cs, "Healthcheck"); withheld {
			masked = true
		} else if hc != nil {
			switch test := hc["Test"].(type) {
			case []any:
				if len(test) > 1 {
					hc["Test"] = []any{test[0], Placeholder}
					masked = true
				}
			case nil:
			default:
				hc["Test"] = Placeholder
				masked = true
			}
		}
		if maskMountsDoc(cs, "Mounts") {
			masked = true
		}
	}
	if ld, withheld := objectAt(tt, "LogDriver"); withheld {
		masked = true
	} else if ld != nil {
		switch opts := ld["Options"].(type) {
		case map[string]any:
			for name := range opts {
				opts[name] = Placeholder
				masked = true
			}
		case nil:
		default:
			ld["Options"] = Placeholder
			masked = true
		}
	}
	return masked
}

// driverOptions are the options of a mount's volume driver, nil when it names none.
func driverOptions(m mount.Mount) map[string]string {
	if m.VolumeOptions == nil || m.VolumeOptions.DriverConfig == nil {
		return nil
	}
	return m.VolumeOptions.DriverConfig.Options
}

// withDriverOptions is m with opts for the options of its volume driver. m has a volume driver;
// it is copied, not written into.
func withDriverOptions(m mount.Mount, opts map[string]string) mount.Mount {
	volume, driver := *m.VolumeOptions, *m.VolumeOptions.DriverConfig
	driver.Options = opts
	volume.DriverConfig = &driver
	m.VolumeOptions = &volume
	return m
}

// maskMounts returns mounts with every value of their volume driver options replaced by
// Placeholder, and whether it replaced something. The mounts it changes are copied.
func maskMounts(mounts []mount.Mount) (out []mount.Mount, masked bool) {
	out = mounts
	for i, m := range mounts {
		opts := driverOptions(m)
		if len(opts) == 0 {
			continue
		}
		hidden := make(map[string]string, len(opts))
		for name := range opts {
			hidden[name] = Placeholder
		}
		if !masked {
			out, masked = slices.Clone(mounts), true
		}
		out[i] = withDriverOptions(m, hidden)
	}
	return out, masked
}

// maskMountsDoc is maskMounts for the list of mounts at obj[key] of an inspect document, in
// place. A list, a mount, its volume options, its driver or the driver's options of a shape the
// engine does not send is withheld whole.
func maskMountsDoc(obj map[string]any, key string) (masked bool) {
	var mounts []any
	switch v := obj[key].(type) {
	case []any:
		mounts = v
	case nil:
		return false
	default:
		obj[key] = Placeholder
		return true
	}
	for i, e := range mounts {
		m, ok := e.(map[string]any)
		if !ok {
			if e != nil {
				mounts[i], masked = Placeholder, true
			}
			continue
		}
		volume, withheld := objectAt(m, "VolumeOptions")
		masked = masked || withheld
		if volume == nil {
			continue
		}
		driver, withheld := objectAt(volume, "DriverConfig")
		masked = masked || withheld
		if driver == nil {
			continue
		}
		opts, withheld := objectAt(driver, "Options")
		masked = masked || withheld
		for name := range opts {
			opts[name], masked = Placeholder, true
		}
	}
	return masked
}

// objectAt returns m[key] as an object. An absent or null value is nil, false: there is nothing
// to mask. A value that is not an object is not a shape the engine sends, so it is replaced by
// Placeholder and reported withheld.
func objectAt(m map[string]any, key string) (obj map[string]any, withheld bool) {
	switch v := m[key].(type) {
	case map[string]any:
		return v, false
	case nil:
		return nil, false
	default:
		m[key] = Placeholder
		return nil, true
	}
}

var (
	// ErrPlaceholderUnmatched means the submitted spec holds a Placeholder that stands for no
	// current value: a variable, argv, health check command or log option the service does not
	// have, or a volume driver option that no mount of the service gives it (MergeMaskedSpec).
	// The error is a *PlaceholderError naming the field.
	ErrPlaceholderUnmatched = errors.New("redact: a hidden value has nothing to stand for")
	// ErrPlaceholderReserved means a caller who may reveal secrets sent Placeholder, which is
	// reserved for the masked form and cannot be a real value. The error is a *PlaceholderError
	// naming the field.
	ErrPlaceholderReserved = errors.New("redact: the placeholder is reserved and cannot be a value")
)

// PlaceholderError is ErrPlaceholderUnmatched or ErrPlaceholderReserved with the spec path of
// the field. The path names a variable or an option, never a value.
type PlaceholderError struct {
	Err  error
	Path string
}

func (e *PlaceholderError) Error() string { return e.Err.Error() + " (" + e.Path + ")" }
func (e *PlaceholderError) Unwrap() error { return e.Err }

// MergeMaskedSpec puts the values a caller could not see back into the spec they submitted
// (D-09, D-39). current is the spec as Docker holds it now, submitted the spec the caller
// edited, which for a caller without secrets.reveal came from MaskServiceSpec.
//
// Only Placeholder is recognised. Each env entry NAME=<hidden> takes the value of NAME from
// current, the nth entry of a name taking the nth of current so duplicate names stay
// positional; Command or Args equal to [<hidden>] keep the current argv; a health check test of
// [mode, <hidden>] keeps the current command under the submitted mode; a log option whose value
// is <hidden> keeps the current value, while the driver is the one current has; a volume driver
// option that is <hidden> keeps the value of the same option of the mount with the same target,
// while the volume driver is the one that mount has and each spec has one mount at that target.
// An entry the caller removed is gone, and a value they typed replaces the old one. A
// Placeholder with nothing to stand for is ErrPlaceholderUnmatched, and a volume driver option
// that holds Placeholder among other text is ErrPlaceholderReserved.
//
// With reveal true the caller saw every value, so Placeholder in those fields can only be a
// real value typed by mistake: it is ErrPlaceholderReserved and nothing is merged.
// Neither spec is modified.
func MergeMaskedSpec(current, submitted swarm.ServiceSpec, reveal bool) (swarm.ServiceSpec, error) {
	if reveal {
		if err := reservedIn(submitted); err != nil {
			return swarm.ServiceSpec{}, err
		}
		return submitted, nil
	}
	out := submitted
	if cs := submitted.TaskTemplate.ContainerSpec; cs != nil {
		c := *cs
		var cur swarm.ContainerSpec
		if cc := current.TaskTemplate.ContainerSpec; cc != nil {
			cur = *cc
		}
		var err error
		if c.Env, err = mergeEnv(cur.Env, c.Env); err != nil {
			return swarm.ServiceSpec{}, err
		}
		if c.Command, err = mergeArgv(cur.Command, c.Command, containerSpecPath+"Command"); err != nil {
			return swarm.ServiceSpec{}, err
		}
		if c.Args, err = mergeArgv(cur.Args, c.Args, containerSpecPath+"Args"); err != nil {
			return swarm.ServiceSpec{}, err
		}
		if c.Healthcheck, err = mergeHealthcheck(cur.Healthcheck, c.Healthcheck); err != nil {
			return swarm.ServiceSpec{}, err
		}
		if c.Mounts, err = mergeMounts(cur.Mounts, c.Mounts); err != nil {
			return swarm.ServiceSpec{}, err
		}
		out.TaskTemplate.ContainerSpec = &c
	}
	ld, err := mergeLogDriver(current.TaskTemplate.LogDriver, submitted.TaskTemplate.LogDriver)
	if err != nil {
		return swarm.ServiceSpec{}, err
	}
	out.TaskTemplate.LogDriver = ld
	return out, nil
}

const (
	containerSpecPath = "TaskTemplate.ContainerSpec."
	logOptionsPath    = "TaskTemplate.LogDriver.Options"
)

// envValue splits an env entry; hidden is true when its value is exactly Placeholder.
func envValue(kv string) (name string, hidden bool) {
	name, v, has := strings.Cut(kv, "=")
	return name, has && v == Placeholder
}

// reservedIn finds a Placeholder in a secret-bearing field of a spec a revealing caller sent.
func reservedIn(spec swarm.ServiceSpec) error {
	reserved := func(path string) error { return &PlaceholderError{Err: ErrPlaceholderReserved, Path: path} }
	if cs := spec.TaskTemplate.ContainerSpec; cs != nil {
		for _, kv := range cs.Env {
			if name, hidden := envValue(kv); hidden {
				return reserved(containerSpecPath + "Env[" + name + "]")
			}
		}
		if slices.Contains(cs.Command, Placeholder) {
			return reserved(containerSpecPath + "Command")
		}
		if slices.Contains(cs.Args, Placeholder) {
			return reserved(containerSpecPath + "Args")
		}
		if hc := cs.Healthcheck; hc != nil && len(hc.Test) > 1 && slices.Contains(hc.Test[1:], Placeholder) {
			return reserved(containerSpecPath + "Healthcheck.Test")
		}
		for _, m := range cs.Mounts {
			opts := driverOptions(m)
			for _, name := range slices.Sorted(maps.Keys(opts)) {
				if strings.Contains(opts[name], Placeholder) {
					return reserved(driverOptionPath(m.Target, name))
				}
			}
		}
	}
	if ld := spec.TaskTemplate.LogDriver; ld != nil {
		for _, name := range slices.Sorted(maps.Keys(ld.Options)) {
			if ld.Options[name] == Placeholder {
				return reserved(logOptionsPath + "[" + name + "]")
			}
		}
	}
	return nil
}

// driverOptionPath is the spec path of one volume driver option, its mount named by its target.
func driverOptionPath(target, name string) string {
	return containerSpecPath + "Mounts[" + target + "].VolumeOptions.DriverConfig.Options[" + name + "]"
}

// onlyMountAt is the one mount of mounts at target; no mount or more than one is not ok.
func onlyMountAt(mounts []mount.Mount, target string) (found mount.Mount, ok bool) {
	for _, m := range mounts {
		if m.Target != target {
			continue
		}
		if ok {
			return mount.Mount{}, false
		}
		found, ok = m, true
	}
	return found, ok
}

// mounted says whether one of mounts is of source.
func mounted(mounts []mount.Mount, source string) bool {
	return slices.ContainsFunc(mounts, func(m mount.Mount) bool { return m.Source == source })
}

// mergeMounts puts back each volume driver option submitted as Placeholder: the value of the same
// option of the mount of cur at the same target, while the volume driver is the one that mount
// has. A target that either list has twice names no mount, so nothing is taken for it, nor for a
// volume that cur mounts elsewhere: it would be made with the options of another one.
func mergeMounts(cur, sub []mount.Mount) ([]mount.Mount, error) {
	out := sub
	copied := false
	for i, m := range sub {
		opts := driverOptions(m)
		var merged map[string]string
		for _, name := range slices.Sorted(maps.Keys(opts)) {
			if opts[name] != Placeholder {
				if strings.Contains(opts[name], Placeholder) {
					return nil, &PlaceholderError{Err: ErrPlaceholderReserved, Path: driverOptionPath(m.Target, name)}
				}
				continue
			}
			v, ok := "", false
			_, one := onlyMountAt(sub, m.Target)
			if was, found := onlyMountAt(cur, m.Target); one && found && driverOptions(was) != nil &&
				was.VolumeOptions.DriverConfig.Name == m.VolumeOptions.DriverConfig.Name &&
				(m.Source == "" || m.Source == was.Source || !mounted(cur, m.Source)) {
				v, ok = was.VolumeOptions.DriverConfig.Options[name]
			}
			if !ok {
				return nil, &PlaceholderError{Err: ErrPlaceholderUnmatched, Path: driverOptionPath(m.Target, name)}
			}
			if merged == nil {
				merged = maps.Clone(opts)
			}
			merged[name] = v
		}
		if merged == nil {
			continue
		}
		if !copied {
			out, copied = slices.Clone(sub), true
		}
		out[i] = withDriverOptions(m, merged)
	}
	return out, nil
}

// mergeEnv replaces each NAME=<hidden> by the entry of the same name and position in cur.
func mergeEnv(cur, sub []string) ([]string, error) {
	if !slices.ContainsFunc(sub, func(kv string) bool { _, hidden := envValue(kv); return hidden }) {
		return sub, nil
	}
	byName := map[string][]string{}
	for _, kv := range cur {
		name, _, _ := strings.Cut(kv, "=")
		byName[name] = append(byName[name], kv)
	}
	seen := map[string]int{}
	out := make([]string, len(sub))
	for i, kv := range sub {
		name, hidden := envValue(kv)
		if !hidden {
			name, _, _ = strings.Cut(kv, "=")
		}
		n := seen[name]
		seen[name]++
		if !hidden {
			out[i] = kv
			continue
		}
		entries := byName[name]
		if n >= len(entries) || !strings.Contains(entries[n], "=") {
			return nil, &PlaceholderError{Err: ErrPlaceholderUnmatched, Path: containerSpecPath + "Env[" + name + "]"}
		}
		out[i] = entries[n]
	}
	return out, nil
}

// mergeArgv keeps the current argv for a submitted one that is exactly [Placeholder].
func mergeArgv(cur, sub []string, path string) ([]string, error) {
	if !slices.Contains(sub, Placeholder) {
		return sub, nil
	}
	if len(sub) == 1 && len(cur) > 0 {
		return slices.Clone(cur), nil
	}
	return nil, &PlaceholderError{Err: ErrPlaceholderUnmatched, Path: path}
}

// mergeHealthcheck keeps the current command of a health check whose test is [mode, Placeholder],
// under the submitted mode.
func mergeHealthcheck(cur, sub *container.HealthConfig) (*container.HealthConfig, error) {
	if sub == nil || len(sub.Test) < 2 || !slices.Contains(sub.Test[1:], Placeholder) {
		return sub, nil
	}
	if len(sub.Test) != 2 || cur == nil || len(cur.Test) < 2 {
		return nil, &PlaceholderError{Err: ErrPlaceholderUnmatched, Path: containerSpecPath + "Healthcheck.Test"}
	}
	h := *sub
	h.Test = append([]string{sub.Test[0]}, cur.Test[1:]...)
	return &h, nil
}

// mergeLogDriver keeps the current value of each log option submitted as Placeholder, while the
// driver is the one the service has.
func mergeLogDriver(cur, sub *swarm.Driver) (*swarm.Driver, error) {
	if sub == nil {
		return nil, nil
	}
	hiddenAny := false
	for _, v := range sub.Options {
		hiddenAny = hiddenAny || v == Placeholder
	}
	if !hiddenAny {
		return sub, nil
	}
	opts := maps.Clone(sub.Options)
	for _, name := range slices.Sorted(maps.Keys(sub.Options)) {
		if sub.Options[name] != Placeholder {
			continue
		}
		v, ok := "", false
		if cur != nil && cur.Name == sub.Name {
			v, ok = cur.Options[name]
		}
		if !ok {
			return nil, &PlaceholderError{Err: ErrPlaceholderUnmatched, Path: logOptionsPath + "[" + name + "]"}
		}
		opts[name] = v
	}
	return &swarm.Driver{Name: sub.Name, Options: opts}, nil
}

// minScrub is the shortest value ScrubServiceText replaces.
const minScrub = 4

// ScrubServiceText returns text with every secret-bearing value of spec replaced by Placeholder:
// the values of its environment, each element of its Command and Args, the command of its health
// check, the values of its log options and what is secret in the options of its mounts' volume drivers
// (driverSecrets). Docker echoes parts of a spec in some of its error
// messages, and a caller who may not reveal secrets must not read them there (Pitfall 7). A value
// shorter than four characters is left alone, since it cannot be told from the prose around it.
func ScrubServiceText(text string, spec swarm.ServiceSpec) string {
	var secrets []string
	add := func(v string) {
		if len(v) >= minScrub {
			secrets = append(secrets, v)
		}
	}
	if cs := spec.TaskTemplate.ContainerSpec; cs != nil {
		for _, kv := range cs.Env {
			if _, v, has := strings.Cut(kv, "="); has {
				add(v)
			}
		}
		for _, v := range cs.Command {
			add(v)
		}
		for _, v := range cs.Args {
			add(v)
		}
		if hc := cs.Healthcheck; hc != nil && len(hc.Test) > 1 {
			for _, v := range hc.Test[1:] {
				add(v)
			}
		}
		for _, m := range cs.Mounts {
			if m.VolumeOptions == nil || m.VolumeOptions.DriverConfig == nil {
				continue
			}
			for name, v := range m.VolumeOptions.DriverConfig.Options {
				driverSecrets(name, v, add)
			}
		}
	}
	if ld := spec.TaskTemplate.LogDriver; ld != nil {
		for _, v := range ld.Options {
			add(v)
		}
	}
	if len(secrets) == 0 {
		return text
	}
	// Longest first, so a value that holds another is replaced whole.
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, 2*len(secrets))
	for _, v := range slices.Compact(secrets) {
		pairs = append(pairs, v, Placeholder)
	}
	return strings.NewReplacer(pairs...).Replace(text)
}

// driverSecrets gives add what is secret in one option of a volume driver, by the rules that the mask has: the value of
// an option whose name is a secret's, the value of a part of a list whose name is one, as the password of a CIFS share's
// "o", and the user and password of a share path. A path, an address and a plain flag are left, since they are what an
// error is about (A2-WR-01).
func driverSecrets(name, value string, add func(string)) {
	for _, m := range userInfo.FindAllString(value, -1) {
		info := strings.TrimSuffix(strings.TrimPrefix(m, "//"), "@")
		add(info)
		if _, password, has := strings.Cut(info, ":"); has {
			add(password)
		}
	}
	parts := strings.Split(value, ",")
	if secretName(name) {
		add(value)
		for _, part := range parts {
			add(part)
		}
		return
	}
	for i, part := range parts {
		of, secret, has := strings.Cut(part, "=")
		if !has || !secretName(of) || secret == "" {
			continue
		}
		// The pieces with no "=" that follow may be the rest of a password that holds a comma, which cifs writes
		// doubled, or plain flags. They are replaced together with what is before them, never on their own.
		// An empty piece is a doubled comma, and what comes after it is of the password also where it holds a "=".
		for j, next := range append([]string{""}, parts[i+1:]...) {
			if strings.Contains(next, "=") && (j < 2 || parts[i+j-1] != "") {
				break
			}
			if j > 0 {
				secret += "," + next
			}
			add(secret)
			add(strings.ReplaceAll(secret, ",,", ","))
			// A password too short to be replaced on its own goes with its name.
			if first, _, _ := strings.Cut(secret, ","); len(first) < minScrub {
				add(of + "=" + secret)
			}
		}
	}
}
