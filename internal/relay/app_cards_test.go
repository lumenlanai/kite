package relay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

// releaseCardPlugin 是带发布卡的插件的假对端：读卡、给摘要，执行前核销票号。
type releaseCardPlugin struct {
	cardPlugin
	released *int
}

func (p releaseCardPlugin) RelayDecisions() ext.RelayDecisions { return p }
func (p releaseCardPlugin) DecisionRoute(id string) string {
	if strings.HasPrefix(id, "rlc_") {
		return decisionKindRelease
	}
	return p.cardPlugin.DecisionRoute(id)
}

func (releaseCardPlugin) ReleaseCard(_ context.Context, owner, id string) (ext.DecisionProjection, bool, error) {
	if owner != "user-alice" || id != "rlc_fixture" {
		return ext.DecisionProjection{}, false, nil
	}
	return ext.DecisionProjection{ID: id, Payload: json.RawMessage(`{"id":"rlc_fixture","kind":"release"}`)}, true, nil
}

func (releaseCardPlugin) ReleaseCardPreview(context.Context, string, string) (string, bool) {
	return "release-preview", true
}

func (p releaseCardPlugin) AnswerReleaseCard(c *gin.Context, _, _ string) {
	proof, ok := ext.OwnerProofOf(c)
	if !ok || proof.Consume(c.Request.Context()) != nil {
		c.Status(http.StatusConflict)
		return
	}
	*p.released++
	c.Status(http.StatusOK)
}

// phoneCards 是应用里账号本人的两个动作：读卡拿摘要、带或不带确认票地发请求。
type phoneCards struct {
	t        *testing.T
	app      *App
	r        http.Handler
	confirms *fakeConfirm
}

func (p phoneCards) send(method, path, body, ticket string) *httptest.ResponseRecorder {
	p.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer phone")
	if ticket != "" {
		req.Header.Set("X-Lumenlan-Confirm", ticket)
	}
	w := httptest.NewRecorder()
	p.r.ServeHTTP(w, req)
	return w
}

// answer 带一张绑在这份请求体上的确认票作答。
func (p phoneCards) answer(id, body string) (*httptest.ResponseRecorder, string) {
	p.t.Helper()
	ticket := p.confirms.issue("user-alice", "card.answer", id, sha256.Sum256([]byte(body)))
	return p.send(http.MethodPost, "/v1/decisions/"+id+"/answer", body, ticket), ticket
}

func (p phoneCards) want(w *httptest.ResponseRecorder, status int, contains string) {
	p.t.Helper()
	mcpCheck.Equal(p.t, status, w.Code, w.Body.String())
	mcpCheck.Contains(p.t, w.Body.String(), contains)
}

// hash 按卡号读卡，回卡上的 appAnswer 摘要；没给回空串。
func (p phoneCards) hash(id string) string {
	p.t.Helper()
	w := p.send(http.MethodGet, "/v1/decisions/"+id+"?caps=device_confirm.v1", "", "")
	mcpCheck.Equal(p.t, http.StatusOK, w.Code, w.Body.String())
	var out struct {
		Decision struct {
			AppAnswer *struct{ PreviewHash string }
		}
	}
	mcpCheck.NoError(p.t, json.Unmarshal(w.Body.Bytes(), &out))
	if out.Decision.AppAnswer == nil {
		return ""
	}
	return out.Decision.AppAnswer.PreviewHash
}

