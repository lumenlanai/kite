package relay

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

func TestL4NotifyDispatcherFourTriggersQueueAndBackoff(t *testing.T) {
	app, _, _, _ := newL4NotifyApp(t)
	owner := "user-alice"
	install, service := seedL4NotifyInstall(t, app, owner, "feishu", "active")
	seedL4ConnectedChannel(t, app, owner, service, "")
	if err := app.notifySubs.upsert(t.Context(), notify.ChannelSubscription{
		Owner: owner, InstallID: install.ID, Enabled: true,
		Events:      []notify.OutboundEvent{notify.EventAuthzPending, notify.EventDelegationDone, notify.EventDelegationFailed, notify.EventMachineOffline},
		UpdatedAtMS: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	d := newNotifyPluginDispatcher(app, app.notifySubs, app.cfg.WebAppBaseURL, zap.NewNop())
	app.notifyChannels = d
	var mu sync.Mutex
	argsSeen := make([]string, 0, 8)
	d.deliverFn = func(ctx context.Context, owner string, install addonInstall, manifest *addon.Manifest, tool string, args json.RawMessage) (json.RawMessage, error) {
		if tool != "send_message" {
			t.Errorf("send tool = %q", tool)
		}
		mu.Lock()
		argsSeen = append(argsSeen, string(args))
		mu.Unlock()
		return json.RawMessage(`{}`), nil
	}
	d.DispatchAuthzPending(owner, &PendingEvent{Action: wire.RemoteActionExec, OriginMachine: "m1", TargetMachine: "m2", Command: "echo hi"})
	app.dispatchDelegationOutcome(owner, DelegatedTask{Status: DelegationDone, TargetMachine: "m2", Summary: "run", Result: "done"})
	app.dispatchDelegationOutcome(owner, DelegatedTask{Status: DelegationFailed, TargetMachine: "m2", Summary: "run", Error: "boom"})
	d.DispatchMachineOffline(owner, "m1", "dev-box")
	waitL4(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(argsSeen) == 4
	})
	mu.Lock()
	for _, raw := range argsSeen {
		var args map[string]any
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			t.Fatalf("send args invalid: %v", err)
		}
		for key := range args {
			if key != "title" && key != "body" && key != "deepLink" {
				t.Fatalf("send args contain a forbidden key %q: %s", key, raw)
			}
		}
		if body, _ := args["body"].(string); body == "" {
			t.Fatalf("send args missing body: %s", raw)
		}
		if link, _ := args["deepLink"].(string); !strings.HasPrefix(link, "https://kite.example/") {
			t.Fatalf("deep link not generated from trusted base: %s", raw)
		}
	}
	mu.Unlock()
	// Delivery timestamp is recorded.
	var lastDelivered int64
	waitL4(t, func() bool {
		sub, ok, _ := app.notifySubs.get(t.Context(), owner, install.ID)
		if !ok {
			return false
		}
		lastDelivered = sub.LastDeliveredAtMS
		return lastDelivered > 0
	})

	// Backoff is keyed by binding version and cleared on reconnect.
	var failing atomic.Int32
	mu.Lock()
	argsSeen = argsSeen[:0]
	mu.Unlock()
	d.deliverFn = func(ctx context.Context, owner string, install addonInstall, manifest *addon.Manifest, tool string, args json.RawMessage) (json.RawMessage, error) {
		failing.Add(1)
		return nil, addonProblem{Code: "ops_upstream_rejected"}
	}
	d.DispatchAuthzPending(owner, &PendingEvent{Action: wire.RemoteActionAgent, OriginMachine: "m1", TargetMachine: "m2"})
	waitL4(t, func() bool { return failing.Load() == 1 })
	waitL4(t, func() bool {
		sub, _, _ := app.notifySubs.get(t.Context(), owner, install.ID)
		return sub.LastErrorCode != ""
	})
	d.DispatchAuthzPending(owner, &PendingEvent{Action: wire.RemoteActionAgent, OriginMachine: "m1", TargetMachine: "m2"})
	time.Sleep(150 * time.Millisecond)
	if failing.Load() != 1 {
		t.Fatalf("backoff did not block retry: %d", failing.Load())
	}
	app.mcpBindingChanged(t.Context(), service, owner) // reconnect clears backoff
	d.DispatchAuthzPending(owner, &PendingEvent{Action: wire.RemoteActionAgent, OriginMachine: "m1", TargetMachine: "m2"})
	waitL4(t, func() bool { return failing.Load() == 2 })

	// Queue boundary sits before subscription lookup; full queue drops without blocking.
	block := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	blocking := newNotifyPluginDispatcher(app, app.notifySubs, app.cfg.WebAppBaseURL, zap.NewNop())
	blocking.deliverFn = func(context.Context, string, addonInstall, *addon.Manifest, string, json.RawMessage) (json.RawMessage, error) {
		once.Do(func() { close(started) })
		<-block
		return json.RawMessage(`{}`), nil
	}
	enqueued := 0
	if !blocking.enqueue(notifyDispatchJob{owner: owner, event: notify.EventAuthzPending, title: "t", body: "b", target: notify.Target{Kind: "security", Section: "pending"}, hasLink: true}) {
		t.Fatal("first enqueue failed")
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("blocking delivery never started")
	}
	var dropped int
	for i := 0; i < 300; i++ {
		if !blocking.enqueue(notifyDispatchJob{owner: owner, event: notify.EventAuthzPending, title: "t", body: "b"}) {
			dropped++
		}
	}
	close(block)
	if dropped == 0 {
		t.Fatal("full queue did not drop jobs")
	}
	_ = enqueued
}

