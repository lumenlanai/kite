package daemon

import "testing"

// 忙时并入本轮的承载支持表：只认已真机核实的家。
// 让 ACP 也进表 → 对应行红（那会把消息写进一个不认这种写法的界面）。
func TestTTYJoinsRunningTurnOnlyVerifiedCarriers(t *testing.T) {
	// codex 不在表里：它的忙时并入走官方接口的 turn/steer（codex_proto_deliver.go），不往终端里写。
	for _, vendor := range []string{"claude-code", "opencode"} {
		if !ttyJoinsRunningTurn(vendor) {
			t.Fatalf("%s 的忙时写入已真机核实（OpenCode 2.x 回车即 steer，KZ2 W5），应支持并入", vendor)
		}
	}
	for _, vendor := range []string{"codex", "deepseek-harness", "kimi", "codebuddy", "copilot", "qoder"} {
		if ttyJoinsRunningTurn(vendor) {
			t.Errorf("%s 还没在本版版本上真机核实并入形态，不能进表", vendor)
		}
	}
}