// gates 是每一类同意都要过的几道门：开关、演示账号、确认票、卡上内容。回卡上的摘要。
func (p phoneCards) gates(class, id string, body func(hash string) string) string {
	p.t.Helper()
	p.app.cfg.DeviceConfirmCards = []string{class}
	hash := p.hash(id)
	mcpCheck.True(p.t, hash != "", class)

	p.app.cfg.DeviceConfirmCards = nil
	mcpCheck.Equal(p.t, "", p.hash(id), class)
	off, _ := p.answer(id, body(hash))
	p.want(off, http.StatusServiceUnavailable, "feature_unavailable")
	p.app.cfg.DeviceConfirmCards = []string{class}

	demo := p.app.cfg.DemoActors
	p.app.cfg.DemoActors = []string{"user-alice"}
	mcpCheck.Equal(p.t, "", p.hash(id), class)
	denied, _ := p.answer(id, body(hash))
	p.want(denied, http.StatusForbidden, "demo_denied")
	p.app.cfg.DemoActors = demo

	// 网页的操作密码放行窗口开着也一样要确认票。
	p.app.opPassword.Grant("user-alice")
	p.want(p.send(http.MethodPost, "/v1/decisions/"+id+"/answer", body(hash), ""), http.StatusForbidden, "confirm_required")
	stale, _ := p.answer(id, body("stale"))
	p.want(stale, http.StatusConflict, "preview_stale")
	return hash
}

// confirmTrail 从查操作记录的三个接口各取一次：本人看得到自己的确认（挂在电脑上的那张卡带归属，
// 账号级的那张留空），别的账号、以及确认发生在其电脑上的主人都看不到。
// once 是合并视图里这些电脑上办成、没办成各该有几次：一次确认只算一次，原始记录两条都在。
func (p phoneCards) confirmTrail(card, machine, session, accountCard, otherMachine string, mine func(string) bool, done, undone int) {
	p.t.Helper()
	// 本人在别人分享来的电脑上点过确认，那个对话后来删了；另有两条不带电脑的记录。
	mcpCheck.NoError(p.t, p.app.shares.SaveGrant(p.t.Context(), ShareGrant{ID: "shr-" + otherMachine, MachineID: otherMachine,
		SharerAccount: "user-bob", GranteeAccount: "user-alice", Status: ShareStatusActive}))
	gone := "gone-" + otherMachine
	p.app.audit.Log(AuditEntry{Kind: AuditDecisionConfirm, Actor: "user-alice", MachineID: otherMachine, SessionID: gone, Target: "shared-" + otherMachine, Result: "ok"})
	p.app.audit.Log(AuditEntry{Kind: AuditDecisionConfirm, Actor: "user-alice", Target: "account-" + otherMachine, Result: "probe"})
	// 同一台电脑上连着的几种结局：折叠时不能被一行盖住另一行。
	for _, result := range []string{"ok", "denied", "failed", "failed", "failed"} {
		p.app.audit.Log(AuditEntry{Kind: AuditDecisionConfirm, Actor: "user-alice", MachineID: otherMachine, SessionID: gone, Target: "shared-" + otherMachine, Result: result})
	}
	p.app.audit.Log(AuditEntry{Kind: AuditScopeDenied, Actor: "user-alice", Target: "plain-" + otherMachine, Result: "denied"})
	read := func(token, path string) (out []struct {
		Kind, Event, Target, MachineID, SessionID, Result string
		Steps                                             int
	}) {
		p.t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		p.r.ServeHTTP(w, req)
		mcpCheck.Equal(p.t, http.StatusOK, w.Code, w.Body.String())
		var body struct{ Entries json.RawMessage }
		mcpCheck.NoError(p.t, json.Unmarshal(w.Body.Bytes(), &body))
		mcpCheck.NoError(p.t, json.Unmarshal(body.Entries, &out))
		return out
	}
	check := func(extra string) {
		p.t.Helper()
		for _, path := range []string{"/v1/audit?limit=1000", "/v1/authz/audit?limit=100", "/v1/audit/threads?limit=100"} {
			threads := strings.Contains(path, "threads")
			results, targets, shared := map[string]bool{}, map[string]bool{}, map[string]bool{}
			times := map[string]int{}
			for _, e := range read("alice", path+extra) {
				mcpCheck.True(p.t, e.Target != "plain-"+otherMachine || path != "/v1/audit?limit=1000", "other kinds stay hidden")
				if e.Kind != "decision.confirm" && e.Event != "decision.confirm" {
					continue
				}
				results[e.Result], targets[e.Target] = true, true
				if mine(e.MachineID) {
					times[e.Result] += max(1, e.Steps)
				}
				if e.MachineID == otherMachine {
					shared[e.Result] = true
				}
				if e.Target == card {
					mcpCheck.Equal(p.t, machine+"/"+session, e.MachineID+"/"+e.SessionID, path)
				}
				if e.Target == accountCard {
					mcpCheck.Equal(p.t, "/", e.MachineID+"/"+e.SessionID, path)
				}
			}
			mcpCheck.True(p.t, results["ok"] && results["denied"] && results["probe"], path, fmt.Sprint(results))
			// 上层列表不回对象，只看结局。
			mcpCheck.True(p.t, threads || targets[card] && targets[accountCard] && targets["shared-"+otherMachine], path, fmt.Sprint(targets))
			if threads {
				mcpCheck.Equal(p.t, done, times["ok"], path)
				mcpCheck.Equal(p.t, undone, times["failed"], path)
			}
			mcpCheck.True(p.t, shared["ok"] && shared["denied"] && shared["failed"], path, fmt.Sprint(shared))
			for _, e := range read("bob", path+extra) {
				mcpCheck.True(p.t, e.Kind != "decision.confirm" && e.Event != "decision.confirm", path, e.Target)
			}
		}
	}
	check("")
	// 团队口径按电脑放出、不带 Actor：同电脑的成员仍看不到别人的确认，本人一条不少。
	team, plugins := p.app.caps.TeamPolicy, p.app.plugins
	defer func() { p.app.caps.TeamPolicy, p.app.plugins = team, plugins }()
	p.app.caps.TeamPolicy = true
	p.app.plugins = append(slices.Clone(plugins), teamAuditFixturePolicy{machines: []string{machine, otherMachine}})
	// 换一个时间窗，免得读到上一遍装配好的缓存。
	check("&since=" + time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))
}

