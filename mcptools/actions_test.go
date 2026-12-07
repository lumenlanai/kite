package sessiontools

import (
	"testing"
)

// 新建行动的工具：远程与本地同一份定义、方法名可往返、参数一律严格（未知字段拒绝）。
func TestActionCreateToolsShareOneContract(t *testing.T) {
	for _, remote := range []bool{false, true} {
		found := map[string]Tool{}
		for _, tool := range LoopTools(remote) {
			found[tool.Name] = tool
		}
		for _, name := range []string{ListActionOptions, StartCompanion, RefreshModelOptions} {
			tool, ok := found[name]
			if !ok {
				t.Fatalf("remote=%v 缺 %s", remote, name)
			}
			if tool.InputSchema["additionalProperties"] != false {
				t.Fatalf("%s 参数必须严格", name)
			}
			if LoopToolForMethod(LoopMethod(name)) != name {
				t.Fatalf("%s 方法名映射丢失", name)
			}
		}
		// 托管行动入口已下线：创建托管行动的两件工具不在清单里（本地与远程都是）。
		for _, removed := range []string{"kite_start_workflow", "kite_start_action"} {
			if _, ok := found[removed]; ok {
				t.Fatalf("remote=%v 不该再有 %s", remote, removed)
			}
		}
		if _, ok := found["list_external_decisions"]; ok {
			t.Fatalf("remote=%v still advertises retired external decisions", remote)
		}
	}
	dossier := map[string]bool{}
	for _, tool := range DossierTools() {
		dossier[tool.Name] = true
	}
	for _, name := range []string{CreateActionDraft, LaunchAction} {
		if !dossier[name] {
			t.Fatalf("missing dossier tool %s", name)
		}
	}
}
