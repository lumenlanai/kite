package relay

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/relay/relaytest/testfixture"
	"github.com/lumenlanai/kite/wire"
)

type enrollCoreFixture struct {
	testfixture.Enrollment
	app *App
	r   *gin.Engine
	dc  *wsConn
	now time.Time
}

func newEnrollCoreFixture(t *testing.T) *enrollCoreFixture {
	t.Helper()
	app, r := newEnrollApp()
	app.cfg.MachineEnrollTickets, app.cfg.DaemonVersion = true, "v0.29.3"
	app.installEnvironment = map[string]string{"KITE_DAEMON_ACCOUNT_BASE_URL": "https://account.example.invalid"}
	now := time.Now()
	app.enrolls.now = func() time.Time { return now }
	f := &enrollCoreFixture{app: app, r: r, now: now, dc: seedOwnedMachine(app, "user-alice", "m1", "")}
	seedOwnedMachine(app, "user-bob", "m2", "")
	wantEnrollCore(t, app.sessions.Start(wire.SessionStarted{SessionID: "s-alice", MachineID: "m1", Agent: "codex", StartedBy: "user-alice", TUI: true}) == nil, "起会话失败")
	f.Enrollment = testfixture.Enrollment{
		Request: f.do, Tool: f.callTool, Require: wantEnrollCore,
		StartMissing: "start 返回缺字段: %+v",
		StartTicket:  "第一次发起必须给凭证与安装命令: %+v",
		SingleCard:   "应恰好一张接入卡，got %d: %+v",
	}
	return f
}

func wantEnrollCore(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}

func (f *enrollCoreFixture) advance(d time.Duration) {
	f.now = f.now.Add(d)
	now := f.now
	f.app.enrolls.now = func() time.Time { return now }
}

func (f *enrollCoreFixture) do(t *testing.T, method, path, bearer string, body any) (int, []byte) {
	t.Helper()
	w := relaytest.ServerJSON(t, f.r, bearer, "", method, path, body)
	return w.Code, w.Body.Bytes()
}

// callTool 走 daemon 转来的动作通道（有人在看的对话里智能体的真实入口）。
func (f *enrollCoreFixture) callTool(t *testing.T, method string, args map[string]any) wire.ActionToolResponse {
	t.Helper()
	collectDaemonFrames(f.dc)
	raw, _ := json.Marshal(args)
	req := wire.ActionToolRequest{ReqID: "req-" + method, SessionID: "s-alice", Method: method, Arguments: raw}
	f.app.handleActionToolRequest("m1", relaytest.Frame(t, wire.TypeActionToolRequest, req))
	for _, frame := range collectDaemonFrames(f.dc) {
		if frame.Type == wire.TypeActionToolResponse {
			var out wire.ActionToolResponse
			wantEnrollCore(t, frame.Decode(&out) == nil, "解码动作回执失败")
			return out
		}
	}
	t.Fatalf("动作通道没有回 %s", method)
	return wire.ActionToolResponse{}
}