// teamAuditFixturePolicy 是团队插件的假对端：谁来查都按这几台电脑放出。
type teamAuditFixturePolicy struct {
	singleUserPolicy
	relaytest.MCPPlugin
	machines []string
}

func (p teamAuditFixturePolicy) TeamAuditOwnerQuery(string) (ext.AuditQuery, error) {
	return ext.AuditQuery{Scoped: true, MachineIDs: p.machines}, nil
}

func newPhoneCards(t *testing.T, app *App, r http.Handler, confirms *fakeConfirm) phoneCards {
	useTestWebAuthn(app, phoneCardAuth{})
	app.delegatedPolicy = handoffPolicy{}
	return phoneCards{t: t, app: app, r: r, confirms: confirms}
}

// 应用里的账号本人移除离线电脑、确认发布：一次本人确认，失败后仍待办的卡一张票只进得去一次。
func TestAppOwnerConfirmsDeviceAndReleaseCards(t *testing.T) {
	released := 0
	confirms := &fakeConfirm{}
	app, r, _ := setupMCP(t, releaseCardPlugin{cardPlugin: cardPlugin{fakeConfirm: confirms}, released: &released})
	app.sessionCommands = &sessionCommandJournal{pg: &MySQLStore{db: app.mcp.store.db}}
	// 生产的审计落库：移除电脑要求审计和删除在同一个事务里。
	app.audit = NewMysqlAudit(&MySQLStore{db: app.mcp.store.db, ctx: t.Context()})
	phone := newPhoneCards(t, app, r, confirms)

	machine := "m-card-" + uuid.NewString()
	// 电脑只登记、从没连上来过：记录在库里，服务起来够久后就是确定离线。
	_, err := NewMysqlAuthn(&MySQLStore{db: app.mcp.store.db, ctx: t.Context()}, "", "", MachineScope{}).IssueOwnedChecked(machine, "user-alice", MachineScope{})
	mcpCheck.NoError(t, err)
	t.Cleanup(func() {
		for _, q := range []string{"DELETE FROM machines WHERE id=?", "DELETE FROM machine_tokens WHERE machine_id=?"} {
			_, err := app.mcp.store.db.Exec(q, machine)
			mcpCheck.NoError(t, err)
		}
	})
	app.bootAt = time.Now().Add(-time.Hour)
	card, _, err := app.openMachineRemovalCard(t.Context(), "user-alice", "", "Agent", machine)
	mcpCheck.NoError(t, err)

	// 通用答复通道结不了移除、合并卡。
	mcpCheck.False(t, app.resolveSessionReview("user-alice", mustFrame(t, wire.TypeReviewResponse, wire.ReviewAnswer{ReqID: card.ID, Answer: "confirm"}), "app"))

	body := func(hash string) string { return `{"action":"confirm","previewHash":"` + hash + `"}` }
	hash := phone.gates("mr", card.ID, body)
	list := phone.send(http.MethodGet, "/v1/decisions?status=pending&kind=all&caps=device_confirm.v1", "", "")
	phone.want(list, http.StatusOK, `"appAnswer":{"previewHash":"`+hash+`"}`)

	// 电脑回来了：这次没办成，卡仍待办；同一张票不能再用。
	dc := fakeDaemonConn()
	app.hub.addDaemon(machine, dc)
	failed, ticket := phone.answer(card.ID, body(hash))
	phone.want(failed, http.StatusConflict, "machine_online")
	app.hub.removeDaemon(machine, dc)
	phone.want(phone.send(http.MethodPost, "/v1/decisions/"+card.ID+"/answer", body(hash), ticket), http.StatusConflict, "confirm_used")
	done, _ := phone.answer(card.ID, body(hash))
	phone.want(done, http.StatusOK, "")
	phone.want(phone.send(http.MethodGet, "/v1/decisions/"+card.ID, "", ""), http.StatusOK, `"status":"answered"`)
	phone.want(phone.send(http.MethodGet, "/v1/decisions/mr_absent", "", ""), http.StatusNotFound, "not_found")
	// 别人的应用按同一个卡号读不到。
	other := httptest.NewRequest(http.MethodGet, "/v1/decisions/"+card.ID, nil)
	other.Header.Set("Authorization", "Bearer phone-bob")
	denied := httptest.NewRecorder()
	r.ServeHTTP(denied, other)
	phone.want(denied, http.StatusNotFound, "not_found")

	// 先拒绝再同意：电脑和它上面的对话不动，票也不核销。
	spare := "m-spare-" + uuid.NewString()
	_, err = NewMysqlAuthn(&MySQLStore{db: app.mcp.store.db, ctx: t.Context()}, "", "", MachineScope{}).IssueOwnedChecked(spare, "user-alice", MachineScope{})
	mcpCheck.NoError(t, err)
	t.Cleanup(func() {
		for _, q := range []string{"DELETE FROM machines WHERE id=?", "DELETE FROM machine_tokens WHERE machine_id=?"} {
			_, err := app.mcp.store.db.Exec(q, spare)
			mcpCheck.NoError(t, err)
		}
	})
	sid := "s-spare-" + uuid.NewString()
	mustStartLegacySessionFixture(app.sessions, wire.SessionStarted{SessionID: sid, MachineID: spare, StartedBy: "user-alice", Agent: "claude", Vendor: "claude-code", Workspace: "~/work"})
	declined, preview, err := app.openMachineRemovalCard(t.Context(), "user-alice", "", "Agent", spare)
	mcpCheck.NoError(t, err)
	phone.want(phone.send(http.MethodPost, "/v1/decisions/"+declined.ID+"/answer", `{"action":"reject"}`, ""), http.StatusOK, "")
	late, _ := phone.answer(declined.ID, body(preview.PreviewHash))
	phone.want(late, http.StatusConflict, "invalid_confirmation")
	kept, ok2 := app.sessions.Get(sid)
	mcpCheck.True(t, ok2 && kept.EndedAt == nil, "session ended")
	_, err = app.buildMachineRemovalPreview(t.Context(), "user-alice", spare)
	mcpCheck.NoError(t, err)
	for _, entry := range app.audit.Query(AuditQuery{Kind: AuditDecisionConfirm}) {
		mcpCheck.True(t, entry.Target != declined.ID || entry.Result != "ok", "ticket consumed", entry.Detail)
	}

	release := func(hash string) string { return `{"answer":"confirm","previewHash":"` + hash + `"}` }
	mcpCheck.Equal(t, "", phone.hash("rlc_fixture"))
	app.cfg.DeviceConfirmCards = []string{"rlc"}
	mcpCheck.Equal(t, "release-preview", phone.hash("rlc_fixture"))
	app.cfg.DeviceConfirmCards = nil
	off, _ := phone.answer("rlc_fixture", release("release-preview"))
	phone.want(off, http.StatusServiceUnavailable, "feature_unavailable")
	app.cfg.DeviceConfirmCards = []string{"rlc"}
	phone.want(phone.send(http.MethodPost, "/v1/decisions/rlc_fixture/answer", release("release-preview"), ""), http.StatusForbidden, "confirm_required")
	mcpCheck.Equal(t, 0, released)
	ok, _ := phone.answer("rlc_fixture", release("release-preview"))
	phone.want(ok, http.StatusOK, "")
	mcpCheck.Equal(t, 1, released)

	audits := app.audit.Query(AuditQuery{Kind: AuditDecisionConfirm})
	outcomes := map[string]int{}
	for _, entry := range audits {
		if entry.Target == card.ID && strings.Contains(entry.Detail, "digest=") {
			outcomes[entry.Result]++
		}
	}
	// 每次核销记一条 ok（两次执行），办成的那次再记一条结局；没办成的那次结局记 failed。
	mcpCheck.Equal(t, 3, outcomes["ok"])
	mcpCheck.Equal(t, 1, outcomes["failed"])

	// 归属记在应用自己认的那份里，它才算别人的电脑。
	theirs := "m-bob-" + uuid.NewString()
	seedOwnedMachine(app, "user-bob", theirs, "")
	// 移除电脑那张卡：没办成一次、办成一次。
	phone.confirmTrail(card.ID, machine, "", "rlc_fixture", theirs, func(m string) bool { return m == machine }, 1, 1)
}

