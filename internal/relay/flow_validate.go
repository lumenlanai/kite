package relay

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/lib/dialpolicy"
	"github.com/lumenlanai/kite/wire"
)

const (
	flowDefinitionMax = 64 << 10
	flowScriptMax     = 256 << 10
	flowScriptsMax    = 1 << 20
	flowStepsMax      = 40
	flowPreflightMax  = 8
	flowAsksMax       = 12
	// A test environment may spend at most ¥5, for at most three hours. The
	// vendors need a release time at least half an hour ahead.
	flowEnvironmentCost = 500
	flowEnvironmentMin  = 35
	flowEnvironmentMax  = 180
)

var (
	flowIDPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	flowCommitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	flowSHAPattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	flowEntryArgs     = []string{"version", "rc", "to", "stage", "observeMinutes"}
)

// flowToolLookup answers with the declared tool of an installed plugin that is
// built in or from the directory.
type flowToolLookup func(plugin, name string) (addon.Tool, bool)

type flowValidator struct {
	def      wire.FlowDefinition
	tools    flowToolLookup
	problems []wire.FlowProblem
	inputs   map[string]bool
	earlier  map[string]bool // steps whose output a later one may read
	asks     int
}

func (v *flowValidator) bad(step, field, code string) {
	v.problems = append(v.problems, wire.FlowProblem{StepID: step, Field: field, Code: code})
}

func (v *flowValidator) check(ok bool, step, field, code string) {
	if !ok {
		v.bad(step, field, code)
	}
}

func flowText(s string, limit int) bool { return strings.TrimSpace(s) != "" && len(s) <= limit }

func flowLocal(t wire.LocalText) bool { return flowText(t.ZH, 200) && flowText(t.EN, 200) }

// validateFlow checks a definition and the scripts sent with it. Every problem
// names the step and field it is about.
func validateFlow(def wire.FlowDefinition, scripts map[string]string, tools flowToolLookup) []wire.FlowProblem {
	v := &flowValidator{def: def, tools: tools, inputs: map[string]bool{}, earlier: map[string]bool{}}
	if raw, err := json.Marshal(def); err != nil || len(raw) > flowDefinitionMax {
		v.bad("", "definition", "too_large")
		return v.problems
	}
	v.check(def.Schema == 1, "", "schema", "invalid")
	v.check(flowIDPattern.MatchString(def.Product.ID), "", "product.id", "invalid")
	v.check(flowText(def.Product.Name, 200), "", "product.name", "required")
	environment := def.Kind == wire.FlowKindEnvironment
	v.check(environment || def.Kind == wire.FlowKindRelease, "", "kind", "invalid")
	versions := 0
	for _, input := range def.Inputs {
		v.check(flowIDPattern.MatchString(input.ID) && !v.inputs[input.ID], input.ID, "inputs.id", "invalid")
		v.inputs[input.ID] = true
		v.check(flowLocal(input.Label), input.ID, "inputs.label", "required")
		_, err := regexp.Compile(input.Pattern)
		v.check(err == nil && len(input.Pattern) <= 200, input.ID, "inputs.pattern", "invalid")
		v.check(input.Role == "" || input.Role == "version", input.ID, "inputs.role", "invalid")
		if input.Role == "version" {
			versions++
		}
	}
	v.check(versions <= 1, "", "inputs.role", "too_many")
	cost := def.Limits.Cost
	v.check(cost.AmountMinor >= 0 && (cost.AmountMinor == 0 || len(cost.Currency) == 3), "", "limits.cost", "invalid")
	v.check(def.Limits.Minutes > 0, "", "limits.minutes", "required")
	if environment {
		v.check(cost.AmountMinor <= flowEnvironmentCost && (cost.AmountMinor == 0 || cost.Currency == "CNY"), "", "limits.cost", "too_large")
	}
	v.check(len(def.Preflight) <= flowPreflightMax, "", "preflight", "too_many")
	for _, p := range def.Preflight {
		v.check(flowIDPattern.MatchString(p.ID) && flowLocal(p.Label), p.ID, "preflight", "invalid")
		v.readCheck(p.ID, "preflight.check", &p.Check, false)
	}
	v.check(len(def.Steps) >= 1 && len(def.Steps) <= flowStepsMax, "", "steps", "invalid")
	v.check(len(def.Undo) <= flowStepsMax && len(def.Always) <= flowStepsMax, "", "undo", "too_many")
	ids := map[string]bool{}
	for _, step := range slices.Concat(def.Steps, def.Undo, def.Always) {
		v.check(flowIDPattern.MatchString(step.ID) && !ids[step.ID], step.ID, "id", "duplicate")
		ids[step.ID] = true
		v.step(step, environment)
		v.earlier[step.ID] = true
	}
	v.check(v.asks <= flowAsksMax, "", "steps", "too_many_confirmations")
	v.scripts(scripts)
	v.cleanup()
	return v.problems
}

