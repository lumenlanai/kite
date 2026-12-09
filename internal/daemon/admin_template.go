package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/wire"
)

const (
	adminSudo   = "/usr/bin/sudo"
	adminShell  = "/bin/sh"
	adminPrefix = "printf '\\033]7799;kite-admin;%s\\007' \"$1\"; shift\n"
)

type adminInitiators uint8

const (
	adminWeb adminInitiators = 1 << iota
	adminAgent
)

type adminTemplate struct {
	name            string
	platforms       []string
	params          []adminParam
	derive          func(args map[string]string) (adminDerived, error)
	script          string
	timeout         time.Duration
	summary         map[string]string
	initiators      adminInitiators
	noPasswordTrial bool
	onFinished      func(args map[string]string, outcome string)
}

type adminParam struct {
	name   string
	values func() []string
}

type adminDerived struct {
	positional      []string
	positionalNames []string
	summaryParams   map[string]string
}

type adminTemplateError struct{ Code string }

func (e *adminTemplateError) Error() string { return e.Code }

var (
	adminTemplatesMu     sync.RWMutex
	adminTemplates       = map[string]adminTemplate{}
	adminTemplateName    = regexp.MustCompile(`^[a-z][a-z0-9_]{2,63}$`)
	adminEnumValue       = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	adminFileName        = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)
	adminScriptForbidden = regexp.MustCompile("\\beval\\b|`|\\$\\(")
)

func registerAdminTemplate(t adminTemplate) {
	if !adminTemplateName.MatchString(t.name) || t.timeout < time.Second || t.timeout > 10*time.Minute ||
		t.timeout%time.Second != 0 || t.derive == nil || t.script == "" || !utf8.ValidString(t.script) ||
		strings.ContainsRune(t.script, 0) || adminScriptForbidden.MatchString(t.script) ||
		t.summary["zh"] == "" || t.summary["en"] == "" ||
		t.initiators == 0 || t.initiators & ^(adminWeb|adminAgent) != 0 || len(t.platforms) == 0 {
		panic("invalid administrator template: " + t.name)
	}
	for _, platform := range t.platforms {
		if platform != "linux" && platform != "darwin" {
			panic("invalid administrator template platform: " + t.name)
		}
	}
	seen := map[string]bool{}
	for _, p := range t.params {
		if !adminEnumValue.MatchString(p.name) || seen[p.name] || p.values == nil {
			panic("invalid administrator template parameter: " + t.name)
		}
		seen[p.name] = true
	}
	adminTemplatesMu.Lock()
	defer adminTemplatesMu.Unlock()
	if _, exists := adminTemplates[t.name]; exists {
		panic("duplicate administrator template: " + t.name)
	}
	adminTemplates[t.name] = t
}

func adminTemplateByName(name string) (adminTemplate, bool) {
	adminTemplatesMu.RLock()
	defer adminTemplatesMu.RUnlock()
	t, ok := adminTemplates[name]
	return t, ok
}

func fireAdminTemplateFinished(name string, args map[string]string, outcome string) {
	if t, ok := adminTemplateByName(name); ok && t.onFinished != nil {
		t.onFinished(maps.Clone(args), outcome)
	}
}

func listAdminTemplates() []wire.AdminTemplateInfo {
	adminTemplatesMu.RLock()
	snapshot := maps.Clone(adminTemplates)
	adminTemplatesMu.RUnlock()
	result := make([]wire.AdminTemplateInfo, 0, len(snapshot))
	for _, name := range slices.Sorted(maps.Keys(snapshot)) {
		t := snapshot[name]
		if !slices.Contains(t.platforms, runtime.GOOS) {
			continue
		}
		info := wire.AdminTemplateInfo{Name: name, Summary: maps.Clone(t.summary), Params: make([]wire.AdminTemplateParam, 0, len(t.params))}
		for _, p := range t.params {
			values := make([]string, 0)
			for _, value := range p.values() {
				if adminEnumValue.MatchString(value) && !slices.Contains(values, value) {
					values = append(values, value)
				}
			}
			info.Params = append(info.Params, wire.AdminTemplateParam{Name: p.name, Values: values})
		}
		result = append(result, info)
	}
	return result
}

