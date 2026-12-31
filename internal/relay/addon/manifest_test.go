package addon_test

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
		{name: "minor", protocol: "1.7", err: addon.ErrProtocolUnsupported},
		// A version from the future is unsupported, never a field error.
		{name: "future minor", protocol: "1.9", ext: `,"connect":{}`, err: addon.ErrProtocolUnsupported},
		{name: "default risk", risk: "unrated"},
		{name: "reserved prefix", prefix: "get", field: "toolPrefix"},
		{name: "registered name", prefix: "vellum", err: addon.ErrPrefixTaken},
		{name: "missing cost preview", extra: `,"risk":"cost"`, field: "tools.read.previewTool"},
		{name: "subject needs 1.3", extra: `,"risk":"read","subject":{"tool":"read","path":"a"}`, field: "tools.read.subject"},
		{name: "argument names need 1.3", extra: `,"argumentNames":{}`, field: "tools.read.argumentNames"},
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
	t.Run("connect", checkConnectContract)
	t.Run("composed app", checkComposedContract)
}

// A 1.3 app that uses another plugin's tools, forwards one of its own and has
// no uses of its own.
func checkComposedContract(t *testing.T) {
	const items = `{"plugin":"tracker","minVersion":"1.2.0","tools":["list_items","get_item"],"purpose":{"zh":"读条目","en":"Read items"}}`
	const base = `{"name":"devloop","version":"1.0.0","description":"Dev loop","extensions":{"com.lumenlan.kite":{
		"protocol":"1.3","toolPrefix":"devloop","displayName":{"en":"Dev loop"},"category":"other",
		"description":{"zh":"看清每一步","en":"See every step"},"dependencies":[` + items + `],
		"forwards":{"main":{"tool":"call_tool","nameField":"name","argumentsField":"arguments"}},
		"tools":{"get_round":{"server":"main","risk":"read","upstream":"vendor_get_round","inputSchema":{"type":"object"},"label":{"en":"Round"}},
			"add":{"server":"local","risk":"write","creates":["server"],"label":{"en":"Add"}}},
		"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"页","en":"Page"}}],"entry":"main","uses":[],"opens":["release"]}
	}}}`
	const mcp = `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{
		"main":{"type":"streamable-http","url":"https://api.example.com/mcp"},"local":{"type":"stdio","command":"./bin/server"}}}`
	change := func(from string, pairs ...string) string {
		t.Helper()
		for i := 0; i < len(pairs); i += 2 {
			if !strings.Contains(from, pairs[i]) {
				t.Fatalf("fixture has no %q", pairs[i])
			}
			from = strings.Replace(from, pairs[i], pairs[i+1], 1)
		}
		return from
	}
	parse := func(plugin string) *addon.Manifest {
		t.Helper()
		m, err := addon.Parse([]byte(plugin), []byte(mcp))
		if err != nil {
			t.Fatalf("parse %.200s: %v", plugin, err)
		}
		return m
	}
	valid := parse(change(base, `"description":{"zh"`, `"blurb":7,"description":{"zh"`))
	if len(valid.Dependencies) != 1 || valid.Forwards["main"].Tool != "call_tool" || valid.Blurb().ZH != "看清每一步" {
		t.Fatalf("composed app = %+v", valid.Extension)
	}

	many := func(n int, format string) string {
		var out strings.Builder
		for i := range n {
			fmt.Fprintf(&out, format, i)
		}
		return out.String()
	}
	// A 1.2 core reads the stored form into these; it must still decode.
	stored, err := json.Marshal(valid)
	var previous struct{ Name, Version, Description string }
	var again addon.Manifest
	if err != nil || json.Unmarshal(stored, &previous) != nil || previous.Description != "Dev loop" ||
		json.Unmarshal(stored, &again) != nil || again.Blurb() != valid.Blurb() {
		t.Fatalf("stored manifest does not round-trip: %v %s", err, stored)
	}

	long, huge := strings.Repeat("a", 201), `"title":"`+strings.Repeat("a", 16000)+`",`
	const dep, round = "dependencies.0.", "tools.get_round."
	const bare = `"inputSchema":{"type":"object"},`
	const named = `"inputSchema":{"type":"object","properties":{"note":{}}},"argumentNames":{`
	why := `"note":{"zh":"理由","en":"Why"}},`
	for _, tc := range []struct{ field, old, new string }{
		{"description", `"en":"See every step"`, `"en":""`},
		{"description", `See every step`, long},
		{"requires", `"category":"other",`, `"category":"other","requires":[],`},
		{"requires", `"category":"other",`, `"category":"other","requires":null,`},
		{"dependencies", items, many(12, `{"plugin":"p%d"},`) + items},
		{"dependencies", `"app":{`, `"unread":{`},
		{dep + "plugin", `"tracker"`, `""`},
		{dep + "plugin", `"tracker"`, `"devloop"`},
		{"dependencies.1.plugin", items, items + "," + items},
		{dep + "minVersion", `"1.2.0"`, `"1.2"`},
		{dep + "minVersion", `"1.2.0"`, `"1.2.0-rc1"`},
		{dep + "tools", `["list_items","get_item"]`, `[]`},
		{dep + "tools", `"list_items"`, `"get_item"`},
		{dep + "tools", `"list_items",`, many(64, `"t%d",`)},
		{dep + "purpose", `"Read items"`, `"` + long + `"`},
		{dep + "displayName", `"minVersion"`, `"displayName":{"en":"Tracker"},"minVersion"`},
		{"forwards.local", `"forwards":{"main"`, `"forwards":{"local"`},
		{"forwards.main.tool", `"call_tool"`, `""`},
		{"forwards.main.tool", `"call_tool"`, `"` + long + `"`},
		{"forwards.main.nameField", `"nameField":"name"`, `"nameField":""`},
		{"forwards.main.argumentsField", `"argumentsField":"arguments"`, `"argumentsField":"name"`},
		{round + "upstream", `"upstream":"vendor_get_round",`, ``},
		{round + "upstream", `"vendor_get_round"`, `"call_tool"`},
		{round + "inputSchema", `"inputSchema":{"type":"object"},`, ``},
		{round + "inputSchema", `{"type":"object"}`, `{"type":"string"}`},
		{round + "inputSchema", `{"type":"object"}`, `{` + huge + `"description":"` + strings.Repeat("a", 400) + `","type":"object"}`},
		{"tools.t16.inputSchema", `"add":`, many(17, `"t%02d":{"server":"main","upstream":"u","inputSchema":{`+huge+`"type":"object"},"label":{"en":"T"}},`) + `"add":`},
		{"tools.add.upstream", `"creates"`, `"upstream":"x","creates"`},
		{"tools.add.inputSchema", `"creates"`, `"inputSchema":{"type":"object"},"creates"`},
		{"tools.add.creates", `"risk":"write"`, `"risk":"read"`},
		{"tools.add.creates", `["server"]`, `[]`},
		{"tools.add.creates", `["server"]`, `["a\u202eb"]`},
		{"tools.add.creates", `["server"]`, `["server","server"]`},
		{round + "argumentNames.other", bare, named + strings.Replace(why, "note", "other", 1)},
		{round + "argumentNames.note", bare, named + `"note":{"en":"Why"}},`},
		{round + "argumentNames.note", bare, named + `"note":{"zh":"理由"}},`},
		{round + "argumentNames.note", bare, named + strings.Replace(why, "理由", strings.Repeat("理", 41), 1)},
		{"tools.add.argumentNames.note", `"creates"`, `"argumentNames":{` + why + `"creates"`},
		{"tools.add.subject.tool", `"creates"`, `"subject":{"tool":"none","path":"a"},"creates"`},
		{"tools.add.subject.tool", `"creates"`, `"subject":{"tool":"add","path":"a"},"creates"`},
		{round + "subject.tool", `"upstream":"vendor_get_round",`, `"upstream":"vendor_get_round","internal":true,"subject":{"tool":"get_round","path":"a"},`},
		{"tools.add.subject.path", `"creates"`, `"subject":{"tool":"get_round","path":"a..b"},"creates"`},
		{"tools.add.subject.path", `"creates"`, `"subject":{"tool":"get_round","path":"a[0]"},"creates"`},
		{"tools.add.subject.path", `"creates"`, `"subject":{"tool":"get_round","path":"a[k={x}]"},"creates"`},
		{"tools.add.subject", `"creates"`, `"previewTool":"get_round","subject":{"tool":"get_round","path":"a"},"creates"`},
		{"app.uses", `"dependencies":`, `"unread":`},
		{"app.opens", `["release"]`, `["devloop"]`},
		{"app.opens", `["release"]`, `["a1","a2","a3","a4","a5"]`},
	} {
		_, err := addon.Parse([]byte(change(base, tc.old, tc.new)), []byte(mcp))
		var invalid *addon.InputError
		if !errors.As(err, &invalid) || invalid.Field != tc.field {
			t.Errorf("%s -> %.60s: want invalid field %q, got %v", tc.old, tc.new, tc.field, err)
		}
	}
	if _, err := addon.Parse([]byte(change(base, `"1.3"`, `"1.7"`)), []byte(mcp)); !errors.Is(err, addon.ErrProtocolUnsupported) {
		t.Fatalf("a newer protocol = %v", err)
	}
	// Older protocols never had these keys, whatever they hold.
	old := parse(change(base, `"1.3"`, `"1.2"`, `{"zh":"看清每一步","en":"See every step"}`, `7`, `[`+items+`]`, `"x"`, `"uses":[]`, `"uses":["add"]`))
	if old.Dependencies != nil || old.Forwards != nil || old.App.Opens != nil || old.Tools["add"].Creates != nil ||
		old.Tools["get_round"].Upstream != "" || old.Blurb().ZH != "Dev loop" {
		t.Fatalf("1.2 manifest = %+v", old.Extension)
	}

	optional := change(base, `"minVersion"`, `"optional":true,"minVersion"`)
	for _, tc := range []struct {
		name, from, to string
		widens         bool
	}{
		{"unchanged", base, base, false},
		{"forward target", base, change(base, `"call_tool"`, `"invoke"`), true},
		{"upstream", base, change(base, `vendor_get_round`, `vendor_get_round_v2`), true},
		{"new forwarding tool", base, change(base, `"add":`, `"more":{"server":"main","risk":"read","upstream":"other","inputSchema":{"type":"object"},"label":{"en":"More"}},"add":`), true},
		{"creates", base, change(base, `["server"]`, `["server","disk"]`), true},
		{"subject", base, change(base, `"creates"`, `"subject":{"tool":"get_round","path":"a.b"},"creates"`), true},
		{"new dependency", base, change(base, items, items+","+change(items, `tracker`, `review`)), true},
		{"more tools", base, change(base, `"get_item"`, `"get_item","drop_item"`), true},
		{"now required", optional, base, true},
		{"now optional", base, optional, false},
		{"fewer tools", base, change(base, `,"get_item"`, ``), false},
		{"dependency dropped", base, change(base, items, ``, `"uses":[]`, `"uses":["add"]`), false},
	} {
		if d := addon.Diff(parse(tc.from), parse(tc.to)); d.Wire().Widens != tc.widens {
			t.Errorf("%s: widens = %v, diff %+v", tc.name, d.Widens(), d)
		}
	}
	// Changes that do not widen are still listed for the person upgrading.
	renamed := addon.Diff(valid, parse(change(base, bare, named+strings.Replace(why, "理由", strings.Repeat("理", 40), 1)))).Wire()
	if renamed.Widens || len(renamed.Changed) != 1 || renamed.Changed[0].Field != "argumentNames" {
		t.Errorf("argument names = %+v", renamed)
	}
	raised := addon.Diff(valid, parse(change(base, `"1.2.0"`, `"1.3.0"`))).Wire()
	if raised.Widens || len(raised.DependenciesChanged) != 1 || raised.DependenciesChanged[0].MinVersion != "1.3.0" {
		t.Errorf("raised minimum version = %+v", raised)
	}
	dropped := addon.Diff(valid, parse(change(base, items, ``, `"uses":[]`, `"uses":["add"]`))).Wire()
	if dropped.Widens || len(dropped.DependenciesRemoved) != 1 || dropped.DependenciesRemoved[0].ZH != "tracker" {
		t.Errorf("dropped dependency = %+v", dropped)
	}
}

