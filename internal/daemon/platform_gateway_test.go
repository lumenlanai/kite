package daemon

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/wire"
)

func TestPlatformGatewayMissingDoesNotUseLocalKey(t *testing.T) {
	ctx := context.Background()
	var event string
	keys := &runtimeKeys{containerMode: true, containerChannel: "platform", reportGatewayEvent: func(value string) { event = value }}
	base := []string{"DEEPSEEK_API_KEY=local-fixture"}
	local := runtimeKeyPlan{Source: wire.AgentKeySourceLocal}
	got := keys.EnvFor(ctx, "deepseek-harness", base, spawnACP, local)
	if got.Code != "container_channel_unavailable" || len(got.Env) != 0 || event != "gateway_missing" {
		t.Fatalf("missing gateway: code=%q env entries=%d event=%q", got.Code, len(got.Env), event)
	}
	if code := (&runtimeKeyUnavailable{Reason: got.Reason}).sessionErrorCode(); code != got.Code {
		t.Fatalf("startup translated gateway failure to %q", code)
	}
	for _, channel := range []string{"", "byok"} {
		keys.containerChannel = channel
		got = keys.EnvFor(ctx, "deepseek-harness", base, spawnACP, local)
		if got.Code != "" || len(got.Env) != len(base) {
			t.Fatalf("local key compatibility for %q: %q", channel, got.Code)
		}
	}
	t.Run("ticket stays in memory", checkGatewayTicketStaysInMemory)
}

