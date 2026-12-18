package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	kitdigest "github.com/lumenlanai/kite/kit/digest"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

type reviewTestStore struct{ archiveStore }

func (s reviewTestStore) Head(ctx context.Context, key string) (storageHead, error) {
	return s.archiveStore.(storageHeadStore).Head(ctx, key)
}
func (s reviewTestStore) URL(_ context.Context, key string) (string, error) {
	return "https://objects.invalid/" + key, nil
}
func (s reviewTestStore) SignPut(_ context.Context, key, _ string, _ bool) (string, error) {
	return "https://objects.invalid/put/" + key, nil
}

type reviewFixture struct {
	a            *App
	dc           *wsConn
	clock, calls atomic.Int64
	fail         atomic.Bool
	rendered     chan struct{}
}

func newReviewFixture(t *testing.T) *reviewFixture {
	t.Helper()
	f := &reviewFixture{a: newTestApp(), rendered: make(chan struct{}, 64)}
	f.clock.Store(time.Now().UTC().UnixNano())
	f.a.viewReviews.now = func() time.Time { return time.Unix(0, f.clock.Load()).UTC() }
	f.a.views.(*memAgentViewStore).now = f.a.viewReviews.now
	f.dc = seedOwnedMachine(f.a, "userA", "m1", "")
	f.dc.debugTunnelCap = true
	seedTUISession(t, f.a, "m1", "s_review", "claude-code")
	store := reviewTestStore{&localArchiveStore{base: t.TempDir()}}
	f.a.archiveStore = store
	f.a.viewReviews.shot.store = store
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		var p struct {
			Origin string
			Paths  []string
			Spec   wire.ReviewShotsSpec
			Proxy  struct{ Server, Username, Password string }
		}
		if e := json.NewDecoder(r.Body).Decode(&p); e != nil {
			t.Error(e)
			w.WriteHeader(400)
			return
		}
		if p.Origin != "http://127.0.0.1:5173" || !strings.HasPrefix(p.Proxy.Username, "cap_") || p.Proxy.Password == "" {
			t.Error("missing round-bound proxy grant")
		}
		shots := []map[string]any{}
		for _, path := range p.Paths {
			for _, vp := range p.Spec.Viewports {
				sh := map[string]any{"path": path, "viewport": vp, "state": "failed", "code": "port_closed"}
				if !f.fail.Load() {
					width := 1440
					dpr := 1
					if vp == "mobile" {
						width = 780
						dpr = 2
					}
					var b, thumb bytes.Buffer
					_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, width, 200)))
					_ = jpeg.Encode(&thumb, image.NewRGBA(image.Rect(0, 0, 360, 60)), nil)
					sh = map[string]any{"path": path, "viewport": vp, "state": "ok", "httpStatus": 200, "width": width, "height": 200, "cssWidth": width / dpr, "dpr": dpr, "mime": "image/png", "data": base64.StdEncoding.EncodeToString(b.Bytes()), "thumbData": base64.StdEncoding.EncodeToString(thumb.Bytes())}
				}
				shots = append(shots, sh)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"shots": shots})
		f.rendered <- struct{}{}
	}))
	t.Cleanup(server.Close)
	f.a.cfg.ShotURL = server.URL
	f.a.cfg.ShotProxyListen = "relay:4082"
	f.a.viewReviews.shot.url = server.URL
	f.a.viewReviews.shot.proxyAddress = "relay:4082"
	return f
}
func (f *reviewFixture) ask(t *testing.T, n int) wire.DebugTunnelRequestResult {
	t.Helper()
	items := []wire.ReviewFocusItem{}
	for i := 0; i < n; i++ {
		items = append(items, wire.ReviewFocusItem{Text: fmt.Sprintf("评审第 %d 处", i+1), Path: fmt.Sprintf("/page/%d", i)})
	}
	req := wire.DebugTunnelRequest{ReqID: fmt.Sprintf("req-%d", f.clock.Load()), SessionID: "s_review", Port: 5173, Title: "中文页面评审", Shots: &wire.ReviewShotsSpec{Viewports: []string{"mobile", "desktop"}}}
	if n > 0 {
		req.ReviewFocus = &wire.ReviewFocus{Items: items}
	}
	frame := mustFrame(t, wire.TypeDebugTunnelRequest, req)
	f.a.handleDebugTunnelRequest("m1", frame)
	timeout := time.NewTimer(10 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case msg := <-f.dc.send:
			if msg.json.Type == wire.TypeDebugTunnelRequestResult {
				var out wire.DebugTunnelRequestResult
				if e := msg.json.Decode(&out); e != nil {
					t.Fatal(e)
				}
				return out
			}
		case <-timeout.C:
			t.Fatal("no request result frame")
			return wire.DebugTunnelRequestResult{}
		}
	}
}
func (f *reviewFixture) router(id Identity) *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("identity", id)
		c.Set("actor", id.Actor)
		c.Next()
	})
	r.GET("/v1/decisions", f.a.getDecisions)
	r.GET("/v1/decisions/:id/review", f.a.getViewReview)
	r.PUT("/v1/decisions/:id/review/draft", f.a.putViewReviewDraft)
	r.POST("/v1/decisions/:id/review/uploads", f.a.postViewReviewUploads)
	r.POST("/v1/decisions/:id/review/submit", f.a.postViewReviewSubmit)
	r.POST("/v1/decisions/:id/review/capture", f.a.postViewReviewCapture)
	return r
}
func reviewAppIdentity() Identity {
	return Identity{Actor: "userA", Kind: credentialWeb}
}
func (f *reviewFixture) capture(t *testing.T, id, key string, force bool) *httptest.ResponseRecorder {
	t.Helper()
	w := lifecycleRequest(f.router(reviewAppIdentity()), "POST", "/v1/decisions/"+id+"/review/capture", map[string]any{"idempotencyKey": key, "force": force})
	if w.Code != 200 {
		t.Fatalf("capture %d %s", w.Code, w.Body.String())
	}
	return w
}
func (f *reviewFixture) wait(t *testing.T, id string) reviewRecord {
	t.Helper()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		r, ok, e := f.a.viewReviews.store.get(context.Background(), "userA", id)
		_, busy := f.a.viewReviews.owners.Load("userA")
		if e == nil && ok && r.Attempt != nil && r.Attempt.State != "capturing" && !busy {
			return r
		}
		select {
		case <-timer.C:
			t.Fatalf("capture did not finish: %+v %v", r, e)
			return r
		case <-tick.C:
		}
	}
}
func reviewEvents(t *testing.T, a *App, kind string) int {
	t.Helper()
	events, e := a.agentEvents.ListAgentEvents(context.Background(), "userA", 0, 1000)
	if e != nil {
		t.Fatal(e)
	}
	n := 0
	for _, ev := range events {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}
func TestReviewShotsCaptureOnlyWhenUserOpens(t *testing.T) {
	f := newReviewFixture(t)
	res := f.ask(t, 8)
	if res.Shots == nil || res.Shots.State != "awaiting_open" || res.Shots.Items != 8 || res.Shots.Planned != 16 || f.calls.Load() != 0 {
		t.Fatalf("request %+v, calls %d", res, f.calls.Load())
	}
	f.ask(t, 8)
	notifications, e := f.a.notifyStore.(*notify.MemStore).ListByTypeSince(context.Background(), "userA", notify.TypeDecisionRequested, time.Time{}, 100)
	if e != nil || len(notifications) != 1 {
		t.Fatalf("notification count %d %v", len(notifications), e)
	}
	if got := reviewEvents(t, f.a, sessiontools.EventDecisionRequested); got != 1 {
		t.Fatalf("notifications %d", got)
	}
	f.capture(t, res.DecisionID, "open-1", false)
	ready := f.wait(t, res.DecisionID)
	if ready.State != "ready" || len(ready.Shots) != 16 {
		t.Fatalf("ready %+v", ready)
	}
	f.clock.Add(int64(9 * time.Minute))
	f.capture(t, res.DecisionID, "open-2", false)
	if f.calls.Load() != 1 {
		t.Fatal("fresh capture not reused")
	}
	f.clock.Add(int64(2 * time.Minute))
	f.capture(t, res.DecisionID, "open-3", false)
	f.wait(t, res.DecisionID)
	if f.calls.Load() != 2 {
		t.Fatal("aged capture not refreshed")
	}
	f.clock.Add(int64(time.Minute))
	f.fail.Store(true)
	f.capture(t, res.DecisionID, "open-fail", true)
	failed := f.wait(t, res.DecisionID)
	if failed.State != "ready" || failed.Round != 2 || failed.Attempt.State != "failed" || failed.Attempt.Code != "port_closed" {
		t.Fatalf("lost old images %+v", failed)
	}
	f.a.hub.removeDaemon("m1", f.dc)
	f.clock.Add(int64(time.Minute))
	w := f.capture(t, res.DecisionID, "offline", true)
	var summary decisionViewReview
	_ = json.Unmarshal(w.Body.Bytes(), &summary)
	if summary.Attempt.State != "blocked" || summary.Attempt.Code != "machine_offline" || f.calls.Load() != 3 {
		t.Fatalf("offline %+v", summary)
	}
	count := reviewEvents(t, f.a, sessiontools.EventReviewShots)
	f.clock.Add(int64(time.Minute))
	f.capture(t, res.DecisionID, "offline-again", true)
	if reviewEvents(t, f.a, sessiontools.EventReviewShots) != count {
		t.Fatal("duplicate blocked event")
	}
	if count != 4 {
		t.Fatalf("capture events %d", count)
	}
	f.a.hub.addDaemon("m1", f.dc)
	f.a.cfg.ShotURL = ""
	old := f.ask(t, 1)
	if old.Shots.State != "unsupported" || old.Shots.Code != "capture_unavailable" {
		t.Fatalf("unsupported %+v", old.Shots)
	}
}
func TestCaptureProxyOnlyReachesTheRecordPort(t *testing.T) {
	var opens atomic.Int64
	meter := NewTrafficMeter()
	var streams *tunnelStreamHub
	streams = newTunnelStreamHub(zap.NewNop(), func(machine string, b []byte) bool {
		if len(b) > 0 && b[0] == wire.BinTunnelOpen {
			_, _, port, e := wire.DecodeTunnelOpen(b)
			if e != nil || port != 5173 || machine != "m1" {
				t.Error("wrong target")
			}
			opens.Add(1)
		}
		if len(b) > 0 && b[0] == wire.BinTunnelData {
			id, sid, data, e := wire.DecodeTunnelData(b)
			if e != nil || len(data) == 0 {
				t.Error("missing upstream request")
			}
			go streams.OnDaemonFrame("m1", wire.EncodeTunnelData(id, sid, []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")))
		}
		return true
	}, meter)
	proxy := &captureProxy{streams: streams}
	grant, e := proxy.register(AgentView{MachineID: "m1", Port: 5173})
	if e != nil {
		t.Fatal(e)
	}
	defer proxy.revoke(grant)
	server := httptest.NewServer(proxy)
	defer server.Close()
	challenge := httptest.NewRecorder()
	proxy.ServeHTTP(challenge, httptest.NewRequest("GET", "http://127.0.0.1:5173/", nil))
	if challenge.Code != http.StatusProxyAuthRequired || challenge.Header().Get("Proxy-Authenticate") == "" || opens.Load() != 0 {
		t.Fatalf("proxy challenge %d opens=%d", challenge.Code, opens.Load())
	}
	pu, _ := url.Parse(server.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}, Timeout: time.Second}
	for _, tt := range []struct {
		target, pass string
		status       int
	}{{"http://127.0.0.1:5173/", grant.Secret, 200}, {"http://127.0.0.1:5174/", grant.Secret, 403}, {"http://example.com:5173/", grant.Secret, 403}, {"http://localhost:5173/", "wrong", 403}} {
		req, _ := http.NewRequest("GET", tt.target, nil)
		req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(grant.ID+":"+tt.pass)))
		resp, e := client.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != tt.status {
			t.Fatalf("%s: %d", tt.target, resp.StatusCode)
		}
	}
	if opens.Load() != 1 {
		t.Fatalf("unexpected open count %d", opens.Load())
	}
	rows := meter.Snapshot()
	if len(rows) != 1 || rows[0].Down == 0 || rows[0].Up == 0 {
		t.Fatalf("unmetered %+v", rows)
	}
	proxy.revoke(grant)
	if _, _, ok := streams.Target(grant.ID); ok {
		t.Fatal("grant survived round")
	}
}
func TestReviewDraftSubmitAndReplay(t *testing.T) {
	// Startup verification runs after scheduled ledgers have been bound.
	_ = newRelaySchedule(newTestApp(), nil)
	for _, backend := range []string{"memory", "mysql"} {
		t.Run(backend, func(t *testing.T) {
			f := newReviewFixture(t)
			if backend == "mysql" {
				if !testMySQLConfigured() {
					if strings.Contains(flagTestRun(), "mysql") {
						t.Fatal("MySQL selected without DSN")
					}
					t.Logf("MySQL not selected; run selected CI with %s", mysqlDSNEnv)
					return
				}

				t.Setenv("KITE_RELAY_DB_POLICY", "strict")
				pg, done := openTestMySQL(t, requireMySQLDSN(t))
				defer done()
				truncateExtra(t, pg, "view_reviews", "agent_view_requests")
				f.a.views = NewMysqlAgentViewStore(pg)
				repo := newReviewStore(pg.db, cacheForReviewTest())
				repo.views = f.a.views
				f.a.viewReviews.store = repo
				ctx := schedule.WithSource(t.Context(), schedule.TaskSource("views.expiry"))
				if ready, err := f.a.saViewsReady(ctx); ready || err != nil {
					t.Fatalf("views expiry on an empty database = (%t, %v), want (false, nil)", ready, err)
				}

				f.a.viewReviews.now = func() time.Time { return time.Unix(0, f.clock.Load()).UTC() }
				defer func() {
					_, e := pg.db.ExecContext(dbpolicytest.FixtureContext(context.Background()), `DELETE FROM view_reviews WHERE owner='userA'`)
					if e != nil {
						t.Error(e)
					}
				}()
			}
			res := f.ask(t, 1)
			reader := Identity{Actor: "userA", Kind: credentialDelegated, Scopes: []string{scopeFleetRead}}
			inbox := lifecycleRequest(f.router(reader), http.MethodGet, "/v1/decisions?kind=all", nil)
			var listed struct {
				Decisions          []decisionView
				UnavailableSources json.RawMessage
			}
			if err := json.Unmarshal(inbox.Body.Bytes(), &listed); err != nil || inbox.Code != http.StatusOK ||
				listed.UnavailableSources != nil || !slices.ContainsFunc(listed.Decisions, func(card decisionView) bool {
				return card.ID == res.DecisionID && card.Kind == "view"
			}) {
				t.Fatalf("review card missing from inbox: HTTP %d %s (%v)", inbox.Code, inbox.Body.String(), err)
			}
			f.capture(t, res.DecisionID, "open", false)
			ready := f.wait(t, res.DecisionID)
			round := ready.Round
			r := f.router(reviewAppIdentity())
			base := "/v1/decisions/" + res.DecisionID + "/review"
			w := lifecycleRequest(r, "GET", base, nil)
			if w.Code != 200 || !strings.Contains(w.Body.String(), "https://objects.invalid/") {
				t.Fatalf("direct read %d %s", w.Code, w.Body.String())
			}
			denied := reviewAppIdentity()
			denied.Actor = "userB"
			if w = lifecycleRequest(f.router(denied), "GET", base, nil); w.Code != 404 {
				t.Fatal("cross-owner image access")
			}
			body := reviewBody{Items: []reviewItemFeedback{{Index: 0, Verdict: "change", Comment: "底部按钮需要留白"}}}
			payload := map[string]any{"round": round, "baseVersion": 0, "body": body}
			w = lifecycleRequest(r, "PUT", base+"/draft", payload)
			if w.Code != 200 {
				t.Fatalf("draft %d %s", w.Code, w.Body.String())
			}
			w = lifecycleRequest(r, "PUT", base+"/draft", payload)
			if w.Code != 409 || !strings.Contains(w.Body.String(), "draft") {
				t.Fatalf("CAS %d %s", w.Code, w.Body.String())
			}
			update := f.ask(t, 1)
			if update.Shots.State != "pending_update" {
				t.Fatal("draft update not offered")
			}
			f.clock.Add(int64(time.Minute))
			captureReply := f.capture(t, res.DecisionID, "draft-open", false)
			var captureSummary decisionViewReview
			_ = json.Unmarshal(captureReply.Body.Bytes(), &captureSummary)
			if captureSummary.Attempt != nil && captureSummary.Attempt.State == "capturing" {
				t.Fatal("draft images replaced by an automatic capture")
			}

			if f.calls.Load() != 1 {
				t.Fatal("draft images silently replaced")
			}
			w = lifecycleRequest(r, "POST", base+"/submit", map[string]any{"idempotencyKey": "submit", "round": round})
			if w.Code != 422 {
				t.Fatalf("missing verdict %d %s", w.Code, w.Body.String())
			}
			submit := map[string]any{"idempotencyKey": "submit", "round": round, "items": body.Items}
			for i := 0; i < 2; i++ {
				w = lifecycleRequest(r, "POST", base+"/submit", submit)
				if w.Code != 200 {
					t.Fatalf("submit %d %s", w.Code, w.Body.String())
				}
			}
			submit["idempotencyKey"] = "other"
			w = lifecycleRequest(r, "POST", base+"/submit", submit)
			if w.Code != 409 || !strings.Contains(w.Body.String(), "already_submitted") {
				t.Fatalf("second submit %d %s", w.Code, w.Body.String())
			}
			if reviewEvents(t, f.a, sessiontools.EventDecisionAnswered) != 1 {
				t.Fatal("answer event repeated")
			}
			f.clock.Add(int64(8 * 24 * time.Hour))
			f.a.viewReviews.purgeDue(context.Background())
			_, stored, e := f.a.viewReviews.get(context.Background(), "userA", res.DecisionID)
			if e != nil || !stored.ImagesPurged {
				t.Fatalf("purge %+v %v", stored, e)
			}
			if _, e = f.a.archiveStore.Get(context.Background(), ready.Shots[0].ObjectKey); e == nil {
				t.Fatal("object retained")
			}
			fresh := f.ask(t, 1)
			f.clock.Add(int64(25 * time.Hour))
			w = lifecycleRequest(r, "POST", "/v1/decisions/"+fresh.DecisionID+"/review/submit", map[string]any{"idempotencyKey": "expired", "round": 1, "items": body.Items})
			if w.Code != 410 {
				t.Fatalf("expired review %d %s", w.Code, w.Body.String())
			}

		})
	}
}
func TestSubmittedReviewReachesAskerSession(t *testing.T) {
	f := newReviewFixture(t)
	res := f.ask(t, 1)
	f.capture(t, res.DecisionID, "open", false)
	r := f.wait(t, res.DecisionID)
	sh := r.Shots[0]
	base := "/v1/decisions/" + res.DecisionID + "/review"
	router := f.router(reviewAppIdentity())
	var pngData bytes.Buffer
	_ = png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, sh.Width, sh.Height)))
	digest := kitdigest.Bytes(pngData.Bytes())
	w := lifecycleRequest(router, "POST", base+"/uploads", map[string]any{"images": []reviewUploadInput{{SHA256: digest, Size: int64(pngData.Len()), Mime: "image/png"}}})
	if w.Code != 200 {
		t.Fatalf("mint %d %s", w.Code, w.Body.String())
	}
	_, record, e := f.a.viewReviews.get(context.Background(), "userA", res.DecisionID)
	if e != nil {
		t.Fatal(e)
	}
	im := record.Images[0]
	if e = f.a.archiveStore.Put(context.Background(), im.ObjectKey, pngData.Bytes(), im.Mime); e != nil {
		t.Fatal(e)
	}
	marks := []reviewMark{{ID: "m1", Seq: 1, ShotID: sh.ID, Kind: "ellipse", Color: "red", Width: 2, X: 100, Y: 50, W: 100, H: 50}}
	items := []reviewItemFeedback{{Index: 0, Verdict: "change", Comment: "这里被挡住了", Marks: marks, Annotated: []reviewAnnotated{{ShotID: sh.ID, UploadRef: im.ID}}}}
	collectDaemonFrames(f.dc)

	w = lifecycleRequest(router, "POST", base+"/submit", map[string]any{"idempotencyKey": "answer", "round": r.Round, "items": items})
	if w.Code != 200 {
		t.Fatalf("submit %d %s", w.Code, w.Body.String())
	}
	credential := localSessionAgent("userA", "s_review")
	got, e := f.a.agentLoopTool(context.Background(), credential, sessiontools.GetDecision, json.RawMessage(`{"decisionId":"`+res.DecisionID+`"}`))
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(got)
	if !bytes.Contains(raw, []byte(`"x":100`)) || bytes.Contains(raw, []byte("objects.invalid")) {
		t.Fatalf("MCP feedback %s", raw)
	}
	got, e = f.a.agentLoopTool(context.Background(), credential, sessiontools.ReadReviewImage, json.RawMessage(`{"decisionId":"`+res.DecisionID+`","imageId":"`+im.ID+`"}`))
	if e != nil {
		t.Fatal(e)
	}
	imageResult := got.(reviewImageResult)
	if len(imageResult.Content) != 2 || imageResult.Content[0].Type != "image" {
		t.Fatalf("not an MCP image %+v", got)
	}
	var meta struct{ Region reviewRegion }
	_ = json.Unmarshal([]byte(imageResult.Content[1].Text), &meta)
	if meta.Region.X != 90 || meta.Region.Y != 45 || meta.Region.W != 120 || meta.Region.H != 60 {
		t.Fatalf("crop %+v", meta.Region)
	}
	frames := collectDaemonFrames(f.dc)
	encoded, _ := json.Marshal(frames)
	expectedDelivery := daemonDeliveryID(sessionDelivery{Owner: "userA", SessionID: "s_review", DeliveryID: "review:" + res.DecisionID})
	ref, found, e := f.a.noticeRefs.get(context.Background(), "userA", "s_review", expectedDelivery)
	if e != nil || !found || ref.DeliveryID != "review:"+res.DecisionID {
		t.Fatalf("notice identity %+v %v", ref, e)
	}
	if !bytes.Contains(encoded, []byte(expectedDelivery)) || !bytes.Contains(encoded, []byte("这里被挡住了")) {
		t.Fatalf("feedback not queued to daemon: %s", encoded)
	}
	w = lifecycleRequest(router, "POST", base+"/submit", map[string]any{"idempotencyKey": "answer", "round": r.Round, "items": items})
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	if len(collectDaemonFrames(f.dc)) != 0 {
		t.Fatal("replayed delivery")
	}
}

