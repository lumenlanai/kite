package relay

import (
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// 约定 的八行表：每行只让一个事实为真，判定与表一致。
func TestContinueCheckTable(t *testing.T) {
	cases := []struct {
		name   string
		facts  continueFacts
		wantAv bool
		want   string
	}{
		{"1 不是主对话", continueFacts{accessible: true, main: false, machineOnline: true, hasConn: true, capCheck: true}, false, wire.ContinueReasonNotMain},
		{"2 会话不存在/无权", continueFacts{accessible: false}, false, wire.ContinueReasonNotFound},
		{"3 机器不在线", continueFacts{accessible: true, main: true, machineOnline: false}, false, wire.ContinueReasonMachineOffline},
		{"4 旧 daemon 退回旗标（可接）", continueFacts{accessible: true, main: true, machineOnline: true, hasConn: true, capCheck: false, flagResumable: true}, true, wire.ContinueReasonCheckedByFlag},
		{"4b 旧 daemon 退回旗标（不可接）", continueFacts{accessible: true, main: true, machineOnline: true, hasConn: true, capCheck: false, flagResumable: false}, false, wire.ContinueReasonCheckedByFlag},
		{"5 现查超时", continueFacts{accessible: true, main: true, machineOnline: true, hasConn: true, capCheck: true, timeout: true}, false, wire.ContinueReasonCheckTimeout},
		{"6 daemon 回 native_missing", continueFacts{accessible: true, main: true, machineOnline: true, hasConn: true, capCheck: true, result: wire.SessionResumeCheckResult{Available: false, Reason: wire.ContinueReasonNativeMissing}}, false, wire.ContinueReasonNativeMissing},
		{"7 正在续接", continueFacts{accessible: true, main: true, resuming: true, machineOnline: true, hasConn: true, capCheck: true}, false, wire.ContinueReasonResuming},
		{"8 都过了", continueFacts{accessible: true, main: true, machineOnline: true, hasConn: true, capCheck: true, result: wire.SessionResumeCheckResult{Available: true}}, true, ""},
	}
	for _, c := range cases {
		got := decideContinue(c.facts)
		if got.Available != c.wantAv || got.Reason != c.want {
			t.Fatalf("%s：available/reason = %v/%q，期望 %v/%q", c.name, got.Available, got.Reason, c.wantAv, c.want)
		}
	}
}
