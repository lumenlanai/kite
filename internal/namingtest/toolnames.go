package namingtest

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

var toolAction = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)+$`)

// CheckToolNames 检查 MCP 工具名是否符合共享命名约定。
// raw 是 tools/list 序列化后的 JSON（不是定义结构体）：检查的是客户端真正收到的字节。
//
// 六条：① 匹配产品前缀与小写动宾；② 产品名与注册源一致；③ 全表无重复（含规整后）；④ 完整显示名不超过客户端上限；
// ⑤ inputSchema 顶层没有组合关键字（F6 的兜底）；⑥ 工具数不少于 minCount（防注册源被误删后空跑）。

func CheckToolNames(t testing.TB, raw []byte, serverName, product string, minCount int) {
	t.Helper()
	var payload struct {
		Tools []struct {
			Name        string         `json:"name"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("tools/list 不是合法 JSON：%v", err)
	}
	if len(payload.Tools) < minCount {
		t.Fatalf("只收到 %d 个工具，少于下限 %d：注册源可能被误删，检查不能空跑", len(payload.Tools), minCount)
	}
	seen := map[string]bool{}
	normalized := map[string]string{}
	for _, tool := range payload.Tools {
		switch tool.Name {
		case "search_tools", "load_tools", "call_tool", "get_skill": // shared discovery tools
		default:
			action, ok := strings.CutPrefix(tool.Name, product+"_")
			if !ok || !toolAction.MatchString(action) {
				t.Errorf("invalid %s tool name: %q", product, tool.Name)
			}
		}
		if seen[tool.Name] {
			t.Errorf("%q 重复出现", tool.Name)
		}
		seen[tool.Name] = true
		key := normalizeToolName(tool.Name)
		if other, ok := normalized[key]; ok && other != tool.Name {
			t.Errorf("%q 与 %q 规整后同名（%q）", tool.Name, other, key)
		}
		normalized[key] = tool.Name
		if limit := 64 - len("mcp__"+serverName+"__"); len(tool.Name) > limit {
			t.Errorf("%q 太长：完整名超过 64，客户端会截断（上限 %d）", tool.Name, limit)
		}
		for _, keyword := range []string{"oneOf", "anyOf", "allOf", "not"} {
			if _, ok := tool.InputSchema[keyword]; ok {
				t.Errorf("%q 的 inputSchema 顶层有 %s：严格校验的客户端会拒收整张工具列表", tool.Name, keyword)
			}
		}
	}
}

func normalizeToolName(name string) string {
	var b strings.Builder
	lastUnderscore := false
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
			lastUnderscore = false
		default:
			if !lastUnderscore {
				b.WriteByte('_')
				lastUnderscore = true
			}
		}
	}
	return b.String()
}