func flagTestRun() string                 { return flag.Lookup("test.run").Value.String() }
func cacheForReviewTest() *cache.Registry { return cache.NewRegistry(cache.NoopBus(), nil) }

func TestTunnelBacklogClosesOnlyThatStream(t *testing.T) {
	const tunnel, machine = "backlog", "m1"
	congested := make(chan uint32, 1)
	streams := newTunnelStreamHub(zap.NewNop(), func(_ string, frame []byte) bool {
		if _, sid, reason, err := wire.DecodeTunnelClose(frame); err == nil && reason == wire.TunnelCloseCongested {
			congested <- sid
		}
		return true
	}, nil)
	streams.Register(tunnel, machine, 5173)
	defer streams.Close(tunnel, wire.TunnelCloseGone)
	a, err := streams.Dial(t.Context(), tunnel)
	mcpCheck.NoError(t, err)
	b, err := streams.Dial(t.Context(), tunnel)
	mcpCheck.NoError(t, err)
	stalled, flowing := a.(*tunnelStream), b.(*tunnelStream)
	data := make([]byte, 128<<10)
	frame := wire.EncodeTunnelData(tunnel, stalled.streamID, data)
	for i := 0; i <= (8<<20)/len(data); i++ {
		delivered := make(chan struct{})
		go func() { streams.OnDaemonFrame(machine, frame); close(delivered) }()
		srvTestWait(t, delivered, 50*time.Millisecond, "tunnel frame waited for the stalled reader")
	}
	select {
	case sid := <-congested:
		if sid != stalled.streamID {
			t.Fatalf("congestion closed stream %d, want %d", sid, stalled.streamID)
		}
	case <-time.After(time.Second):
		t.Fatal("stalled tunnel stream did not close as congested")
	}
	want := []byte("independent stream")
	if !streams.OnDaemonFrame(machine, wire.EncodeTunnelData(tunnel, flowing.streamID, want)) {
		t.Fatal("second stream stopped accepting data")
	}
	_ = flowing.SetReadDeadline(time.Now().Add(time.Second))
	got := make([]byte, len(want))
	if _, err := io.ReadFull(flowing, got); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("second stream read %q, err=%v", got, err)
	}
}
