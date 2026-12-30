package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/lumenlanai/kite/wire"
)

func installAppEventFixture(t *testing.T, app *App, router *gin.Engine, name, permissions string) string {
	t.Helper()
	origin := serveAddonFixture(t, app, "1.0.0", `,"description":{"en":"Events","zh":"事件"}`, nil, addonFixtureOptions{
		name: name, prefix: name, protocol: "1.6", servers: `{}`, tools: `{}`,
		views: map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte("<!doctype html>")},
		app: `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"主页","en":"Main"}}],
			"entry":"main","uses":["kite:kite_get_plugin"],"permissions":` + permissions + `}`,
		assets: map[string][]byte{"skills/" + name + "/SKILL.md": []byte("# Events")},
	})
	return installAddonFixture(t, app, router, "alice", previewAddonFixture(t, router, origin, name)).InstallID
}

func setAppEventPermission(t *testing.T, router *gin.Engine, installID, permission, choice string) {
	t.Helper()
	reply := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/plugins/"+installID+":set-permissions",
		gin.H{"choices": map[string]string{permission: choice}})
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
}

func setAppEventState(t *testing.T, router *gin.Engine, installID, state string) {
	t.Helper()
	reply := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/plugins/"+installID+":set-state",
		gin.H{"state": state})
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
}

func revokeAppEventRelease(t *testing.T, app *App, installID string) {
	t.Helper()
	install, err := app.addons.getInstall(t.Context(), installID)
	mcpCheck.NoError(t, err)
	mcpCheck.NoError(t, app.addons.putRevocation(t.Context(), addonRevocation{
		Name: install.Name, Version: install.Version, SeenAtMS: mcpNow(),
	}))
	t.Cleanup(func() {
		_, _ = app.addons.db.Exec("DELETE FROM addon_revocations WHERE name=? AND version=?", install.Name, install.Version)
	})
}

func revokeAppEventInstall(t *testing.T, app *App, installID string) {
	t.Helper()
	_, err := app.addons.db.ExecContext(t.Context(), "UPDATE addon_installs SET state='revoked' WHERE id=?", installID)
	mcpCheck.NoError(t, err)
}

func disableAppEventService(t *testing.T, app *App, installID string) {
	t.Helper()
	_, err := app.addons.db.ExecContext(t.Context(), "UPDATE mcp_services SET state='disabled' WHERE addon_install_id=?", installID)
	mcpCheck.NoError(t, err)
}

func dialAppEventWS(t *testing.T, server *httptest.Server, token string, caps ...string) *daemonFrameLog {
	t.Helper()
	q := url.Values{}
	q.Set("token", token)
	if len(caps) > 0 {
		q.Set("caps", strings.Join(caps, ","))
	}
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/web/connect?"+q.Encode(), nil)
	mcpCheck.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })
	return startDaemonFrameLog(ws)
}

func waitAppEventWS(t *testing.T, app *App, owner string, cap bool) {
	t.Helper()
	srvTestEventually(t, func() bool {
		for _, c := range app.hub.snapshotWebs() {
			if c.actor == owner && c.appEventsCap == cap {
				return true
			}
		}
		return false
	}, 3*time.Second, "web connection was not registered")
}

func waitAppNews(t *testing.T, app *App) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		app.appNews.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("app news senders did not finish")
	}
}

func appEventFramesOf(l *daemonFrameLog) []wire.AppEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []wire.AppEvent
	for _, f := range l.frames {
		if f.Type != wire.TypeAppEvent {
			continue
		}
		var event wire.AppEvent
		if f.Decode(&event) == nil {
			out = append(out, event)
		}
	}
	return out
}

func expectAppEvent(t *testing.T, app *App, log *daemonFrameLog, topic, id string, installs []string) wire.Frame {
	t.Helper()
	app.announceAppEvent("user-alice", topic, id)
	frame := log.wait(t, func(f wire.Frame) bool {
		if f.Type != wire.TypeAppEvent {
			return false
		}
		var event wire.AppEvent
		return f.Decode(&event) == nil && event.Topic == topic && event.ID == id
	}, 5*time.Second)
	var event wire.AppEvent
	mcpCheck.NoError(t, frame.Decode(&event))
	mcpCheck.Equal(t, topic, event.Topic)
	mcpCheck.Equal(t, id, event.ID)
	mcpCheck.ElementsMatch(t, installs, event.Installs)
	mcpCheck.False(t, event.Missed)
	waitAppNews(t, app)
	return frame
}

