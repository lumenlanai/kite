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

// MaxFileHandlerBytes is the largest file an app may take from the core, and
// what a handler takes when it states no limit of its own.
const MaxFileHandlerBytes = 50 << 20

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
	releaseVersionPattern   = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	semverPattern           = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-([0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*))?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)
	hostPattern             = regexp.MustCompile(`^[a-z0-9*]([a-z0-9*-]{0,61}[a-z0-9*])?$`)
	headerPattern           = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
	iconStyleURL            = regexp.MustCompile(`(?i)url\s*\(\s*['"]?#`)
	viewTagPattern          = regexp.MustCompile(`(?is)<[a-z][^>]*>`)
	extensionPattern        = regexp.MustCompile(`^\.[a-z0-9]{1,12}$`)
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
	Connect       *Connect        `json:"connect,omitempty"`
	Cards         []Card          `json:"cards,omitempty"`
	App           *App            `json:"app,omitempty"`
	Requires      []string        `json:"requires,omitempty"`
	// Protocol 1.3.
	// plugin.json calls this "description". Stored manifests cannot: a 1.2 core
	// would read that key into Manifest.Description, a string.
	Description  LocalText          `json:"blurb,omitzero"`
	Dependencies []Dependency       `json:"dependencies,omitempty"`
	Forwards     map[string]Forward `json:"forwards,omitempty"` // by server name
	// Protocol 1.5.
	Notify *NotifyChannel `json:"notify,omitempty"`
}

// NotifyChannel says the plugin can deliver the core's notifications.
type NotifyChannel struct {
	SendTool string   `json:"sendTool"`
	TestTool string   `json:"testTool,omitempty"` // SendTool when not named
	Events   []string `json:"events"`
}

// Dependency names another plugin whose tools this plugin's app uses.
type Dependency struct {
	Plugin     string    `json:"plugin"`
	MinVersion string    `json:"minVersion"`
	Tools      []string  `json:"tools"`
	Optional   bool      `json:"optional,omitempty"`
	Purpose    LocalText `json:"purpose"`
	// DisplayName is what to call the plugin where the directory cannot say.
	DisplayName LocalText `json:"displayName,omitzero"`
}

// Forward says that a server takes this plugin's tools through one of its own:
// Tool is called with the real name and arguments in the two named fields.
type Forward struct {
	Tool           string `json:"tool"`
	NameField      string `json:"nameField"`
	ArgumentsField string `json:"argumentsField"`
}

type App struct {
	Views []AppView `json:"views"`
	Entry string    `json:"entry"`
	Uses  []string  `json:"uses"`
	Nav   AppNav    `json:"nav,omitempty"`
	Opens []string  `json:"opens,omitempty"` // other apps this one can open
	// Protocol 1.3: what the app asks the person to let it see. It states no
	// reason of its own.
	Permissions []string `json:"permissions,omitempty"`
	// Protocol 1.5: the file types the app's views open.
	FileHandlers []AppFileHandler `json:"fileHandlers,omitempty"`
	// Protocol 1.6: how the host lays out the app's view and where the app can
	// be offered as an entry point.
	Layout    string   `json:"layout,omitempty"`
	Placement []string `json:"placement,omitempty"`
}

// AppFileHandler names the view that opens files with these extensions, and
// optionally the tool that reads their text for an agent.
type AppFileHandler struct {
	View        string   `json:"view"`
	Extensions  []string `json:"extensions"`
	MaxBytes    int64    `json:"maxBytes"`
	ExtractTool string   `json:"extractTool,omitempty"`
}

// UnmarshalJSON fills the default limit only where maxBytes is left out, so
// that a written 0 or null stays invalid.
func (h *AppFileHandler) UnmarshalJSON(data []byte) error {
	type plain AppFileHandler
	limit := int64(MaxFileHandlerBytes)
	out := struct {
		plain
		MaxBytes *int64 `json:"maxBytes"`
	}{MaxBytes: &limit}
	err := json.Unmarshal(data, &out)
	*h = AppFileHandler(out.plain)
	if out.MaxBytes != nil {
		h.MaxBytes = *out.MaxBytes
	}
	return err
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
	Subject        *Subject        `json:"subject,omitempty"`
	ConfirmWrite   bool            `json:"confirmWrite,omitempty"`
	ArgumentNames  ArgumentNames   `json:"argumentNames,omitempty"`
	Internal       bool            `json:"internal,omitempty"`
	Reconcilable   bool            `json:"reconcilable,omitempty"`
	Role           string          `json:"role,omitempty"`
	TopUpURL       string          `json:"topUpUrl,omitempty"`
	TimeoutSec     int             `json:"timeoutSec,omitempty"`
	ResourceAction *ResourceAction `json:"resourceAction,omitempty"`
	Upstream       string          `json:"upstream,omitempty"` // the name a forwarding server knows it by
	InputSchema    json.RawMessage `json:"inputSchema,omitempty"`
	Creates        []string        `json:"creates,omitempty"` // resource kinds a call creates
}

