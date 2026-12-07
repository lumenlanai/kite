package daemon

import (
	"context"
	"encoding/json"
	"testing"
)

// 真机录下的 DSH 应答（dsh-acp 0.2.1-rc.2-r2，2026-11-04 生产机 Linux）：思考深度选项 id 是
// reasoning_effort、category 是 thought_level。曾把 thought_level 当 id 匹配，目录整批作废，
// 「DeepSeek 永远查不到模型」。单测夹具当时也写成了同样的错形状，所以一直全绿。
const dshRealSessionNew = `{"sessionId":"d375f779","configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"[\"deepseek-official\",\"deepseek-v4-flash\"]","options":[{"group":"deepseek-official","name":"DeepSeek","options":[{"value":"[\"deepseek-official\",\"deepseek-v4-flash\"]","name":"deepseek-v4-flash"},{"value":"[\"deepseek-official\",\"deepseek-flash\"]","name":"DeepSeek-V4.1-Flash"},{"value":"[\"deepseek-official\",\"deepseek-v4-pro\"]","name":"DeepSeek-V4-Pro"}]}]},{"id":"reasoning_effort","name":"Reasoning effort","category":"thought_level","type":"select","currentValue":"high","options":[{"value":"off","name":"Off"},{"value":"low","name":"Low"},{"value":"high","name":"High"},{"value":"max","name":"Max"}]}]}`

// dshRealShapePeer 按真机形状回 set_config_option：回显当前模型与同一个思考深度选项。
type dshRealShapePeer struct {
	t     *testing.T
	calls []string
}

func (p *dshRealShapePeer) Call(_ context.Context, method string, params any, result any) error {
	m := params.(map[string]any)
	id, _ := m["configId"].(string)
	value, _ := m["value"].(string)
	p.calls = append(p.calls, id)
	if method != "session/set_config_option" || id != "model" {
		p.t.Fatalf("目录探测只该切模型、且用 DSH 自己回的 id：%s %q", method, id)
	}
	echo := map[string]any{"configOptions": []any{
		map[string]any{"id": "model", "category": "model", "currentValue": value},
		map[string]any{"id": "reasoning_effort", "category": "thought_level", "currentValue": "high",
			"options": []any{map[string]any{"value": "off"}, map[string]any{"value": "low"}, map[string]any{"value": "high"}, map[string]any{"value": "max"}}},
	}}
	raw, _ := json.Marshal(echo)
	return json.Unmarshal(raw, result)
}

func TestDSHCatalogFromRealShape(t *testing.T) {
	var session dshConfigResult
	if err := json.Unmarshal([]byte(dshRealSessionNew), &session); err != nil {
		t.Fatal(err)
	}
	peer := &dshRealShapePeer{t: t}
	catalog, err := readinessCatalogFromSession(context.Background(), peer, session)
	if err != nil {
		t.Fatalf("真机形状的应答必须读出模型目录：%v", err)
	}
	if len(catalog.Models) != 3 || len(peer.calls) != 3 {
		t.Fatalf("应读出 3 个模型：%+v calls=%v", catalog.Models, peer.calls)
	}
	for _, m := range catalog.Models {
		if len(m.Efforts) != 4 {
			t.Fatalf("每个模型都应带 4 档思考深度：%+v", m)
		}
	}
	if catalog.Default.Model != `["deepseek-official","deepseek-v4-flash"]` || catalog.Default.Effort != "high" {
		t.Fatalf("默认选择错：%+v", catalog.Default)
	}
	session.ConfigOptions[0].ID = "unknown_model_id"
	if _, err := readinessCatalogFromSession(context.Background(), peer, session); err == nil || len(peer.calls) != 3 {
		t.Fatalf("DSH readiness must reject an unknown native model ID before RPC: %v, calls=%v", err, peer.calls)
	}
}

// 会话里切思考深度：内部名 reasoning_effort，回传用 DSH 自己的 id；category 认出来的选项不能丢。
func TestDSHSessionOptionsNormalizeByCategory(t *testing.T) {
	var session dshConfigResult
	if err := json.Unmarshal([]byte(dshRealSessionNew), &session); err != nil {
		t.Fatal(err)
	}
	s := &acpSession{}
	s.setConfigEchoLocked(session.ConfigOptions)
	model, effort := s.config[dshOptModel], s.config[dshOptEffort]
	if model == "" || effort != "high" {
		t.Fatalf("会话配置没认出模型 / 思考深度：model=%q effort=%q", model, effort)
	}
	if got := s.readinessWireConfigID(dshOptEffort); got != "reasoning_effort" {
		t.Fatalf("回传 id 应是 DSH 自己回的 reasoning_effort，got %q", got)
	}
	// 旧版不带 category、id 写成 thought_level 时仍认得，并按原 id 回传。
	s2 := &acpSession{}
	s2.setConfigEchoLocked([]dshConfigOption{{ID: "thought_level", CurrentValue: "low"}})
	if s2.config[dshOptEffort] != "low" || s2.readinessWireConfigID(dshOptEffort) != "thought_level" {
		t.Fatalf("旧形状没认出：%+v", s2.configOptions)
	}
}
