package relay

import "testing"

// KITE-AC-F5-01：无效 token 无法注册；token 可按机器吊销。
func TestAuthnIssueVerifyRevoke(t *testing.T) {
	a := NewMemAuthn("", "", MachineScope{})

	// 空 / 未知 token 被拒。
	if _, err := a.Verify(""); err == nil {
		t.Error("空 token 应被拒")
	}
	if _, err := a.Verify("kite_notexist"); err == nil {
		t.Error("未知 token 应被拒")
	}

	mt := a.Issue("PC-A", MachineScope{Agents: []string{"claude"}})
	if mt.Token == "" || mt.MachineID != "PC-A" {
		t.Fatalf("签发结果异常: %+v", mt)
	}

	got, err := a.Verify(mt.Token)
	if err != nil {
		t.Fatalf("有效 token 应通过: %v", err)
	}
	if got.MachineID != "PC-A" {
		t.Errorf("机器绑定错: %q", got.MachineID)
	}

	// 吊销后立即失效。
	if !a.Revoke("PC-A") {
		t.Error("Revoke 应返回 true")
	}
	if _, err := a.Verify(mt.Token); err == nil {
		t.Error("吊销后 token 应被拒")
	}
	if a.Revoke("PC-A") {
		t.Error("重复吊销应返回 false")
	}
}

// Remove vs Revoke：Remove 吊销 token **并**打 removed 标记，
// IsRemovedToken 凭（已吊销的）token 反查 removed；Revoke（轮换）不置 removed。
func TestAuthnRemoveVsRevoke(t *testing.T) {
	a := NewMemAuthn("", "", MachineScope{})

	// 轮换：Revoke 后 token 失效，但 IsRemovedToken=false（daemon 重连可 re-enroll）。
	rotated := a.Issue("PC-ROT", MachineScope{})
	a.Revoke("PC-ROT")
	if a.IsRemovedToken(rotated.Token) {
		t.Error("Revoke（轮换）不应把机器标 removed")
	}

	// 永久移除：Remove 后 token 失效 + IsRemovedToken=true。
	removedMt := a.Issue("PC-RM", MachineScope{})
	if !a.Remove("PC-RM") {
		t.Error("Remove 应返回 true（命中 token）")
	}
	if _, err := a.Verify(removedMt.Token); err == nil {
		t.Error("Remove 后 token 应失效")
	}
	if !a.IsRemovedToken(removedMt.Token) {
		t.Error("Remove 后应 IsRemovedToken=true")
	}

	// 先 revoke 再 remove：removed 标记仍补打上（覆盖已吊销 token）。
	mixedMt := a.Issue("PC-MIX", MachineScope{})
	a.Revoke("PC-MIX")
	if !a.Remove("PC-MIX") {
		t.Error("对已吊销机器 Remove 仍应命中 token 补打 removed 标")
	}
	if !a.IsRemovedToken(mixedMt.Token) {
		t.Error("先 revoke 再 remove 也应 IsRemovedToken=true")
	}

	// 不存在 / 空 token。
	if a.IsRemovedToken("") || a.IsRemovedToken("kite_nope") {
		t.Error("空 / 未知 token 应 IsRemovedToken=false")
	}
	if a.Remove("PC-NONE") {
		t.Error("不存在的机器 Remove 应返回 false")
	}
}