// ArgumentNames names top-level properties of a tool's input definition on the
// card that asks about a call (protocol 1.3).
type ArgumentNames map[string]LocalText

// Subject says where the card that asks about a call finds the words for what
// the call is about (protocol 1.3).
type Subject struct {
	Tool string `json:"tool"` // a read tool of this plugin
	// Path into that tool's structuredContent: fields joined by ".", where
	// "field[key={argument}]" picks the first element whose key equals the
	// argument of the call.
	Path string `json:"path"`
}

var subjectSegment = regexp.MustCompile(`^([A-Za-z0-9_-]+)(?:\[([A-Za-z0-9_-]+)=\{([A-Za-z0-9_-]+)\}\])?$`)

// SubjectStep is one field of a path; Key and Argument pick from a list.
type SubjectStep struct{ Field, Key, Argument string }

// Steps reads Path; ok is false when it is written any other way.
func (s Subject) Steps() (steps []SubjectStep, ok bool) {
	for _, segment := range strings.Split(s.Path, ".") {
		parts := subjectSegment.FindStringSubmatch(segment)
		if parts == nil {
			return nil, false
		}
		steps = append(steps, SubjectStep{Field: parts[1], Key: parts[2], Argument: parts[3]})
	}
	return steps, true
}

func (m *Manifest) validateSubjects(minor uint64) error {
	for _, name := range slices.Sorted(maps.Keys(m.Tools)) {
		t := m.Tools[name]
		if t.Subject == nil {
			continue
		}
		field := "tools." + name + ".subject"
		if minor < 3 || t.PreviewTool != "" {
			return &InputError{Field: field}
		}
		if read, ok := m.Tools[t.Subject.Tool]; !ok || read.Risk != "read" || read.Internal {
			return &InputError{Field: field + ".tool"}
		}
		var input struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		_ = json.Unmarshal(t.InputSchema, &input)
		steps, ok := t.Subject.Steps()
		if !ok || slices.ContainsFunc(steps, func(step SubjectStep) bool {
			_, declared := input.Properties[step.Argument]
			return step.Argument != "" && !declared
		}) {
			return &InputError{Field: field + ".path"}
		}
	}
	return nil
}

