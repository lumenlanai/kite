package sessiontools

import (
	"errors"
	"regexp"
	"strings"

	"github.com/lumenlanai/kite/lib/toolalias"
)

// ServerName and canonical tool names are shared by relay, daemon and clients.
const (
	ServerName         = "lumenlan"
	LegacyKitePrefix   = "kite_"
	ErrToolRenamed     = "mcp.tool_renamed"
	TeamRemoveAvatar   = "kite_team_remove_avatar"
	TeamStartWorkspace = "kite_team_start_workspace"
)

type NameForm int

const (
	FormUnknown NameForm = iota
	FormCanonical
	FormLegacyKite
)

// legacyRenames 是按「动宾」规则改过名的内建工具：旧正名 → 新正名。
// 只用于给旧形态调用者一个能照做的提示；旧形态本身一律拒收。
var legacyRenames = map[string]string{
	"archive_list":             "list_archives",
	"archive_mark_digested":    "mark_archive_digested",
	"archive_read":             "read_archive",
	"archive_search":           "search_archives",
	"memory_forget":            "forget_memory",
	"memory_overview":          "get_memory_overview",
	"memory_search":            "search_memory",
	"memory_update":            "update_memory",
	"memory_write":             "write_memory",
	"release_gates":            "get_release_gates",
	"release_list":             "list_releases",
	"release_pause":            "pause_release",
	"release_quote":            "quote_release",
	"release_rehearse":         "rehearse_release",
	"release_request":          "request_release",
	"release_rollback_request": "request_release_rollback",
	"release_status":           "get_release_status",
	"remote_agent":             "run_remote_agent",
	"remote_put_file":          "put_remote_file",
	"remote_read_file":         "read_remote_file",
	"remote_shell":             "run_remote_shell",
	// get_review 已拆分，旧名指向 get_decision。
	"get_review": "get_decision",
}

// compat: remove in v0.52.0 after the production audit window in transitions.md.
var retiringToolRenames = map[string]RenamedToolError{
	"list_mcp_services":   {Use: ListPlugins, Retire: "v0.52.0", Hint: map[string]string{"kind": "custom_tools"}},
	"list_skills":         {Use: ListPlugins, Retire: "v0.52.0", Hint: map[string]string{"kind": "custom_guide"}},
	"list_ops_catalog":    {Use: SearchPlugins, Retire: "v0.52.0", Hint: map[string]string{"category": "ops"}},
	"connect_ops_service": {Use: InstallPlugin, Retire: "v0.52.0"},
}

// ToolRenames maps a former bare name to its replacement bare name.
type ToolRenames map[string]string

type RenameProvider interface {
	ToolRenames() ToolRenames
}

// Resolve returns the canonical name and the spelling the caller used.
func Resolve(name string) (string, NameForm) { return ToolRenames(nil).resolve(name) }

func (extra ToolRenames) resolve(name string) (string, NameForm) {
	if name == "" {
		return "", FormUnknown
	}
	bare := strings.TrimPrefix(name, "lumenlan.kite.")
	dotted := bare != name
	if !dotted {
		bare = strings.TrimPrefix(name, LegacyKitePrefix)
	}
	if retired, ok := retiringToolRenames[bare]; ok {
		return retired.Use, FormLegacyKite
	}
	if renamed := extra[bare]; renamed != "" {
		return LegacyKitePrefix + renamed, FormLegacyKite
	}
	if renamed := legacyRenames[bare]; renamed != "" {
		return LegacyKitePrefix + renamed, FormLegacyKite
	}
	if dotted {
		return LegacyKitePrefix + bare, FormLegacyKite
	}
	if bare != name {
		return name, FormCanonical
	}
	return "", FormUnknown
}

// RenamedToolError 是旧名被拒时的结构化原因：MCP 回 content 文本，同时把 code 与正名放进 structuredContent。
type RenamedToolError struct {
	Use    string
	Retire string
	Hint   map[string]string
}

func (e *RenamedToolError) Error() string { return ErrToolRenamed + ": use " + e.Use }

// NormalizeCall accepts canonical names and gives the replacement for renamed tools.
func NormalizeCall(name string) (string, error) {
	return ToolRenames(nil).NormalizeCall(name)
}

func (extra ToolRenames) NormalizeCall(name string) (string, error) {
	bare := strings.TrimPrefix(strings.TrimPrefix(name, "lumenlan.kite."), LegacyKitePrefix)
	if retired, ok := retiringToolRenames[bare]; ok {
		return "", &retired
	}
	return normalizeResolved(extra.resolve(name))
}

func normalizeResolved(canonical string, form NameForm) (string, error) {
	switch form {
	case FormCanonical:
		return canonical, nil
	case FormLegacyKite:
		return "", &RenamedToolError{Use: canonical}
	default:
		return "", errors.New("unknown_tool")
	}
}

// CallAuditName preserves the wire spelling when a proxy forwards a canonical call.
func CallAuditName(canonical, requested, forwarded string) (string, error) {
	if !strings.HasPrefix(canonical, LegacyKitePrefix) {
		return requested, nil
	}
	names, err := toolalias.New(canonical, strings.TrimPrefix(canonical, LegacyKitePrefix))
	if err != nil {
		return "", err
	}
	if original, ok := names.Called(forwarded); ok {
		return original, nil
	}
	original, _ := names.Called(requested)
	return original, nil
}

// Canonical 由内部方法名构造正名，供内部路由使用。
func Canonical(name string) string {
	canonical, form := Resolve(name)
	if name != "" && form == FormUnknown {
		return LegacyKitePrefix + name
	}
	return canonical
}

// DisplayName 是客户端看到的完整工具名（`mcp__lumenlan__<正名>`）。
func DisplayName(canonical string) string {
	return "mcp__" + ServerName + "__" + Canonical(canonical)
}

var toolReferenceToken = regexp.MustCompile(`\b[a-z][a-z0-9]*(?:_[a-z0-9]+)+\b`)

// QualifyText updates references in product-owned descriptions and templates.
// Names come from the actual registry; user content and tool arguments never pass here.
func QualifyText(text string, names ...string) string {
	return qualifyTextWithNames(names)(text)
}

func qualifyTextWithNames(names []string) func(string) string {
	aliases := make(map[string]string, len(names))
	for _, name := range names {
		if strings.HasPrefix(name, "kite_") {
			aliases[strings.TrimPrefix(name, "kite_")] = name
		}
	}
	replaceToken := func(token string) string {
		if name, ok := aliases[token]; ok {
			return name
		}
		return token
	}
	return func(text string) string {
		return toolReferenceToken.ReplaceAllStringFunc(text, replaceToken)
	}
}

func QualifyToolDescriptions(tools []Tool, names []string) []Tool {
	rewrite := qualifyTextWithNames(names)
	out := append([]Tool(nil), tools...)
	for i := range out {
		out[i].Description = rewrite(out[i].Description)
		out[i].InputSchema = schemaDescriptions(out[i].InputSchema, rewrite)
	}
	return out
}
