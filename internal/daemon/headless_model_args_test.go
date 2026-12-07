package daemon

import (
	"slices"
	"testing"
)

// 模型与思考深度的按家分派表。
//
// 每一条都对着 2026-08-20 的本机 `--help` 实测写死（那张表）。它们**不是猜的**，
// 所以也不许被顺手改成「看起来更统一」的样子——同名参数在各家的取值形态未必一样，
// claude 的 `--json-schema` 收原文、codex 的 `--output-schema` 收文件路径就是踩过的坑。

func TestHeadlessModelAndEffortArgsMatchVerifiedForms(t *testing.T) {
	cases := []struct {
		vendor     string
		model      string
		effort     string
		wantModel  []string
		wantEffort []string
	}{
		// claude 2.1.238：--model <model>（别名或全名）、--effort <level>
		{"claude-code", "opus", "xhigh", []string{"--model", "opus"}, []string{"--effort", "xhigh"}},
		{"claude-code", "claude-fable-5", "max", []string{"--model", "claude-fable-5"}, []string{"--effort", "max"}},
		// codex 0.145.0：两项都走全局 -c（-m 只在 exec 子命令上，前置会被当未知参数）
		{"codex", "o3", "xhigh", []string{"-c", "model=o3"}, []string{"-c", "model_reasoning_effort=xhigh"}},
		// copilot 1.0.80：--model（含 auto）、--effort
		{"copilot", "auto", "medium", []string{"--model", "auto"}, []string{"--effort", "medium"}},
		// codebuddy 2.137.1：--model 收它自己的白名单模型 ID，与 claude 的别名毫无交集
		{"codebuddy", "glm-5.3", "minimal", []string{"--model", "glm-5.3"}, []string{"--effort", "minimal"}},
	}
	for _, tc := range cases {
		gotModel, ok := headlessModelArgs(tc.vendor, tc.model)
		if !ok || !slices.Equal(gotModel, tc.wantModel) {
			t.Fatalf("%s 模型参数应为 %v，得 %v（ok=%v）", tc.vendor, tc.wantModel, gotModel, ok)
		}
		gotEffort, ok := headlessEffortArgs(tc.vendor, tc.effort)
		if !ok || !slices.Equal(gotEffort, tc.wantEffort) {
			t.Fatalf("%s 思考深度参数应为 %v，得 %v（ok=%v）", tc.vendor, tc.wantEffort, gotEffort, ok)
		}
	}
}

// 没核实过的家一律当作不支持：不拼任何 argv，如实说没生效。
func TestHeadlessOptionsRefuseUnverifiedVendors(t *testing.T) {
	for _, vendor := range []string{"deepseek-harness", "kimi", "qoder", "trae", "nonesuch"} {
		if args, ok := headlessModelArgs(vendor, "opus"); ok || len(args) > 0 {
			t.Fatalf("%s 没有已核实的模型写法，不该拼出 %v", vendor, args)
		}
		if args, ok := headlessEffortArgs(vendor, "high"); ok || len(args) > 0 {
			t.Fatalf("%s 没有已核实的思考深度写法，不该拼出 %v", vendor, args)
		}
	}
	// 🔴 opencode 的**模型**核实过了（1.18.23，见 headless_spec.go），
	// 思考深度仍然没有：`--variant` 收的是 provider 特定的值域，与云鸢的四档不是同一套。
	// 两者要分开断言——把它整家留在「都没核实」里，就是让那次核实白做。
	if args, ok := headlessModelArgs("opencode", "zai-coding-plan/glm-5.3"); !ok ||
		!slices.Equal(args, []string{"--model", "zai-coding-plan/glm-5.3"}) {
		t.Fatalf("opencode 的模型写法已核实，应当拼出来：%v（ok=%v）", args, ok)
	}
	if args, ok := headlessEffortArgs("opencode", "high"); ok || len(args) > 0 {
		t.Fatalf("opencode 的思考深度没有已核实的写法，不该拼出 %v", args)
	}
}

// 没要求就没有「没生效」这回事——空值必须是 ok=true 且不拼参数，
// 否则每一次普通调用都会平白多出两条「没生效」的噪音。
func TestHeadlessOptionsEmptyValueIsNotAFailure(t *testing.T) {
	for _, vendor := range []string{"claude-code", "codex", "opencode", "nonesuch"} {
		if args, ok := headlessModelArgs(vendor, ""); !ok || len(args) > 0 {
			t.Fatalf("%s 空模型应无声通过，得 %v（ok=%v）", vendor, args, ok)
		}
		if args, ok := headlessEffortArgs(vendor, "  "); !ok || len(args) > 0 {
			t.Fatalf("%s 空思考深度应无声通过，得 %v（ok=%v）", vendor, args, ok)
		}
	}
}

// 取值白名单存在时，不在其中的一律当没生效——绝不把 CLI 不认的值塞进 argv 让整次调用当场失败。
func TestHeadlessEffortRejectsValuesOutsideVerifiedSet(t *testing.T) {
	// claude 的档位没有 minimal（copilot / codebuddy 才有）。
	if args, ok := headlessEffortArgs("claude-code", "minimal"); ok || len(args) > 0 {
		t.Fatalf("claude 没有 minimal 档，不该拼出 %v", args)
	}
	// copilot 有 none，claude 没有。
	if _, ok := headlessEffortArgs("copilot", "none"); !ok {
		t.Fatal("copilot 的 none 档是实测存在的，不该被挡")
	}
	if args, ok := headlessEffortArgs("codebuddy", "none"); ok || len(args) > 0 {
		t.Fatalf("codebuddy 的档位里没有 none，不该拼出 %v", args)
	}
	// 模型名是开放集合（各家自己的模型库），不设白名单。
	if _, ok := headlessModelArgs("claude-code", "some-future-model"); !ok {
		t.Fatal("模型名是开放集合，不该被白名单挡住")
	}
}
