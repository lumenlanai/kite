package relay

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	kitids "github.com/lumenlanai/kite/kit/ids"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/relaytest"
)

func listedMCPTools(t *testing.T, router http.Handler, auth func(*http.Request)) []sessiontools.Tool {
	t.Helper()
	tools, _ := relaytest.ListMCPTools(t, router, auth)
	return tools
}

// 说明里写的错误码、参数名、工具名必须是服务端真有的。
// 事故：run_remote_agent 的说明写 machine_purpose_not_dispatchable，实际返回 machine_kind_not_dispatchable，
// 智能体按说明去匹配就永远匹配不上。码本身为兼容不改，所以对账以服务端常量为准、改说明。
// 工具取个人版在 /v1/mcp 上实际列出的：用户会话一份，持全部可签作用域的智能体凭据一份。
func TestMCPToolDescriptionCodesExistOnServer(t *testing.T) {
	var log bytes.Buffer
	app := NewAppWithDeps(&Config{Edition: "solo"}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{&soloPlugin{localLog: &log}}})
	router := gin.New()
	app.RegisterRoutes(router)
	setup := relaytestHTTP(router, "").Request(http.MethodPost, "/solo-auth/setup", gin.H{"code": relaytest.SoloSetupCode(t, log.String()), "password": kitids.RandomHex(16)})
	var login struct{ AccessToken string }
	if setup.Code != http.StatusOK || json.Unmarshal(setup.Body.Bytes(), &login) != nil || login.AccessToken == "" {
		t.Fatalf("solo setup: %d", setup.Code)
	}
	var scopes []string
	for _, scope := range agentScopes {
		if app.validGrantScopes([]string{scope}) {
			scopes = append(scopes, scope)
		}
	}
	agentToken := relaytestHTTP(router, login.AccessToken).AgentBearer(t, "description-codes", scopes...)
	bearer := func(token string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
	}
	tools := append(listedMCPTools(t, router, bearer(login.AccessToken)), listedMCPTools(t, router, bearer(agentToken))...)
	var bots int
	for _, tool := range tools {
		if sessiontools.BotToolForMethod(tool.Name) != "" {
			bots++
		}
	}
	if bots != 28 {
		t.Fatalf("automation tool entries = %d, want 14 user and 14 agent entries", bots)
	}
	relaytest.CheckMCPToolDescriptionCodes(t, "solo", tools, ".")
	relaytest.CheckMCPToolDescriptionCodes(t, "plugins", sessiontools.PluginTools(), ".")
	raw, err := os.ReadFile("../../scripts/guards/oss-tidy.json")
	if err != nil {
		t.Fatal(err)
	}
	var guard struct{ Rules map[string]string }
	if err := json.Unmarshal(raw, &guard); err != nil {
		t.Fatal(err)
	}
	ecoName := regexp.MustCompile(guard.Rules["eco-name"])
	for _, tool := range tools {
		check := func(description string) {
			if match := ecoName.FindString(description); match != "" {
				t.Errorf("%s description contains ecosystem name %q", tool.Name, match)
			}
			// 文案单元要在给智能体之前展开；{{kite:…}} 是正文里的引用写法，原样保留。
			if strings.Contains(description, "{{eco.") {
				t.Errorf("%s description has an unexpanded text unit: %s", tool.Name, description)
			}
		}
		var schemaDescriptions func(any)
		schemaDescriptions = func(schema any) {
			switch schema := schema.(type) {
			case map[string]any:
				for key, value := range schema {
					if desc, ok := value.(string); key == "description" && ok {
						check(desc)
					}
					schemaDescriptions(value)
				}
			case []any:
				for _, value := range schema {
					schemaDescriptions(value)
				}
			}
		}
		check(tool.Description)
		schemaDescriptions(tool.InputSchema)
	}
}

func TestEditionTextOverlayReachesToolsAndInstructions(t *testing.T) {
	const toolKey, initKey, skillKey = "eco.resume_pack.milestones_unavailable", "eco.legacy_entry.ecosystem", "eco.rt.name.robin"
	const toolText, initText, skillText = "overlay milestones unavailable", ". Overlay connection instructions.", "overlay planner"
	overlay, err := sessiontools.NewTextOverlay(map[string]string{toolKey: toolText, initKey: initText, skillKey: skillText})
	if err != nil {
		t.Fatal(err)
	}
	for _, install := range []bool{true, false} {
		var log bytes.Buffer
		app := NewAppWithDeps(&Config{Edition: "solo"}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{&soloPlugin{localLog: &log}}})
		wantTool, wantInit, wantSkill := toolText, initText, skillText
		if install {
			hostRuntime{a: app}.InstallTextOverlay(overlay)
		} else {
			app.agentKeys = newAgentKeyService(nil, &personalKeyVault{})
			wantTool = agenttext.T(agenttext.ZH, toolKey, nil)
			wantInit = agenttext.T(agenttext.ZH, initKey, nil)
			wantSkill = agenttext.T(agenttext.ZH, skillKey, nil)
		}
		router := gin.New()
		app.RegisterRoutes(router)
		setup := relaytestHTTP(router, "").Request(http.MethodPost, "/solo-auth/setup", gin.H{"code": relaytest.SoloSetupCode(t, log.String()), "password": kitids.RandomHex(16)})
		var login struct{ AccessToken string }
		if setup.Code != http.StatusOK || json.Unmarshal(setup.Body.Bytes(), &login) != nil || login.AccessToken == "" {
			t.Fatalf("solo setup: %d", setup.Code)
		}
		var scopes []string
		for _, scope := range agentScopes {
			if app.validGrantScopes([]string{scope}) {
				scopes = append(scopes, scope)
			}
		}
		token := relaytestHTTP(router, login.AccessToken).AgentBearer(t, "edition-text-overlay", scopes...)
		list := func(token, name string) string {
			t.Helper()
			for _, tool := range listedMCPTools(t, router, func(r *http.Request) {
				r.Header.Set("Authorization", "Bearer "+token)
			}) {
				if tool.Name == name {
					return tool.Description
				}
			}
			t.Fatalf("tool %s not listed", name)
			return ""
		}
		if description := list(token, sessiontools.GetActionResumePack); !strings.Contains(description, wantTool) {
			t.Errorf("overlay=%v tools/list description %q lacks %q", install, description, wantTool)
		}
		if !install && !strings.Contains(list(login.AccessToken, sessiontools.RequestAgentKey), "in a personal Kite form") {
			t.Error("the personal vault form description was not selected")
		}
		mcp := relaytestHTTP(router, token)
		init := mcp.Request(http.MethodPost, "/v1/mcp", gin.H{"jsonrpc": "2.0", "id": 1, "method": "initialize"})
		if body := init.Body.String(); init.Code != http.StatusOK || strings.Count(body, wantInit) != 1 || strings.Contains(body, "expires in") || strings.Contains(body, "v0.34.0") {
			t.Errorf("overlay=%v unexpected initialize for suffix %q: %s", install, wantInit, body)
		}
		var skill sessiontools.ProductSkill
		if !mcp.Tool(t, sessiontools.GetSkill, gin.H{"section": "mixed_criteria"}, &skill) ||
			len(skill.Sections) != 1 || !strings.Contains(skill.Sections[0].Title, wantSkill) {
			t.Errorf("overlay=%v Skill did not include %q", install, wantSkill)
		}
	}
}