func checkGatewayTicketStaysInMemory(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	var expected atomic.Value
	expected.Store("test-platform-ticket-one")
	var calls atomic.Int64
	streamRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseStream := func() { releaseOnce.Do(func() { close(streamRelease) }) }
	defer releaseStream()
	staleArrived, staleRelease := make(chan struct{}), make(chan struct{})
	var staleOnce sync.Once
	releaseStale := func() { staleOnce.Do(func() { close(staleRelease) }) }
	staleBody := `{"error":"run_budget_exhausted"}` + strings.Repeat(" ", 70<<10)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/chat/completions" || r.URL.RawQuery != "" || r.Header.Get("X-Lumenlan-Feature") != "kite:container" {
			t.Error("gateway lost fixed route or billing feature")
		}
		if r.Header.Get("Authorization") != "Bearer "+expected.Load().(string) {
			t.Error("upstream did not receive current platform ticket")
		}
		if r.Header.Get("Accept") == "application/x-ticket-rotation" {
			close(staleArrived)
			<-staleRelease
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, staleBody)
			return
		}
		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "first\n")
			w.(http.Flusher).Flush()
			<-streamRelease
			_, _ = io.WriteString(w, "second\n")
			return
		}
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, `{"error":"insufficient_steps"}`)
	}))
	defer func() { releaseStale(); releaseStream(); upstream.Close() }()
	pool := secretmem.NewUnlocked(256 * 1024)
	defer func() { _ = pool.Close() }()
	guard, err := secretguard.New(secretguard.Options{Pool: pool, Key: bytes.Repeat([]byte{1}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime := &runtimeKeys{pool: pool, guard: guard}
	link := &RelayLink{send: make(chan linkItem, 10), ctx: ctx, cfg: &Config{ContainerMode: true, ContainerID: "dc_gateway", Agents: []string{"deepseek-harness"}}, runtimeKeys: runtime, log: zap.NewNop()}
	link.plugins = assembleDaemonPlugins([]daemonext.DaemonPlugin{stubGatewayPlugin{}})
	apply := func(ticket, id string) {
		t.Helper()
		frame, err := wire.NewFrame(wire.TypeContainerModelTicket, wire.ContainerModelTicket{ContainerID: id, Ticket: ticket, BaseURL: upstream.URL, ExpiresAt: time.Now().Add(4 * time.Minute).UnixMilli()})
		if err != nil {
			t.Fatal(err)
		}
		link.dispatch(frame)
		if bytes.Contains(frame.Payload, []byte(ticket)) {
			t.Fatal("inbound ticket payload retained")
		}
	}
	apply(expected.Load().(string), "dc_other")
	var rejected wire.ContainerGatewayEvent
	if len(link.send) != 1 || (<-link.send).Decode(&rejected) != nil || rejected.Event != "ticket_rejected:container_mismatch" {
		t.Fatal("wrong-container ticket rejection not reported")
	}
	if runtime.gateway.Load() != nil {
		t.Fatal("accepted ticket for another container")
	}
	runtime.pool, runtime.poolFailure = nil, errors.New("lock limit 65536 bytes, 262144 needed")
	apply(expected.Load().(string), "dc_gateway")
	if len(link.send) != 1 || (<-link.send).Decode(&rejected) != nil || rejected.Event != "ticket_rejected:gateway_start_failed" || !strings.Contains(rejected.Detail, "lock limit 65536 bytes") {
		t.Fatal("gateway start failure reported without its cause", rejected)
	}
	runtime.pool, runtime.poolFailure = pool, nil
	apply(expected.Load().(string), "dc_gateway")
	gateway := runtime.gateway.Load()
	if gateway == nil {
		t.Fatal("ticket frame did not start gateway")
	}
	defer gateway.close()
	gateway.client = upstream.Client()
	gateway.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	env := runtime.EnvFor(ctx, "deepseek-harness", []string{"PATH=/bin", "DEEPSEEK_API_KEY=stale", "DEEPSEEK_BASE_URL=https://stale.invalid"}, spawnACP)
	if env.Code != "" || len(env.Env) != 3 {
		t.Fatalf("platform env unavailable: %s", env.Code)
	}
	localKey, baseURL := "", ""
	for _, entry := range env.Env {
		if strings.Contains(entry, expected.Load().(string)) {
			t.Fatal("platform ticket exposed in child environment")
		}
		if strings.HasPrefix(entry, "DEEPSEEK_API_KEY=") {
			localKey = strings.TrimPrefix(entry, "DEEPSEEK_API_KEY=")
		}
		if strings.HasPrefix(entry, "DEEPSEEK_BASE_URL=") {
			baseURL = strings.TrimPrefix(entry, "DEEPSEEK_BASE_URL=")
		}
	}
	if localKey == "" || !strings.HasPrefix(baseURL, "http://127.0.0.1:") {
		t.Fatal("missing loopback-only local credential")
	}
	request := func(method, key string) int {
		t.Helper()
		req, err := http.NewRequest(method, baseURL+"/chat/completions", strings.NewReader(`{"model":"test"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode == 402 && string(body) != `{"error":"insufficient_steps"}` {
			t.Fatal("402 body changed")
		}
		return resp.StatusCode
	}
	for _, key := range []string{"", "wrong", expected.Load().(string)} {
		if status := request(http.MethodPost, key); status != http.StatusUnauthorized {
			t.Fatalf("non-local credential accepted: %d", status)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("unauthorized request reached upstream")
	}
	if status := request(http.MethodPost, localKey); status != 402 {
		t.Fatalf("402 not passed through: %d", status)
	}
	if status := request(http.MethodGet, localKey); status != 402 {
		t.Fatalf("compatible GET not forwarded: %d", status)
	}
	if len(link.send) != 1 {
		t.Fatalf("same ticket emitted %d gateway events", len(link.send))
	}
	eventFrame := <-link.send
	var event wire.ContainerGatewayEvent
	if eventFrame.Type != wire.TypeContainerGatewayEvent || eventFrame.Decode(&event) != nil || event.ContainerID != "dc_gateway" || event.Event != "usage_limit_reached" {
		t.Fatal("gateway event correlation", event)
	}
	assertGatewayStreaming(t, ctx, baseURL, localKey, releaseStream)
	expected.Store("test-platform-ticket-two")
	apply(expected.Load().(string), "dc_gateway")
	if bytes.Contains(pool.Backing(), []byte("test-platform-ticket-one")) {
		t.Fatal("replaced ticket retained in secret pool")
	}
	staleReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/chat/completions", strings.NewReader(`{"model":"test"}`))
	if err != nil {
		t.Fatal(err)
	}
	staleReq.Header.Set("Authorization", "Bearer "+localKey)
	staleReq.Header.Set("Accept", "application/x-ticket-rotation")
	staleResult := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(staleReq)
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil {
				err = readErr
			} else if resp.StatusCode != 402 || string(body) != staleBody {
				err = fmt.Errorf("stale response changed: %d, %d bytes", resp.StatusCode, len(body))
			}
		}
		staleResult <- err
	}()
	select {
	case <-staleArrived:
	case <-time.After(3 * time.Second):
		t.Fatal("old ticket did not reach upstream")
	}
	expected.Store("test-platform-ticket-three")
	apply(expected.Load().(string), "dc_gateway")
	releaseStale()
	select {
	case err := <-staleResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("old response did not finish")
	}
	if len(link.send) != 0 {
		t.Fatal("response from replaced ticket emitted an event")
	}
	if status := request(http.MethodPost, localKey); status != 402 {
		t.Fatalf("renewed ticket failed: %d", status)
	}
	if len(link.send) != 1 {
		t.Fatalf("renewed ticket event count %d", len(link.send))
	}
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, value := range []string{"test-platform-ticket-one", "test-platform-ticket-two", localKey} {
			if bytes.Contains(data, []byte(value)) {
				t.Errorf("credential persisted: %s", path)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	gateway.mu.Lock()
	gateway.expiresAt = time.Now().Add(-time.Second).UnixMilli()
	gateway.mu.Unlock()
	if status := request(http.MethodPost, localKey); status != 503 {
		t.Fatalf("expired ticket accepted: %d", status)
	}
	gateway.close()
	if bytes.Contains(pool.Backing(), []byte("test-platform-ticket-two")) || bytes.Contains(pool.Backing(), []byte(localKey)) {
		t.Fatal("gateway credentials retained after close")
	}
	cmd, err := containerSessionStart(&Config{ContainerMode: true, Agents: []string{"opencode"}}, wire.SessionStart{Agent: "opencode"})
	if err != nil || cmd.Model != "deepseek/deepseek-flash" {
		t.Fatal("container model", cmd.Model, err)
	}
	args, _ := headlessModelArgs("opencode", cmd.Model)
	if !strings.Contains(strings.Join(args, " "), "--model deepseek/deepseek-flash") {
		t.Fatal("container model argv", args)
	}
	ordinary := (&runtimeKeys{}).EnvFor(ctx, "opencode", []string{"PATH=/normal"}, headlessRun)
	if len(ordinary.Env) != 1 || ordinary.Env[0] != "PATH=/normal" {
		t.Fatal("ordinary machine environment changed")
	}
	link.cfg.ContainerChannel = "team"
	runtime.gateway.Store(nil)
	frame, err := wire.NewFrame(wire.TypeContainerModelTicket, wire.ContainerModelTicket{
		ContainerID: "dc_gateway", Channel: "team", Ticket: "team-fixture", BaseURL: upstream.URL,
		ExpiresAt: time.Now().Add(time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	link.dispatch(frame)
	teamGateway := runtime.gateway.Load()
	if teamGateway == nil || teamGateway.channel == nil {
		t.Fatal("team ticket did not select the registered gateway channel")
	}
	defer teamGateway.close()
	reply := httptest.NewRecorder()
	teamGateway.forward(reply, httptest.NewRequest(http.MethodPost, "/fixture", nil))
	if reply.Code != http.StatusAccepted {
		t.Fatalf("team channel did not receive the forwarded request: %d", reply.Code)
	}
}

func assertGatewayStreaming(t *testing.T, ctx context.Context, baseURL, localKey string, releaseStream func()) {
	t.Helper()
	streamCtx, streamCancel := context.WithTimeout(ctx, 3*time.Second)
	defer streamCancel()
	streamRequest, err := http.NewRequestWithContext(streamCtx, http.MethodPost, baseURL+"/stream", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	streamRequest.Header.Set("Authorization", "Bearer "+localKey)
	streamRequest.Header.Set("Accept", "text/event-stream")
	streamResponse, err := http.DefaultClient.Do(streamRequest)
	if err != nil {
		t.Fatalf("first SSE event did not flush: %v", err)
	}
	reader := bufio.NewReader(streamResponse.Body)
	first, err := reader.ReadString('\n')
	if err != nil || first != "first\n" {
		t.Fatalf("first SSE event=%q %v", first, err)
	}
	releaseStream()
	second, err := reader.ReadString('\n')
	_ = streamResponse.Body.Close()
	if err != nil || second != "second\n" {
		t.Fatalf("second SSE event=%q %v", second, err)
	}
}

type stubGatewayPlugin struct{ fixtureDaemonPlugin }

func (stubGatewayPlugin) Name() string { return "gateway-fixture" }

func (stubGatewayPlugin) NewGatewayObserver(g daemonext.ModelGateway, report func(string)) daemonext.GatewayResponseObserver {
	return &stubTicketObserver{gateway: g, report: report}
}

func (stubGatewayPlugin) GatewayChannels() map[string]func(daemonext.ModelGateway) daemonext.GatewayChannel {
	return map[string]func(daemonext.ModelGateway) daemonext.GatewayChannel{
		"team": func(daemonext.ModelGateway) daemonext.GatewayChannel { return &stubGatewayChannel{} },
	}
}

type stubTicketObserver struct {
	gateway  daemonext.ModelGateway
	report   func(string)
	reported uint64
}

func (*stubTicketObserver) InspectStatus(status int) bool {
	return status == http.StatusPaymentRequired
}

func (o *stubTicketObserver) ObserveResponse(generation uint64, _ []byte) {
	o.gateway.Lock()
	defer o.gateway.Unlock()
	if generation == o.gateway.Tickets().Generation && generation != o.reported {
		o.reported = generation
		o.report("usage_limit_reached")
	}
}

type stubGatewayChannel struct{ daemonext.GatewayChannel }

func (*stubGatewayChannel) InstallTicketLocked(wire.ContainerModelTicket, *url.URL) error { return nil }
func (*stubGatewayChannel) GatewayStarted()                                               {}
func (*stubGatewayChannel) TicketApplied(wire.ContainerModelTicket)                       {}
func (*stubGatewayChannel) ServesRequests() bool                                          { return true }
func (*stubGatewayChannel) ServeRequest(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusAccepted)
}