// validateArgumentNames checks that a tool names only arguments its own input
// definition declares, in both languages.
func (m *Manifest) validateArgumentNames(minor uint64) error {
	for _, name := range slices.Sorted(maps.Keys(m.Tools)) {
		t := m.Tools[name]
		if t.ArgumentNames == nil {
			continue
		}
		field := "tools." + name + ".argumentNames"
		if minor < 3 {
			return &InputError{Field: field}
		}
		var input struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		_ = json.Unmarshal(t.InputSchema, &input)
		for _, argument := range slices.Sorted(maps.Keys(t.ArgumentNames)) {
			if _, declared := input.Properties[argument]; !declared || !guideText(t.ArgumentNames[argument], maxArgumentNameRunes) {
				return &InputError{Field: field + "." + argument}
			}
		}
	}
	return nil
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
	// A later protocol may shape any key differently, so say it is unsupported
	// before reading the rest.
	var head struct {
		Protocol string `json:"protocol"`
	}
	if json.Unmarshal(p.Extensions[extensionName], &head) == nil && protocolPattern.MatchString(head.Protocol) {
		if _, supported := protocolMinor(head.Protocol); !supported {
			return nil, ErrProtocolUnsupported
		}
	}
	var m Manifest
	m.Name, m.Version, m.Description = p.Name, p.Version, p.Description
	extension := ignoreUnknownKeys(p.Extensions[extensionName])
	var declared struct {
		Description LocalText       `json:"description"`
		Requires    json.RawMessage `json:"requires"`
	}
	err := json.Unmarshal(extension, &m.Extension)
	if err == nil {
		err = json.Unmarshal(extension, &declared)
	}
	if err != nil {
		var field *json.UnmarshalTypeError
		if errors.As(err, &field) && field.Field != "" {
			return nil, &InputError{Field: field.Field}
		}
		return nil, &InputError{Field: "extensions." + extensionName}
	}
	m.Extension.Description = declared.Description
	// 1.3 has no requires key at all, not even a null one.
	if minor, supported := protocolMinor(m.Protocol); supported && minor >= 3 && declared.Requires != nil {
		return nil, &InputError{Field: "requires"}
	}
	if err := retiredConnectKey(p.Extensions[extensionName]); err != nil {
		return nil, err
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

// ignoreUnknownKeys drops the keys a plugin.json of this protocol does not
// have, so they stay unread: "blurb", which only stored manifests use, and,
// before 1.3 and 1.5, the keys those protocols added.
func ignoreUnknownKeys(extension json.RawMessage) json.RawMessage {
	var head struct {
		Protocol string `json:"protocol"`
	}
	if json.Unmarshal(extension, &head) != nil {
		return extension
	}
	minor, supported := protocolMinor(head.Protocol)
	var raw map[string]any
	decoder := json.NewDecoder(bytes.NewReader(extension))
	decoder.UseNumber()
	if decoder.Decode(&raw) != nil {
		return extension
	}
	dropped := false
	drop := func(object any, names ...string) {
		fields, _ := object.(map[string]any)
		for key := range fields {
			if slices.ContainsFunc(names, func(name string) bool { return strings.EqualFold(key, name) }) {
				delete(fields, key)
				dropped = true
			}
		}
	}
	drop(raw, "blurb")
	if supported && minor < 5 {
		drop(raw, "notify")
		for key, value := range raw {
			if strings.EqualFold(key, "app") {
				drop(value, "fileHandlers")
			}
		}
	}
	if supported && minor < 6 {
		for key, value := range raw {
			if strings.EqualFold(key, "app") {
				drop(value, "layout", "placement")
			}
		}
	}
	if supported && minor < 3 {
		drop(raw, "description", "dependencies", "forwards")
		for key, value := range raw {
			switch {
			case strings.EqualFold(key, "app"):
				drop(value, "opens", "permissions")
			case strings.EqualFold(key, "tools"):
				tools, _ := value.(map[string]any)
				for _, tool := range tools {
					drop(tool, "upstream", "inputSchema", "creates")
				}
			}
		}
	}
	if !dropped {
		return extension
	}
	out, err := json.Marshal(raw)
	if err != nil {
		return extension
	}
	return out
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

// protocolMinor returns the minor version of a plugin protocol this core reads.
func protocolMinor(protocol string) (uint64, bool) {
	v := protocolPattern.FindStringSubmatch(protocol)
	if v == nil || v[1] != "1" {
		return 0, false
	}
	minor, err := strconv.ParseUint(v[2], 10, 64)
	return minor, err == nil && minor <= 6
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
	minor, supported := protocolMinor(m.Protocol)
	if !supported {
		return ErrProtocolUnsupported
	}
	// Parse leaves these unread before 1.5; a manifest built otherwise may not
	// carry them either.
	if minor < 5 && m.Notify != nil {
		return &InputError{Field: "notify"}
	}
	if minor < 5 && m.App != nil && len(m.App.FileHandlers) > 0 {
		return &InputError{Field: "app.fileHandlers"}
	}
	if minor < 6 && m.App != nil && m.App.Layout != "" && m.App.Layout != "standard" {
		return &InputError{Field: "app.layout"}
	}
	if minor < 6 && m.App != nil && len(m.App.Placement) > 0 {
		return &InputError{Field: "app.placement"}
	}
	if minor >= 3 {
		if !guideText(m.Extension.Description, maxBlurbRunes) {
			return &InputError{Field: "description"}
		}
		// 1.3 declares dependencies instead.
		if m.Requires != nil {
			return &InputError{Field: "requires"}
		}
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
	if err := m.validateSubjects(minor); err != nil {
		return err
	}
	if err := m.validateArgumentNames(minor); err != nil {
		return err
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
	// Protocol 1.2 replaces credentials with connect; neither is read across.
	if minor >= 2 && m.Credentials != nil {
		return &InputError{Field: "credentials"}
	}
	if minor < 2 && m.Connect != nil {
		return &InputError{Field: "connect"}
	}
	if err := m.validateCredentials(); err != nil {
		return err
	}
	if err := m.validateConnect(); err != nil {
		return err
	}
	if err := m.validateCards(); err != nil {
		return err
	}
	// compat: T-34 (scripts/guards/transitions.md) — protocol 1.2 and earlier.
	if len(m.Requires) != 0 {
		return ErrRequiresUnsupported
	}
	if err := m.validateApp(minor); err != nil {
		return err
	}
	if err := m.validateNotify(); err != nil {
		return err
	}
	if minor < 3 {
		return nil
	}
	if err := m.validateDependencies(); err != nil {
		return err
	}
	return m.validateForwards()
}

const (
	maxBlurbRunes        = 200
	maxArgumentNameRunes = 40
	maxWireNameBytes     = 128
	maxInputSchema       = 16 << 10
	maxInputSchemasAll   = 256 << 10
)

// distinct reports whether there are at most limit values, each valid and none
// listed twice.
func distinct(values []string, limit int, valid func(string) bool) bool {
	seen := make(map[string]bool)
	for _, value := range values {
		if !valid(value) || seen[value] {
			return false
		}
		seen[value] = true
	}
	return len(values) <= limit
}

// wireName accepts a name another product chose for a tool or a field.
func wireName(s string) bool {
	return s != "" && len(s) <= maxWireNameBytes && strings.TrimSpace(s) == s && plainText(s, false)
}

func (m *Manifest) validateDependencies() error {
	if len(m.Dependencies) > 12 || len(m.Dependencies) > 0 && m.App == nil {
		return &InputError{Field: "dependencies"}
	}
	plugins := make(map[string]bool)
	for i, d := range m.Dependencies {
		field := fmt.Sprintf("dependencies.%d.", i)
		switch {
		case !namePattern.MatchString(d.Plugin) || d.Plugin == m.Name || plugins[d.Plugin]:
			return &InputError{Field: field + "plugin"}
		case len(d.MinVersion) > 64 || !releaseVersionPattern.MatchString(d.MinVersion):
			return &InputError{Field: field + "minVersion"}
		case len(d.Tools) == 0 || !distinct(d.Tools, 64, toolPattern.MatchString):
			return &InputError{Field: field + "tools"}
		case !guideText(d.Purpose, maxBlurbRunes):
			return &InputError{Field: field + "purpose"}
		case d.DisplayName != (LocalText{}) && !guideText(d.DisplayName, maxArgumentNameRunes):
			return &InputError{Field: field + "displayName"}
		}
		plugins[d.Plugin] = true
	}
	return nil
}

// validateForwards checks the forwarding servers and the tools that go through
// them. Such a tool is only known from the manifest, so it brings its own schema.
func (m *Manifest) validateForwards() error {
	for _, name := range slices.Sorted(maps.Keys(m.Forwards)) {
		f := m.Forwards[name]
		field := "forwards." + name
		switch {
		case m.Servers[name].Type != "streamable-http":
			return &InputError{Field: field}
		case !wireName(f.Tool):
			return &InputError{Field: field + ".tool"}
		case !wireName(f.NameField):
			return &InputError{Field: field + ".nameField"}
		case !wireName(f.ArgumentsField) || f.ArgumentsField == f.NameField:
			return &InputError{Field: field + ".argumentsField"}
		}
	}
	total := 0
	for _, name := range slices.Sorted(maps.Keys(m.Tools)) {
		t := m.Tools[name]
		field := "tools." + name
		forward, forwarded := m.Forwards[t.Server]
		if !forwarded {
			if t.Upstream != "" {
				return &InputError{Field: field + ".upstream"}
			}
			if t.InputSchema != nil {
				return &InputError{Field: field + ".inputSchema"}
			}
			continue
		}
		// Forwarding to the forwarding tool itself would reach every tool.
		if !wireName(t.Upstream) || t.Upstream == forward.Tool {
			return &InputError{Field: field + ".upstream"}
		}
		total += len(t.InputSchema)
		var schema struct {
			Type string `json:"type"`
		}
		if len(t.InputSchema) > maxInputSchema || total > maxInputSchemasAll ||
			json.Unmarshal(t.InputSchema, &schema) != nil || schema.Type != "object" {
			return &InputError{Field: field + ".inputSchema"}
		}
	}
	return nil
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

func (m *Manifest) validateApp(minor uint64) error {
	app := m.App
	if app == nil {
		return nil
	}
	if minor < 1 {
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
	if app.Layout == "" {
		app.Layout = "standard"
	}
	if app.Layout != "standard" && app.Layout != "workspace" {
		return &InputError{Field: "app.layout"}
	}
	if !distinct(app.Placement, 1, func(id string) bool { return id == "actions" }) {
		return &InputError{Field: "app.placement"}
	}
	// An app with dependencies uses their tools, one with permissions gets the
	// tools they open, and one that opens files may only show them, so each may
	// have none of its own.
	ownToolsOptional := minor >= 3 && len(m.Dependencies)+len(app.Permissions) > 0 || minor >= 5 && len(app.FileHandlers) > 0
	if len(app.Uses) < 1 && !ownToolsOptional || len(app.Uses) > 64 {
		return &InputError{Field: "app.uses"}
	}
	permissionLimit := 6
	if minor >= 6 {
		permissionLimit = 12
	}
	if minor < 3 && len(app.Permissions) > 0 || !distinct(app.Permissions, permissionLimit, func(id string) bool { return appPermissionKnown(id, minor) }) ||
		// Changing a service starts from seeing it.
		slices.Contains(app.Permissions, "ops_act") && !slices.Contains(app.Permissions, "ops_view") {
		return &InputError{Field: "app.permissions"}
	}
	if !distinct(app.Opens, 4, namePattern.MatchString) || slices.Contains(app.Opens, m.Name) {
		return &InputError{Field: "app.opens"}
	}
	for _, selector := range app.Uses {
		switch {
		case selector == "self:*":
		// From 1.4 operations are asked for in permissions.
		case selector == "category:ops" && minor < 4:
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
	return m.validateFileHandlers(names)
}

func (m *Manifest) validateFileHandlers(views map[string]bool) error {
	handlers := m.App.FileHandlers
	if handlers == nil {
		return nil
	}
	if len(handlers) < 1 || len(handlers) > 16 {
		return &InputError{Field: "app.fileHandlers"}
	}
	// One extension opens in one view of the app.
	taken := make(map[string]bool)
	for i, h := range handlers {
		field := fmt.Sprintf("app.fileHandlers.%d.", i)
		free := func(extension string) bool {
			ok := extensionPattern.MatchString(extension) && !taken[extension]
			taken[extension] = true
			return ok
		}
		switch {
		case !views[h.View]:
			return &InputError{Field: field + "view"}
		case len(h.Extensions) < 1 || !distinct(h.Extensions, 16, free):
			return &InputError{Field: field + "extensions"}
		case h.MaxBytes < 1 || h.MaxBytes > MaxFileHandlerBytes:
			return &InputError{Field: field + "maxBytes"}
		// The core calls it by itself, so it may only read. A declared tool is
		// bound to a server, so this also asks for a backend.
		case h.ExtractTool != "" && m.Tools[h.ExtractTool].Risk != "read":
			return &InputError{Field: field + "extractTool"}
		}
	}
	return nil
}

func (m *Manifest) validateNotify() error {
	n := m.Notify
	if n == nil {
		return nil
	}
	if n.TestTool == "" {
		n.TestTool = n.SendTool
	}
	// Both send something out, so both declare a write that is asked about.
	sends := func(name string) bool {
		t := m.Tools[name]
		return t.Risk == "write" && t.ConfirmWrite
	}
	if !sends(n.SendTool) {
		return &InputError{Field: "notify.sendTool"}
	}
	if !sends(n.TestTool) {
		return &InputError{Field: "notify.testTool"}
	}
	known := func(event string) bool {
		switch event {
		case "authz_pending", "delegation_done", "delegation_failed", "machine_offline":
			return true
		}
		return false
	}
	if len(n.Events) < 1 || !distinct(n.Events, 8, known) {
		return &InputError{Field: "notify.events"}
	}
	return nil
}

// appPermissionKnown lists what an app may ask for. Adding one takes a new
// protocol minor version.
func appPermissionKnown(id string, minor uint64) bool {
	switch id {
	case "conversations", "action_files":
		return true
	case "ops_view", "ops_act", "flow_runs":
		return minor >= 4
	case "action_insights":
		return minor >= 5
	case "debug_manage", "container_manage", "dispatch_policy_manage", "rules_manage",
		"action_manage", "action_files_manage":
		return minor >= 6
	}
	return false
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
	kind := func(s string) bool {
		return s != "" && len(s) <= 64 && strings.TrimSpace(s) == s && plainText(s, false)
	}
	if t.Creates != nil && (t.Risk != "cost" && t.Risk != "write" || len(t.Creates) == 0 || !distinct(t.Creates, 8, kind)) {
		return &InputError{Field: field + ".creates"}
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

const (
	maxGuideBytes     = 32 << 10
	maxGuideCodeBytes = 4 << 10
)

var (
	siteIDPattern   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	methodIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
)

// Connect declares the account a user connects on another site (protocol 1.2).
type Connect struct {
	Site       ConnectSite     `json:"site"`
	Methods    []ConnectMethod `json:"methods,omitempty"` // the first one is recommended
	FirstParty *FirstParty     `json:"firstParty,omitempty"`
}

type ConnectSite struct {
	ID   string    `json:"id"` // only used to match stored secrets
	Name LocalText `json:"name"`
}

type ConnectMethod struct {
	ID             string            `json:"id"`
	Type           string            `json:"type"` // oauth | secret
	Label          LocalText         `json:"label"`
	Help           LocalText         `json:"help,omitempty"`
	Guide          *ConnectGuide     `json:"guide,omitempty"`
	OAuth          *ConnectOAuth     `json:"oauth,omitempty"`
	CredentialType string            `json:"credentialType,omitempty"`
	Fields         []CredentialField `json:"fields,omitempty"`
	Delivery       Delivery          `json:"delivery"`
	Account        *AccountProbe     `json:"account,omitempty"`
}

type ConnectOAuth struct {
	Discover              bool               `json:"discover,omitempty"`
	Issuer                string             `json:"issuer,omitempty"`
	AuthorizationEndpoint string             `json:"authorizationEndpoint,omitempty"`
	TokenEndpoint         string             `json:"tokenEndpoint,omitempty"`
	IssParameter          bool               `json:"issParameter,omitempty"`
	ClientAuth            string             `json:"clientAuth,omitempty"` // basic | post | none
	AuthorizeParams       map[string]string  `json:"authorizeParams,omitempty"`
	Scopes                []Scope            `json:"scopes"`
	Grants                []LocalText        `json:"grants,omitempty"`
	Revocation            *ConnectRevocation `json:"revocation,omitempty"`
	App                   *AppGuide          `json:"app,omitempty"`
}

type Scope struct {
	Name  string    `json:"name"`
	Label LocalText `json:"label"`
}

type ConnectRevocation struct {
	Type   string `json:"type"` // rfc7009 | http
	URL    string `json:"url"`
	Method string `json:"method,omitempty"` // http: DELETE | POST
	Body   string `json:"body,omitempty"`   // http: json_access_token
}

type AppGuide struct {
	ConsoleURL  string      `json:"consoleUrl"`
	Steps       []LocalText `json:"steps,omitempty"`
	InstallPage *LocalText  `json:"installPage,omitempty"`
}

type Delivery struct {
	Mode   string            `json:"mode"` // proxy | handoff | service
	Hosts  []string          `json:"hosts,omitempty"`
	Header *CredentialHeader `json:"header,omitempty"`
}

type ConnectGuide struct {
	Ways []GuideWay `json:"ways"` // the quickest one first
}

type GuideWay struct {
	Title LocalText   `json:"title"`
	Steps []GuideStep `json:"steps"`
}

type GuideStep struct {
	Text LocalText  `json:"text"`
	Link *GuideLink `json:"link,omitempty"`
	Code *LocalText `json:"code,omitempty"`
}

type GuideLink struct {
	Label LocalText `json:"label"`
	URL   string    `json:"url"`
}

type AccountProbe struct {
	URL   string `json:"url"`
	Field string `json:"field"`
}

// ConnectMethods is the only way to read how a plugin connects an account. A
// 1.0 or 1.1 credentials block reads as one secret method that keeps its old
// delivery: it is never turned into a proxied one.
func (m *Manifest) ConnectMethods() []ConnectMethod {
	if m.Connect != nil {
		return slices.Clone(m.Connect.Methods)
	}
	// compat: T-24 (scripts/guards/transitions.md) — 1.0/1.1 credentials.
	// The method has no Label: whoever shows it supplies the generic wording.
	c := m.Credentials
	if c == nil || c.FirstParty != nil {
		return nil
	}
	delivery := Delivery{Mode: "handoff"}
	if m.remoteOnly() {
		delivery = Delivery{Mode: "service", Header: c.Header}
	}
	return []ConnectMethod{{
		ID: "default", Type: "secret", Help: c.Help,
		CredentialType: c.Type, Fields: slices.Clone(c.Fields), Delivery: delivery,
	}}
}

// ConnectSite names the site of the account; false when nothing is connected.
func (m *Manifest) ConnectSite() (ConnectSite, bool) {
	if len(m.ConnectMethods()) == 0 {
		return ConnectSite{}, false
	}
	if m.Connect != nil {
		return m.Connect.Site, true
	}
	return ConnectSite{ID: m.Name, Name: m.DisplayName}, true
}

func (m *Manifest) remoteOnly() bool {
	for _, s := range m.Servers {
		if s.Type != "streamable-http" {
			return false
		}
	}
	return len(m.Servers) > 0
}

func (m *Manifest) hasRemoteServer() bool {
	for _, s := range m.Servers {
		if s.Type == "streamable-http" {
			return true
		}
	}
	return false
}

// retiredConnectKey rejects the 1.1 keys that 1.2 dropped. Unknown keys are
// otherwise ignored, so these have to be looked for.
func retiredConnectKey(extension json.RawMessage) error {
	var raw map[string]json.RawMessage
	if json.Unmarshal(extension, &raw) != nil {
		return nil
	}
	for key, value := range raw {
		if !strings.EqualFold(key, "connect") {
			continue
		}
		var connect map[string]json.RawMessage
		if json.Unmarshal(value, &connect) != nil {
			return nil
		}
		if err := retiredKeyIn(connect, "connect"); err != nil {
			return err
		}
		for name, list := range connect {
			var methods []map[string]json.RawMessage
			if !strings.EqualFold(name, "methods") || json.Unmarshal(list, &methods) != nil {
				continue
			}
			for i, method := range methods {
				if err := retiredKeyIn(method, fmt.Sprintf("connect.methods.%d", i)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func retiredKeyIn(object map[string]json.RawMessage, field string) error {
	for _, key := range slices.Sorted(maps.Keys(object)) {
		if strings.EqualFold(key, "policyHint") || strings.EqualFold(key, "helpUrl") {
			return &InputError{Field: field + "." + key}
		}
	}
	return nil
}

func (m *Manifest) validateConnect() error {
	c := m.Connect
	if c == nil {
		return nil
	}
	if c.FirstParty != nil {
		switch {
		case len(c.Methods) != 0 || !m.hasRemoteServer():
			return &InputError{Field: "connect.firstParty"}
		case strings.TrimSpace(c.FirstParty.Audience) == "":
			return &InputError{Field: "connect.firstParty.audience"}
		}
		return nil
	}
	if !siteIDPattern.MatchString(c.Site.ID) {
		return &InputError{Field: "connect.site.id"}
	}
	if !hasLabel(c.Site.Name) {
		return &InputError{Field: "connect.site.name"}
	}
	if len(c.Methods) < 1 || len(c.Methods) > 3 {
		return &InputError{Field: "connect.methods"}
	}
	ids := make(map[string]bool)
	for i := range c.Methods {
		method := &c.Methods[i]
		field := fmt.Sprintf("connect.methods.%d", i)
		if !methodIDPattern.MatchString(method.ID) || ids[method.ID] {
			return &InputError{Field: field + ".id"}
		}
		ids[method.ID] = true
		if err := m.validateConnectMethod(method, field); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manifest) validateConnectMethod(method *ConnectMethod, field string) error {
	if !hasLabel(method.Label) {
		return &InputError{Field: field + ".label"}
	}
	switch method.Type {
	case "secret":
		if method.OAuth != nil {
			return &InputError{Field: field + ".oauth"}
		}
		if strings.TrimSpace(method.CredentialType) == "" {
			return &InputError{Field: field + ".credentialType"}
		}
		if err := validateConnectFields(method.Fields, field); err != nil {
			return err
		}
	case "oauth":
		if method.CredentialType != "" || len(method.Fields) != 0 {
			return &InputError{Field: field + ".fields"}
		}
		if method.OAuth == nil {
			return &InputError{Field: field + ".oauth"}
		}
		if err := m.validateConnectOAuth(method.OAuth, field+".oauth"); err != nil {
			return err
		}
	default:
		return &InputError{Field: field + ".type"}
	}
	if err := m.validateDelivery(method, field+".delivery"); err != nil {
		return err
	}
	if err := validateAccountProbe(method.Account, method.Delivery.Hosts, field+".account"); err != nil {
		return err
	}
	return validateGuide(method.Guide, field+".guide")
}

func validateConnectFields(list []CredentialField, field string) error {
	if len(list) < 1 || len(list) > 4 {
		return &InputError{Field: field + ".fields"}
	}
	keys := make(map[string]bool)
	for i, f := range list {
		if f.Key == "" || f.VaultField == "" || !hasLabel(f.Label) || keys[f.Key] {
			return &InputError{Field: fmt.Sprintf("%s.fields.%d", field, i)}
		}
		keys[f.Key] = true
	}
	return nil
}

func (m *Manifest) validateDelivery(method *ConnectMethod, field string) error {
	d := &method.Delivery
	switch d.Mode {
	case "proxy":
		if len(d.Hosts) < 1 || len(d.Hosts) > 8 {
			return &InputError{Field: field + ".hosts"}
		}
		for i, host := range d.Hosts {
			host = strings.ToLower(host)
			if strings.Contains(host, "*") || !validHost(host) || !slices.Contains(m.Hosts, host) {
				return &InputError{Field: field + ".hosts"}
			}
			d.Hosts[i] = host
		}
	case "handoff":
		// A signed-in account is proxied or stays with the service itself.
		if method.Type != "secret" {
			return &InputError{Field: field + ".mode"}
		}
		if len(d.Hosts) != 0 {
			return &InputError{Field: field + ".hosts"}
		}
		if d.Header != nil {
			return &InputError{Field: field + ".header"}
		}
		return nil
	case "service":
		if !m.hasRemoteServer() {
			return &InputError{Field: field + ".mode"}
		}
		if len(d.Hosts) != 0 {
			return &InputError{Field: field + ".hosts"}
		}
	default:
		return &InputError{Field: field + ".mode"}
	}
	return m.validateDeliveryHeader(method, field+".header")
}

// validateDeliveryHeader: a secret method names the header and the field that
// goes into it. A signed-in account has no fields and defaults to a bearer
// Authorization header.
func (m *Manifest) validateDeliveryHeader(method *ConnectMethod, field string) error {
	h := method.Delivery.Header
	if h == nil {
		if method.Type == "secret" {
			return &InputError{Field: field}
		}
		return nil
	}
	named := h.Field == "" && method.Type == "oauth" ||
		slices.ContainsFunc(method.Fields, func(f CredentialField) bool { return f.Key == h.Field })
	if !named || !headerPattern.MatchString(h.Name) || strings.ContainsAny(h.Prefix, "\r\n\x00") {
		return &InputError{Field: field}
	}
	for name, server := range m.Servers {
		if _, ok := server.Headers[textproto.CanonicalMIMEHeaderKey(h.Name)]; ok {
			return &InputError{Field: "mcpServers." + name + ".headers"}
		}
	}
	return nil
}

// connectURL reports whether raw is an https address on the default port with
// no user information or fragment.
func connectURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.Contains(raw, "#") ||
		u.Port() != "" && u.Port() != "443" || !plainText(raw, false) {
		return nil, false
	}
	return u, true
}

func (m *Manifest) validateConnectOAuth(o *ConnectOAuth, field string) error {
	if err := m.validateOAuthEndpoints(o, field); err != nil {
		return err
	}
	switch o.ClientAuth {
	case "", "basic", "post", "none":
	default:
		return &InputError{Field: field + ".clientAuth"}
	}
	for key, value := range o.AuthorizeParams {
		if key != "access_type" && key != "prompt" || value == "" || len(value) > 64 || !plainText(value, false) {
			return &InputError{Field: field + ".authorizeParams"}
		}
	}
	names := make(map[string]bool)
	for i, scope := range o.Scopes {
		if scope.Name == "" || strings.ContainsAny(scope.Name, " \r\n\t\x00") || names[scope.Name] || !hasLabel(scope.Label) {
			return &InputError{Field: fmt.Sprintf("%s.scopes.%d", field, i)}
		}
		names[scope.Name] = true
	}
	if len(o.Scopes) == 0 && len(o.Grants) == 0 {
		return &InputError{Field: field + ".grants"}
	}
	for _, grant := range o.Grants {
		if !hasLabel(grant) {
			return &InputError{Field: field + ".grants"}
		}
	}
	return validateAppGuide(o.App, field+".app")
}

func (m *Manifest) validateOAuthEndpoints(o *ConnectOAuth, field string) error {
	if o.Discover {
		// The service publishes its own endpoints, so only remote plugins may
		// ask for discovery and they declare none.
		if !m.remoteOnly() || o.Issuer != "" || o.AuthorizationEndpoint != "" || o.TokenEndpoint != "" ||
			o.Revocation != nil || o.App != nil {
			return &InputError{Field: field + ".discover"}
		}
		return nil
	}
	if _, ok := connectURL(o.Issuer); !ok {
		return &InputError{Field: field + ".issuer"}
	}
	authorize, ok := connectURL(o.AuthorizationEndpoint)
	if !ok || authorize.Query().Has("state") || authorize.Query().Has("redirect_uri") || authorize.Query().Has("client_id") {
		return &InputError{Field: field + ".authorizationEndpoint"}
	}
	if _, ok := connectURL(o.TokenEndpoint); !ok {
		return &InputError{Field: field + ".tokenEndpoint"}
	}
	if o.App == nil {
		return &InputError{Field: field + ".app"}
	}
	return validateRevocation(o.Revocation, field+".revocation")
}

func validateRevocation(r *ConnectRevocation, field string) error {
	if r == nil {
		return nil
	}
	address := r.URL
	switch r.Type {
	case "rfc7009":
		if r.Method != "" || r.Body != "" {
			return &InputError{Field: field + ".method"}
		}
	case "http":
		if r.Method != "DELETE" && r.Method != "POST" {
			return &InputError{Field: field + ".method"}
		}
		if r.Body != "" && r.Body != "json_access_token" {
			return &InputError{Field: field + ".body"}
		}
		address = strings.Replace(address, "{client_id}", "client", 1)
	default:
		return &InputError{Field: field + ".type"}
	}
	u, ok := connectURL(address)
	if !ok || strings.ContainsAny(address, "{}") || strings.ContainsAny(u.Host, "{}") {
		return &InputError{Field: field + ".url"}
	}
	return nil
}

func validateAppGuide(app *AppGuide, field string) error {
	if app == nil {
		return nil
	}
	if _, ok := connectURL(app.ConsoleURL); !ok {
		return &InputError{Field: field + ".consoleUrl"}
	}
	if len(app.Steps) > 3 || slices.ContainsFunc(app.Steps, func(step LocalText) bool { return !hasLabel(step) }) {
		return &InputError{Field: field + ".steps"}
	}
	if app.InstallPage != nil && !hasLabel(*app.InstallPage) {
		return &InputError{Field: field + ".installPage"}
	}
	return nil
}

func validateAccountProbe(probe *AccountProbe, hosts []string, field string) error {
	if probe == nil {
		return nil
	}
	u, ok := connectURL(probe.URL)
	if !ok || !slices.Contains(hosts, strings.ToLower(u.Hostname())) {
		return &InputError{Field: field + ".url"}
	}
	parts := strings.Split(probe.Field, ".")
	if len(parts) > 3 || slices.Contains(parts, "") {
		return &InputError{Field: field + ".field"}
	}
	return nil
}

// plainText rejects control and direction-changing characters, so that what a
// reader sees is what they copy. Newlines are allowed when multiline is set.
func plainText(s string, multiline bool) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		switch {
		case r == '\n' && multiline:
		case r < 0x20, r >= 0x7f && r <= 0x9f,
			r == 0x061c, r == 0x200e, r == 0x200f, r == 0x2028, r == 0x2029,
			r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			return false
		}
	}
	return true
}

// guideText checks one bilingual guide string; limit 0 means no rune limit.
func guideText(text LocalText, limit int) bool {
	for _, s := range []string{text.ZH, text.EN} {
		if strings.TrimSpace(s) == "" || !plainText(s, true) || limit > 0 && utf8.RuneCountInString(s) > limit {
			return false
		}
	}
	return true
}

func validateGuide(guide *ConnectGuide, field string) error {
	if guide == nil {
		return nil
	}
	if raw, err := json.Marshal(guide); err != nil || len(raw) > maxGuideBytes {
		return &InputError{Field: field}
	}
	if len(guide.Ways) < 1 || len(guide.Ways) > 3 {
		return &InputError{Field: field + ".ways"}
	}
	for i, way := range guide.Ways {
		at := fmt.Sprintf("%s.ways.%d", field, i)
		if !guideText(way.Title, 40) {
			return &InputError{Field: at + ".title"}
		}
		if len(way.Steps) < 1 || len(way.Steps) > 12 {
			return &InputError{Field: at + ".steps"}
		}
		for j, step := range way.Steps {
			if err := validateGuideStep(step, fmt.Sprintf("%s.steps.%d", at, j)); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateGuideStep(step GuideStep, field string) error {
	if !guideText(step.Text, 300) {
		return &InputError{Field: field + ".text"}
	}
	if link := step.Link; link != nil {
		u, err := url.Parse(link.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || len(link.URL) > 1024 ||
			!plainText(link.URL, false) || !guideText(link.Label, 40) {
			return &InputError{Field: field + ".link"}
		}
	}
	if code := step.Code; code != nil {
		if !guideText(*code, 0) || len(code.ZH) > maxGuideCodeBytes || len(code.EN) > maxGuideCodeBytes {
			return &InputError{Field: field + ".code"}
		}
	}
	return nil
}