func (v *flowValidator) step(s wire.FlowStep, environment bool) {
	v.check(flowLocal(s.Label), s.ID, "label", "required")
	v.check(s.TimeoutSec > 0 && s.TimeoutSec <= 21600, s.ID, "timeoutSec", "invalid")
	v.check(s.OnFail == "" || s.OnFail == "pause" || s.OnFail == "undo" || s.OnFail == "finish", s.ID, "onFail", "invalid")
	present := map[string]bool{wire.FlowStepTool: s.Tool != nil, wire.FlowStepEntry: s.Entry != nil,
		wire.FlowStepCheck: s.Check != nil, wire.FlowStepHold: s.Hold != nil}
	if _, known := present[s.Kind]; !known && s.Kind != wire.FlowStepConfirm {
		v.bad(s.ID, "kind", "invalid")
		return
	}
	for kind, has := range present {
		v.check(has == (kind == s.Kind), s.ID, kind, "mismatch")
	}
	retryable := s.Kind == wire.FlowStepEntry
	switch {
	case s.Kind == wire.FlowStepTool && s.Tool != nil:
		definition := v.tool(s.ID, s.Tool)
		retryable = definition.Risk == "read" && definition.Reconcilable
	case s.Kind == wire.FlowStepEntry && s.Entry != nil:
		v.check(!environment, s.ID, "kind", "not_allowed")
		v.entry(s.ID, s.Entry)
	case s.Kind == wire.FlowStepCheck && s.Check != nil:
		v.readCheck(s.ID, "check", s.Check, true)
	case s.Kind == wire.FlowStepHold && s.Hold != nil:
		v.check(s.Hold.MaxMinutes > 0 && s.Hold.MaxMinutes <= 360, s.ID, "hold.maxMinutes", "invalid")
		if s.Hold.While != nil {
			v.readCheck(s.ID, "hold.while", s.Hold.While, false)
		}
	}
	v.check(s.Retry >= 0 && s.Retry <= 3 && (s.Retry == 0 || retryable), s.ID, "retry", "not_allowed")
}

func (v *flowValidator) declared(step, field string, ref *wire.FlowTool) addon.Tool {
	definition, ok := v.tools(ref.Plugin, ref.Name)
	v.check(ok, step, field, "not_installed")
	return definition
}

func (v *flowValidator) tool(id string, t *wire.FlowTool) addon.Tool {
	definition := v.declared(id, "tool.name", t)
	if definition.Risk == "" {
		return definition
	}
	releaseAt, from := v.args(id, "tool.args", t.Args)
	if definition.Risk != "read" {
		v.asks++
	}
	if definition.Risk == "cost" {
		limit := t.Cap
		v.check(limit != nil && limit.AmountMinor > 0 && limit.Currency == v.def.Limits.Cost.Currency, id, "tool.cap", "required")
		// What is billed by time carries its own release time in the request.
		timed := definition.Role == "create_server" || t.MaxMinutes != 0 || releaseAt
		v.check(!timed || t.MaxMinutes > 0, id, "tool.maxMinutes", "required")
		v.check(!timed || releaseAt, id, "tool.args", "release_time_required")
		if timed && v.def.Kind == wire.FlowKindEnvironment {
			v.check(t.MaxMinutes >= flowEnvironmentMin && t.MaxMinutes <= flowEnvironmentMax, id, "tool.maxMinutes", "invalid")
		}
	} else {
		v.check(!releaseAt, id, "tool.args", "not_allowed")
	}
	if definition.Risk == "delete" {
		v.check(t.Deletes != nil && len(t.Deletes.Kinds) > 0 && t.Deletes.Max > 0, id, "tool.deletes", "required")
	}
	v.check(definition.Risk != "unrated" || !from, id, "tool.args", "not_allowed")
	return definition
}