// 应用里的账号本人同意换权限、接入新电脑。
func TestAppOwnerConfirmsPermissionAndEnrollCards(t *testing.T) {
	f := newEnrollCoreFixture(t)
	confirms := &fakeConfirm{}
	f.app.deviceConfirm = confirms
	phone := newPhoneCards(t, f.app, f.r, confirms)

	f.app.permissionLaunch = func(string, string) error { return nil }
	conn := seedOwnedMachine(f.app, "user-alice", permTestMachine, "")
	conn.sessionResumeModeCap, conn.sessionResumeModeV2Cap, conn.switchModelCap, conn.sessionShellsCap = true, true, true, true
	f.app.registry.ApplyReportedAgents(permTestMachine, []AgentInfo{{Name: "claude", Vendor: "claude-code", Installed: true,
		Caps: &wire.AgentCaps{Resume: true, PermissionModes: []string{"manual", "auto"}}}}, MachineScope{})
	mustStartLegacySessionFixture(f.app.sessions, wire.SessionStarted{SessionID: permTestSID, MachineID: permTestMachine, StartedBy: "user-alice",
		Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, PermissionMode: "manual"})
	f.app.sessions.SetBackgroundShells(permTestSID, 1)
	ask := askPermission(t, f.app, "user-alice", permTestSID, "auto", "now")

	body := func(hash string) string { return `{"answer":"permission_switch.approve","snapshot":"` + hash + `"}` }
	hash := phone.gates("ps", ask, body)
	// 看过之后后果变了：回现状和新摘要（请求不带 caps），按新的一份重新确认。
	f.app.sessions.SetBackgroundShells(permTestSID, 2)
	changed, _ := phone.answer(ask, body(hash))
	var stale struct {
		Code     string
		Decision struct {
			AppAnswer *struct{ PreviewHash string }
		}
	}
	mcpCheck.NoError(t, json.Unmarshal(changed.Body.Bytes(), &stale))
	mcpCheck.Equal(t, http.StatusConflict, changed.Code, changed.Body.String())
	mcpCheck.Equal(t, "preview_stale", stale.Code, changed.Body.String())
	mcpCheck.True(t, stale.Decision.AppAnswer != nil && stale.Decision.AppAnswer.PreviewHash != hash, changed.Body.String())
	denials := 0
	for _, entry := range f.app.audit.Query(AuditQuery{Kind: AuditDecisionConfirm}) {
		if entry.Target == ask && strings.Contains(entry.Detail, "reason=preview_stale") {
			denials++
		}
	}
	mcpCheck.Equal(t, 2, denials) // 过门时一次，这次一次
	approved, _ := phone.answer(ask, body(stale.Decision.AppAnswer.PreviewHash))
	phone.want(approved, http.StatusOK, `"status":"answered"`)
	control, ok := f.app.sessions.Get(permTestSID)
	mcpCheck.True(t, ok)
	mcpCheck.True(t, f.app.permissionControlView(control).Pending != nil)
	phone.want(phone.send(http.MethodGet, "/v1/decisions/"+ask, "", ""), http.StatusOK, `"status":"answered"`)

	started := f.Start(t, "app-card", true)
	code, raw := f.Submit(t, started.Ticket, 600)
	mcpCheck.Equal(t, http.StatusCreated, code, string(raw))
	card := "en_" + started.RequestID
	approve := func(hash string) string { return `{"answer":"approve","previewHash":"` + hash + `"}` }
	hash = phone.gates("en", card, approve)
	accepted, _ := phone.answer(card, approve(hash))
	phone.want(accepted, http.StatusOK, "new-box")
	phone.want(phone.send(http.MethodPost, "/v1/machines/enroll-requests/"+started.RequestID+"/outcome", `{"result":"approved"}`, ""), http.StatusNoContent, "")
	read := phone.send(http.MethodGet, "/v1/decisions/"+card, "", "")
	phone.want(read, http.StatusOK, `"id":"`+card+`"`)
	mcpCheck.NotContains(t, read.Body.String(), "WDJB-MJHT") // 按卡号读不带机器码

	// 不同意只要写权限，不要确认票，开关关着也能点。
	f.app.cfg.DeviceConfirmCards = nil
	next := f.Start(t, "app-card-reject", true)
	code, raw = f.Submit(t, next.Ticket, 600)
	mcpCheck.Equal(t, http.StatusCreated, code, string(raw))
	phone.want(phone.send(http.MethodPost, "/v1/decisions/en_"+next.RequestID+"/answer", `{"answer":"reject"}`, ""), http.StatusOK, "")
	// 换权限、接入电脑两次不同的确认。
	phone.confirmTrail(ask, permTestMachine, permTestSID, card, "m2", func(m string) bool { return m != "m2" }, 2, 0)
}