func checkConnectContract(t *testing.T) {
	const base = `{"name":"mosaic","version":"1.0.0","extensions":{"com.lumenlan.kite":{
		"protocol":"1.2","toolPrefix":"mosaic","displayName":{"en":"Mosaic"},"category":"other",
		"hosts":["auth.example.com","api.example.com","*.cdn.example.com"],"tools":{"read":{"label":{"en":"Read"}}},
		"connect":{"site":{"id":"mosaic","name":{"en":"Mosaic"}},"methods":[
			{"id":"signin","type":"oauth","label":{"en":"Sign in"},"oauth":{"issuer":"https://auth.example.com",
				"authorizationEndpoint":"https://auth.example.com/authorize","tokenEndpoint":"https://auth.example.com/token",
				"issParameter":true,"clientAuth":"post","authorizeParams":{"prompt":"consent"},"scopes":[{"name":"read","label":{"en":"Read"}}],
				"revocation":{"type":"http","url":"https://api.example.com/apps/{client_id}/token","method":"DELETE","body":"json_access_token"},
				"app":{"consoleUrl":"https://auth.example.com/apps","installPage":{"en":"Install page"}}},
				"delivery":{"mode":"proxy","hosts":["api.example.com"]},"account":{"url":"https://api.example.com/user","field":"login"}},
			{"id":"token","type":"secret","label":{"en":"Token"},"credentialType":"api_token",
				"fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"secret"}],
				"guide":{"ways":[{"title":{"zh":"手动","en":"By hand"},"steps":[{"text":{"zh":"建令牌","en":"Create a token"},
					"link":{"label":{"zh":"打开","en":"Open"},"url":"https://docs.example.com/token"},"code":{"zh":"echo 好","en":"echo ok"}}]}]},
				"delivery":{"mode":"proxy","hosts":["api.example.com"],"header":{"name":"Authorization","prefix":"Bearer ","field":"token"}}}
		]}}}}`
	const mcp = `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"mosaic":{"type":"stdio","command":"./bin/server"}}}`
	// Each case changes the one valid manifest in exactly one place.
	change := func(old, new string) string {
		t.Helper()
		if !strings.Contains(base, old) {
			t.Fatalf("fixture has no %q", old)
		}
		return strings.Replace(base, old, new, 1)
	}
	secretHosts := `"hosts":["api.example.com"],"header"`
	manifest, err := addon.Parse([]byte(base), []byte(mcp))
	if err != nil || len(manifest.ConnectMethods()) != 2 || manifest.ConnectMethods()[0].ID != "signin" {
		t.Fatalf("valid 1.2 manifest: %v", err)
	}
	withApp := change(`"connect":{`, `"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"页","en":"Page"}}],"entry":"main","uses":["self:*"]},"connect":{`)
	if _, err := addon.Parse([]byte(withApp), []byte(mcp)); err != nil {
		t.Fatalf("1.2 manifest with an app page: %v", err)
	}
	const guide = "connect.methods.1.guide.ways.0."
	for _, tc := range []struct{ field, old, new string }{
		{"connect.methods.1.delivery.hosts", secretHosts, `"hosts":["*.cdn.example.com"],"header"`},
		{"connect.methods.1.delivery.hosts", secretHosts, `"hosts":["other.example.com"],"header"`},
		{"connect.methods.0.delivery.mode", `"mode":"proxy","hosts":["api.example.com"]},"account"`, `"mode":"handoff"},"account"`},
		{"connect.methods.1.delivery.header", `,"header":{"name":"Authorization","prefix":"Bearer ","field":"token"}`, ``},
		{"connect.site.id", `"site":{"id":"mosaic",`, `"site":{`},
		{"connect.methods.1.id", `"id":"token"`, `"id":"signin"`},
		{"connect.methods.0.oauth.discover", `"issParameter":true`, `"discover":true`},
		{"connect.methods.0.oauth.authorizationEndpoint", `/authorize"`, `/authorize?state=x"`},
		{"connect.methods.0.oauth.tokenEndpoint", `https://auth.example.com/token`, `http://auth.example.com/token`},
		{"connect.methods.0.oauth.grants", `[{"name":"read","label":{"en":"Read"}}]`, `[]`},
		{"connect.methods.0.account.url", `https://api.example.com/user`, `https://auth.example.com/user`},
		{"credentials", `"connect":{`, `"credentials":{"type":"api_token"},"connect":{`},
		{"connect", `"protocol":"1.2"`, `"protocol":"1.1"`},
		{"connect.methods.1.policyHint", `"credentialType"`, `"policyHint":["Read"],"credentialType"`},
		{guide + "steps.0.link", `https://docs.example.com/token`, `http://docs.example.com/token`},
		{guide + "steps.0.text", `Create a token`, strings.Repeat("a", 301)},
		{guide + "title", `,"en":"By hand"`, ``},
		{guide + "steps.0.code", `echo ok`, `echo \u202eko`},
	} {
		_, err := addon.Parse([]byte(change(tc.old, tc.new)), []byte(mcp))
		var invalid *addon.InputError
		if !errors.As(err, &invalid) || invalid.Field != tc.field {
			t.Errorf("%s -> %.40s: want invalid field %q, got %v", tc.old, tc.new, tc.field, err)
		}
	}

	// The released 1.1 manifests read as one secret method with their old delivery.
	for name, want := range map[string]struct {
		kind   string
		fields int
	}{"github": {"api_token", 1}, "aliyun": {"access_key", 2}, "volcengine": {"access_key", 2}, "cloudflare": {"api_token", 1}, "postmark": {"api_token", 1}} {
		plugin, err := os.ReadFile("testdata/manifests-1.1/" + name + "/plugin.json")
		if err != nil {
			t.Fatal(err)
		}
		servers, err := os.ReadFile("testdata/manifests-1.1/" + name + "/mcp.json")
		if err != nil {
			t.Fatal(err)
		}
		old, err := addon.Parse(plugin, servers)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		methods := old.ConnectMethods()
		site, ok := old.ConnectSite()
		if len(methods) != 1 || !ok || site.ID != name || methods[0].ID != "default" || methods[0].Type != "secret" ||
			methods[0].CredentialType != want.kind || len(methods[0].Fields) != want.fields ||
			methods[0].Delivery.Mode != "handoff" || methods[0].Delivery.Header != nil {
			t.Errorf("%s reads as %+v", name, methods)
		}
	}
	remote := `{"name":"mosaic","version":"1.0.0","extensions":{"com.lumenlan.kite":{"protocol":"1.1","toolPrefix":"mosaic",
		"displayName":{"en":"Mosaic"},"category":"other","tools":{},"credentials":{"type":"api_token",
		"fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"secret"}],
		"header":{"name":"Authorization","prefix":"Bearer ","field":"token"}}}}}`
	old, err := addon.Parse([]byte(remote), []byte(strings.Replace(mcp, `"type":"stdio","command":"./bin/server"`, `"type":"streamable-http","url":"https://api.example.com/mcp"`, 1)))
	if err != nil || old.ConnectMethods()[0].Delivery.Mode != "service" || old.ConnectMethods()[0].Delivery.Header == nil {
		t.Fatalf("remote 1.1 delivery: %v", err)
	}

	// The plugin SDK validates with the same rules.
	core, err := os.ReadFile("manifest_rules.go")
	if err != nil {
		t.Fatal(err)
	}
	sdk, err := os.ReadFile("../../../pluginsdk/manifest/rules.go")
	if err != nil {
		t.Fatal(err)
	}
	_, core, _ = bytes.Cut(core, []byte("\n"))
	_, sdk, _ = bytes.Cut(sdk, []byte("\n"))
	if !bytes.Equal(core, sdk) {
		t.Fatal("core and SDK manifest rules differ")
	}
}

