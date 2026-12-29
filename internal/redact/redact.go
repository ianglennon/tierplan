// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package redact keeps secret-bearing values from reaching a browser that may not
// see them (D-15a, AUTH-07). Masking happens on the server: an environment
// variable's value is never put in a response unless the caller holds
// secrets.reveal on that environment, so no amount of client-side hiding is
// relied on. Every endpoint that returns a container's or service's environment
// (the inspect views of Phase 4 and Phase 6) must send it through Env, with
// CanReveal deciding the second argument. A document that is sent as it is
// structured (a container, service, volume or image inspect) is masked with
// Placeholder, "<hidden>", the one sentinel there is (D-39).
package redact

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ianglennon/tierplan/internal/rbac"
)

// EnvVar is one environment variable as a browser receives it. Value is empty
// and omitted while Masked is true, so the masked form carries the name and
// nothing of the value, not even its length.
type EnvVar struct {
	Name   string `json:"name" doc:"The variable's name"`
	Value  string `json:"value,omitempty" doc:"The variable's value; absent while masked"`
	Masked bool   `json:"masked" doc:"True when the value was withheld because the caller may not reveal secrets on this environment"`
}

// Placeholder stands for a value withheld from a document that is sent as it is
// structured, such as the raw inspect of a container.
const Placeholder = "<hidden>"

// OptionVar is one option of a log driver as a browser receives it. The values of
// these options can hold credentials (a syslog address with a password, a Splunk
// token), so they are masked exactly as environment values are.
type OptionVar struct {
	Name   string `json:"name" doc:"The option's name"`
	Value  string `json:"value,omitempty" doc:"The option's value; absent while masked"`
	Masked bool   `json:"masked" doc:"True when the value was withheld because the caller may not reveal secrets on this environment"`
}

// Options turns a map of driver options into OptionVars sorted by name. With reveal
// false every value is withheld.
func Options(opts map[string]string, reveal bool) []OptionVar {
	out := make([]OptionVar, 0, len(opts))
	for _, name := range slices.Sorted(maps.Keys(opts)) {
		if reveal {
			out = append(out, OptionVar{Name: name, Value: opts[name]})
			continue
		}
		out = append(out, OptionVar{Name: name, Masked: true})
	}
	return out
}

// Env turns the "NAME=value" strings Docker reports into EnvVars, in the same
// order. The name is everything before the first "=", the value everything after
// it, so a value that holds "=" stays whole; an entry with no "=" is a name with
// an empty value. With reveal false every value is withheld.
func Env(env []string, reveal bool) []EnvVar {
	out := make([]EnvVar, 0, len(env))
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if reveal {
			out = append(out, EnvVar{Name: name, Value: value})
			continue
		}
		out = append(out, EnvVar{Name: name, Masked: true})
	}
	return out
}

// Argv withholds a command line from a caller who may not reveal secrets. A command,
// an entrypoint or a health check is routinely where a password or token is passed
// (--requirepass, -p<password>, --api-key=, a DSN), so it is treated like an
// environment value: with reveal false a non-empty argv becomes one Placeholder and
// masked is true; an empty one has nothing to withhold and stays as it is.
func Argv(argv []string, reveal bool) (out []string, masked bool) {
	if reveal || len(argv) == 0 {
		return argv, false
	}
	return []string{Placeholder}, true
}

// CanReveal says whether p may see secret values on envID: exactly when the
// Checker allows secrets.reveal there, which an Admin, an Operator granted the
// extra and an instance admin hold. A missing Checker or principal, and any
// failure to decide, is no.
func CanReveal(ctx context.Context, c *rbac.Checker, p *rbac.Principal, envID string) bool {
	if c == nil || p == nil {
		return false
	}
	return c.Check(ctx, p, rbac.Requirement{Perm: rbac.PermSecretsReveal, Scope: rbac.ScopeEnvironment}, envID).Allowed
}