func deriveAdminTemplate(req wire.AdminRunRequest, initiator string) (adminTemplate, adminDerived, error) {
	t, ok := adminTemplateByName(req.Template)
	if !ok || req.Kind != "template" || len(req.Argv) != 0 || !slices.Contains(t.platforms, runtime.GOOS) {
		return t, adminDerived{}, &adminTemplateError{Code: "template_unknown"}
	}
	if initiator == "web" && t.initiators&adminWeb == 0 || initiator == "agent" && t.initiators&adminAgent == 0 {
		return t, adminDerived{}, &adminTemplateError{Code: "template_unavailable"}
	}
	if len(req.Args) != len(t.params) {
		return t, adminDerived{}, &adminTemplateError{Code: "template_args_invalid"}
	}
	for _, p := range t.params {
		value := req.Args[p.name]
		if !adminEnumValue.MatchString(value) || !slices.Contains(p.values(), value) {
			return t, adminDerived{}, &adminTemplateError{Code: "template_args_invalid"}
		}
	}
	derived, err := t.derive(maps.Clone(req.Args))
	if err == nil {
		err = validateAdminPositional(derived, t.noPasswordTrial)
	}
	return t, derived, err
}

func validateAdminPositional(d adminDerived, trial bool) error {
	invalid := &adminTemplateError{Code: "template_args_invalid"}
	if len(d.positional) > 9 || len(d.positionalNames) != len(d.positional) {
		return invalid
	}
	for i, value := range d.positional {
		name := d.positionalNames[i]
		body := strings.HasSuffix(name, "body")
		limit := 4 << 10
		if body {
			limit = 64 << 10
		}
		if len(value) > limit || !utf8.ValidString(value) || !adminEnumValue.MatchString(name) {
			return invalid
		}
		for _, b := range []byte(value) {
			if (b < 0x20 || b == 0x7f) && !(body && (b == '\n' || b == '\t')) {
				return invalid
			}
		}
		switch {
		case strings.HasSuffix(name, "path"):
			resolved, err := filepath.EvalSymlinks(value)
			if trial || err != nil || !filepath.IsAbs(value) || resolved != value {
				return invalid
			}
		case strings.HasSuffix(name, "sha256"):
			if !ids.ValidSHA256Hex(value) {
				return invalid
			}
		case strings.HasSuffix(name, "name"):
			if !adminFileName.MatchString(value) || value == "." || value == ".." {
				return invalid
			}
		}
	}
	return nil
}

func buildAdminArgv(t adminTemplate, derived adminDerived, prompt, nonce string, trial bool) []string {
	argv := []string{adminSudo}
	if trial {
		argv = append(argv, "-n", "-k")
	} else {
		argv = append(argv, "-k", "-p", prompt)
	}
	argv = append(argv, "--", adminShell, "-euc", adminPrefix+t.script, "kite-admin", nonce)
	return append(argv, derived.positional...)
}

func adminArgvFingerprint(t adminTemplate, derived adminDerived) string {
	argv := buildAdminArgv(t, derived, "", "", true)
	// Drop trial-only -n and the nonce slot after normalizing to a prompt-free argv.
	argv = slices.Delete(argv, 1, 2)
	argv = slices.Delete(argv, 7, 8)
	encoded, _ := json.Marshal(argv)
	hash := sha256.Sum256(encoded)
	return hex.EncodeToString(hash[:])
}

func adminDisplay(t adminTemplate, d adminDerived, prompt string) wire.AdminRunDisplay {
	summary := make(map[string]string, 2)
	names := slices.Sorted(maps.Keys(d.summaryParams))
	replacements := make([]string, 0, len(names)*2)
	for _, name := range names {
		replacements = append(replacements, "{"+name+"}", d.summaryParams[name])
	}
	replacer := strings.NewReplacer(replacements...)
	for _, lang := range []string{"zh", "en"} {
		summary[lang] = replacer.Replace(t.summary[lang])
	}
	argv := buildAdminArgv(t, d, prompt, "<nonce>", false)
	for i, arg := range argv {
		argv[i] = "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
	}
	return wire.AdminRunDisplay{Summary: summary, Command: t.script, Full: strings.Join(argv, " "), Lines: []string{}}
}

func adminTemplateReason(err error) string {
	var e *adminTemplateError
	if errors.As(err, &e) && adminEnumValue.MatchString(e.Code) {
		return e.Code
	}
	return "template_unavailable"
}
