package daemon

import (
	"context"

	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// 真机门：本机装了 claude 就真起一次 PTY 问它要清单。
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIModelPicker -v
//
// 🔴 它**不发 prompt、零推理、零计费**：输入白名单只有内置的 `/model` 与退出键。
// 验的是「解析器与真 CLI 此刻的那一屏还对得上」——claude 改了选择器排版时这条先红，
// 而不是等到用户在设置里看到一个空下拉。
func TestRealCLIModelPickerStillParses(t *testing.T) {
	requireRealCLI(t)
	resolved, ok := resolveAgentBin("claude")
	if !ok {
		t.Skip("本机没装 claude")
	}
	models, status, code := probeAgentRunOptionsTTY(
		context.Background(), "claude-code", resolved, nil, nil,
	)
	t.Logf("status=%s code=%s models=%v", status, code, models)
	if code == "custom_model_only" {
		t.Skip("这台机器上的 claude 被配成了自定义模型，选择器里没有可列的型号——门没法判断解析器是否对得上")
	}
	if status != wire.AgentRunOptionsOK || len(models) == 0 {
		t.Fatalf("🔴 真机上没问出模型清单：status=%s code=%s", status, code)
	}
	// 不写死具体型号（会随 CLI 升级过期，那天分不清是它坏了还是代码坏了），
	// 只断言形状：每一项都是 `--model` 直接认的写法——旧别名或 claude-<系列>-<版本>。
	for _, v := range models {
		if !claudeModelValueShape(v) {
			t.Errorf("清单里有 --model 不认的写法 %q：%v", v, models)
		}
	}
}

func claudeModelValueShape(v string) bool {
	for _, alias := range claudeModelPickerAliases {
		if v == alias {
			return true
		}
	}
	return regexp.MustCompile(`^claude-(opus|sonnet|haiku|fable)-\d+(-\d+)?$`).MatchString(v)
}

// 真机门：本机装着哪家就问哪家要清单，逐家核对形状。
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIModelListsPerVendor -v
//
// 🔴 全程**不发 prompt、零推理、零计费**：PTY 那几家的输入白名单只有内置的 `/model`、
// 信任提示的应答键与退出键；子命令那两家只读本地配置。
func TestRealCLIModelListsPerVendor(t *testing.T) {
	requireRealCLI(t)
	for _, tc := range []struct {
		vendor string
		bin    string
		// wantSome 是这一家清单里**必定**有的一个取值；空表示只要求「拿到了非空清单」。
		wantSome string
	}{
		// claude / codex 不写死型号（随 CLI 升级过期），形状在下面单独断言。
		{"claude-code", "claude", ""},
		{"codex", "codex", ""},
		// copilot 不在这里：真机用例已拿掉，不再跑（用户 2026-11-06）。
		// qoder 只给档位（Auto / Ultimate / Fast / Efficient），具体名随 CLI 升级会变，不写死（2026-11-06 qodercli 实测）。
		{"qoder", "qodercli", ""},
		{"opencode", "opencode", ""},
		{"kimi", "kimi", ""},
	} {
		t.Run(tc.vendor, func(t *testing.T) {
			resolved, ok := resolveAgentBin(tc.bin)
			if !ok {
				t.Skipf("CLI not installed: %s", tc.vendor)
				return
			}
			ctx := context.Background()
			models := probeAgentModelsByCommand(ctx, tc.vendor, resolved)
			via := "子命令"
			if len(models) == 0 {
				var status, code string
				models, status, code = probeAgentRunOptionsTTY(ctx, tc.vendor, resolved, nil, nil)
				via = "PTY " + status + " " + code
			}
			t.Logf("%-12s via=%-16s models=%v", tc.vendor, via, models)
			if len(models) == 0 {
				t.Errorf("🔴 %s 一个模型都没问到", tc.vendor)
				return
			}
			for _, v := range models {
				if (tc.vendor == "claude-code" && !claudeModelValueShape(v)) || (tc.vendor == "codex" && v != strings.ToLower(v)) {
					t.Errorf("%s 清单里有 --model 不认的写法 %q：%v", tc.vendor, v, models)
				}
			}
			if tc.wantSome != "" && !slices.Contains(models, tc.wantSome) {
				t.Errorf("%s 的清单里少了 %q：%v", tc.vendor, tc.wantSome, models)
			}
		})
	}
}
