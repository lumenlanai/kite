package sessiontools

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
)

// TextOverlay holds an edition's overrides for the core eco.* text units.
// Its zero value uses the core text.
type TextOverlay struct {
	entries agenttext.Catalog
	static  *strings.Replacer
}

var (
	ecoPlaceholder = regexp.MustCompile(`\{[a-zA-Z_][a-zA-Z0-9_]*\}`)
	ecoSnakeToken  = regexp.MustCompile(`\b[a-z][a-z0-9]*(?:_[a-z0-9]+)+\b`)
	ecoToken       = regexp.MustCompile(`\{\{(eco\.[^{}\s]+)\}\}`)
)

// NewTextOverlay validates each override against the core Chinese catalog.
func NewTextOverlay(entries map[string]string) (TextOverlay, error) {
	overlay := TextOverlay{entries: agenttext.Catalog{agenttext.ZH: maps.Clone(entries)}}
	type replacement struct{ neutral, edition string }
	var static []replacement
	for key, value := range entries {
		neutral := agenttext.T(agenttext.ZH, key, nil)
		switch {
		case !strings.HasPrefix(key, "eco.") || neutral == key:
			return TextOverlay{}, fmt.Errorf("unknown eco text unit %q", key)
		case strings.TrimSpace(value) == "":
			return TextOverlay{}, fmt.Errorf("empty override for %q", key)
		case !maps.Equal(ecoMatches(ecoPlaceholder, neutral), ecoMatches(ecoPlaceholder, value)):
			return TextOverlay{}, fmt.Errorf("placeholder mismatch for %q", key)
		case !maps.Equal(ecoMatches(ecoSnakeToken, neutral), ecoMatches(ecoSnakeToken, value)):
			return TextOverlay{}, fmt.Errorf("snake code mismatch for %q", key)
		}
		if !strings.HasPrefix(key, "eco.rt.") {
			static = append(static, replacement{neutral, value})
		}
	}
	sort.Slice(static, func(i, j int) bool {
		return len(static[i].neutral) > len(static[j].neutral)
	})
	if len(static) != 0 {
		pairs := make([]string, 0, 2*len(static))
		for _, r := range static {
			pairs = append(pairs, r.neutral, r.edition)
		}
		overlay.static = strings.NewReplacer(pairs...)
	}
	return overlay, nil
}

func ecoMatches(pattern *regexp.Regexp, s string) map[string]bool {
	set := make(map[string]bool)
	for _, match := range pattern.FindAllString(s, -1) {
		set[match] = true
	}
	return set
}

// Text replaces static units in a single pass, giving longer matches priority.
func (o TextOverlay) Text(s string) string {
	if o.static == nil {
		return s
	}
	return o.static.Replace(s)
}

// Tool rewrites a tool's description and its schema descriptions without
// modifying the registered tool or schema.
func (o TextOverlay) Tool(t Tool) Tool {
	if o.static != nil {
		t.Description = o.Text(t.Description)
		t.InputSchema = schemaDescriptions(t.InputSchema, o.Text)
	}
	return t
}

func schemaDescriptions(schema map[string]any, rewrite func(string) string) map[string]any {
	out := maps.Clone(schema)
	for key, value := range schema {
		if rewrite != nil {
			switch key {
			case "description":
				if description, ok := value.(string); ok {
					out[key] = rewrite(description)
					continue
				}
			case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas":
				if members, ok := value.(map[string]any); ok {
					cloned := maps.Clone(members)
					for name, child := range members {
						cloned[name] = schemaValue(child, rewrite)
					}
					out[key] = cloned
					continue
				}
			case "default", "const", "enum", "example", "examples":
				out[key] = schemaValue(value, nil)
				continue
			}
		}
		out[key] = schemaValue(value, rewrite)
	}
	return out
}

func schemaValue(value any, rewrite func(string) string) any {
	switch value := value.(type) {
	case map[string]any:
		return schemaDescriptions(value, rewrite)
	case []any:
		out := slices.Clone(value)
		for i, item := range value {
			out[i] = schemaValue(item, rewrite)
		}
		return out
	case []map[string]any:
		out := slices.Clone(value)
		for i, item := range value {
			out[i] = schemaDescriptions(item, rewrite)
		}
		return out
	default:
		return value
	}
}

// Unit returns the edition text for a catalog key, with core text as fallback.
func (o TextOverlay) Unit(key string, p agenttext.P) string {
	if _, ok := o.entries[agenttext.ZH][key]; ok {
		return o.entries.Text(agenttext.ZH, key, p)
	}
	if agenttext.T(agenttext.ZH, key, nil) == key {
		panic(fmt.Sprintf("unknown eco text unit %q", key))
	}
	return agenttext.T(agenttext.ZH, key, p)
}

// Missing lists the core eco.* keys (static and eco.rt.*) this overlay does
// not override, sorted. An edition uses it to require a complete overlay.
func (o TextOverlay) Missing() []string {
	var missing []string
	for _, key := range agenttext.KeysWithPrefix("eco.") {
		if _, ok := o.entries[agenttext.ZH][key]; !ok {
			missing = append(missing, key)
		}
	}
	return missing
}

// ExpandEcoTokens expands embedded {{eco.<key>}} markers using the edition text.
func ExpandEcoTokens(s string, o TextOverlay) string {
	return ecoToken.ReplaceAllStringFunc(s, func(token string) string {
		return o.Unit(token[2:len(token)-2], nil)
	})
}

// coreText returns a Chinese catalog entry with its {{eco.<key>}} markers
// expanded to the core text; static units in it stay rewritable by Text.
func coreText(key string) string { return coreTextWith(key, nil) }

func coreTextWith(key string, p agenttext.P) string {
	return ExpandEcoTokens(agenttext.T(agenttext.ZH, key, p), TextOverlay{})
}

// DossierPathParams fills example paths with the names the server recognizes,
// whatever language the surrounding text is in.
func DossierPathParams() agenttext.P {
	return agenttext.P{
		"goal":    agenttext.T(agenttext.ZH, "dossier.goal_path", nil),
		"briefs":  agenttext.T(agenttext.ZH, "dossier.brief_prefix", nil),
		"reports": agenttext.T(agenttext.ZH, "dossier.report_prefix", nil),
	}
}
