package relay

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func uiPrefsLocaleRouter(a *App, owner string) *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("identity", Identity{Actor: owner, Kind: credentialWeb})
		c.Set("actor", owner)
		c.Next()
	})
	r.GET("/v1/me/ui-prefs", a.getUIPrefs)
	r.PUT("/v1/me/ui-prefs", a.putUIPrefs)
	return r
}

func uiPrefsLocaleCall(t *testing.T, r *gin.Engine, method, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, "/v1/me/ui-prefs", strings.NewReader(body)))
	return w
}

// TestUIPrefsLocaleSnapshotsIntoNewSessions 覆盖 DI-1 / DI-2。
func TestUIPrefsLocaleSnapshotsIntoNewSessions(t *testing.T) {
	run := func(t *testing.T, app *App) {
		const owner = "u-xkg-di-locale"
		r := uiPrefsLocaleRouter(app, owner)
		decode := func(w *httptest.ResponseRecorder) uiPrefs {
			var got uiPrefs
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			return got
		}
		w := uiPrefsLocaleCall(t, r, http.MethodPut, `{"locale":"en","expectedRevision":0,"idempotencyKey":"di-locale-1"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("put locale en: %d %s", w.Code, w.Body.String())
		}
		if got := decode(w); got.Locale == nil || *got.Locale != "en" || got.Revision != 1 {
			t.Fatalf("put locale en -> %+v，要 locale=en、revision=1", got)
		}
		// 同键重放不再加版本。
		w = uiPrefsLocaleCall(t, r, http.MethodPut, `{"locale":"en","expectedRevision":1,"idempotencyKey":"di-locale-1"}`)
		if got := decode(w); w.Code != http.StatusOK || got.Revision != 1 {
			t.Fatalf("同键重放不该加版本：%d %+v", w.Code, got)
		}
		// 非法语言：400 ui_prefs_locale_invalid，且不写。
		w = uiPrefsLocaleCall(t, r, http.MethodPut, `{"locale":"fr","expectedRevision":1,"idempotencyKey":"di-locale-bad"}`)
		var code struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &code)
		if w.Code != http.StatusBadRequest || code.Error != errUIPrefsLocaleInvalid {
			t.Fatalf("非法 locale 要 400 %s，拿到 %d %q", errUIPrefsLocaleInvalid, w.Code, code.Error)
		}
		start := func(sid string) {
			if err := app.sessions.Start(wire.SessionStarted{SessionID: sid, MachineID: "m-di-locale", Agent: "claude", Vendor: "claude-code", StartedBy: owner}); err != nil {
				t.Fatal(err)
			}
		}
		start("s_di_locale_a")
		if s, _ := app.sessions.Get("s_di_locale_a"); s.AgentLocale != "en" {
			t.Fatalf("新会话要记下 en，拿到 %q", s.AgentLocale)
		}
		// 改回 zh：已有会话不变、新会话用新值、续接不变。
		w = uiPrefsLocaleCall(t, r, http.MethodPut, `{"locale":"zh","expectedRevision":1,"idempotencyKey":"di-locale-2"}`)
		if got := decode(w); w.Code != http.StatusOK || got.Locale == nil || *got.Locale != "zh" || got.Revision != 2 {
			t.Fatalf("put locale zh -> %d %+v", w.Code, got)
		}
		if s, _ := app.sessions.Get("s_di_locale_a"); s.AgentLocale != "en" {
			t.Fatalf("改账号语言不该影响已有会话，现在是 %q", s.AgentLocale)
		}
		start("s_di_locale_b")
		if s, _ := app.sessions.Get("s_di_locale_b"); s.AgentLocale != "zh" {
			t.Fatalf("新会话要用新值 zh，拿到 %q", s.AgentLocale)
		}
		start("s_di_locale_a")
		if s, _ := app.sessions.Get("s_di_locale_a"); s.AgentLocale != "en" {
			t.Fatalf("续接要保留原语言 en，拿到 %q", s.AgentLocale)
		}
	}
	t.Run("memory", func(t *testing.T) { run(t, newTestApp()) })
	t.Run("mysql", func(t *testing.T) {
		_ = mysqlDSN(t) // 没库就跳过；有库时先核版本
		pg, ctx := historyTestMySQL(t)
		const owner = "u-xkg-di-locale"
		if _, err := pg.db.ExecContext(ctx, `DELETE FROM account_ui_prefs WHERE owner=?`, owner); err != nil {
			t.Fatal(err)
		}
		app := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{DB: pg, Repo: NewMysqlSessionRepo(pg)})
		run(t, app)
		var agentLocale, locale string
		if err := pg.db.QueryRowContext(ctx, `SELECT agent_locale FROM sessions WHERE id=?`, "s_di_locale_a").Scan(&agentLocale); err != nil {
			t.Fatal(err)
		}
		if err := pg.db.QueryRowContext(ctx, `SELECT locale FROM account_ui_prefs WHERE owner=?`, owner).Scan(&locale); err != nil {
			t.Fatal(err)
		}
		if agentLocale != "en" || locale != "zh" {
			t.Fatalf("落库值不对：sessions.agent_locale=%q account_ui_prefs.locale=%q", agentLocale, locale)
		}
	})
}

// The focus contract uses production-version MySQL through the shared database entry.
func TestUIPrefsFocusSharedBetweenWebAndAgent(t *testing.T) {
	_ = mysqlDSN(t)
	pg, ctx := historyTestMySQL(t)
	const owner = "u-focus-contract"
	if _, err := pg.db.ExecContext(ctx, `DELETE FROM account_ui_prefs WHERE owner=?`, owner); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.db.ExecContext(ctx, `DELETE FROM account_ui_prefs WHERE owner=?`, owner) })
	app := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{DB: pg, Repo: NewMysqlSessionRepo(pg)})
	router := uiPrefsLocaleRouter(app, owner)
	read := func() uiPrefs {
		t.Helper()
		got, err := app.agentGetUIPreferences(ctx, agentCredential{ID: "focus-agent", Owner: owner}, json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		return got.(uiPrefs)
	}
	if got := read(); got.Focus != nil || got.Revision != 0 {
		t.Fatalf("new account: %+v", got)
	}
	w := uiPrefsLocaleCall(t, router, http.MethodPut, `{"focus":"creator","uiMode":"easy","expectedRevision":0,"idempotencyKey":"focus-web"}`)
	if got := read(); w.Code != 200 || uiPrefsValue(got.Focus) != "creator" || uiPrefsValue(got.UIMode) != "easy" || got.SetBy != "user" || got.Revision != 1 {
		t.Fatalf("web -> agent: %d %s %+v", w.Code, w.Body.String(), got)
	}
	raw := json.RawMessage(`{"focus":"developer","expectedRevision":1,"idempotencyKey":"focus-agent"}`)
	for i := 0; i < 2; i++ {
		out, err := app.agentSetUIPreferences(ctx, agentCredential{ID: "focus-agent", Owner: owner}, raw)
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 && out.(map[string]any)["replayed"] != true {
			t.Fatalf("replay: %v", out)
		}
	}
	w = uiPrefsLocaleCall(t, router, http.MethodGet, "")
	var got uiPrefs
	if json.Unmarshal(w.Body.Bytes(), &got) != nil || w.Code != 200 || uiPrefsValue(got.Focus) != "developer" || uiPrefsValue(got.UIMode) != "easy" || got.SetBy != "agent" || got.Revision != 2 {
		t.Fatalf("agent -> web: %d %s", w.Code, w.Body.String())
	}
	w = uiPrefsLocaleCall(t, router, http.MethodPut, `{"focus":"creator","expectedRevision":1,"idempotencyKey":"focus-stale"}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "ui_prefs_conflict") {
		t.Fatalf("CAS: %d %s", w.Code, w.Body.String())
	}
	var focus, by string
	if err := pg.db.QueryRowContext(ctx, `SELECT focus,updated_by FROM account_ui_prefs WHERE owner=?`, owner).Scan(&focus, &by); err != nil || focus != "developer" || by != "agent:focus-agent" {
		t.Fatalf("persisted: %q %q %v", focus, by, err)
	}
	for _, focus := range []string{"", "designer"} {
		body, _ := json.Marshal(map[string]any{"focus": focus, "expectedRevision": 2, "idempotencyKey": "focus-invalid-" + focus})
		w = uiPrefsLocaleCall(t, router, http.MethodPut, string(body))
		if w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_arguments") || read().Revision != 2 {
			t.Fatalf("invalid focus %q: %d %s", focus, w.Code, w.Body.String())
		}
	}
	seedOwnedMachine(app, owner, "m-prefs-own", "")
	seedOwnedMachine(app, "other-prefs-owner", "m-prefs-foreign", "")
	w = uiPrefsLocaleCall(t, router, http.MethodPut, `{"createRunOn":"m-prefs-own","createOwnAsk":"later","expectedRevision":2,"idempotencyKey":"creator-own-prefs"}`)
	if got := read(); w.Code != 200 || uiPrefsValue(got.CreateRunOn) != "m-prefs-own" || uiPrefsValue(got.CreateOwnAsk) != "later" || got.Revision != 3 {
		t.Fatalf("creator web -> MCP: %d %s %+v", w.Code, w.Body.String(), got)
	}
	for _, body := range []string{`{"createRunOn":"m-prefs-foreign","expectedRevision":3,"idempotencyKey":"foreign"}`, `{"createOwnAsk":"never","expectedRevision":3,"idempotencyKey":"invalid-ask"}`} {
		if rec := uiPrefsLocaleCall(t, router, http.MethodPut, body); rec.Code != 400 || !strings.Contains(rec.Body.String(), "ui_prefs_invalid") {
			t.Fatalf("creator invalid: %d %s", rec.Code, rec.Body.String())
		}
	}
	_, err := app.agentSetUIPreferences(ctx, agentCredential{ID: "focus-agent", Owner: owner}, json.RawMessage(`{"createRunOn":"cloud","createOwnAsk":"yes","expectedRevision":3,"idempotencyKey":"creator-agent-prefs"}`))
	if err != nil {
		t.Fatal(err)
	}
	w = uiPrefsLocaleCall(t, router, http.MethodGet, "")
	if json.Unmarshal(w.Body.Bytes(), &got) != nil || uiPrefsValue(got.CreateRunOn) != "cloud" || uiPrefsValue(got.CreateOwnAsk) != "yes" || got.Revision != 4 {
		t.Fatalf("creator MCP -> web: %s", w.Body.String())
	}
	var runOn, ask string
	if err = pg.db.QueryRowContext(ctx, `SELECT create_run_on,create_own_ask FROM account_ui_prefs WHERE owner=?`, owner).Scan(&runOn, &ask); err != nil || runOn != "cloud" || ask != "yes" {
		t.Fatalf("creator persisted: %q %q %v", runOn, ask, err)
	}

	cur := read()
	navBody, err := json.Marshal(map[string]any{"appNav": map[string]any{"order": []string{"ops"}, "hidden": []string{"cal"}, "home": "ops"},
		"expectedRevision": cur.Revision, "idempotencyKey": "appnav-agent"})
	mcpCheck.NoError(t, err)
	_, err = app.agentSetUIPreferences(ctx, agentCredential{ID: "focus-agent", Owner: owner}, navBody)
	mcpCheck.NoError(t, err)
	gotNav := read()
	if gotNav.Revision != cur.Revision+1 || gotNav.SetBy != "agent" || gotNav.AppNav == nil ||
		!slices.Equal(gotNav.AppNav.Order, []string{"ops"}) || !slices.Equal(gotNav.AppNav.Hidden, []string{"cal"}) || gotNav.AppNav.Home != "ops" {
		t.Fatalf("agent appNav: %+v", gotNav)
	}
	w = uiPrefsLocaleCall(t, router, http.MethodGet, "")
	var webNav uiPrefs
	if json.Unmarshal(w.Body.Bytes(), &webNav) != nil || w.Code != 200 || webNav.Revision != gotNav.Revision ||
		webNav.AppNav == nil || webNav.AppNav.Home != "ops" {
		t.Fatalf("appNav shared web: %d %s", w.Code, w.Body.String())
	}
	tooMany := make([]string, 65)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("app-%02d", i)
	}
	for _, nav := range []any{
		map[string]any{"order": []string{}, "hidden": []string{}, "home": "Bad Name"},
		map[string]any{"order": tooMany, "hidden": []string{}, "home": ""},
	} {
		raw, _ := json.Marshal(map[string]any{"appNav": nav, "expectedRevision": gotNav.Revision, "idempotencyKey": fmt.Sprintf("appnav-invalid-%d", len(tooMany))})
		if _, err := app.agentSetUIPreferences(ctx, agentCredential{ID: "focus-agent", Owner: owner}, raw); err == nil {
			t.Fatalf("invalid appNav accepted: %v", nav)
		}
	}
	if after := read(); after.Revision != gotNav.Revision || after.AppNav == nil || after.AppNav.Home != "ops" {
		t.Fatalf("invalid appNav changed state: %+v", after)
	}

}