// P-01: each protocol reads only its own keys.
func TestManifestProtocol15TieredRules(t *testing.T) {
	const mcp = `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"mosaic":{"type":"stdio","command":"./bin/server"}}}`
	const handler = `{"view":"main","extensions":[".abc"],"extractTool":"read"}`
	const notify = `{"sendTool":"send","events":["authz_pending"]}`
	const all = `"conversations","action_files","ops_view","ops_act","flow_runs","action_insights"`
	parse := func(protocol, uses, permissions, handlers, notify string) (*addon.Manifest, error) {
		return addon.Parse(fmt.Appendf(nil, `{"name":"mosaic","version":"1.0.0","extensions":{"com.lumenlan.kite":{
			"protocol":%q,"toolPrefix":"mosaic","displayName":{"en":"Mosaic"},"description":{"zh":"拼图","en":"Mosaic"},
			"category":"other","tools":{"read":{"risk":"read","label":{"en":"Read"}},
				"send":{"risk":"write","confirmWrite":true,"label":{"en":"Send"}},
				"quiet":{"risk":"write","label":{"en":"Quiet"}},"unrated":{"label":{"en":"Unrated"}}},
			"app":{"entry":"main","uses":[%s],"permissions":[%s],"fileHandlers":%s,
				"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"主页","en":"Main"}}]},
			"notify":%s}}}`, protocol, uses, permissions, handlers, notify), []byte(mcp))
	}
	handlers := func(replace ...string) string {
		return "[" + strings.NewReplacer(replace...).Replace(handler) + "]"
	}
	// Before 1.5 the new keys are unread, whatever they hold.
	for _, protocol := range []string{"1.1", "1.2", "1.3", "1.4"} {
		m, err := parse(protocol, `"read"`, ``, `7`, `"x"`)
		if err != nil || m.Notify != nil || m.App.FileHandlers != nil {
			t.Fatalf("%s read a 1.5 key: %v", protocol, err)
		}
	}
	// Before 1.3 permissions are unread too.
	if m, err := parse("1.2", `"read"`, `"action_insights"`, `[]`, `{}`); err != nil || m.App.Permissions != nil {
		t.Fatalf("1.2 permissions: %v", err)
	}
	full, err := parse("1.5", ``, all, handlers(), notify)
	if err != nil || len(full.App.Permissions) != 6 || full.Notify.TestTool != "send" ||
		full.App.FileHandlers[0].MaxBytes != addon.MaxFileHandlerBytes {
		t.Fatalf("1.5 manifest: %v %+v", err, full)
	}
	if _, err := parse("1.5", ``, ``, handlers(), `null`); err != nil {
		t.Fatalf("a viewer needs no tool of its own: %v", err)
	}
	// A later protocol is unsupported however it shapes a key.
	for _, protocol := range []string{"1.7", "2.0"} {
		if _, err := parse(protocol, `7`, ``, `"x"`, `[]`); !errors.Is(err, addon.ErrProtocolUnsupported) {
			t.Fatalf("%s = %v", protocol, err)
		}
	}
	// Validate holds the same version gate as Parse.
	for _, field := range []string{"notify", "app.fileHandlers"} {
		full.Protocol = "1.4"
		var invalid *addon.InputError
		if err := full.Validate(); !errors.As(err, &invalid) || invalid.Field != field {
			t.Fatalf("Validate before 1.5: want %q, got %v", field, err)
		}
		full.Notify = nil
	}
	many := "[" + strings.Repeat(handler+",", 16) + handler + "]"
	for _, tc := range []struct{ name, protocol, uses, permissions, handlers, notify, field string }{
		{name: "new permission in 1.3", protocol: "1.3", permissions: `"action_insights"`, field: "app.permissions"},
		{name: "new permission in 1.4", protocol: "1.4", permissions: `"action_insights"`, field: "app.permissions"},
		{name: "viewer before 1.5", protocol: "1.4", uses: `none`, field: "app.uses"},
		{name: "nothing to use", uses: `none`, handlers: `null`, field: "app.uses"},
		{name: "repeated permission", permissions: `"action_files","action_files"`, field: "app.permissions"},
		{name: "no handler", handlers: `[]`, field: "app.fileHandlers"},
		{name: "too many handlers", handlers: many, field: "app.fileHandlers"},
		{name: "unknown view", handlers: handlers(`"main"`, `"other"`), field: "app.fileHandlers.0.view"},
		{name: "no extension", handlers: handlers(`".abc"`, ``), field: "app.fileHandlers.0.extensions"},
		{name: "upper case extension", handlers: handlers(`.abc`, `.ABC`), field: "app.fileHandlers.0.extensions"},
		{name: "extension without dot", handlers: handlers(`.abc`, `abc`), field: "app.fileHandlers.0.extensions"},
		{name: "repeated extension", handlers: handlers(`".abc"`, `".abc",".abc"`), field: "app.fileHandlers.0.extensions"},
		{name: "zero bytes", handlers: handlers(`"view"`, `"maxBytes":0,"view"`), field: "app.fileHandlers.0.maxBytes"},
		{name: "over the limit", handlers: handlers(`"view"`, `"maxBytes":52428801,"view"`), field: "app.fileHandlers.0.maxBytes"},
		{name: "null bytes", handlers: handlers(`"view"`, `"maxBytes":null,"view"`), field: "app.fileHandlers.0.maxBytes"},
		{name: "extension taken by another handler", handlers: "[" + handler + "," + handler + "]", field: "app.fileHandlers.1.extensions"},
		{name: "extract tool that writes", handlers: handlers(`"read"`, `"send"`), field: "app.fileHandlers.0.extractTool"},
		{name: "unknown extract tool", handlers: handlers(`"read"`, `"other"`), field: "app.fileHandlers.0.extractTool"},
		{name: "no send tool", notify: `{"events":["authz_pending"]}`, field: "notify.sendTool"},
		{name: "send tool that reads", notify: `{"sendTool":"read","events":["authz_pending"]}`, field: "notify.sendTool"},
		{name: "unrated send tool", notify: `{"sendTool":"unrated","events":["authz_pending"]}`, field: "notify.sendTool"},
		{name: "send tool not asked about", notify: `{"sendTool":"quiet","events":["authz_pending"]}`, field: "notify.sendTool"},
		{name: "test tool that reads", notify: `{"sendTool":"send","testTool":"read","events":["authz_pending"]}`, field: "notify.testTool"},
		{name: "test tool not asked about", notify: `{"sendTool":"send","testTool":"quiet","events":["authz_pending"]}`, field: "notify.testTool"},
		{name: "unknown test tool", notify: `{"sendTool":"send","testTool":"other","events":["authz_pending"]}`, field: "notify.testTool"},
		{name: "no event", notify: `{"sendTool":"send","events":[]}`, field: "notify.events"},
		{name: "unknown event", notify: `{"sendTool":"send","events":["other"]}`, field: "notify.events"},
		{name: "repeated event", notify: `{"sendTool":"send","events":["authz_pending","authz_pending"]}`, field: "notify.events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			switch tc.uses {
			case "":
				tc.uses = `"read"`
			case "none":
				tc.uses = ""
			}
			_, err := parse(cmp.Or(tc.protocol, "1.5"), tc.uses, tc.permissions,
				cmp.Or(tc.handlers, handlers()), cmp.Or(tc.notify, notify))
			var invalid *addon.InputError
			if !errors.As(err, &invalid) || invalid.Field != tc.field {
				t.Fatalf("want invalid field %q, got %v", tc.field, err)
			}
		})
	}
	// The five packages this release ships, as designed.
	for _, name := range []string{"office-preview", "action-insights", "feishu", "wecom", "dingtalk"} {
		t.Run(name, func(t *testing.T) {
			plugin, err := os.ReadFile("testdata/protocol-1.5/" + name + ".plugin.json")
			if err != nil {
				t.Fatal(err)
			}
			servers, err := os.ReadFile("testdata/protocol-1.5/" + name + ".mcp.json")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := addon.Parse(plugin, servers); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A1: protocol 1.6 accepts the six new permissions up to twelve and the
// layout/placement declarations; older protocols reject or drop them.
func TestManifestProtocol16(t *testing.T) {
	const mcp = `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"mosaic":{"type":"stdio","command":"./bin/server"}}}`
	const oldPermissions = `"conversations","action_files","ops_view","ops_act","flow_runs","action_insights"`
	const newPermissions = `"debug_manage","container_manage","dispatch_policy_manage","rules_manage","action_manage","action_files_manage"`
	newIDs := []string{"debug_manage", "container_manage", "dispatch_policy_manage", "rules_manage", "action_manage", "action_files_manage"}
	parse := func(protocol, permissions, extra string) (*addon.Manifest, error) {
		return addon.Parse(fmt.Appendf(nil, `{"name":"mosaic","version":"1.0.0","extensions":{"com.lumenlan.kite":{
			"protocol":%q,"toolPrefix":"mosaic","displayName":{"en":"Mosaic"},"description":{"zh":"拼图","en":"Mosaic"},
			"category":"other","tools":{"read":{"risk":"read","label":{"en":"Read"}}},
			"app":{"entry":"main","uses":["read"],"permissions":[%s]%s,
				"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"主页","en":"Main"}}]}}}}`,
			protocol, permissions, extra), []byte(mcp))
	}
	expectField := func(t *testing.T, err error, field string) {
		t.Helper()
		var invalid *addon.InputError
		if !errors.As(err, &invalid) || invalid.Field != field {
			t.Fatalf("want invalid field %q, got %v", field, err)
		}
	}
	for _, id := range newIDs {
		t.Run("1.6 accepts "+id, func(t *testing.T) {
			m, err := parse("1.6", `"`+id+`"`, "")
			if err != nil || len(m.App.Permissions) != 1 || m.App.Permissions[0] != id {
				t.Fatalf("1.6 %s: %v %+v", id, err, m)
			}
		})
		t.Run("1.5 rejects "+id, func(t *testing.T) {
			_, err := parse("1.5", `"`+id+`"`, "")
			expectField(t, err, "app.permissions")
		})
	}
	old, err := parse("1.5", oldPermissions, "")
	if err != nil || len(old.App.Permissions) != 6 || old.App.Layout != "standard" || len(old.App.Placement) != 0 {
		t.Fatalf("1.5 six old permissions: %v %+v", err, old)
	}
	all := oldPermissions + "," + newPermissions
	full, err := parse("1.6", all, `,"layout":"workspace","placement":["actions"]`)
	if err != nil || len(full.App.Permissions) != 12 || full.App.Layout != "workspace" ||
		len(full.App.Placement) != 1 || full.App.Placement[0] != "actions" {
		t.Fatalf("1.6 full manifest: %v %+v", err, full)
	}
	standard, err := parse("1.6", `"debug_manage"`, "")
	if err != nil || standard.App.Layout != "standard" || len(standard.App.Placement) != 0 {
		t.Fatalf("1.6 default layout: %v %+v", err, standard)
	}
	for _, tc := range []struct {
		name, protocol, permissions, extra, field string
	}{
		{"1.6 thirteen permissions", "1.6", all + `,"conversations"`, ``, "app.permissions"},
		{"1.6 duplicate permission", "1.6", `"action_files","action_files"`, ``, "app.permissions"},
		{"1.5 seven permissions", "1.5", oldPermissions + `,"debug_manage"`, ``, "app.permissions"},
		{"1.6 unknown layout", "1.6", `"debug_manage"`, `,"layout":"bogus"`, "app.layout"},
		{"1.6 case-sensitive layout", "1.6", `"debug_manage"`, `,"layout":"Workspace"`, "app.layout"},
		{"1.6 placement wrong value", "1.6", `"debug_manage"`, `,"placement":["other"]`, "app.placement"},
		{"1.6 placement twice", "1.6", `"debug_manage"`, `,"placement":["actions","actions"]`, "app.placement"},
		{"1.6 placement two values", "1.6", `"debug_manage"`, `,"placement":["actions","other"]`, "app.placement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parse(tc.protocol, tc.permissions, tc.extra)
			expectField(t, err, tc.field)
		})
	}
	emptyPlacement, err := parse("1.6", `"debug_manage"`, `,"placement":[]`)
	if err != nil || len(emptyPlacement.App.Placement) != 0 {
		t.Fatalf("1.6 empty placement: %v %+v", err, emptyPlacement)
	}
	for _, protocol := range []string{"1.3", "1.4", "1.5"} {
		t.Run(protocol+" drops 1.6 keys", func(t *testing.T) {
			m, err := parse(protocol, `"action_files"`, `,"layout":"bogus","placement":["other","actions"]`)
			if err != nil || m.App.Layout != "standard" || len(m.App.Placement) != 0 {
				t.Fatalf("%s kept 1.6 keys: %v %+v", protocol, err, m)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		mutate func(*addon.Manifest)
		field  string
	}{
		{"layout before 1.6", func(m *addon.Manifest) { m.Protocol, m.App.Layout = "1.5", "workspace" }, "app.layout"},
		{"placement before 1.6", func(m *addon.Manifest) { m.Protocol, m.App.Placement = "1.5", []string{"actions"} }, "app.placement"},
	} {
		t.Run("Validate "+tc.name, func(t *testing.T) {
			m, err := parse("1.6", `"debug_manage"`, "")
			if err != nil {
				t.Fatal(err)
			}
			tc.mutate(m)
			expectField(t, m.Validate(), tc.field)
		})
	}
}

func TestDiffFileHandlers(t *testing.T) {
	mcp := []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"m":{"type":"stdio","command":"./bin/server"}}}`)
	base := func(handlers string) *addon.Manifest {
		t.Helper()
		m, err := addon.Parse([]byte(`{"name":"viewer","version":"1.0.0","extensions":{"com.lumenlan.kite":{"protocol":"1.5","toolPrefix":"viewer","displayName":{"en":"Viewer","zh":"查看器"},"description":{"en":"Viewer","zh":"查看器"},"category":"other","hosts":[],"tools":{"read":{"server":"m","risk":"read","label":{"en":"Read","zh":"读"}}},"app":{"entry":"main","views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"en":"Main","zh":"主"}}],"uses":[],"fileHandlers":`+handlers+`}}}}`), mcp)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	from := base(`[{"view":"main","extensions":[".abc"],"maxBytes":100,"extractTool":"read"}]`)
	to := base(`[{"view":"main","extensions":[".abc",".def"],"maxBytes":200}]`)
	d := addon.Diff(from, to)
	if len(d.FileHandlersAdded) == 0 || len(d.FileHandlersRemoved) == 0 || !d.Widens() {
		t.Fatalf("file handler diff = %+v widens=%v", d, d.Widens())
	}
	w := d.Wire()
	if len(w.FileHandlersAdded) == 0 || len(w.FileHandlersRemoved) == 0 || !w.Widens {
		t.Fatalf("wire diff = %+v", w)
	}
	same := addon.Diff(from, base(`[{"view":"main","extensions":[".abc"],"maxBytes":100,"extractTool":"read"}]`))
	if len(same.FileHandlersAdded) != 0 || len(same.FileHandlersRemoved) != 0 {
		t.Fatalf("unchanged handlers diff = %+v", same)
	}
}
