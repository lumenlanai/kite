package daemon

import (
	"encoding/json"
	"testing"
)

// 真机门：就绪检查的模型目录必须能从真 DSH 读出来。2026-11-04 之前没有这条，就绪检查把
// category 的值 thought_level 当 id 匹配，生产上「DeepSeek 永远查不到模型」，而单测与其它真机门全绿。
// 跑法：KITE_REAL_CLI_TEST=1 KITE_DSH_BIN=<绝对路径> DEEPSEEK_API_KEY=… go test -run TestRealCLI_DSH_ReadinessCatalog
func TestRealCLI_DSH_ReadinessCatalog(t *testing.T) {
	requireRealCLI(t)
	if !dshRealEnabled(t, true) {
		return
	}
	rig := newDSHReal(t, "read-only")
	var session dshConfigResult
	if err := json.Unmarshal(rig.result("session/new"), &session); err != nil || session.SessionID == "" || len(session.ConfigOptions) == 0 {
		t.Fatal("real session/new returned no session id or config options")
	}
	catalog, err := readinessCatalogFromSession(rig.ctx, rig.s.peer, session)
	if err != nil {
		t.Fatalf("真 DSH 的模型目录读不出来（就绪检查会报模型目录失败）：%v", err)
	}
	if len(catalog.Models) == 0 || catalog.Default.Model == "" {
		t.Fatalf("目录为空或没有默认模型：%+v", catalog)
	}
	for _, m := range catalog.Models {
		if len(m.Efforts) == 0 {
			t.Fatalf("模型 %s 没读到思考深度档位", m.ID)
		}
	}
	t.Logf("DSH catalog: %d models, default effort=%q", len(catalog.Models), catalog.Default.Effort)
}
