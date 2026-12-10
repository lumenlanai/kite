package daemon

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// 真机模型 / 思考深度门。
//
// 🔴 这条门验的不是「模型有没有变聪明」，而是**参数会不会被 CLI 当场拒掉**。
//
// 本仓踩过的坑都是这一类：claude 的 `--json-schema` 收原文、codex 的 `--output-schema` 收文件
// 路径——同名参数在各家的取值形态未必一样，照形态相似推断出来的写法只在真机上才会暴露。
// 模型与思考深度是刚挂上去的第三张分派表，同样必须真机核实一次。
//
// 使用本机可用的模型，要求带模型和思考深度参数的真实调用成功。参数错误、超时或其它调用失败
// 都不能静默跳过；只有明确的厂商账号策略拒绝可说明后跳过。结果正文不属于本条门的断言。
//
// 默认跳过：要花真实的订阅额度，也要求本机装了并登录了对应 CLI。
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIModelAndEffort -v
func TestRealCLIModelAndEffortArgsAreAccepted(t *testing.T) {
	requireRealCLI(t)
	cases := []struct {
		vendor string
		bin    string
		// model 用**这一家自己认的**标识：它们互不通用，这正是云鸢不在 Go 侧认识取值的理由。
		model  string
		effort string
	}{
		{vendor: "claude-code", bin: "claude", model: "sonnet", effort: "low"},
		{vendor: "codex", bin: "codex", effort: "low"},
		// copilot 不在这里：真机用例已拿掉，不再跑（用户 2026-11-06）。
		// codebuddy 不在这里：企业版，个人用户不用，暂不在支持范围（用户 2026-11-06）。
	}
	for _, tc := range cases {
		t.Run(tc.vendor, func(t *testing.T) {
			resolved, ok := resolveAgentBin(tc.bin)
			if !ok {
				t.Skipf("本机没有 %s，跳过——不猜它的形态", tc.bin)
			}
			if tc.vendor == "codex" {
				// Exercise --model with a value from this installed CLI's real catalog.
				// A retired fixed model used to fail the call and silently skip this gate.
				models := probeAgentModelsByCommand(context.Background(), tc.vendor, resolved)
				if len(models) == 0 {
					var status, code string
					models, status, code = probeAgentRunOptionsTTY(context.Background(), tc.vendor, resolved, nil, nil)
					if len(models) == 0 {
						t.Fatalf("cannot select a real Codex model: status=%s code=%s", status, code)
					}
				}
				tc.model = models[0]
				if requested := strings.TrimSpace(os.Getenv("KITE_REAL_CLI_MODEL_CODEX")); requested != "" {
					found := false
					for _, model := range models {
						if model == requested {
							found = true
							break
						}
					}
					if !found {
						t.Fatalf("requested Codex model %q is absent from the installed catalog", requested)
					}
					tc.model = requested
				}
			}
			argv, ok := remoteAgentArgv(tc.vendor, "回答一个字：好")
			if !ok {
				t.Fatalf("%s 没有已登记的一次性入口", tc.vendor)
			}
			permissionArgs, permissionEnv, permissionOK := headlessPermissionArgs(
				tc.vendor, headlessPermissionReadOnly,
			)
			if !permissionOK {
				t.Skipf("%s 没有已核实的只读写法", tc.vendor)
			}
			// argv 从产品代码那一处取：这里曾经自己 prepend 三次，
			// 复刻了产品的拼法，因而对「参数位置错了」这一类缺陷完全不敏感。
			parts := headlessArgvParts{permission: permissionArgs}
			if tc.model != "" {
				modelArgs, applied := headlessModelArgs(tc.vendor, tc.model)
				if !applied {
					t.Fatalf("%s 的模型写法没登记", tc.vendor)
				}
				parts.model = modelArgs
			}
			effortArgs, applied := headlessEffortArgs(tc.vendor, tc.effort)
			if !applied {
				t.Fatalf("%s 的思考深度写法没登记", tc.vendor)
			}
			parts.effort = effortArgs
			argv, failedKind, placedOK := assembleHeadlessArgv(tc.vendor, argv, parts)
			if !placedOK {
				t.Fatalf("🔴 %s 的 %s 参数放不下去：锚点在 argv 里找不到", tc.vendor, failedKind)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, resolved, argv...)
			cmd.Env = append(os.Environ(), permissionEnv...)
			cmd.Dir = t.TempDir()
			out, err := cmd.CombinedOutput()
			text := string(out)
			t.Logf("argv=%v\nexit=%v\nout=%s", argv, err, truncateForLog(text))

			// 参数错误单独诊断；其它真实调用失败也不能假装参数门已通过。
			for _, marker := range []string{
				"unknown option", "unknown flag", "unrecognized option",
				"invalid value", "unexpected argument", "error: option",
			} {
				if strings.Contains(strings.ToLower(text), marker) {
					t.Fatalf("🔴 %s 拒了模型/思考深度参数（%s）：%s", tc.vendor, marker,
						truncateForLog(text))
				}
			}
			if err != nil {
				t.Fatalf("%s real model/effort call failed: %v\n%s", tc.vendor, err, text)
			}
		})
	}
}
