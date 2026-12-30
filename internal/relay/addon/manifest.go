package addon

import (
	"errors"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

var ErrPrefixTaken = errors.New("plugin_prefix_taken")

type PrefixConflict struct {
	ServiceID string
	InstallID string
}

func (*PrefixConflict) Error() string { return ErrPrefixTaken.Error() }
func (*PrefixConflict) Unwrap() error { return ErrPrefixTaken }

// CheckPrefix checks complete exposed names separately from the prefix claim.
func CheckPrefix(m *Manifest, registered func(string) bool, occupied func(string) *PrefixConflict) error {
	if !prefixPattern.MatchString(m.ToolPrefix) || reservedPrefix(m.ToolPrefix) {
		return &PrefixConflict{}
	}
	for name, t := range m.Tools {
		if t.Internal {
			continue
		}
		exposed := m.ToolPrefix + "_" + name
		switch exposed {
		case "get_skill", "search_tools", "load_tools", "call_tool":
			return &PrefixConflict{}
		}
		if registered(exposed) {
			return &PrefixConflict{}
		}
	}
	if conflict := occupied(m.ToolPrefix); conflict != nil {
		return conflict
	}
	return nil
}

func (m *Manifest) Permissions(runOptions []string) wire.PluginPermissions {
	p := wire.PluginPermissions{
		Tools:      make([]wire.PluginTool, 0, len(m.Tools)),
		Hosts:      append([]string{}, m.Hosts...),
		RunOptions: append([]string{}, runOptions...),
	}
	for _, name := range slices.Sorted(maps.Keys(m.Tools)) {
		t := m.Tools[name]
		if !t.Internal {
			p.Tools = append(p.Tools, m.toolView(name, t))
		}
	}
	if c := m.CredentialSpec(""); c != nil {
		p.Credentials = &wire.PluginCredentials{
			Fields: make([]wire.OpsCredField, 0, len(c.Fields)),
			Help:   wire.LocalText(c.Help),
		}
		for _, f := range c.Fields {
			p.Credentials.Fields = append(p.Credentials.Fields, wire.OpsCredField{
				Key: f.Key, Label: wire.LocalText(f.Label), Secret: f.Secret,
			})
		}
	}
	p.Reach = m.reach()
	return p
}

// PermissionText is the core's own name ("name") or description ("detail") of
// an app permission.
func PermissionText(id, part string) wire.LocalText {
	key := "app.permission." + id + "." + part
	return wire.LocalText{ZH: agenttext.T(agenttext.ZH, key, nil), EN: agenttext.T(agenttext.EN, key, nil)}
}

// reach lists where what an app with permissions sees could end up: addresses
// it names, a program of its own, and the plugins it uses, by their name.
func (m *Manifest) reach() []wire.PluginReach {
	if len(m.AppPermissions()) == 0 {
		return nil
	}
	hosts := slices.Clone(m.Hosts)
	program := false
	for _, server := range m.Servers {
		if host := serverHost(server.URL); host != "" {
			hosts = append(hosts, host)
		}
		program = program || server.Type == "stdio"
	}
	slices.Sort(hosts)
	var out []wire.PluginReach
	for _, host := range slices.Compact(hosts) {
		out = append(out, wire.PluginReach{Kind: wire.PluginReachHost, Host: host})
	}
	if program {
		out = append(out, wire.PluginReach{Kind: wire.PluginReachProgram})
	}
	for _, dep := range m.Dependencies {
		out = append(out, wire.PluginReach{Kind: wire.PluginReachPlugin,
			Name: &wire.LocalText{ZH: dep.Plugin, EN: dep.Plugin}})
	}
	return out
}

// The core tools an app before protocol 1.4 named in uses, by what each now
// takes permission for.
// compat: T-37 (scripts/guards/transitions.md).
var legacyOpsUses = map[string]string{
	"category:ops":              "ops_act",
	"kite_get_ops_overview":     "ops_view",
	"kite_list_ops_resources":   "ops_view",
	"kite_list_ops_tools":       "ops_view",
	"kite_list_ops_calls":       "ops_view",
	"kite_get_ops_call":         "ops_view",
	"kite_list_ops_credentials": "ops_view",
	"kite_set_ops_policy":       "ops_act",
	"kite_test_ops_connection":  "ops_act",
	"kite_list_plugin_cards":    "ops_view",
	"kite_list_plugins":         "ops_view",
	"kite_list_servers":         "ops_view",
	"kite_get_server":           "ops_view",
}

// LegacyOpsUse reports whether an app before protocol 1.4 may name selector in
// uses to reach operations.
func (m *Manifest) LegacyOpsUse(selector string) bool {
	minor, ok := protocolMinor(m.Protocol)
	if name, core := strings.CutPrefix(selector, "kite:"); core {
		selector = "kite_" + strings.TrimPrefix(name, "kite_")
	}
	return ok && minor < 4 && legacyOpsUses[selector] != ""
}

// AppPermissions is what the app has to be allowed: what it declares, and for
// an app before protocol 1.4 what its operations selectors now take.
func (m *Manifest) AppPermissions() []string {
	if m.App == nil {
		return nil
	}
	asked := make(map[string]bool)
	for _, selector := range m.App.Uses {
		if !m.LegacyOpsUse(selector) {
			continue
		}
		if name, core := strings.CutPrefix(selector, "kite:"); core {
			selector = "kite_" + strings.TrimPrefix(name, "kite_")
		}
		asked["ops_view"] = true
		asked["ops_act"] = asked["ops_act"] || legacyOpsUses[selector] == "ops_act"
	}
	out := slices.Clone(m.App.Permissions)
	for _, id := range []string{"ops_view", "ops_act"} {
		if asked[id] && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// NeedsGuide reports whether the package has to ship a SKILL.md: from protocol
// 1.3, one with tools or an app does.
func (m *Manifest) NeedsGuide() bool {
	minor, ok := protocolMinor(m.Protocol)
	return ok && minor >= 3 && (len(m.Tools) > 0 || m.App != nil)
}

// Blurb is the plugin's one-line description. Before protocol 1.3 a package
// has a single text, shown in both languages.
// compat: T-34 (scripts/guards/transitions.md) — that single text.
func (m *Manifest) Blurb() wire.LocalText {
	if m.Extension.Description != (LocalText{}) {
		return wire.LocalText(m.Extension.Description)
	}
	return wire.LocalText{ZH: m.Description, EN: m.Description}
}

func (m *Manifest) toolView(name string, t Tool) wire.PluginTool {
	return wire.PluginTool{
		Name: m.ToolPrefix + "_" + name, Label: wire.LocalText(t.Label),
		Risk: t.Risk, ConfirmWrite: t.ConfirmWrite,
	}
}

type PluginDiff struct {
	Added              []wire.PluginTool
	Removed            []wire.PluginTool
	Changed            []wire.PluginRiskChange
	CredentialsChanged bool
	// NotifyChanged: the expression of notification delivery changed.
	NotifyChanged  bool
	HostsChanged   []string
	ServersChanged bool
	// ConnectChanged: a connection made before does not cover this version.
	ConnectChanged bool
	// ForwardsChanged and CreatesChanged name the affected tools.
	ForwardsChanged []wire.LocalText
	CreatesChanged  []wire.LocalText
	// DependenciesAdded holds what now asks for more: a new dependency, one with
	// more tools, or an optional one that became required. DependenciesChanged
	// holds every other change to a kept one: its minimum version, fewer tools,
	// or no longer required. Only the first widens.
	DependenciesAdded   []wire.PluginDependency
	DependenciesChanged []wire.PluginDependency
	DependenciesRemoved []wire.LocalText
	// PermissionsAdded and PermissionsRemoved are what an app asks to see.
	PermissionsAdded   []string
	PermissionsRemoved []string
	// FileHandlersAdded and FileHandlersRemoved say what an app opens or
	// extracts now that it did not before.
	FileHandlersAdded   []wire.PluginFileHandler
	FileHandlersRemoved []wire.PluginFileHandler
	// forwardingChanged also covers a forwarding block no kept tool goes through.
	forwardingChanged bool
}

func Diff(old, next *Manifest) PluginDiff {
	d := PluginDiff{
		Added: []wire.PluginTool{}, Removed: []wire.PluginTool{},
		Changed: []wire.PluginRiskChange{}, HostsChanged: []string{},
		CredentialsChanged: !reflect.DeepEqual(old.Credentials, next.Credentials),
		NotifyChanged:      !reflect.DeepEqual(old.Notify, next.Notify),
		forwardingChanged:  !maps.Equal(old.Forwards, next.Forwards),
	}
	d.diffDependencies(old.Dependencies, next.Dependencies)
	d.PermissionsAdded = missingFrom(old.AppPermissions(), next.AppPermissions())
	d.PermissionsRemoved = missingFrom(next.AppPermissions(), old.AppPermissions())
	d.diffFileHandlers(old, next)
	for _, name := range slices.Sorted(maps.Keys(next.Tools)) {
		t := next.Tools[name]
		previous, ok := old.Tools[name]
		if !ok {
			d.Added = append(d.Added, next.toolView(name, t))
			// A new name can reach anything behind a forwarding tool, or create
			// resources, whatever risk it declares.
			if t.Upstream != "" {
				d.ForwardsChanged = append(d.ForwardsChanged, wire.LocalText(t.Label))
			}
			if len(t.Creates) > 0 {
				d.CreatesChanged = append(d.CreatesChanged, wire.LocalText(t.Label))
			}
			continue
		}
		if previous.Upstream != t.Upstream || old.Forwards[previous.Server] != next.Forwards[t.Server] {
			d.ForwardsChanged = append(d.ForwardsChanged, wire.LocalText(t.Label))
		}
		if !slices.Equal(slices.Sorted(slices.Values(previous.Creates)), slices.Sorted(slices.Values(t.Creates))) {
			d.CreatesChanged = append(d.CreatesChanged, wire.LocalText(t.Label))
		}
		for _, change := range []struct{ field, from, to string }{
			{"risk", previous.Risk, t.Risk},
			{"confirmWrite", strconv.FormatBool(previous.ConfirmWrite), strconv.FormatBool(t.ConfirmWrite)},
			{"previewTool", previous.PreviewTool, t.PreviewTool},
			{"subject", previous.Subject.String(), t.Subject.String()},
			{argumentNamesField, argumentNamesText(previous.ArgumentNames), argumentNamesText(t.ArgumentNames)},
			{"internal", strconv.FormatBool(previous.Internal), strconv.FormatBool(t.Internal)},
			{"server", previous.Server, t.Server},
		} {
			if change.from != change.to {
				d.Changed = append(d.Changed, wire.PluginRiskChange{
					Tool: next.ToolPrefix + "_" + name, Field: change.field, From: change.from, To: change.to,
				})
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(old.Tools)) {
		if _, ok := next.Tools[name]; !ok {
			d.Removed = append(d.Removed, old.toolView(name, old.Tools[name]))
		}
	}
	for _, host := range old.Hosts {
		if !slices.Contains(next.Hosts, host) {
			d.HostsChanged = append(d.HostsChanged, host)
		}
	}
	for _, host := range next.Hosts {
		if !slices.Contains(old.Hosts, host) {
			d.HostsChanged = append(d.HostsChanged, host)
		}
	}
	slices.Sort(d.HostsChanged)
	d.ServersChanged = !maps.EqualFunc(old.Servers, next.Servers, func(a, b Server) bool {
		return a.Type == b.Type && serverHost(a.URL) == serverHost(b.URL) && maps.Equal(a.Headers, b.Headers)
	})
	return d
}

// diffDependencies records how a version changes what it asks of other plugins.
func (d *PluginDiff) diffDependencies(old, next []Dependency) {
	left := make(map[string]Dependency, len(old))
	for _, dep := range old {
		left[dep.Plugin] = dep
	}
	// Only the plugin's name is in the manifest, not its display name.
	named := func(plugin string) wire.LocalText { return wire.LocalText{ZH: plugin, EN: plugin} }
	for _, dep := range next {
		was, kept := left[dep.Plugin]
		delete(left, dep.Plugin)
		entry := wire.PluginDependency{
			Plugin: dep.Plugin, Name: named(dep.Plugin), MinVersion: dep.MinVersion,
			Optional: dep.Optional, Purpose: wire.LocalText(dep.Purpose),
		}
		switch {
		case !kept || was.Optional && !dep.Optional ||
			slices.ContainsFunc(dep.Tools, func(tool string) bool { return !slices.Contains(was.Tools, tool) }):
			d.DependenciesAdded = append(d.DependenciesAdded, entry)
		case was.MinVersion != dep.MinVersion || was.Optional != dep.Optional ||
			slices.ContainsFunc(was.Tools, func(tool string) bool { return !slices.Contains(dep.Tools, tool) }):
			d.DependenciesChanged = append(d.DependenciesChanged, entry)
		}
	}
	for _, plugin := range slices.Sorted(maps.Keys(left)) {
		d.DependenciesRemoved = append(d.DependenciesRemoved, named(plugin))
	}
}

func fileHandlerView(h AppFileHandler) wire.PluginFileHandler {
	return wire.PluginFileHandler{View: h.View, Extensions: slices.Clone(h.Extensions), MaxBytes: h.MaxBytes, ExtractTool: h.ExtractTool}
}

func fileHandlerKey(h wire.PluginFileHandler) string {
	return h.View + "\x00" + strings.Join(h.Extensions, ",") + "\x00" + h.ExtractTool
}

func (d *PluginDiff) diffFileHandlers(old, next *Manifest) {
	var oldList, nextList []AppFileHandler
	if old != nil && old.App != nil {
		oldList = old.App.FileHandlers
	}
	if next != nil && next.App != nil {
		nextList = next.App.FileHandlers
	}
	oldMap := make(map[string]wire.PluginFileHandler, len(oldList))
	for _, h := range oldList {
		view := fileHandlerView(h)
		oldMap[fileHandlerKey(view)] = view
	}
	nextMap := make(map[string]wire.PluginFileHandler, len(nextList))
	for _, h := range nextList {
		view := fileHandlerView(h)
		nextMap[fileHandlerKey(view)] = view
		if previous, exists := oldMap[fileHandlerKey(view)]; !exists || previous.MaxBytes != view.MaxBytes {
			d.FileHandlersAdded = append(d.FileHandlersAdded, view)
		}
	}
	for key, view := range oldMap {
		if _, exists := nextMap[key]; !exists {
			d.FileHandlersRemoved = append(d.FileHandlersRemoved, view)
			continue
		}
		if nextView := nextMap[key]; nextView.MaxBytes != view.MaxBytes {
			d.FileHandlersRemoved = append(d.FileHandlersRemoved, view)
		}
	}
	slices.SortFunc(d.FileHandlersAdded, func(a, b wire.PluginFileHandler) int {
		return strings.Compare(fileHandlerKey(a), fileHandlerKey(b))
	})
	slices.SortFunc(d.FileHandlersRemoved, func(a, b wire.PluginFileHandler) int {
		return strings.Compare(fileHandlerKey(a), fileHandlerKey(b))
	})
}

// missingFrom returns what values holds and known does not.
func missingFrom(known, values []string) []string {
	var out []string
	for _, value := range values {
		if !slices.Contains(known, value) {
			out = append(out, value)
		}
	}
	return out
}

func permissionNames(ids []string) []wire.LocalText {
	var out []wire.LocalText
	for _, id := range ids {
		out = append(out, PermissionText(id, "name"))
	}
	return out
}

// argumentNamesField is listed for the person upgrading but never widens: it
// changes what a card calls an argument, not what the plugin may do.
const argumentNamesField = "argumentNames"

// argumentNamesText is a tool's argument names as an upgrade shows them.
func argumentNamesText(names map[string]LocalText) string {
	var out []string
	for _, argument := range slices.Sorted(maps.Keys(names)) {
		out = append(out, argument+"="+names[argument].ZH+" / "+names[argument].EN)
	}
	return strings.Join(out, "; ")
}

// String is the subject as an upgrade shows it; none is empty.
func (s *Subject) String() string {
	if s == nil {
		return ""
	}
	return s.Tool + ": " + s.Path
}

func serverHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

func (d PluginDiff) Widens() bool {
	renamesOnly := !slices.ContainsFunc(d.Changed, func(c wire.PluginRiskChange) bool { return c.Field != argumentNamesField })
	if !renamesOnly || d.CredentialsChanged || d.NotifyChanged || len(d.HostsChanged) > 0 || d.ServersChanged || d.ConnectChanged ||
		d.forwardingChanged || len(d.ForwardsChanged) > 0 || len(d.CreatesChanged) > 0 || len(d.DependenciesAdded) > 0 ||
		len(d.FileHandlersAdded) > 0 {
		return true
	}
	return slices.ContainsFunc(d.Added, func(t wire.PluginTool) bool { return t.Risk != "read" })
}

func (d PluginDiff) Wire() wire.PluginDiff {
	return wire.PluginDiff{
		Added: d.Added, Removed: d.Removed, Changed: d.Changed,
		CredentialsChanged: d.CredentialsChanged, NotifyChanged: d.NotifyChanged, HostsChanged: d.HostsChanged,
		ServersChanged: d.ServersChanged, ConnectChanged: d.ConnectChanged, Widens: d.Widens(),
		ForwardsChanged: d.ForwardsChanged, CreatesChanged: d.CreatesChanged,
		DependenciesAdded: d.DependenciesAdded, DependenciesChanged: d.DependenciesChanged,
		DependenciesRemoved: d.DependenciesRemoved,
		PermissionsAdded:    permissionNames(d.PermissionsAdded),
		PermissionsRemoved:  permissionNames(d.PermissionsRemoved),
		FileHandlersAdded:   d.FileHandlersAdded,
		FileHandlersRemoved: d.FileHandlersRemoved,
	}
}

func (m *Manifest) OpsEntry(source wire.PluginSource, runKind string) ext.OpsCatalogEntry {
	entry := ext.OpsCatalogEntry{
		ID: m.Name, Name: wire.LocalText(m.DisplayName), Source: "kite",
		Blurb: m.Blurb(), Hosts: slices.Clone(m.Hosts),
		Standard: make(map[string]string),
		Auth:     ext.OpsCatalogAuth{Kind: "none"},
		Provides: []string{},
	}
	if runKind == "remote" {
		entry.Source = "official"
		for _, name := range slices.Sorted(maps.Keys(m.Servers)) {
			if server := m.Servers[name]; server.Type == "streamable-http" {
				entry.Endpoint = server.URL
				break
			}
		}
	}
	if c := m.CredentialSpec(""); c != nil {
		entry.Auth = ext.OpsCatalogAuth{
			Kind: c.Type, CredentialType: c.Type, Help: wire.LocalText(c.Help), PolicyHint: slices.Clone(c.PolicyHint),
		}
		if c.Type == "api_token" {
			entry.Auth.Kind = "token"
		}
		if c.Header != nil {
			entry.Auth.Header = &ext.OpsTokenHeader{Name: c.Header.Name, Prefix: c.Header.Prefix}
		}
		for _, field := range c.Fields {
			entry.Auth.Fields = append(entry.Auth.Fields, ext.OpsCatalogField{
				OpsCredField: wire.OpsCredField{Key: field.Key, Label: wire.LocalText(field.Label), Secret: field.Secret},
				VaultField:   field.VaultField,
			})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(m.Tools)) {
		t := m.Tools[name]
		entry.Tools = append(entry.Tools, ext.OpsCatalogTool{
			Name: name, Label: wire.LocalText(t.Label), Description: wire.LocalText(t.Description),
			Risk: t.Risk, PreviewTool: t.PreviewTool, ConfirmWrite: t.ConfirmWrite,
			Internal: t.Internal, Reconcilable: t.Reconcilable,
		})
		switch t.Role {
		case "health":
			if t.Risk == "read" && entry.Probe == "" {
				entry.Probe = name
				entry.Provides = append(entry.Provides, t.Role)
			}
		case "billing", "resources":
			if t.Risk == "read" && entry.Standard[t.Role] == "" {
				entry.Standard[t.Role] = name
				entry.Provides = append(entry.Provides, t.Role)
				if t.Role == "billing" {
					entry.TopUpURL = t.TopUpURL
				}
			}
		case "quote_server", "create_server", "release_preview", "release_server":
			if source == "official" && entry.Standard[t.Role] == "" {
				entry.Standard[t.Role] = name
			}
		}
	}
	// Every catalog entry offers the activity section: it reads the ops call
	// log, not a plugin tool. Order follows the catalog's.
	order := map[string]int{"billing": 0, "resources": 1, "health": 2}
	slices.SortStableFunc(entry.Provides, func(a, b string) int { return order[a] - order[b] })
	entry.Provides = append(entry.Provides, "activity")
	return entry
}
