package daemon

import (
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// TestUpgradeRunCallsDrainBeforeExit 验自更新执行器在 exit（触发重启杀会话）**之前**调 drain
// 归档（[hotfix 先归档再强升]）：顺序错了就等于没归档。
func TestUpgradeRunCallsDrainBeforeExit(t *testing.T) {
	fr := newFakeRelease(t, "v0.1.0-rc2", "v0.1.0-rc1", false, "")
	ex, _, exited, _ := newExec(t, fr, "v0.1.0-rc1")

	var order []string
	ex.drain = func() { order = append(order, "drain") }
	baseExit := ex.exit
	ex.exit = func() { order = append(order, "exit"); baseExit() }

	ex.run(wire.DaemonUpgrade{TargetVersion: "v0.1.0-rc2"})

	if !*exited {
		t.Fatal("happy path 应触发 exit")
	}
	if len(order) != 2 || order[0] != "drain" || order[1] != "exit" {
		t.Fatalf("应先 drain 再 exit，实际顺序 %v", order)
	}
}