func (v *flowValidator) entry(id string, e *wire.FlowEntry) {
	v.check(flowText(e.Machine, 200), id, "entry.machine", "required")
	v.check(wire.ValidJobEntryName(e.Entry), id, "entry.entry", "invalid")
	v.check(wire.ValidJobMode(e.Mode), id, "entry.mode", "invalid")
	if e.Mode != wire.JobModeProbe {
		v.asks++
	}
	var args map[string]any
	if len(e.Args) > 0 && json.Unmarshal(e.Args, &args) != nil {
		v.bad(id, "entry.args", "invalid")
	}
	for key := range args {
		v.check(slices.Contains(flowEntryArgs, key), id, "entry.args."+key, "not_allowed")
	}
	releaseAt, _ := v.args(id, "entry.args", e.Args)
	v.check(!releaseAt, id, "entry.args", "not_allowed")
	clean := path.Clean(e.Script.Path)
	v.check(e.Script.Path != "" && clean == e.Script.Path && !path.IsAbs(clean) && clean != ".." && !strings.HasPrefix(clean, "../"), id, "entry.script.path", "invalid")
	v.check(flowCommitPattern.MatchString(e.Script.Commit), id, "entry.script.commit", "invalid")
	v.check(flowSHAPattern.MatchString(e.Script.SHA256), id, "entry.script.sha256", "invalid")
}

// scripts: the text sent with a version is only for showing differences, so it
// has to be the text the digest names.
func (v *flowValidator) scripts(scripts map[string]string) {
	total, used := 0, map[string]bool{}
	for _, step := range slices.Concat(v.def.Steps, v.def.Undo, v.def.Always) {
		if step.Entry == nil {
			continue
		}
		text, ok := scripts[step.Entry.Script.Path]
		used[step.Entry.Script.Path] = true
		if !ok {
			v.bad(step.ID, "entry.script", "required")
			continue
		}
		sum := sha256.Sum256([]byte(text))
		v.check(hex.EncodeToString(sum[:]) == step.Entry.Script.SHA256, step.ID, "entry.script.sha256", "mismatch")
	}
	for name, text := range scripts {
		total += len(text)
		v.check(len(text) <= flowScriptMax, "", "scripts."+name, "too_large")
		v.check(used[name], "", "scripts."+name, "not_allowed")
	}
	v.check(total <= flowScriptsMax, "", "scripts", "too_large")
}

func (v *flowValidator) readCheck(step, field string, c *wire.FlowCheck, repeats bool) {
	v.check((c.Tool == nil) != (c.URL == ""), step, field+".url", "invalid")
	if c.Tool != nil {
		definition := v.declared(step, field+".tool", c.Tool)
		v.check(definition.Risk == "" || definition.Risk == "read", step, field+".tool", "not_allowed")
		releaseAt, _ := v.args(step, field+".tool.args", c.Tool.Args)
		v.check(!releaseAt, step, field+".tool.args", "not_allowed")
	}
	if c.URL != "" {
		v.check(flowPublicURL(c.URL), step, field+".url", "not_allowed")
	}
	v.check(flowText(c.Path, 200), step, field+".path", "required")
	v.check(len(c.Equals) > 0, step, field+".equals", "required")
	v.value(step, field+".equals", c.Equals)
	if repeats {
		v.check(c.EverySec >= 10 && c.EverySec <= 300, step, field+".everySec", "invalid")
	}
	if c.FailOn != nil {
		v.check(flowText(c.FailOn.Path, 200) && len(c.FailOn.In) > 0, step, field+".failOn", "invalid")
	}
}

