package manifest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"image/png"
	"io"
	"maps"
	"net"
	"net/textproto"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const extensionName = "com.lumenlan.kite"
const mcpSchema = "https://agent-plugins.org/schemas/1.0.0/mcp.schema.json"
const DefaultTimeoutSec = 30
const MaxTimeoutSec = 45
const MaxIconBytes = 256 << 10
const MaxViewBytes = 2 << 20

var (
	ErrProtocolUnsupported  = errors.New("plugin_protocol_unsupported")
	ErrRequiresUnsupported  = errors.New("plugin_requires_unsupported")
	ErrViewInvalid          = errors.New("view_invalid")
	namePattern             = regexp.MustCompile(`^[a-z][a-z0-9-]{1,39}$`)
	prefixPattern           = regexp.MustCompile(`^[a-z][a-z0-9]{1,15}$`)
	toolPattern             = regexp.MustCompile(`^[a-z][a-z0-9_]{1,40}$`)
	viewNamePattern         = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	coreToolPattern         = regexp.MustCompile(`^[a-z][a-z0-9_]{1,60}$`)
	protocolPattern         = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	semverPattern           = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-([0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*))?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)
	hostPattern             = regexp.MustCompile(`^[a-z0-9*]([a-z0-9*-]{0,61}[a-z0-9*])?$`)
	headerPattern           = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
	iconStyleURL            = regexp.MustCompile(`(?i)url\s*\(\s*['"]?#`)
	viewTagPattern          = regexp.MustCompile(`(?is)<[a-z][^>]*>`)
	viewExternalAttrPattern = regexp.MustCompile(`(?i)\b(?:src|href)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))`)
)

type InputError struct {
	Field string
}

func (e *InputError) Error() string { return "mcp_input_invalid: " + e.Field }

type LocalText struct {
	ZH string `json:"zh"`
	EN string `json:"en"`
}

type Manifest struct {
	Name        string
	Version     string
	Description string
	Extension
	Servers map[string]Server
	Icon    *IconRef `json:"icon,omitempty"`
}

type IconRef struct {
	SHA256 string `json:"sha256"`
	Type   string `json:"type"`
}

type Icon struct {
	IconRef
	Body []byte
}

// SelectIcon prefers a safe SVG and falls back to a decodable PNG.
func SelectIcon(candidates map[string][]byte) (Icon, bool) {
	for _, candidate := range []struct {
		path, contentType string
		valid             func([]byte) bool
	}{
		{"assets/icon.svg", "image/svg+xml", validIconSVG},
		{"assets/icon.png", "image/png", validIconPNG},
	} {
		body := candidates[candidate.path]
		if len(body) == 0 || len(body) > MaxIconBytes || !candidate.valid(body) {
			continue
		}
		sum := sha256.Sum256(body)
		return Icon{IconRef: IconRef{SHA256: hex.EncodeToString(sum[:]), Type: candidate.contentType}, Body: body}, true
	}
	return Icon{}, false
}

func validIconPNG(body []byte) bool {
	cfg, err := png.DecodeConfig(bytes.NewReader(body))
	if err != nil || cfg.Width < 16 || cfg.Width > 1024 || cfg.Height < 16 || cfg.Height > 1024 {
		return false
	}
	_, err = png.Decode(bytes.NewReader(body))
	return err == nil
}

