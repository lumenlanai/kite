package daemon

import (
	"os"
	"testing"
)

// 各 CLI 接收输出 schema 的参数形态。
//
// 🔴 「同名参数各家取值形态一样」是个会让整条领队链路静默断掉的假设。
// claude 与 codex 的参数长得都像 `--<某>-schema <值>`，但：
//   - claude / codebuddy 收的是 **schema 原文**，喂路径会当场退出：
//     Error: --json-schema is not valid JSON: JSON Parse error: Unrecognized token '/'
//   - codex 收的是**文件路径**（`--output-schema <FILE>`）。
//
// 此前 claude 这一档按路径传，于是领队一落到 claude 就必挂，而失败只表现为「进程失败」。
func TestHeadlessSchemaArgFormPerVendor(t *testing.T) {
	const schema = `{"type":"object","required":["a"],"additionalProperties":false,` +
		`"properties":{"a":{"type":"string"}}}`

	for _, vendor := range []string{"claude-code", "codebuddy"} {
		args, cleanup, ok := headlessSchemaArgs(vendor, schema, t.TempDir())
		defer cleanup()
		if !ok || len(args) != 2 {
			t.Fatalf("%s: 期望拿到两段参数，得 %v ok=%v", vendor, args, ok)
		}
		if args[1] != schema {
			t.Errorf("%s: 必须传 schema 原文，实际传了 %q", vendor, args[1])
		}
	}

	args, cleanup, ok := headlessSchemaArgs("codex", schema, t.TempDir())
	defer cleanup()
	if !ok || len(args) != 2 {
		t.Fatalf("codex: 期望拿到两段参数，得 %v ok=%v", args, ok)
	}
	if args[1] == schema {
		t.Fatal("codex 收的是文件路径，不是 schema 原文")
	}
	body, err := os.ReadFile(args[1])
	if err != nil {
		t.Fatalf("codex: schema 文件读不出来：%v", err)
	}
	if string(body) != schema {
		t.Error("codex: 落盘的 schema 与下发的不一致")
	}
}
