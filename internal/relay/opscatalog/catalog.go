package opscatalog

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

//go:embed catalog.json
var embedded []byte

var catalogID = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

type Entry ext.OpsCatalogEntry
type Tool = ext.OpsCatalogTool
type TokenHeader = ext.OpsTokenHeader

type Catalog []Entry

func Load() (Catalog, error) {
	var catalog Catalog
	err := json.Unmarshal(embedded, &catalog)
	return catalog, err
}

func (catalog Catalog) Find(id string) (Entry, bool) {
	for _, entry := range catalog {
		if entry.ID == id {
			return entry, true
		}
	}
	return Entry{}, false
}

func (entry Entry) Tool(name string) (Tool, bool) {
	for _, tool := range entry.Tools {
		if tool.Name == name {
			return tool, true
		}
	}
	return Tool{}, false
}

func (entry Entry) AllowsHost(host string) bool {
	for _, allowed := range entry.Hosts {
		if host == allowed {
			return true
		}
		prefix, suffix, wildcard := strings.Cut(allowed, "*")
		if wildcard && len(host) > len(prefix)+len(suffix) &&
			strings.HasPrefix(host, prefix) && strings.HasSuffix(host, suffix) &&
			!strings.Contains(host[len(prefix):len(host)-len(suffix)], ".") {
			return true
		}
	}
	return false
}

func (catalog Catalog) Overlay(edition ext.OpsEdition) (Catalog, error) {
	if edition == nil {
		return catalog, nil
	}
	// Use a fresh base for the edition so changes can be checked against the original.
	base, err := Load()
	if err != nil {
		return nil, err
	}
	entries := make([]ext.OpsCatalogEntry, len(base))
	for i, entry := range base {
		entries[i] = ext.OpsCatalogEntry(entry)
	}
	adjusted := edition.CatalogOverlay(entries)
	result := make(Catalog, 0, len(adjusted))
	for _, entry := range adjusted {
		if original, found := catalog.Find(entry.ID); found {
			if len(original.Tools) != len(entry.Tools) {
				return nil, fmt.Errorf("ops catalog overlay redefined %s", entry.ID)
			}
			for i, tool := range entry.Tools {
				old := original.Tools[i]
				old.Internal = tool.Internal
				if !reflect.DeepEqual(old, tool) || original.Tools[i].Internal && !tool.Internal {
					return nil, fmt.Errorf("ops catalog overlay redefined %s/%s", entry.ID, tool.Name)
				}
			}
			original.Tools = entry.Tools
			if !reflect.DeepEqual(original, Entry(entry)) {
				return nil, fmt.Errorf("ops catalog overlay redefined %s", entry.ID)
			}
		}
		result = append(result, Entry(entry))
	}
	return result, nil
}

// Validate checks directory references against the runtime connector registry.
// lookup returns whether the connector is installed and supports reconciliation for the named tool.
func (catalog Catalog) Validate(lookup func(id, tool string) (installed, reconciles bool)) error {
	ids := make(map[string]bool)
	for _, entry := range catalog {
		if !catalogID.MatchString(entry.ID) || ids[entry.ID] {
			return fmt.Errorf("invalid or duplicate ops catalog id %q", entry.ID)
		}
		ids[entry.ID] = true
		builtin, thin := strings.CutPrefix(entry.Endpoint, "builtin:")
		if thin {
			installed, _ := lookup(builtin, "")
			if entry.Source != "kite" || builtin != entry.ID || !installed || len(entry.Hosts) == 0 {
				return fmt.Errorf("ops catalog %s: invalid built-in connector", entry.ID)
			}
		} else {
			endpoint, err := url.Parse(entry.Endpoint)
			if err != nil || entry.Source != "official" || endpoint.Scheme != "https" ||
				endpoint.Hostname() == "" || endpoint.User != nil {
				return fmt.Errorf("ops catalog %s: invalid official endpoint", entry.ID)
			}
		}
		tools := make(map[string]bool)
		for _, tool := range entry.Tools {
			if tool.Name == "" || tools[tool.Name] {
				return fmt.Errorf("ops catalog %s: invalid or duplicate tool %q", entry.ID, tool.Name)
			}
			tools[tool.Name] = true
			switch tool.Risk {
			case "read", "write":
			case "cost", "delete":
				preview, ok := entry.Tool(tool.PreviewTool)
				if !ok || preview.Risk != "read" {
					return fmt.Errorf("ops catalog %s/%s: missing read-only preview tool", entry.ID, tool.Name)
				}
			default:
				return fmt.Errorf("ops catalog %s/%s: invalid risk %q", entry.ID, tool.Name, tool.Risk)
			}
			if tool.Reconcilable {
				if _, supported := lookup(builtin, tool.Name); !supported {
					return fmt.Errorf("ops catalog %s/%s: reconciliation missing", entry.ID, tool.Name)
				}
			}
		}
		for _, section := range entry.Provides {
			var name string
			switch section {
			case "activity":
				continue
			case "health":
				name = entry.Probe
			case "billing", "resources":
				name = entry.Standard[section]
			default:
				return fmt.Errorf("ops catalog %s: unknown section %q", entry.ID, section)
			}
			tool, ok := entry.Tool(name)
			if !ok || tool.Risk != "read" {
				return fmt.Errorf("ops catalog %s: %s requires a read-only tool", entry.ID, section)
			}
		}
	}
	return nil
}

func (entry Entry) View() wire.OpsCatalogEntry {
	view := wire.OpsCatalogEntry{
		ID: entry.ID, Name: entry.Name, Blurb: entry.Blurb, Source: entry.Source,
		AuthKind: entry.Auth.Kind, Fields: make([]wire.OpsCredField, 0, len(entry.Auth.Fields)), Provides: entry.Provides, Help: entry.Auth.Help,
		Tools: make([]wire.OpsToolView, 0, len(entry.Tools)),
	}
	for _, field := range entry.Auth.Fields {
		view.Fields = append(view.Fields, field.OpsCredField)
	}
	for _, tool := range entry.Tools {
		if !tool.Internal {
			view.Tools = append(view.Tools, wire.OpsToolView{Name: tool.Name, Label: tool.Label, Risk: tool.Risk})
		}
	}
	return view
}

func (entry Entry) CredentialSpec() ext.OpsCredentialSpec {
	spec := ext.OpsCredentialSpec{Type: entry.Auth.CredentialType, Fields: make(map[string]string, len(entry.Auth.Fields))}
	for _, field := range entry.Auth.Fields {
		spec.Fields[field.Key] = field.VaultField
	}
	return spec
}