// MaskContainerInspect prepares the raw inspect document of a container for a
// browser. With reveal true the document is returned as it is and masked is
// false. Otherwise the value of every Config.Env entry ("NAME=value" becomes
// "NAME=<hidden>") is replaced by Placeholder and the rest of the document is kept
// as it was, re-encoded with two-space indentation; every HostConfig.LogConfig.Config
// option value is replaced the same way, and every value of the volume driver options
// of HostConfig.Mounts, the mounts as the container was asked for. The command line is withheld too, wherever
// the document carries it: Config.Cmd, Config.Entrypoint, Path and Args become one
// Placeholder when they are not empty, and the command of Config.Healthcheck.Test is
// replaced while its mode (CMD, CMD-SHELL, NONE) stays. masked is true when anything was
// replaced. Numbers keep their exact digits. A document that is not a JSON object
// is an error, never passed through, so a malformed answer cannot carry a value
// past the mask.
func MaskContainerInspect(raw []byte, reveal bool) (out []byte, masked bool, err error) {
	if reveal {
		return raw, false, nil
	}
	doc, err := decodeObject(raw, "container inspect")
	if err != nil {
		return nil, false, err
	}
	if maskArgv(doc, "Args") {
		masked = true
	}
	if path, ok := doc["Path"].(string); ok && path != "" {
		doc["Path"] = Placeholder
		masked = true
	}
	if cfg, ok := doc["Config"].(map[string]any); ok {
		for _, key := range []string{"Cmd", "Entrypoint"} {
			if maskArgv(cfg, key) {
				masked = true
			}
		}
		if hc, ok := cfg["Healthcheck"].(map[string]any); ok {
			if test, ok := hc["Test"].([]any); ok && len(test) > 1 {
				// The first element is the mode, not a secret; the rest is the command.
				hc["Test"] = []any{test[0], Placeholder}
				masked = true
			}
		}
		if env, ok := cfg["Env"].([]any); ok && maskEnvEntries(env) {
			masked = true
		}
	}
	// The log driver's options can hold credentials too (a Splunk token, a syslog
	// address with a password): every value goes, the option names stay.
	if host, ok := doc["HostConfig"].(map[string]any); ok {
		// A mount's volume driver options can hold the password of a share.
		if maskMountsDoc(host, "Mounts") {
			masked = true
		}
		if lc, ok := host["LogConfig"].(map[string]any); ok {
			if opts, ok := lc["Config"].(map[string]any); ok {
				for name := range opts {
					opts[name] = Placeholder
					masked = true
				}
			}
		}
	}
	out, err = encodeObject(doc, "container inspect")
	return out, masked, err
}

// maskEnvEntries replaces the value of every "NAME=value" entry of env by Placeholder, in
// place, and an entry that is not text altogether: the name is not a secret, the value is. An
// entry with no "=" has no value to withhold. It reports whether it replaced something.
func maskEnvEntries(env []any) (masked bool) {
	for i, e := range env {
		kv, isString := e.(string)
		if !isString {
			env[i] = Placeholder
			masked = true
			continue
		}
		if name, _, hasValue := strings.Cut(kv, "="); hasValue {
			env[i] = name + "=" + Placeholder
			masked = true
		}
	}
	return masked
}

// maskArgv replaces the array at m[key] by one Placeholder when it has any element.
// Anything else at that key (absent, null, empty) has nothing to withhold. It reports
// whether it replaced something.
func maskArgv(m map[string]any, key string) bool {
	switch v := m[key].(type) {
	case []any:
		if len(v) > 0 {
			m[key] = []any{Placeholder}
			return true
		}
	case string:
		// Not a shape the engine sends for an argv: withhold rather than pass it on.
		if v != "" {
			m[key] = []any{Placeholder}
			return true
		}
	}
	return false
}