func validIconSVG(body []byte) bool {
	decoder := xml.NewDecoder(bytes.NewReader(body))
	depth, styleDepth := 0, 0
	root, declaration := false, false
	var style strings.Builder
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return root && depth == 0
		}
		if err != nil {
			return false
		}
		switch token := token.(type) {
		case xml.Directive:
			return false
		case xml.ProcInst:
			if token.Target != "xml" || root || declaration {
				return false
			}
			declaration = true
		case xml.StartElement:
			name := strings.ToLower(token.Name.Local)
			if depth == 0 {
				if root || token.Name.Local != "svg" || token.Name.Space != "http://www.w3.org/2000/svg" {
					return false
				}
				root = true
			}
			depth++
			if name == "script" || name == "foreignobject" || styleDepth != 0 {
				return false
			}
			if name == "style" {
				styleDepth = depth
			}
			for _, attr := range token.Attr {
				name := strings.ToLower(attr.Name.Local)
				value := strings.TrimSpace(attr.Value)
				if strings.HasPrefix(name, "on") {
					return false
				}
				switch name {
				case "href":
					if !strings.HasPrefix(value, "#") && !strings.HasPrefix(value, "data:image/png;base64,") &&
						!strings.HasPrefix(value, "data:image/jpeg;base64,") {
						return false
					}
				case "style":
					if !validIconStyle(value) {
						return false
					}
				}
			}
		case xml.EndElement:
			if styleDepth == depth {
				if !validIconStyle(style.String()) {
					return false
				}
				styleDepth = 0
				style.Reset()
			}
			depth--
		case xml.CharData:
			if depth == 0 && strings.TrimSpace(string(token)) != "" {
				return false
			}
			if styleDepth != 0 {
				style.Write(token)
			}
		}
	}
}