func TestAppEventReachesAllowedApps(t *testing.T) {
	app, router, _ := setupMCP(t)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	a := installAppEventFixture(t, app, router, "eventa", `["debug_manage"]`)
	b := installAppEventFixture(t, app, router, "eventb", `["debug_manage","container_manage","action_manage","action_insights"]`)
	_ = installAppEventFixture(t, app, router, "eventc", `["debug_manage"]`) // never allowed
	disabled := installAppEventFixture(t, app, router, "eventd", `["debug_manage"]`)
	versionRevoked := installAppEventFixture(t, app, router, "evente", `["debug_manage"]`)
	installRevoked := installAppEventFixture(t, app, router, "eventf", `["debug_manage"]`)
	serviceDisabled := installAppEventFixture(t, app, router, "eventg", `["debug_manage"]`)
	for _, choice := range []struct{ id, permission string }{
		{a, "debug_manage"}, {b, "debug_manage"}, {b, "container_manage"}, {b, "action_manage"}, {b, "action_insights"},
		{disabled, "debug_manage"}, {versionRevoked, "debug_manage"}, {installRevoked, "debug_manage"}, {serviceDisabled, "debug_manage"},
	} {
		setAppEventPermission(t, router, choice.id, choice.permission, "allow")
	}
	setAppEventState(t, router, disabled, "disabled")
	revokeAppEventRelease(t, app, versionRevoked)
	revokeAppEventInstall(t, app, installRevoked)
	disableAppEventService(t, app, serviceDisabled)
	alice := dialAppEventWS(t, server, "alice", wire.CapAppEventsV1)
	aliceOld := dialAppEventWS(t, server, "alice")
	bob := dialAppEventWS(t, server, "bob", wire.CapAppEventsV1)
	waitAppEventWS(t, app, "user-alice", true)
	waitAppEventWS(t, app, "user-alice", false)
	waitAppEventWS(t, app, "user-bob", true)

	// Every topic maps to its permissions; only active, enabled, unrevoked
	// installs with a live grant are named.
	debugFrame := expectAppEvent(t, app, alice, "debug", "t-1", []string{a, b})
	var raw map[string]json.RawMessage
	mcpCheck.NoError(t, json.Unmarshal(debugFrame.Payload, &raw))
	allowed := map[string]bool{"topic": true, "id": true, "installs": true, "missed": true}
	for key := range raw {
		mcpCheck.True(t, allowed[key], key)
	}
	mcpCheck.Len(t, raw, 3)
	mcpCheck.False(t, strings.Contains(string(debugFrame.Payload), "title"))
	expectAppEvent(t, app, alice, "container", "c-1", []string{b})
	expectAppEvent(t, app, alice, "action", "a-1", []string{b})
	expectAppEvent(t, app, alice, "decision", "d-1", []string{b})
	expectAppEvent(t, app, alice, "fleet", "m-1", []string{a, b})

	// The missed frame uses the same filter and carries the dropped topic.
	app.publishAppEventMissed(t.Context(), "user-alice", "debug")
	missedFrame := alice.wait(t, func(f wire.Frame) bool {
		if f.Type != wire.TypeAppEvent {
			return false
		}
		var event wire.AppEvent
		return f.Decode(&event) == nil && event.Missed
	}, 5*time.Second)
	var missed wire.AppEvent
	mcpCheck.NoError(t, missedFrame.Decode(&missed))
	mcpCheck.Equal(t, "debug", missed.Topic)
	mcpCheck.ElementsMatch(t, []string{a, b}, missed.Installs)
	var missedRaw map[string]json.RawMessage
	mcpCheck.NoError(t, json.Unmarshal(missedFrame.Payload, &missedRaw))
	mcpCheck.Len(t, missedRaw, 3)
	for key := range missedRaw {
		mcpCheck.True(t, allowed[key], key)
	}
	mcpCheck.Equal(t, `"debug"`, string(missedRaw["topic"]))

	// Another member and a connection that did not declare the capability get nothing.
	time.Sleep(100 * time.Millisecond)
	mcpCheck.Len(t, appEventFramesOf(bob), 0)
	mcpCheck.Len(t, appEventFramesOf(aliceOld), 0)

	// Taking the permission back removes the install from the very next event
	// and from missed.
	setAppEventPermission(t, router, a, "debug_manage", "deny")
	expectAppEvent(t, app, alice, "debug", "t-2", []string{b})
	app.publishAppEventMissed(t.Context(), "user-alice", "debug")
	missedAgain := alice.wait(t, func(f wire.Frame) bool {
		if f.Type != wire.TypeAppEvent {
			return false
		}
		var event wire.AppEvent
		return f.Decode(&event) == nil && event.Missed
	}, 5*time.Second)
	var missed2 wire.AppEvent
	mcpCheck.NoError(t, missedAgain.Decode(&missed2))
	mcpCheck.Equal(t, "debug", missed2.Topic)
	mcpCheck.Equal(t, []string{b}, missed2.Installs)
	mcpCheck.Len(t, appEventFramesOf(bob), 0)
	mcpCheck.Len(t, appEventFramesOf(aliceOld), 0)
}

