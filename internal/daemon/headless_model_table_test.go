package daemon

import (
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// 🔴 两张表必须逐字一致：daemon 据 agentRows 的 headless 条目 放 `--model`，relay 据 wire 那张表
// 决定要不要给领队列「可换模型」。各写各的，就会出现「界面列了 8 个、换哪个都不生效」
// ——2026-09-03 生产上正是这一幕。
func TestHeadlessModelTableMatchesTheSharedOne(t *testing.T) {
	for vendor, row := range agentRows {
		spec := row.headless
		if spec == nil {
			continue
		}
		hasForm := spec.modelForm.flag != "" || spec.modelForm.configKey != ""
		if shared := wire.HeadlessModelSupported(vendor); hasForm != shared {
			t.Fatalf("🔴 %q：daemon 这侧%s，wire 那侧%s——两张表漂了",
				vendor,
				map[bool]string{true: "有写法", false: "没写法"}[hasForm],
				map[bool]string{true: "说支持", false: "说不支持"}[shared])
		}
	}
}