// MaskVolumeInspect prepares the raw inspect document of a volume for a browser. With
// reveal true the document is returned as it is and masked is false. Otherwise the value of
// every entry of Options (the driver options, which for a remote share can hold its
// password) is replaced by Placeholder, the names are kept and the rest of the document is
// as it was, re-encoded with two-space indentation. masked is true when anything was
// replaced. A document that is not a JSON object is an error, never passed through.
func MaskVolumeInspect(raw []byte, reveal bool) (out []byte, masked bool, err error) {
	if reveal {
		return raw, false, nil
	}
	doc, err := decodeObject(raw, "volume inspect")
	if err != nil {
		return nil, false, err
	}
	switch opts := doc["Options"].(type) {
	case map[string]any:
		for name := range opts {
			opts[name] = Placeholder
			masked = true
		}
	case nil:
	default:
		// Options that are not a map of text are not a shape the engine sends: withhold
		// them whole rather than pass something unknown through.
		doc["Options"] = Placeholder
		masked = true
	}
	out, err = encodeObject(doc, "volume inspect")
	return out, masked, err
}

// MaskImageInspect prepares the raw inspect document of an image for a browser. With reveal
// true the document is returned as it is and masked is false. Otherwise the value of every
// entry of the image configuration's environment, Config.Env and the ContainerConfig.Env an
// older engine also sends ("NAME=value" becomes "NAME=<hidden>"), is replaced by Placeholder:
// a build can bake a secret into an image's environment. The command (Cmd, Entrypoint, OnBuild)
// and the health check command are withheld exactly as MaskContainerInspect withholds a
// container's, and so are the values of labels whose names say they are secrets (maskLabel). The rest of the document is kept as
// it was, re-encoded with two-space indentation. masked is true when anything was replaced.
// An environment or a configuration of a shape the engine does not send is withheld whole
// rather than passed through. A document that is not a JSON object is an error, never passed
// through, so a malformed answer cannot carry a value past the mask.
func MaskImageInspect(raw []byte, reveal bool) (out []byte, masked bool, err error) {
	if reveal {
		return raw, false, nil
	}
	doc, err := decodeObject(raw, "image inspect")
	if err != nil {
		return nil, false, err
	}
	for _, section := range []string{"Config", "ContainerConfig"} {
		switch cfg := doc[section].(type) {
		case map[string]any:
			switch env := cfg["Env"].(type) {
			case []any:
				if maskEnvEntries(env) {
					masked = true
				}
			case nil:
			default:
				cfg["Env"] = Placeholder
				masked = true
			}
			// The command a build set can carry a secret too, exactly as a container's does, and
			// so can ONBUILD, which is a list of build instructions. Same rule as a container's.
			for _, key := range []string{"Cmd", "Entrypoint", "OnBuild"} {
				if maskArgv(cfg, key) {
					masked = true
				}
			}
			if hc, ok := cfg["Healthcheck"].(map[string]any); ok {
				if test, ok := hc["Test"].([]any); ok && len(test) > 1 {
					hc["Test"] = []any{test[0], Placeholder}
					masked = true
				}
			}
			switch labels := cfg["Labels"].(type) {
			case map[string]any:
				for name, v := range labels {
					if text, isString := v.(string); isString {
						if shown, changed := maskLabel(name, text); changed {
							labels[name] = shown
							masked = true
						}
					} else if v != nil {
						labels[name] = Placeholder
						masked = true
					}
				}
			case nil:
			default:
				cfg["Labels"] = Placeholder
				masked = true
			}
		case nil:
		default:
			doc[section] = Placeholder
			masked = true
		}
	}
	out, err = encodeObject(doc, "image inspect")
	return out, masked, err
}

// provenanceLabelPrefix is the namespace of the OCI image annotations (source, title, authors,
// revision, ...): public provenance, never a secret, and a name like authors would otherwise
// match the word auth.
const provenanceLabelPrefix = "org.opencontainers.image."

