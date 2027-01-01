package manifest

import "slices"

// Summary is what the directory's index says about one release, enough to list
// it without its package. The directory builds it from the verified package.
type Summary struct {
	Name           string    `json:"name"`
	Version        string    `json:"version"`
	DisplayName    LocalText `json:"displayName"`
	Description    LocalText `json:"description"`
	Category       string    `json:"category"`
	App            bool      `json:"app"`
	Connects       bool      `json:"connects"`
	OpsSource      string    `json:"opsSource,omitempty"`
	FileExtensions []string  `json:"fileExtensions,omitempty"`
	NotifyEvents   []string  `json:"notifyEvents,omitempty"`
	Icon           *IconRef  `json:"icon,omitempty"`
	DetailSHA256   string    `json:"detailSha256"`
}

// Detail is the three texts of a package that a look at one plugin needs.
type Detail struct {
	Plugin string `json:"plugin"`
	MCP    string `json:"mcp"`
	Skill  string `json:"skill"`
}

// RunOptions lists where a release from source can run.
func (m *Manifest) RunOptions(source string) []string {
	// A notification plugin is sent from the service, so it runs on the cloud
	// runner only, whatever its servers are; other sources cannot run there.
	if m.Notify != nil {
		if source == "builtin" || source == "third_party" {
			return []string{}
		}
		return []string{"cloud"}
	}
	for _, server := range m.Servers {
		if server.Command != "" {
			switch {
			case source == "builtin":
				// Built-in plugins run only as remote services (A9).
				return []string{}
			case source == "third_party":
				return []string{"machine"}
			default:
				return []string{"machine", "cloud"}
			}
		}
	}
	return []string{"remote"}
}

// Summary fills everything but DetailSHA256. The caller puts the IconRef that
// SelectIcon picked into m.Icon first.
func (m *Manifest) Summary(source string) Summary {
	summary := Summary{
		Name: m.Name, Version: m.Version, DisplayName: m.DisplayName, Description: m.blurb(),
		Category: m.Category, App: m.App != nil, Connects: len(m.ConnectMethods()) > 0,
	}
	if m.App != nil {
		for _, handler := range m.App.FileHandlers {
			summary.FileExtensions = append(summary.FileExtensions, handler.Extensions...)
		}
		slices.Sort(summary.FileExtensions)
		summary.FileExtensions = slices.Compact(summary.FileExtensions)
	}
	if m.Notify != nil {
		summary.NotifyEvents = slices.Clone(m.Notify.Events)
	}
	if m.Icon != nil {
		icon := *m.Icon
		summary.Icon = &icon
	}
	// Something to connect: a server, a credential or an account connection.
	connectable := len(m.Servers) > 0 || m.Credentials != nil || m.Connect != nil
	if options := m.RunOptions(source); m.Category == "ops" && connectable && len(options) > 0 {
		summary.OpsSource = "kite"
		if options[0] == "remote" {
			summary.OpsSource = "official"
		}
	}
	return summary
}

// blurb is the one-line description in both languages. Before protocol 1.3 a
// package has a single text, shown in both.
// compat: T-34 (scripts/guards/transitions.md) — that single text.
func (m *Manifest) blurb() LocalText {
	if m.Extension.Description != (LocalText{}) {
		return m.Extension.Description
	}
	return LocalText{ZH: m.Description, EN: m.Description}
}