func TestMachineEnrollCoreClockAndConfig(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T, f *enrollCoreFixture)
	}{
		{"过期", func(t *testing.T, f *enrollCoreFixture) {
			// (a) 从没提交过的凭证过期：提交回 410。
			stale := f.Start(t, "expire-ticket", true)
			f.advance(11 * time.Minute)
			wantEnrollCore(t, enrollCoreCode(f.Submit(t, stale.Ticket, 600)) == http.StatusGone, "过期凭证应 410")
			// (b) 已建的卡过了有效窗口：按到期时刻呈现 expired、approve 回 409。
			live := f.Start(t, "expire-card", true)
			wantEnrollCore(t, enrollCoreCode(f.Submit(t, live.Ticket, 60)) == http.StatusCreated, "提交申请应 201")
			f.advance(61 * time.Second)
			card := f.OnlyCard(t, "alice", "all")
			wantEnrollCore(t, card.ID == accessEnrollRef(live.RequestID) && card.Access.CardStatus == accessCardExpired && card.Status == ext.DecisionExpired,
				"过期卡状态不对: %+v", card)
			wantEnrollCore(t, f.Status(t, live.RequestID)["status"] == enrollStatusExpired, "查询应是 expired")
			code, _ := f.do(t, http.MethodPost, "/v1/machines/enroll-requests/"+live.RequestID+"/approve", "alice", nil)
			wantEnrollCore(t, code == http.StatusConflict, "过期再 approve 应 409，got %d", code)
		}},
		{"不带凭证", func(t *testing.T, f *enrollCoreFixture) {
			before, _ := f.Cards(t, "alice", "all")
			code, raw := f.do(t, http.MethodPost, "/v1/machines/enroll", "alice", map[string]any{"machineId": "PC-PLAIN", "hostname": "plain"})
			wantEnrollCore(t, code == http.StatusOK, "普通入册应 200，got %d %s", code, raw)
			after, _ := f.Cards(t, "alice", "all")
			wantEnrollCore(t, len(after) == len(before) && len(f.app.enrolls.listPending("user-alice")) == 0, "不带凭证不能建卡 / 建申请")
			code, raw = f.do(t, http.MethodPost, "/v1/machines/enroll", "alice", map[string]any{
				"machineId": "PC-GHOST", "enrollRequestId": "er_doesnotexist",
			})
			wantEnrollCore(t, code == http.StatusForbidden, "不存在的申请号应 403，got %d %s", code, raw)
		}},
		{"工具目录与安装脚本", func(t *testing.T, f *enrollCoreFixture) {
			scopes := map[string]string{}
			for _, tool := range f.app.agentMCPTools(agentCredential{Scopes: agentScopes}) {
				if sessiontools.IsMachineEnroll(tool.Name) {
					scopes[tool.Name] = (relayToolCatalog{}).scope(tool.Name)
				}
			}
			wantEnrollCore(t, scopes[sessiontools.StartMachineEnrollment] == "sessions.write" &&
				scopes[sessiontools.GetMachineEnrollment] == "machines.read", "工具目录 / 权限范围不对: %+v", scopes)
			sections := map[string]string{}
			for _, section := range sessiontools.KiteSkill().Sections {
				sections[section.ID] = section.Body
			}
			wantEnrollCore(t, strings.Contains(sections["machine-enroll"], sessiontools.StartMachineEnrollment) &&
				strings.Contains(sections["machine-enroll"], sessiontools.GetMachineEnrollment),
				"machine-enroll 段必须点名两件工具")
			// 关停：两件工具回 machine_enroll_unavailable；电脑端提交按凭证无效处理（改走机器码）。
			f.app.cfg.MachineEnrollTickets = false
			resp := f.callTool(t, sessiontools.StartMachineEnrollment, map[string]any{"idempotencyKey": "off"})
			wantEnrollCore(t, resp.Status == wire.ActionToolStatusError && resp.Message == "machine_enroll_unavailable", "关停后应回 machine_enroll_unavailable: %+v", resp)
			f.app.cfg.MachineEnrollTickets = true
			ticket := f.Start(t, "issued-before-off", true).Ticket
			f.app.cfg.MachineEnrollTickets = false
			code, raw := f.Submit(t, ticket, 600)
			wantEnrollCore(t, code == http.StatusUnauthorized && strings.Contains(string(raw), "enroll_ticket_invalid"), "关停后提交应 401 enroll_ticket_invalid，got %d", code)
			f.app.cfg.MachineEnrollTickets = true
			f.app.cfg.DaemonVersion = "v0.29.2"
			resp = f.callTool(t, sessiontools.StartMachineEnrollment, map[string]any{"idempotencyKey": "old"})
			wantEnrollCore(t, resp.Status == wire.ActionToolStatusError && resp.Message == "machine_enroll_unavailable", "旧电脑端应回 machine_enroll_unavailable: %+v", resp)
			// 安装脚本：凭证只落独立文件，不进 daemon.env；等待提示改到「等你决定」。
			seedInstallRelease(t, f.app, "", false, false, 1)
			code, sh := f.do(t, http.MethodGet, "/install", "", nil)
			wantEnrollCore(t, code == http.StatusOK && strings.Contains(string(sh), "enroll-ticket") && strings.Contains(string(sh), "umask 077") &&
				strings.Contains(string(sh), "「等你决定」"), "install.sh 的凭证落盘 / 等待提示不对: %d", code)
			wantEnrollCore(t, enrollCoreConfBlock(sh) != "" && !strings.Contains(enrollCoreConfBlock(sh), "KITE_ENROLL_TICKET"), "凭证不能写进 daemon.env")
			code, ps1 := f.do(t, http.MethodGet, "/install.ps1", "", nil)
			wantEnrollCore(t, code == http.StatusOK && strings.Contains(string(ps1), "enroll-ticket") &&
				!strings.Contains(enrollCorePSConfBlock(ps1), "KITE_ENROLL_TICKET"), "install.ps1 的凭证落盘不对: %d", code)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, newEnrollCoreFixture(t)) })
	}
}

func enrollCoreCode(code int, _ []byte) int { return code }

// enrollCoreConfBlock / enrollCorePSConfBlock 截出两份安装脚本里「写 daemon.env」的那一段（凭证绝不能出现在这里）。
func enrollCoreConfBlock(script []byte) string {
	s := string(script)
	start, end := strings.Index(s, `log "写配置 $CONF_FILE"`), strings.Index(s, `rm -f "$conf_tmp"`)
	if start < 0 || end < start {
		return ""
	}
	return s[start:end]
}

func enrollCorePSConfBlock(script []byte) string {
	s := string(script)
	start, end := strings.Index(s, `Info "写配置 $ConfFile"`), strings.Index(s, `Set-Content -Path $ConfFile -Value $lines -Encoding utf8`)
	if start < 0 || end < start {
		return ""
	}
	return s[start:end]
}