// maskLabel is the value of an image label as a caller who may not reveal secrets sees it, and
// whether it differs from the engine's. The value of a label whose name says it is a secret (see
// secretWords) is withheld whole, and the user-info of any URL in another is. The OCI
// annotations are shown as they are.
func maskLabel(name, value string) (string, bool) {
	if strings.HasPrefix(strings.ToLower(name), provenanceLabelPrefix) {
		return value, false
	}
	if secretName(name) {
		if value == "" {
			return value, false // nothing to withhold
		}
		return Placeholder, true
	}
	shown := maskUserInfo(value)
	return shown, shown != value
}

// MaskLabels returns the labels of an image as a caller sees them. With reveal true they are
// returned as they are. Otherwise a new map is returned, with the values maskLabel withholds
// replaced, and masked says one was. The input is not changed.
func MaskLabels(labels map[string]string, reveal bool) (out map[string]string, masked bool) {
	if reveal || len(labels) == 0 {
		return labels, false
	}
	out = make(map[string]string, len(labels))
	for name, value := range labels {
		shown, changed := maskLabel(name, value)
		out[name] = shown
		masked = masked || changed
	}
	return out, masked
}

// historyKeywords are the build instructions whose text MaskHistoryCommand names.
var historyKeywords = map[string]bool{
	"ADD": true, "ARG": true, "CMD": true, "COPY": true, "ENTRYPOINT": true, "ENV": true, "EXPOSE": true,
	"HEALTHCHECK": true, "LABEL": true, "MAINTAINER": true, "ONBUILD": true, "RUN": true, "SHELL": true,
	"STOPSIGNAL": true, "USER": true, "VOLUME": true, "WORKDIR": true,
}

// MaskHistoryCommand is the command that made an image layer as a caller sees it. With reveal
// true it is returned as the engine gave it. Otherwise only the kind of build instruction is
// kept and its text withheld ("ENV <hidden>", "RUN <hidden>"): a build writes ENV and ARG values
// and the arguments of a RUN into the history verbatim, which is the secret that the image
// inspect hides from the same caller. A command that is not recognised is withheld whole, and an
// empty one stays empty. masked says the text differs from the engine's.
func MaskHistoryCommand(createdBy string, reveal bool) (shown string, masked bool) {
	if reveal || strings.TrimSpace(createdBy) == "" {
		return createdBy, false
	}
	t := strings.TrimSpace(createdBy)
	if rest, shell := strings.CutPrefix(t, "/bin/sh -c "); shell {
		// A classic build: "/bin/sh -c #(nop)  ENV A=b" for a metadata instruction, and
		// "/bin/sh -c apt-get ..." for a RUN.
		nop, isNop := strings.CutPrefix(strings.TrimSpace(rest), "#(nop)")
		if !isNop {
			return "RUN " + Placeholder, true
		}
		t = strings.TrimSpace(nop)
	}
	first, _, _ := strings.Cut(t, " ")
	switch {
	case historyKeywords[strings.ToUpper(first)]:
		return strings.ToUpper(first) + " " + Placeholder, true
	case strings.HasPrefix(first, "|"):
		// "|1 ARG=value /bin/sh -c cmd": a RUN that was given build arguments.
		return "RUN " + Placeholder, true
	}
	return Placeholder, true
}

// decodeObject reads raw as one JSON object, keeping every number with its exact digits. Text
// after the object, or anything but an object, is an error.
func decodeObject(raw []byte, what string) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%s is not a JSON object: %w", what, err)
	}
	if doc == nil {
		return nil, fmt.Errorf("%s is not a JSON object", what)
	}
	if _, err := dec.Token(); err == nil {
		return nil, fmt.Errorf("%s has data after the JSON object", what)
	}
	return doc, nil
}