type l4RoundTripFunc func(*http.Request) (*http.Response, error)

func (f l4RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestL4CloudHandoffRefusesInsecureHTTP(t *testing.T) {
	if !addonRunnerURL("https://runner.example") || !addonRunnerURL("http://127.0.0.1:9000") || !addonRunnerURL("http://localhost:9000") ||
		addonRunnerURL("http://runner.example") || addonRunnerURL("http://lumenlan-kite-plugins") || addonRunnerURL("https://user:pass@runner.example") {
		t.Fatal("runner URL policy mismatch")
	}
	app := NewApp(&Config{}, zap.NewNop())
	var hits atomic.Int32
	client := &addonRunnerClient{url: "http://runner.example", token: "test-token", http: &http.Client{
		Transport: l4RoundTripFunc(func(*http.Request) (*http.Response, error) {
			hits.Add(1)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"result":{}}`)), Header: make(http.Header)}, nil
		}),
	}}
	app.addonRunner.Store(client)
	platform := runtime.GOOS + "-" + runtime.GOARCH
	artifacts, _ := json.Marshal([]addon.Artifact{{Platform: platform, URL: "https://plugins.lumenlan.com/v1/packages/feishu/1.0.0/feishu.zip", SHA256: strings.Repeat("a", 64)}})
	install := addonInstall{ID: "ad_cloud_fixture", Name: "feishu", Version: "1.0.0", Source: "official",
		ManifestSHA256: strings.Repeat("b", 64), ArtifactsJSON: artifacts}
	invoke := &wire.AddonInvoke{ReqID: "req-cloud", InstallID: install.ID, Tool: "send_message", TimeoutMs: 1000}
	_, err := app.addonRunnerRequest(t.Context(), install, invoke, json.RawMessage(`{"webhook_url":"secret"}`), nil)
	if err == nil || mcpFailureCode(err) != "runner_insecure" {
		t.Fatalf("insecure runner not refused: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("insecure request was sent %d times", hits.Load())
	}
	// An https runner receives the same credential-bearing request.
	client.url = "https://runner.example"
	client.http.Transport = l4RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hits.Add(1)
		if req.URL.Scheme != "https" {
			t.Errorf("request scheme = %s", req.URL.Scheme)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"result":{}}`)), Header: make(http.Header)}, nil
	})
	if _, err := app.addonRunnerRequest(t.Context(), install, invoke, json.RawMessage(`{"webhook_url":"secret"}`), nil); err != nil {
		t.Fatalf("https runner refused: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("https request count = %d", hits.Load())
	}
	// The URL policy runs before health() too: no bearer token reaches a bad runner.
	client.url = "http://runner.example"
	hits.Store(0)
	client.http.Transport = l4RoundTripFunc(func(*http.Request) (*http.Response, error) {
		hits.Add(1)
		return &http.Response{StatusCode: 204, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
	})
	if _, err := app.addonRunnerRequest(t.Context(), install, invoke, nil, &addonRunnerFetch{Hosts: []string{"example.com"}, Header: "Authorization", Prefix: "Bearer ", Value: json.RawMessage(`"tok"`)}); err == nil || mcpFailureCode(err) != "runner_insecure" {
		t.Fatalf("insecure runner fetch not refused before health: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("bad runner received %d requests", hits.Load())
	}
}

func TestL4NotifyAgentConfirmWriteAndNoForge(t *testing.T) {
	manifest, _ := notifyFixtureManifest(t, "feishu")
	for _, tool := range []string{"send_message", "test_webhook"} {
		if !notifyToolFixed(manifest, tool) {
			t.Fatalf("notify tool %s must be a confirmed write", tool)
		}
	}
	broken := *manifest
	broken.Tools = map[string]addon.Tool{}
	for name, tool := range manifest.Tools {
		broken.Tools[name] = tool
	}
	send := broken.Tools["send_message"]
	send.ConfirmWrite = false
	broken.Tools["send_message"] = send
	if notifyToolFixed(&broken, "send_message") {
		t.Fatal("unconfirmed notify send tool accepted")
	}
	read := broken.Tools["test_webhook"]
	read.Risk = "read"
	broken.Tools["test_webhook"] = read
	if notifyToolFixed(&broken, "test_webhook") {
		t.Fatal("read risk notify test tool accepted")
	}
	raw, err := notifySendArgs("title", "body", "https://kite.example/x")
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := json.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	if len(values) != 3 || values["event"] != nil || values["body"] != "body" {
		t.Fatalf("send args = %s", raw)
	}
}
