package daemon

import (
	"context"

	"testing"
)

// 真机门：本机装了哪家就验哪家，跑的是 `--help`（不消耗任何订阅额度）。
//
// 它验的是「解析器与真 CLI 此刻的输出还对得上」——某家升级后改了 help 排版，这条会先红，
// 而不是等到用户在设置里看到一个空下拉。
func TestRealCLIRunOptionsStillParse(t *testing.T) {
	requireRealCLI(t)
	cases := []struct {
		vendor     string
		bin        string
		wantModels bool
		wantEffort bool
	}{
		{"claude-code", "claude", false, true},
		// copilot、codebuddy 不在这里：都不在支持范围，真机用例不再跑（用户 2026-11-06）。
		// codex 的模型仍旧给不出清单（`-c model=` 不校验，随账号变化，自己维护必然过时）；
		// 深度改为**给得出**：2026-08-22 真机核实到它的取值域之后进了表，
		// help 抠不出来时回落到那张表——界面因此不再让用户手打一个固定枚举。
		{"codex", "codex", false, true},
	}
	for _, tc := range cases {
		resolved, ok := resolveAgentBin(tc.bin)
		if !ok {
			t.Logf("%s 本机没装，跳过", tc.bin)
			continue
		}
		models, efforts := probeAgentRunOptions(context.Background(), tc.vendor, resolved)
		if got := len(models) > 0; got != tc.wantModels {
			t.Errorf("%s 的模型清单：想要 %v，得 %v（%v）", tc.vendor, tc.wantModels, got, models)
		}
		if got := len(efforts) > 0; got != tc.wantEffort {
			t.Errorf("%s 的深度档位：想要 %v，得 %v（%v）", tc.vendor, tc.wantEffort, got, efforts)
		}
		t.Logf("%-12s models=%v efforts=%v", tc.vendor, models, efforts)
	}
}