// encodeObject writes doc with two-space indentation, without escaping HTML and without a
// trailing newline.
func encodeObject(doc map[string]any, what string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode %s: %w", what, err)
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// auditOptionsMax caps the text AuditOptions returns, under the audit log's own limit
// on a detail value.
const auditOptionsMax = 500

// secretWords are the parts of an option name that mark its value as a secret. A volume
// driver may take any option name, so the list errs on the side of masking: a key of any
// kind (apikey, sshkey, key), an auth setting or file, a private key, a certificate and
// an identity file hide their value too, as the audit writer's own key filter already
// treats key as a secret word.
var secretWords = []string{"pass", "secret", "credential", "token", "key", "auth", "private", "cert", "identity"}

// userInfo matches the user[:password]@ part that follows // in a URL or a share path
// (//user:pw@host/share, https://user:pw@host), which holds a credential whatever the
// option is called.
var userInfo = regexp.MustCompile(`//[^/\s@]+@`)

// maskUserInfo replaces the user-info of every URL or share path in value.
func maskUserInfo(value string) string {
	return userInfo.ReplaceAllString(value, "//"+Placeholder+"@")
}

// secretName reports whether an option name says its value is a secret: a password
// (password, passwd, pass), a secret, a credentials file, a token, a key, an auth
// setting, a private key, a certificate or an identity file, in any case.
func secretName(name string) bool {
	lower := strings.ToLower(name)
	for _, w := range secretWords {
		if strings.Contains(lower, w) {
			return true
		}
	}
	return false
}

// AuditOptions renders the driver options of a volume for an audit row: the "name=value"
// pairs sorted by name and joined with "; ", so the row says what was asked for without
// holding a share's password (T-04-55). The user-info of any URL or share path in a value
// (//user:pw@host/share) is replaced by Placeholder. The value of an option whose name
// looks like a secret (see secretWords) is replaced by Placeholder, and so is that part of a comma-separated value such
// as the local driver's o: "addr=h,username=u,password=p" becomes
// "addr=h,username=u,password=<hidden>". The rest of a password that holds a comma (a
// doubled comma is how cifs spells one) would otherwise stay behind, so the pieces with
// no "=" that follow a secret are dropped with it; a plain flag after a password, such as
// rw, is lost from the row for the same reason. The text is cut at 500 bytes without
// splitting a character, after the masking, so a cut can never reveal a value.
func AuditOptions(opts map[string]string) string {
	if len(opts) == 0 {
		return ""
	}
	parts := make([]string, 0, len(opts))
	for _, name := range slices.Sorted(maps.Keys(opts)) {
		value := opts[name]
		if secretName(name) {
			value = Placeholder
		} else {
			value = maskUserInfo(maskSegments(value))
		}
		parts = append(parts, name+"="+value)
	}
	out := strings.Join(parts, "; ")
	if len(out) <= auditOptionsMax {
		return out
	}
	cut := auditOptionsMax
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	return out[:cut]
}

// maskSegments masks the secret segments of a comma-separated option value.
func maskSegments(value string) string {
	segments := strings.Split(value, ",")
	out := make([]string, 0, len(segments))
	afterSecret := false
	for _, seg := range segments {
		name, _, hasValue := strings.Cut(seg, "=")
		switch {
		case hasValue && secretName(name):
			out = append(out, name+"="+Placeholder)
			afterSecret = true
		case !hasValue && afterSecret:
			// What is left of a password that held a comma.
		default:
			out = append(out, seg)
			afterSecret = false
		}
	}
	return strings.Join(out, ",")
}

// webhookPathMarker is the part of a webhook's address that comes before its routing token.
const webhookPathMarker = "/hooks/git/"

// WebhookPlaceholder stands for the routing token of a webhook address in anything that is logged.
const WebhookPlaceholder = "[redacted]"

// WebhookPath is a request path as it may be logged: the routing token in a webhook address (/hooks/git/{token}) is a
// credential, so everything after "/hooks/git/" is replaced by "[redacted]". Any other path is returned as it is. The
// marker is found anywhere in the path, so an address still carrying a base path is covered too.
func WebhookPath(path string) string {
	i := strings.Index(path, webhookPathMarker)
	if i < 0 {
		return path
	}
	return path[:i+len(webhookPathMarker)] + WebhookPlaceholder
}