func TestAppEventOverflowAsksForReload(t *testing.T) {
	app, router, _ := setupMCP(t)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	install := installAppEventFixture(t, app, router, "evento", `["debug_manage"]`)
	disabled := installAppEventFixture(t, app, router, "eventp", `["debug_manage"]`)
	versionRevoked := installAppEventFixture(t, app, router, "eventq", `["debug_manage"]`)
	for _, id := range []string{install, disabled, versionRevoked} {
		setAppEventPermission(t, router, id, "debug_manage", "allow")
	}
	setAppEventState(t, router, disabled, "disabled")
	revokeAppEventRelease(t, app, versionRevoked)

	ctx, cancel := context.WithCancel(context.Background())
	app.backgroundCtx = ctx
	t.Cleanup(cancel)
	log := dialAppEventWS(t, server, "alice", wire.CapAppEventsV1)
	waitAppEventWS(t, app, "user-alice", true)

	// Keep senders occupied so announces only touch the queue.
	n := &app.appNews
	startSender := func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.senders < appNewsSenders {
			n.senders++
			n.wg.Go(func() { app.sendAppNews(app.backgroundParent()) })
		}
	}
	n.mu.Lock()
	n.senders = appNewsSenders
	n.mu.Unlock()

	// The same owner + topic + id merges while queued.
	for i := 0; i < 3; i++ {
		app.announceAppEvent("user-alice", "debug", "same")
	}
	n.mu.Lock()
	mcpCheck.Equal(t, 1, len(n.queue))
	mcpCheck.Equal(t, 1, len(n.items))
	n.senders = 0
	n.mu.Unlock()
	startSender()
	frame := log.wait(t, func(f wire.Frame) bool {
		if f.Type != wire.TypeAppEvent {
			return false
		}
		var event wire.AppEvent
		return f.Decode(&event) == nil && event.Topic == "debug" && event.ID == "same"
	}, 5*time.Second)
	var one wire.AppEvent
	mcpCheck.NoError(t, frame.Decode(&one))
	mcpCheck.Equal(t, []string{install}, one.Installs)
	mcpCheck.False(t, one.Missed)
	waitAppNews(t, app)
	time.Sleep(50 * time.Millisecond)
	mcpCheck.Len(t, appEventFramesOf(log), 0)

	// More distinct keys than the queue holds drop the last one and mark the
	// owner as missed instead of growing without bound.
	n.mu.Lock()
	n.senders = appNewsSenders
	n.mu.Unlock()
	for i := 0; i < appNewsQueueLimit+1; i++ {
		app.announceAppEvent("user-alice", "debug", fmt.Sprintf("many-%d", i))
	}
	n.mu.Lock()
	mcpCheck.Equal(t, appNewsQueueLimit, len(n.queue))
	mcpCheck.Equal(t, "debug", n.missed["user-alice"])
	n.senders = 0
	n.mu.Unlock()
	startSender()
	missedFrame := log.wait(t, func(f wire.Frame) bool {
		if f.Type != wire.TypeAppEvent {
			return false
		}
		var event wire.AppEvent
		return f.Decode(&event) == nil && event.Missed
	}, 5*time.Second)
	var missed wire.AppEvent
	mcpCheck.NoError(t, missedFrame.Decode(&missed))
	mcpCheck.True(t, missed.Missed)
	mcpCheck.Equal(t, "debug", missed.Topic)
	mcpCheck.Equal(t, []string{install}, missed.Installs)
	var missedRaw map[string]json.RawMessage
	mcpCheck.NoError(t, json.Unmarshal(missedFrame.Payload, &missedRaw))
	mcpCheck.Equal(t, `"debug"`, string(missedRaw["topic"]))
	mcpCheck.Len(t, missedRaw, 3)
	cancel()
	waitAppNews(t, app)
}
