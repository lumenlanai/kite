package relay

import (
	"encoding/json"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// 多租授权底线红线测试：A / B 双 owner，断言跨租操控被拒 / 读取被过滤 /
// 广播收不到，且 dev 逃生回归仍放行。所有断言都是真的端到端隔离（真起 handler / 真发两身份
// 请求 / 真路由命令），不只测内部函数。

// 复用 session_lifecycle_test.go 的 fakeDaemonConn()（不绑真 socket 的 wsConn，enqueue 只碰
// send/closed 通道，可断言「命令被路由到 daemon」）。

// seedOwnedMachine 直接在 store 层造一台属于 owner 的机器 + 一条在跑会话，并挂一条假 daemon。
// 返回假 daemon 连接，供断言「命令是否被路由到该机」。
const restartFixtureBirth = "2026-10-19T00:00:00Z"

func seedOwnedMachine(app *App, owner, machineID, sessionID string) *wsConn {
	if store, ok := app.restartReceipts.(*mysqlRestartReceipts); ok {
		if _, err := NewMysqlAuthn(store.pg, "", "", MachineScope{}).IssueOwnedChecked(machineID, owner, MachineScope{}); err != nil {
			panic(err)
		}
	}
	app.authn.Issue(machineID, MachineScope{})
	app.authn.BindOwner(machineID, owner)
	app.registry.Connect(machineID, "host-"+machineID, "~/work", []AgentInfo{{Name: "claude", Installed: true, State: AgentIdle, Conversation: &wire.ConvSupport{Vendor: "claude", Version: "2.1.307", Supported: true}}}, MachineScope{})
	if sessionID != "" {
		mustStartLegacySessionFixture(app.sessions, wire.SessionStarted{
			SessionID: sessionID, MachineID: machineID, Agent: "claude", Vendor: "claude-code", Workspace: "~/work",
		})
	}
	dc := fakeDaemonConn()
	dc.daemonOwner = owner
	dc.termDeliverCap = true
	dc.restartStartedAt = restartFixtureBirth
	dc.restartProof = wire.DaemonRestartOutbox{RestartOutboxKnown: true, RestartOutboxPending: []wire.RestartOutboxPending{}, RestartAttemptKnown: true}
	app.registry.SetDaemonStartedAt(machineID, restartFixtureBirth, nil)
	if prev := app.hub.addDaemon(machineID, dc); prev != nil {
		prev.close()
	}
	return dc
}

// drain 排空一条假 daemon 连接当前缓冲的所有帧。
func drain(c *wsConn) {
	for {
		select {
		case <-c.send:
		default:
			return
		}
	}
}

// drainHasText 排空连接缓冲并报告其中是否出现 want 文本（JSON 序列化后匹配）。
func drainHasText(c *wsConn, want string) bool {
	found := false
	for {
		select {
		case m := <-c.send:
			raw, _ := json.Marshal(m.json)
			if strings.Contains(string(raw), want) {
				found = true
			}
		default:
			return found
		}
	}
}
