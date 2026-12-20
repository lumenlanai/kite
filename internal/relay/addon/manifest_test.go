package addon_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/internal/relay/addon"
)

// C12 validates the construction-time rules and the exposed-name guard used by relay.
func TestManifestContract(t *testing.T) {
	const schema = `"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json"`
	const stdio = `"mcpServers":{"mosaic":{"type":"stdio","command":"./bin/server"}}`
	for _, tc := range []struct {
		name, protocol, prefix, extra, risk string
		ext, mcp, top                       string
		err                                 error
		field                               string
	}{
		{name: "valid", extra: `,"risk":"read"`, risk: "read"},
		{name: "major", protocol: "2.0", err: addon.ErrProtocolUnsupported},
		{name: "minor", protocol: "1.2", err: addon.ErrProtocolUnsupported},
		{name: "default risk", risk: "unrated"},
		{name: "reserved prefix", prefix: "get", field: "toolPrefix"},
		{name: "registered name", prefix: "vellum", err: addon.ErrPrefixTaken},
		{name: "missing cost preview", extra: `,"risk":"cost"`, field: "tools.read.previewTool"},
		{name: "call deadline", extra: `,"timeoutSec":46`, field: "tools.read.timeoutSec"},
		{name: "command placeholder", mcp: `{` + schema + `,"mcpServers":{"mosaic":{"type":"stdio","command":"${PLUGIN_ROOT}/bin/server"}}}`, field: "mcpServers.mosaic.command"},
		{name: "bare command", mcp: `{` + schema + `,"mcpServers":{"mosaic":{"type":"stdio","command":"server"}}}`, field: "mcpServers.mosaic.command"},
		{name: "missing MCP schema", mcp: `{` + stdio + `}`, field: "$schema"},
		{name: "unknown MCP top-level field", mcp: `{` + schema + `,` + stdio + `,"servers":{}}`, field: "servers"},
		{name: "unknown plugin top-level field", top: `,"commands":[]`, field: "commands"},
		{name: "case variant key", ext: `,"TOOLPREFIX":"other"`, field: "plugin.json"},
		{name: "top-level wildcard host", ext: `,"hosts":["*.com"]`, field: "hosts"},
		{name: "wildcard remote host", mcp: `{` + schema + `,"mcpServers":{"mosaic":{"type":"streamable-http","url":"https://*/mcp"}}}`, field: "mcpServers.mosaic.url"},
		{name: "secret fixed header", mcp: `{` + schema + `,"mcpServers":{"mosaic":{"type":"streamable-http","url":"https://api.example.com/mcp","headers":{"X-Access-Key":"k"}}}}`, field: "mcpServers.mosaic.headers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix, protocol := tc.prefix, tc.protocol
			if prefix == "" {
				prefix = "mosaic"
			}
			if protocol == "" {
				protocol = "1.0"
			}
			plugin := fmt.Sprintf(`{
				"name":"mosaic","version":"1.0.0",
				"extensions":{"com.lumenlan.kite":{
					"protocol":%q,"toolPrefix":%q,"displayName":{"en":"Mosaic"},"category":"other",
					"tools":{"read":{"label":{"en":"Read"}%s}}%s
				}}%s
			}`, protocol, prefix, tc.extra, tc.ext, tc.top)
			mcp := tc.mcp
			if mcp == "" {
				mcp = `{` + schema + `,` + stdio + `}`
			}
			manifest, err := addon.Parse([]byte(plugin), []byte(mcp))
			if err == nil {
				err = addon.CheckPrefix(manifest, func(s string) bool { return s == "vellum_read" },
					func(string) *addon.PrefixConflict { return nil })
			}
			if tc.field != "" {
				var invalid *addon.InputError
				if !errors.As(err, &invalid) || invalid.Field != tc.field {
					t.Fatalf("want invalid field %q, got %v", tc.field, err)
				}
				return
			}
			if !errors.Is(err, tc.err) {
				t.Fatalf("want %v, got %v", tc.err, err)
			}
			if err == nil {
				tool := manifest.Tools["read"]
				if tool.Risk != tc.risk || tool.TimeoutSec != addon.DefaultTimeoutSec {
					t.Fatalf("unexpected tool defaults: risk=%q timeoutSec=%d", tool.Risk, tool.TimeoutSec)
				}
				// Without health, billing or resources tools the ops page still
				// gets a list it can read, never null.
				provides, err := json.Marshal(manifest.OpsEntry("official", "machine").Provides)
				if err != nil || string(provides) != `["activity"]` {
					t.Fatalf("ops entry provides = %s, %v", provides, err)
				}
			}
		})
	}
	appBase := `{"name":"relcal","version":"1.0.0","extensions":{"com.lumenlan.kite":{
		"protocol":"1.1","toolPrefix":"relcal","displayName":{"en":"Release calendar"},"category":"other",
		"tools":{"read":{"risk":"read","label":{"en":"Read"}},"preview":{"risk":"read","label":{"en":"Preview"}},"internal":{"risk":"read","internal":true,"label":{"en":"Internal"}},
			"start":{"risk":"cost","previewTool":"preview","label":{"en":"Start"},"resourceAction":{"action":"start","kinds":["server"],"arguments":{"instanceId":"$id","region":"$region"}}},
			"drop":{"risk":"delete","previewTool":"preview","label":{"en":"Drop"},"resourceAction":{"action":"delete","kinds":["domain"],"arguments":{"domainId":"$id"}}}},
		"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"发版日历","en":"Release calendar"}}],
			"entry":"main","uses":["self:*"],"nav":{"default":"hidden"}},"requires":[]
	}}}`
	appMCP := `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"relcal":{"type":"streamable-http","url":"https://relcal.example/mcp"}}}`
	valid, err := addon.Parse([]byte(appBase), []byte(appMCP))
	if err != nil || valid.App == nil || valid.App.Nav.Default != "hidden" || len(valid.ViewFiles()) != 1 {
		t.Fatalf("valid app manifest: %+v %v", valid, err)
	}
	for _, tc := range []struct {
		name, plugin, mcp string
		field             string
		err               error
	}{
		{"app needs 1.1", strings.Replace(appBase, `"protocol":"1.1"`, `"protocol":"1.0"`, 1), appMCP, "app", nil},
		{"requires non-empty", strings.Replace(appBase, `"requires":[]`, `"requires":["other"]`, 1), appMCP, "", addon.ErrRequiresUnsupported},
		{"views empty", strings.Replace(appBase, `"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"发版日历","en":"Release calendar"}}]`, `"views":[]`, 1), appMCP, "app.views", nil},
		{"view name", strings.Replace(appBase, `"name":"main"`, `"name":"Main"`, 1), appMCP, "app.views", nil},
		{"view file prefix", strings.Replace(appBase, `com.lumenlan.kite/ui/main.html`, `ui/main.html`, 1), appMCP, "app.views.file", nil},
		{"view title missing zh", strings.Replace(appBase, `"zh":"发版日历",`, ``, 1), appMCP, "app.views.title", nil},
		{"entry unknown", strings.Replace(appBase, `"entry":"main"`, `"entry":"other"`, 1), appMCP, "app.entry", nil},
		{"uses empty", strings.Replace(appBase, `"uses":["self:*"]`, `"uses":[]`, 1), appMCP, "app.uses", nil},
		{"uses internal tool", strings.Replace(appBase, `"uses":["self:*"]`, `"uses":["internal"]`, 1), appMCP, "app.uses", nil},
		{"uses category other", strings.Replace(appBase, `"uses":["self:*"]`, `"uses":["category:other"]`, 1), appMCP, "app.uses", nil},
		{"nav invalid", strings.Replace(appBase, `"default":"hidden"`, `"default":"pinned"`, 1), appMCP, "app.nav", nil},
		{"resource action risk", strings.Replace(appBase, `"drop":{"risk":"delete"`, `"drop":{"risk":"read"`, 1), appMCP, "tools.drop.resourceAction", nil},
		{"resource action kind duplicate", strings.Replace(appBase, `"kinds":["domain"]`, `"kinds":["domain","domain"]`, 1), appMCP, "tools.drop.resourceAction", nil},
		{"resource action placeholder", strings.Replace(appBase, `"domainId":"$id"`, `"domainId":"$bad"`, 1), appMCP, "tools.drop.resourceAction", nil},
		{"resource action duplicate action kind", strings.Replace(appBase, `"action":"delete","kinds":["domain"]`, `"action":"start","kinds":["server"]`, 1), appMCP, "tools.start.resourceAction", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := addon.Parse([]byte(tc.plugin), []byte(tc.mcp))
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("want %v, got %v", tc.err, err)
				}
				return
			}
			var invalid *addon.InputError
			if !errors.As(err, &invalid) || invalid.Field != tc.field {
				t.Fatalf("want invalid field %q, got %v", tc.field, err)
			}
		})
	}
}