// flowPublicURL is the check on the text of an address. The address it resolves
// to is checked again on every connection.
func flowPublicURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || len(raw) > 2000 {
		return false
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
		return dialpolicy.Allowed(ip, nil)
	}
	return !strings.EqualFold(u.Hostname(), "localhost")
}

func (v *flowValidator) args(step, field string, raw json.RawMessage) (releaseAt, from bool) {
	if len(raw) == 0 {
		return false, false
	}
	var object map[string]any
	if json.Unmarshal(raw, &object) != nil {
		v.bad(step, field, "invalid")
		return false, false
	}
	return v.value(step, field, raw)
}

// value accepts a literal, {"$input": id}, {"$from": "step.path"},
// {"$join": [...]} and, in the arguments of a timed tool, {"$releaseAt": true}.
// There are no expressions.
func (v *flowValidator) value(step, field string, raw json.RawMessage) (releaseAt, from bool) {
	var parsed any
	if json.Unmarshal(raw, &parsed) != nil {
		v.bad(step, field, "invalid")
		return false, false
	}
	var walk func(value any, field string)
	walk = func(value any, field string) {
		switch value := value.(type) {
		case string:
			v.check(!redact.HasSecret([]byte(value)), step, field, "secret")
		case []any:
			for i, item := range value {
				walk(item, field+"."+strconv.Itoa(i))
			}
		case map[string]any:
			for key, item := range value {
				if !strings.HasPrefix(key, "$") {
					// Named values are checked with their names, which is what
					// gives away a password written as a setting.
					if text, ok := item.(string); ok {
						v.check(!redact.HasSecret([]byte(text)) && !redact.HasSecret([]byte(key+"="+text)), step, field+"."+key, "secret")
						continue
					}
					walk(item, field+"."+key)
					continue
				}
				ok := len(value) == 1
				switch key {
				case "$input":
					id, _ := item.(string)
					ok = ok && v.inputs[id]
				case "$from":
					ref, _ := item.(string)
					id, rest, _ := strings.Cut(ref, ".")
					ok, from = ok && v.earlier[id] && rest != "", true
				case "$releaseAt":
					ok, releaseAt = ok && item == true, true
				case "$join":
					parts, list := item.([]any)
					ok = ok && list
					for _, part := range parts {
						switch part := part.(type) {
						case string:
							walk(part, field)
						case map[string]any:
							_, input := part["$input"]
							ok = ok && input
							walk(part, field)
						case float64, bool:
						default:
							ok = false
						}
					}
				default:
					ok = false
				}
				v.check(ok, step, field, "invalid")
			}
		}
	}
	walk(parsed, field)
	return releaseAt, from
}

// cleanup: what a step creates needs a step that deletes it, and in a test
// environment a change needs the same tool again to put it back.
func (v *flowValidator) cleanup() {
	environment := v.def.Kind == wire.FlowKindEnvironment
	closing := v.def.Always
	if !environment {
		closing = slices.Concat(v.def.Always, v.def.Undo)
	}
	for _, step := range v.def.Steps {
		if step.Tool == nil {
			continue
		}
		definition, ok := v.tools(step.Tool.Plugin, step.Tool.Name)
		if !ok {
			continue
		}
		var covered bool
		switch {
		case len(definition.Creates) > 0:
			covered = slices.ContainsFunc(closing, func(c wire.FlowStep) bool {
				if c.Tool == nil || c.Tool.Plugin != step.Tool.Plugin || c.Tool.Deletes == nil {
					return false
				}
				return slices.ContainsFunc(c.Tool.Deletes.Kinds, func(kind string) bool { return slices.Contains(definition.Creates, kind) })
			})
		case environment && definition.Risk == "write":
			covered = slices.ContainsFunc(closing, func(c wire.FlowStep) bool {
				return c.Tool != nil && c.Tool.Plugin == step.Tool.Plugin && c.Tool.Name == step.Tool.Name
			})
		default:
			continue
		}
		v.check(covered, step.ID, "tool.name", "cleanup_missing")
	}
}
