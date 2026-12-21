package daemon

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
)

// 真机录下的 DSH 应答（dsh-acp 0.2.1-rc.2-r2，2026-11-04 生产机 Linux）：思考深度选项 id 是
// reasoning_effort、category 是 thought_level。曾把 thought_level 当 id 匹配，目录整批作废，
// 「DeepSeek 永远查不到模型」。单测夹具当时也写成了同样的错形状，所以一直全绿。
const dshRealSessionNew = `{"sessionId":"d375f779","configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"[\"deepseek-official\",\"deepseek-v4-flash\"]","options":[{"group":"deepseek-official","name":"DeepSeek","options":[{"value":"[\"deepseek-official\",\"deepseek-v4-flash\"]","name":"deepseek-v4-flash"},{"value":"[\"deepseek-official\",\"deepseek-flash\"]","name":"DeepSeek-V4.1-Flash"},{"value":"[\"deepseek-official\",\"deepseek-v4-pro\"]","name":"DeepSeek-V4-Pro"}]}]},{"id":"reasoning_effort","name":"Reasoning effort","category":"thought_level","type":"select","currentValue":"high","options":[{"value":"off","name":"Off"},{"value":"low","name":"Low"},{"value":"high","name":"High"},{"value":"max","name":"Max"}]}]}`

// dshRealShapePeer 按真机形状回 set_config_option：回显当前模型与同一个思考深度选项。
type dshRealShapePeer struct {
	t      *testing.T
	calls  []string
	values []string
}

func (p *dshRealShapePeer) Call(_ context.Context, method string, params any, result any) error {
	m := params.(map[string]any)
	id, _ := m["configId"].(string)
	value, _ := m["value"].(string)
	p.calls = append(p.calls, id)
	p.values = append(p.values, value)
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
	// G1：原生 RPC 值是 DSH 的原始选项串；规范目录是 厂商/模型 键、厂商、显示名、深度索引。
	raw := []string{`["deepseek-official","deepseek-v4-flash"]`, `["deepseek-official","deepseek-flash"]`, `["deepseek-official","deepseek-v4-pro"]`}
	keys := []string{"deepseek-official/deepseek-v4-flash", "deepseek-official/deepseek-flash", "deepseek-official/deepseek-v4-pro"}
	models := []string{"deepseek-v4-flash", "deepseek-flash", "deepseek-v4-pro"}
	labels := []string{"deepseek-v4-flash", "DeepSeek-V4.1-Flash", "DeepSeek-V4-Pro"}
	for i, m := range catalog.Models {
		if m.ID != keys[i] || m.Native != raw[i] || peer.values[i] != raw[i] || m.Provider != "deepseek-official" || m.Model != models[i] || m.Label != labels[i] || m.ProviderLabel != "DeepSeek" || !slices.Equal(m.Efforts, []string{"off", "low", "high", "max"}) {
			t.Fatalf("规范目录第 %d 项错：%+v rpc=%q", i, m, peer.values[i])
		}
	}
	if catalog.Default.Model != keys[0] || catalog.Default.Effort != "high" {
		t.Fatalf("默认选择错：%+v", catalog.Default)
	}
	if old := legacyReadinessCatalog(catalog); old.Default.Model != raw[0] || old.Models[2].ID != raw[2] || old.Models[2].Native != "" || old.Digest == catalog.Digest {
		t.Fatalf("没见到 model.key.v1 时应退回原始选项串写法：%+v", old)
	}
	session.ConfigOptions[0].ID = "unknown_model_id"
	if _, err := readinessCatalogFromSession(context.Background(), peer, session); err == nil || len(peer.calls) != 3 {
		t.Fatalf("DSH readiness must reject an unknown native model ID before RPC: %v, calls=%v", err, peer.calls)
	}
	session.ConfigOptions[0].ID = "model"
	choices := &session.ConfigOptions[0].Options[0].Options
	spaced := `["deepseek-official", "deepseek-flash"]`
	(*choices)[1].Value = spaced
	*choices = append(*choices, dshConfigChoice{Value: raw[1], Name: "重复项"})
	catalog, err = readinessCatalogFromSession(context.Background(), peer, session)
	if err != nil || len(catalog.Models) != 3 || catalog.Models[1].ID != keys[1] || catalog.Models[1].Native != spaced || len(peer.values) != 6 || peer.values[4] != spaced {
		t.Fatalf("含空格的选项串应原样保留、同键第二项拒收：%v %+v rpc=%q", err, catalog, peer.values)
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
	s.vendor, s.agent, s.keyOn = "deepseek-harness", "deepseek", func() bool { return true }
	if got := s.choicesLocked().Models; len(got) != 3 || got[1].Value != "deepseek-official/deepseek-flash" || got[1].Native != `["deepseek-official","deepseek-flash"]` || got[1].Provider != "deepseek-official" || got[1].ProviderLabel != "DeepSeek" || got[1].Label != "DeepSeek-V4.1-Flash" {
		t.Fatalf("会话内模型项应是规范键写法：%+v", got)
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