func validIconStyle(style string) bool {
	// Reject CSS escapes and comments so they cannot hide imports or URL functions.
	style = strings.ToLower(style)
	style = iconStyleURL.ReplaceAllString(style, "")
	return !strings.Contains(style, "@import") && !strings.Contains(style, "url(") &&
		!strings.Contains(style, "/*") && !strings.Contains(style, `\`)
}

type Extension struct {
	Protocol      string          `json:"protocol"`
	ToolPrefix    string          `json:"toolPrefix"`
	DisplayName   LocalText       `json:"displayName"`
	Category      string          `json:"category"`
	Hosts         []string        `json:"hosts"`
	Tools         map[string]Tool `json:"tools"`
	ReconcileTool string          `json:"reconcileTool,omitempty"`
	Credentials   *Credentials    `json:"credentials,omitempty"`
	Cards         []Card          `json:"cards,omitempty"`
	App           *App            `json:"app,omitempty"`
	Requires      []string        `json:"requires,omitempty"`
}

type App struct {
	Views []AppView `json:"views"`
	Entry string    `json:"entry"`
	Uses  []string  `json:"uses"`
	Nav   AppNav    `json:"nav,omitempty"`
}

type AppView struct {
	Name  string    `json:"name"`
	File  string    `json:"file"`
	Title LocalText `json:"title"`
}

type AppNav struct {
	Default string `json:"default,omitempty"`
}

type ResourceAction struct {
	Action    string                     `json:"action"`
	Kinds     []string                   `json:"kinds"`
	Arguments map[string]json.RawMessage `json:"arguments,omitempty"`
}

type Tool struct {
	Server         string          `json:"server,omitempty"`
	Risk           string          `json:"risk,omitempty"`
	Label          LocalText       `json:"label"`
	Description    LocalText       `json:"description,omitempty"`
	PreviewTool    string          `json:"previewTool,omitempty"`
	ConfirmWrite   bool            `json:"confirmWrite,omitempty"`
	Internal       bool            `json:"internal,omitempty"`
	Reconcilable   bool            `json:"reconcilable,omitempty"`
	Role           string          `json:"role,omitempty"`
	TopUpURL       string          `json:"topUpUrl,omitempty"`
	TimeoutSec     int             `json:"timeoutSec,omitempty"`
	ResourceAction *ResourceAction `json:"resourceAction,omitempty"`
}

// ViewFiles lists the UI view files declared by the manifest.
func (m *Manifest) ViewFiles() []string {
	if m.App == nil {
		return nil
	}
	out := make([]string, 0, len(m.App.Views))
	for _, view := range m.App.Views {
		out = append(out, view.File)
	}
	return out
}

// CheckView checks a single self-contained application view document.
func CheckView(body []byte) error {
	if len(body) == 0 || len(body) > MaxViewBytes || !utf8.Valid(body) {
		return ErrViewInvalid
	}
	text := string(body)
	lower := strings.ToLower(text)
	if !strings.Contains(lower, "<html") && !strings.Contains(lower, "<!doctype html") {
		return ErrViewInvalid
	}
	for _, tag := range viewTagPattern.FindAllString(text, -1) {
		for _, match := range viewExternalAttrPattern.FindAllStringSubmatch(tag, -1) {
			value := ""
			for _, candidate := range match[1:] {
				if candidate != "" {
					value = strings.TrimSpace(candidate)
					break
				}
			}
			if value == "" || strings.HasPrefix(value, "#") || strings.HasPrefix(strings.ToLower(value), "data:") {
				continue
			}
			return ErrViewInvalid
		}
	}
	return nil
}

type Credentials struct {
	Type       string            `json:"type"`
	Fields     []CredentialField `json:"fields"`
	Help       LocalText         `json:"help"`
	PolicyHint []string          `json:"policyHint,omitempty"`
	Header     *CredentialHeader `json:"header,omitempty"`
	FirstParty *FirstParty       `json:"firstParty,omitempty"`
}

type CredentialField struct {
	Key        string    `json:"key"`
	Label      LocalText `json:"label"`
	Secret     bool      `json:"secret"`
	VaultField string    `json:"vaultField"`
}

type CredentialHeader struct {
	Name   string `json:"name"`
	Prefix string `json:"prefix"`
	Field  string `json:"field"`
}

type FirstParty struct {
	Audience string   `json:"audience"`
	Scopes   []string `json:"scopes"`
}

type Card struct {
	ID       string    `json:"id"`
	Position string    `json:"position"`
	Kind     string    `json:"kind"`
	Title    LocalText `json:"title"`
	Tool     string    `json:"tool"`
}

type Server struct {
	Type    string            `json:"type"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Cwd     string            `json:"cwd,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Env     json.RawMessage   `json:"env,omitempty"`
}

// Parse reads the two root files and normalizes the validated Kite extension.
func Parse(pluginJSON, mcpJSON []byte) (*Manifest, error) {
	pluginUnique := uniqueJSONKeys(json.NewDecoder(bytes.NewReader(pluginJSON)))
	var metadata map[string]json.RawMessage
	if json.Unmarshal(pluginJSON, &metadata) != nil || metadata == nil {
		return nil, &InputError{Field: "plugin.json"}
	}
	for _, key := range slices.Sorted(maps.Keys(metadata)) {
		switch key {
		case "$schema", "name", "version", "description", "author", "homepage",
			"repository", "license", "keywords", "extensions":
		default:
			return nil, &InputError{Field: key}
		}
	}
	var p struct {
		Name        string                     `json:"name"`
		Version     string                     `json:"version"`
		Description string                     `json:"description"`
		Extensions  map[string]json.RawMessage `json:"extensions"`
	}
	if !pluginUnique || json.Unmarshal(pluginJSON, &p) != nil {
		return nil, &InputError{Field: "plugin.json"}
	}
	var m Manifest
	m.Name, m.Version, m.Description = p.Name, p.Version, p.Description
	if err := json.Unmarshal(p.Extensions[extensionName], &m.Extension); err != nil {
		var field *json.UnmarshalTypeError
		if errors.As(err, &field) && field.Field != "" {
			return nil, &InputError{Field: field.Field}
		}
		return nil, &InputError{Field: "extensions." + extensionName}
	}
	mcpUnique := uniqueJSONKeys(json.NewDecoder(bytes.NewReader(mcpJSON)))
	var config map[string]json.RawMessage
	if json.Unmarshal(mcpJSON, &config) != nil || config == nil {
		return nil, &InputError{Field: "mcp.json"}
	}
	for _, key := range slices.Sorted(maps.Keys(config)) {
		if key != "$schema" && key != "mcpServers" {
			return nil, &InputError{Field: key}
		}
	}
	if !mcpUnique {
		return nil, &InputError{Field: "mcp.json"}
	}
	var schema string
	if json.Unmarshal(config["$schema"], &schema) != nil || schema != mcpSchema {
		return nil, &InputError{Field: "$schema"}
	}
	if json.Unmarshal(config["mcpServers"], &m.Servers) != nil || m.Servers == nil {
		return nil, &InputError{Field: "mcpServers"}
	}
	var serverFields map[string]map[string]json.RawMessage
	if json.Unmarshal(config["mcpServers"], &serverFields) != nil {
		return nil, &InputError{Field: "mcpServers"}
	}
	for _, name := range slices.Sorted(maps.Keys(m.Servers)) {
		server, fields := m.Servers[name], serverFields[name]
		if server.Type == "streamable-http" {
			for _, key := range []string{"command", "args", "cwd", "env"} {
				if _, present := fields[key]; present {
					return nil, &InputError{Field: "mcpServers." + name + "." + key}
				}
			}
		}
		if server.Type == "stdio" {
			if _, present := fields["args"]; present && server.Args == nil {
				return nil, &InputError{Field: "mcpServers." + name + ".args"}
			}
			if _, present := fields["cwd"]; present && server.Cwd == "" {
				return nil, &InputError{Field: "mcpServers." + name + ".cwd"}
			}
		}
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Check duplicate keys before decoding maps so a second tool with the same
// name cannot replace the first declaration.
func uniqueJSONKeys(decoder *json.Decoder) bool {
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	switch token {
	case json.Delim('{'):
		seen := make(map[string]bool)
		for decoder.More() {
			key, err := decoder.Token()
			name, ok := key.(string)
			// encoding/json matches struct fields case-insensitively, so keys
			// differing only in case would let readers disagree on the value.
			name = strings.ToLower(name)
			if err != nil || !ok || seen[name] {
				return false
			}
			seen[name] = true
			if !uniqueJSONKeys(decoder) {
				return false
			}
		}
		_, err = decoder.Token()
	case json.Delim('['):
		for decoder.More() {
			if !uniqueJSONKeys(decoder) {
				return false
			}
		}
		_, err = decoder.Token()
	}
	return err == nil
}

// Validate checks the manifest and fills defaults, including remote hosts.
func (m *Manifest) Validate() error {
	switch {
	case !namePattern.MatchString(m.Name):
		return &InputError{Field: "name"}
	case len(m.Version) > 64 || !validSemver(m.Version):
		return &InputError{Field: "version"}
	case !prefixPattern.MatchString(m.ToolPrefix) || reservedPrefix(m.ToolPrefix):
		return &InputError{Field: "toolPrefix"}
	case m.Category != "ops" && m.Category != "product" && m.Category != "other":
		return &InputError{Field: "category"}
	case !hasLabel(m.DisplayName):
		return &InputError{Field: "displayName"}
	}
	v := protocolPattern.FindStringSubmatch(m.Protocol)
	if v == nil {
		return ErrProtocolUnsupported
	}
	minor, err := strconv.ParseUint(v[2], 10, 64)
	if v[1] != "1" || err != nil || minor > 1 {
		return ErrProtocolUnsupported
	}
	if err := m.validateServers(); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(m.Tools)) {
		t := m.Tools[name]
		if err := m.validateTool(name, &t); err != nil {
			return err
		}
		m.Tools[name] = t
	}
	if m.ReconcileTool != "" {
		t := m.Tools[m.ReconcileTool]
		if !t.Internal || t.Risk != "read" {
			return &InputError{Field: "reconcileTool"}
		}
	}
	if err := m.validateResourceActions(); err != nil {
		return err
	}
	if err := m.validateCredentials(); err != nil {
		return err
	}
	if err := m.validateCards(); err != nil {
		return err
	}
	if len(m.Requires) != 0 {
		return ErrRequiresUnsupported
	}
	return m.validateApp(protocolPattern.FindStringSubmatch(m.Protocol)[2] == "1")
}

func (m *Manifest) validateResourceActions() error {
	seen := make(map[string]bool)
	for _, name := range slices.Sorted(maps.Keys(m.Tools)) {
		t := m.Tools[name]
		action := t.ResourceAction
		if action == nil {
			continue
		}
		field := "tools." + name + ".resourceAction"
		switch action.Action {
		case "start", "stop", "reboot":
			if t.Risk != "write" && t.Risk != "cost" && t.Risk != "delete" {
				return &InputError{Field: field}
			}
		case "delete", "release":
			if t.Risk != "delete" {
				return &InputError{Field: field}
			}
		default:
			return &InputError{Field: field}
		}
		if len(action.Kinds) == 0 || len(action.Kinds) > 8 {
			return &InputError{Field: field}
		}
		for _, kind := range action.Kinds {
			kind = strings.TrimSpace(kind)
			if kind == "" || len(kind) > 64 {
				return &InputError{Field: field}
			}
			key := action.Action + "\x00" + kind
			if seen[key] {
				return &InputError{Field: field}
			}
			seen[key] = true
		}
		if len(action.Arguments) > 32 {
			return &InputError{Field: field}
		}
		for key, raw := range action.Arguments {
			if key == "" || len(key) > 128 || !validActionArgument(raw) {
				return &InputError{Field: field}
			}
		}
	}
	return nil
}

func validActionArgument(raw json.RawMessage) bool {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	switch v := value.(type) {
	case string:
		if strings.HasPrefix(v, "$") {
			switch v {
			case "$id", "$name", "$region", "$kind":
				return true
			}
			return false
		}
		return len(v) <= 1024
	case float64, bool:
		return true
	default:
		return false
	}
}

func (m *Manifest) validateApp(protocol11 bool) error {
	app := m.App
	if app == nil {
		return nil
	}
	if !protocol11 {
		return &InputError{Field: "app"}
	}
	if len(app.Views) < 1 || len(app.Views) > 8 {
		return &InputError{Field: "app.views"}
	}
	names := make(map[string]bool)
	for _, view := range app.Views {
		if !viewNamePattern.MatchString(view.Name) || names[view.Name] {
			return &InputError{Field: "app.views"}
		}
		if !strings.HasPrefix(view.File, "com.lumenlan.kite/ui/") || !strings.HasSuffix(view.File, ".html") ||
			!validLocalPath(view.File) {
			return &InputError{Field: "app.views.file"}
		}
		if strings.TrimSpace(view.Title.ZH) == "" || strings.TrimSpace(view.Title.EN) == "" ||
			utf8.RuneCountInString(view.Title.ZH) > 24 || utf8.RuneCountInString(view.Title.EN) > 24 {
			return &InputError{Field: "app.views.title"}
		}
		names[view.Name] = true
	}
	if !names[app.Entry] {
		return &InputError{Field: "app.entry"}
	}
	if app.Nav.Default == "" {
		app.Nav.Default = "shown"
	}
	if app.Nav.Default != "shown" && app.Nav.Default != "hidden" {
		return &InputError{Field: "app.nav"}
	}
	if len(app.Uses) < 1 || len(app.Uses) > 64 {
		return &InputError{Field: "app.uses"}
	}
	for _, selector := range app.Uses {
		switch {
		case selector == "self:*":
		case selector == "category:ops":
		case strings.HasPrefix(selector, "category:"):
			return &InputError{Field: "app.uses"}
		case strings.HasPrefix(selector, "kite:"):
			if !coreToolPattern.MatchString(strings.TrimPrefix(selector, "kite:")) {
				return &InputError{Field: "app.uses"}
			}
		case strings.HasPrefix(selector, "self:"):
			return &InputError{Field: "app.uses"}
		default:
			tool, ok := m.Tools[selector]
			if !ok || tool.Internal {
				return &InputError{Field: "app.uses"}
			}
		}
	}
	return nil
}

func validSemver(version string) bool {
	match := semverPattern.FindStringSubmatch(version)
	if match == nil {
		return false
	}
	for id := range strings.SplitSeq(match[5], ".") {
		if len(id) > 1 && id[0] == '0' && strings.Trim(id, "0123456789") == "" {
			return false
		}
	}
	return true
}

func reservedPrefix(prefix string) bool {
	switch prefix {
	case "kite", "lumenlan", "mcp", "get", "search", "load", "call":
		return true
	}
	return false
}

func hasLabel(label LocalText) bool {
	return strings.TrimSpace(label.ZH) != "" || strings.TrimSpace(label.EN) != ""
}

func validHost(host string) bool {
	if net.ParseIP(host) != nil {
		return true
	}
	if len(host) > 253 || strings.Count(host, "*") > 1 {
		return false
	}
	labels := strings.Split(host, ".")
	for i, label := range labels {
		if !hostPattern.MatchString(label) {
			return false
		}
		// A wildcard needs at least two fixed labels after it, so it cannot
		// stand for every name under a top-level domain such as *.com.
		if strings.Contains(label, "*") && len(labels)-i-1 < 2 {
			return false
		}
	}
	return true
}

func (m *Manifest) validateServers() error {
	if len(m.Servers) > 2 {
		return &InputError{Field: "mcpServers"}
	}
	hosts := make(map[string]struct{})
	for _, host := range m.Hosts {
		host = strings.ToLower(host)
		if !validHost(host) {
			return &InputError{Field: "hosts"}
		}
		hosts[host] = struct{}{}
	}
	for _, name := range slices.Sorted(maps.Keys(m.Servers)) {
		s := m.Servers[name]
		field := "mcpServers." + name
		switch s.Type {
		case "stdio":
			relative, ok := strings.CutPrefix(s.Command, "./")
			if !ok || !validLocalPath(relative) || s.URL != "" || len(s.Headers) > 0 {
				return &InputError{Field: field + ".command"}
			}
			if len(s.Args) > 32 {
				return &InputError{Field: field + ".args"}
			}
			for _, arg := range s.Args {
				if len(arg) > 1024 || strings.ContainsRune(arg, 0) ||
					strings.Contains(strings.NewReplacer("${PLUGIN_ROOT}", "", "${PLUGIN_DATA}", "").Replace(arg), "${") {
					return &InputError{Field: field + ".args"}
				}
			}
			if !validLocalCwd(s.Cwd) {
				return &InputError{Field: field + ".cwd"}
			}
		case "streamable-http":
			u, err := url.Parse(s.URL)
			if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || u.Fragment != "" || s.Command != "" {
				return &InputError{Field: field + ".url"}
			}
			host := strings.ToLower(u.Hostname())
			if !validHost(host) {
				return &InputError{Field: field + ".url"}
			}
			hosts[host] = struct{}{}
			headers := make(map[string]string, len(s.Headers))
			for key, value := range s.Headers {
				canonical := textproto.CanonicalMIMEHeaderKey(key)
				_, duplicate := headers[canonical]
				if duplicate || !headerPattern.MatchString(key) || strings.ContainsAny(value, "\r\n\x00") {
					return &InputError{Field: field + ".headers"}
				}
				if secretHeader(canonical) {
					return &InputError{Field: field + ".headers"}
				}
				headers[canonical] = value
			}
			s.Headers = headers
		default:
			return &InputError{Field: field + ".type"}
		}
		if len(s.Env) > 0 {
			return &InputError{Field: field + ".env"}
		}
		m.Servers[name] = s
	}
	m.Hosts = slices.Sorted(maps.Keys(hosts))
	return nil
}

func validLocalPath(relative string) bool {
	return relative != "" && relative != "." && relative != ".." &&
		path.Clean(relative) == relative && !strings.HasPrefix(relative, "/") &&
		!strings.HasPrefix(relative, "../") && !strings.ContainsAny(relative, "\\:\x00") &&
		!strings.Contains(relative, "${")
}

func validLocalCwd(cwd string) bool {
	switch cwd {
	case "", "${PLUGIN_ROOT}", "${PLUGIN_DATA}":
		return true
	}
	for _, prefix := range []string{"./", "${PLUGIN_ROOT}/", "${PLUGIN_DATA}/"} {
		if relative, ok := strings.CutPrefix(cwd, prefix); ok {
			return validLocalPath(relative)
		}
	}
	return false
}

func (m *Manifest) validateTool(name string, t *Tool) error {
	field := "tools." + name
	if !toolPattern.MatchString(name) || len(m.ToolPrefix)+1+len(name) > 48 {
		return &InputError{Field: field}
	}
	if t.Server == "" && len(m.Servers) == 1 {
		for server := range m.Servers {
			t.Server = server
		}
	}
	if _, ok := m.Servers[t.Server]; !ok || t.Server == "" {
		return &InputError{Field: field + ".server"}
	}
	if !hasLabel(t.Label) {
		return &InputError{Field: field + ".label"}
	}
	switch t.Risk {
	case "":
		t.Risk = "unrated"
	case "read", "write", "unrated":
	case "cost", "delete":
		if t.PreviewTool == "" {
			return &InputError{Field: field + ".previewTool"}
		}
	default:
		return &InputError{Field: field + ".risk"}
	}
	if t.PreviewTool != "" && m.Tools[t.PreviewTool].Risk != "read" {
		return &InputError{Field: field + ".previewTool"}
	}
	if t.Reconcilable && m.ReconcileTool == "" {
		return &InputError{Field: "reconcileTool"}
	}
	switch t.Role {
	case "", "health", "billing", "resources", "quote_server", "create_server", "release_preview", "release_server":
	default:
		return &InputError{Field: field + ".role"}
	}
	if t.TopUpURL != "" {
		u, err := url.Parse(t.TopUpURL)
		if t.Role != "billing" || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
			return &InputError{Field: field + ".topUpUrl"}
		}
	}
	if t.TimeoutSec == 0 {
		t.TimeoutSec = DefaultTimeoutSec
	}
	if t.TimeoutSec < 0 || t.TimeoutSec > MaxTimeoutSec {
		return &InputError{Field: field + ".timeoutSec"}
	}
	return nil
}

func (m *Manifest) validateCredentials() error {
	c := m.Credentials
	if c == nil {
		return nil
	}
	if c.Type == "" && c.FirstParty == nil {
		return &InputError{Field: "credentials.type"}
	}
	fields := make(map[string]bool)
	for i, f := range c.Fields {
		if f.Key == "" || f.VaultField == "" || !hasLabel(f.Label) || fields[f.Key] {
			return &InputError{Field: fmt.Sprintf("credentials.fields.%d", i)}
		}
		fields[f.Key] = true
	}
	if c.Header != nil || c.FirstParty != nil {
		remote := false
		for _, s := range m.Servers {
			if s.Type == "streamable-http" {
				remote = true
				break
			}
		}
		if !remote {
			return &InputError{Field: "credentials"}
		}
	}
	if c.Header != nil && (c.FirstParty != nil || !headerPattern.MatchString(c.Header.Name) ||
		!fields[c.Header.Field] || strings.ContainsAny(c.Header.Prefix, "\r\n\x00")) {
		return &InputError{Field: "credentials.header"}
	}
	if c.Header != nil {
		for name, server := range m.Servers {
			if _, ok := server.Headers[textproto.CanonicalMIMEHeaderKey(c.Header.Name)]; ok {
				return &InputError{Field: "mcpServers." + name + ".headers"}
			}
		}
	}
	if c.FirstParty != nil && strings.TrimSpace(c.FirstParty.Audience) == "" {
		return &InputError{Field: "credentials.firstParty.audience"}
	}
	return nil
}

// SecretKeyName reports whether a field, query or header name, ignoring case,
// "_" and "-", is one that carries a secret value. Relay uses the same list
// for service endpoints and change payloads.
func SecretKeyName(name string) bool {
	switch strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(name)) {
	case "token", "accesstoken", "refreshtoken", "clientsecret", "oauthclientsecret", "apikey", "key", "secret", "password", "authorization":
		return true
	default:
		return false
	}
}

// secretHeader also rejects header names with any secret word as one part,
// such as X-Access-Key or X-Auth-Token.
func secretHeader(name string) bool {
	if SecretKeyName(name) {
		return true
	}
	lower := strings.ToLower(strings.ReplaceAll(name, "_", "-"))
	if strings.Contains(lower, "api-key") || strings.Contains(lower, "apikey") {
		return true
	}
	for part := range strings.SplitSeq(lower, "-") {
		switch part {
		case "authorization", "cookie", "token", "secret", "password", "credential", "key":
			return true
		}
	}
	return false
}

func (m *Manifest) validateCards() error {
	if len(m.Cards) > 6 {
		return &InputError{Field: "cards"}
	}
	ids := make(map[string]bool)
	for i, card := range m.Cards {
		validPosition := card.Position == "plugin_detail" || card.Position == "ops_connection"
		validKind := card.Kind == "status" || card.Kind == "metric" || card.Kind == "list" || card.Kind == "actions"
		if card.ID == "" || ids[card.ID] || !hasLabel(card.Title) || !validPosition || !validKind ||
			m.Tools[card.Tool].Risk != "read" {
			return &InputError{Field: fmt.Sprintf("cards.%d", i)}
		}
		ids[card.ID] = true
	}
	return nil
}