// 应用里清理存储要本人确认；旧版应用删归档那条两步照旧能办。
func TestAppOwnerConfirmsStorageCleanup(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	confirms := &fakeConfirm{}
	a := newAppWithBundle(&Config{SessionArchiveLocalDir: t.TempDir()}, zap.NewNop(), AppDeps{DB: pg, Archive: NewMysqlArchiveRepo(pg)}, nil)
	a.deviceConfirm = confirms
	router := gin.New()
	a.RegisterRoutes(router)
	phone := newPhoneCards(t, a, router, confirms)
	web := relaytestHTTP(router, "alice")

	archive := func() SessionArchive {
		t.Helper()
		row := SessionArchive{ID: storageNewID("arch_"), AccountID: "user-alice", MachineID: "m1", SessionID: storageNewID("s_"),
			Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now().UTC()}
		row.KeyMD = archiveKey(row.AccountID, row.MachineID, row.SessionID, archiveExtMD)
		mcpCheck.NoError(t, a.archiveStore.Put(ctx, row.KeyMD, []byte("archive body"), "text/markdown"))
		mcpCheck.NoError(t, a.archiveRepo.Save(ctx, row))
		return row
	}
	state := func(row SessionArchive) string {
		t.Helper()
		var got string
		mcpCheck.NoError(t, pg.db.QueryRowContext(ctx, "SELECT state FROM session_archives WHERE account_id=? AND id=?", row.AccountID, row.ID).Scan(&got))
		return got
	}

	// 删归档：建单后直接确认，不带票也不带摘要。
	legacy := archive()
	var ticket storageCleanup
	deleted := web.Request(http.MethodDelete, "/v1/archives/"+legacy.ID, nil)
	mcpCheck.NoError(t, json.Unmarshal(deleted.Body.Bytes(), &ticket))
	phone.want(phone.send(http.MethodPost, "/v1/decisions/"+ticket.ID+"/answer", `{"answer":"confirm","idempotencyKey":"legacy-delete"}`, ""), http.StatusOK, "")
	mcpCheck.Equal(t, "trashed", state(legacy))

	// 演示账号删不了归档。
	demo := archive()
	a.cfg.DemoActors = []string{"user-alice"}
	mcpCheck.Equal(t, http.StatusForbidden, web.Request(http.MethodDelete, "/v1/archives/"+demo.ID, nil).Code)
	a.cfg.DemoActors = nil
	denials := a.audit.Query(AuditQuery{Kind: AuditDemoDenied})
	mcpCheck.True(t, len(denials) == 1 && denials[0].Detail == "archive.delete", "demo audit")

	// 别的清理单没有确认票办不了。
	kept := archive()
	selections := []storageSelection{{Kind: "archive", ID: kept.ID}}
	own, err := a.storage.previewStorage(ctx, "user-alice", "user", "user-alice", "trash", selections, false)
	mcpCheck.NoError(t, err)
	a.cfg.DeviceConfirmCards = []string{"sc"}
	phone.want(phone.send(http.MethodPost, "/v1/decisions/"+own.ID+"/answer", `{"answer":"confirm","idempotencyKey":"generic-delete"}`, ""), http.StatusForbidden, "confirm_required")
	mcpCheck.Equal(t, "active", state(kept))

	asked, err := a.storage.previewStorage(ctx, "user-alice", "agent", "agent-fixture", "trash", selections, false)
	mcpCheck.NoError(t, err)
	body := func(hash string) string {
		return `{"answer":"confirm","idempotencyKey":"card-delete","previewHash":"` + hash + `"}`
	}
	hash := phone.gates("sc", asked.ID, body)
	mcpCheck.Equal(t, "active", state(kept))
	done, _ := phone.answer(asked.ID, body(hash))
	phone.want(done, http.StatusOK, "")
	mcpCheck.Equal(t, "trashed", state(kept))

	// 移除电脑建出的整组清除卡：带有效票和算对的摘要也不能在应用里同意，票不核销。
	members := []SessionArchive{archive(), archive()}
	tx, err := pg.db.BeginTx(ctx, nil)
	mcpCheck.NoError(t, err)
	mcpCheck.NoError(t, storageFileLock(ctx, tx, "user-alice"))
	var tickets []storageCleanup
	for _, row := range members {
		got, err := a.storage.previewStorageTx(ctx, tx, "user-alice", "user", "user-alice", "purge", []storageSelection{{Kind: "archive", ID: row.ID}}, false)
		mcpCheck.NoError(t, err)
		tickets = append(tickets, got)
	}
	mcpCheck.NoError(t, storageGroupPreviewsTx(ctx, tx, "user-alice", tickets))
	mcpCheck.NoError(t, tx.Commit())
	group, err := a.storage.getStorageCleanup(ctx, "user-alice", tickets[0].ID)
	mcpCheck.NoError(t, err)
	refused, unspent := phone.answer(group.ID, fmt.Sprintf(`{"answer":"confirm","idempotencyKey":"card-group","previewHash":%q}`, storageAppDigest(group.Hash, false)))
	phone.want(refused, http.StatusServiceUnavailable, "feature_unavailable")
	mcpCheck.Equal(t, "active", state(members[0]))
	mcpCheck.Equal(t, "active", state(members[1]))
	mcpCheck.NoError(t, a.sessionCommands.consumeConfirm(ctx, "user-alice", unspent))

	// 选择项超过卡片上限：卡上和答复按同一份全量查引用。
	var many []storageSelection
	for range storageCardMax + 1 {
		many = append(many, storageSelection{Kind: "archive", ID: archive().ID})
	}
	large, err := a.storage.previewStorage(ctx, "user-alice", "agent", "agent-fixture", "purge", many, false)
	mcpCheck.NoError(t, err)
	a.storage.externalRefs = func(_ context.Context, _ string, items []storageSelection) (map[string][]storageFileRef, bool) {
		return nil, len(items) > 0
	}
	accepted, _ := phone.answer(large.ID, fmt.Sprintf(`{"answer":"confirm","idempotencyKey":"card-large","previewHash":%q,"acknowledgeReferences":true}`, phone.hash(large.ID)))
	phone.want(accepted, http.StatusOK, "")
	a.storage.externalRefs = nil

	// 外部引用查得到与查不到的翻转：卡上写的、摘要绑的、执行时认的是同一份。
	refsDown := false
	a.storage.externalRefs = func(context.Context, string, []storageSelection) (map[string][]storageFileRef, bool) {
		return nil, refsDown
	}
	purge := func(row SessionArchive, unknown bool) storageCleanup {
		t.Helper()
		got, err := a.storage.previewStorage(ctx, "user-alice", "agent", "agent-fixture", "purge", []storageSelection{{Kind: "archive", ID: row.ID}}, unknown)
		mcpCheck.NoError(t, err)
		return got
	}
	confirm := func(hash string, ack bool) string {
		return fmt.Sprintf(`{"answer":"confirm","idempotencyKey":"card-purge","previewHash":%q,"acknowledgeReferences":%t}`, hash, ack)
	}

	// 建单时查不到、后来查得到：卡上仍写查不到，带「我知道」办得成。
	before := purge(archive(), true)
	card := phone.send(http.MethodGet, "/v1/decisions/"+before.ID+"?caps=device_confirm.v1", "", "")
	phone.want(card, http.StatusOK, `"externalRefsUnknown":true`)
	known, _ := phone.answer(before.ID, confirm(phone.hash(before.ID), true))
	phone.want(known, http.StatusOK, "")

	// 看卡时查得到、提交时查不到：回现状和新摘要，票没有核销。
	after := purge(archive(), false)
	seen := phone.hash(after.ID)
	refsDown = true
	lost, ticketID := phone.answer(after.ID, confirm(seen, false))
	phone.want(lost, http.StatusConflict, "preview_stale")
	mcpCheck.True(t, phone.hash(after.ID) != seen, "digest unchanged")
	refsDown = false
	phone.want(phone.send(http.MethodPost, "/v1/decisions/"+after.ID+"/answer", confirm(seen, false), ticketID), http.StatusOK, "")
}
