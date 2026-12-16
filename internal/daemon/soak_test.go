//go:build soak && linux

package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/wire"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func TestDaemonSoakKeepsLivenessBounded(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
	const secret = "fixture-q6G1nN3r8Mh7Wkb4X"
	variant := base64.StdEncoding.EncodeToString([]byte(secret + "-0"))
	cli := filepath.Join(dir, "soak-shell")
	script := `#!/bin/sh
n=0
while [ "$n" -lt 1800 ]; do
  printf '%s\n' 'soak terminal output'
  n=$((n+1))
  if [ "$((n%500))" -eq 0 ]; then printf '%s\n' '` + variant + `'; fi
  if [ "$((n%100))" -eq 0 ]; then sleep 1; fi
done
`
	if err := os.WriteFile(cli, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", cli)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute+20*time.Second)
	defer cancel()
	pool := secretmem.NewUnlocked(4 << 20)
	defer pool.Close()
	var writing, slow, overlap, masked, leaked, seenDone atomic.Int64
	guard, err := secretguard.New(secretguard.Options{Pool: pool, Key: []byte(strings.Repeat("k", 32)),
		PersistLowEntropy: true, SlowScan: time.Millisecond, OnSlowScan: func(secretguard.ScanStat) {
			slow.Add(1)
			if writing.Load() != 0 {
				overlap.Add(1)
			}
		}})
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	for i := range 30 {
		id := fmt.Sprintf("guard-%d", i)
		value := []byte(secret + fmt.Sprintf("-%d", i))
		if _, err := guard.Add(fmt.Sprintf("fixture-%d", i%20), id, value); err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			guard.DropValue(id)
		}
	}
	initialGuard, _ := json.Marshal(guard.Export())
	var starts sync.Map
	var mu sync.Mutex
	var heartbeats, pongs, startup []time.Duration
	var logSamples [4][]time.Duration
	checkBytes := func(data []byte) {
		if bytes.Contains(data, []byte(secret)) || bytes.Contains(data, []byte(variant)) {
			leaked.Add(1)
		}
		if bytes.Contains(data, []byte(secretguard.Mask)) {
			masked.Add(1)
		}
	}
	connected := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			checkBytes(data)
			return
		}
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		var pingAt time.Time
		ws.SetPongHandler(func(string) error {
			mu.Lock()
			pongs = append(pongs, time.Since(pingAt))
			mu.Unlock()
			return nil
		})
		if _, _, err := ws.ReadMessage(); err != nil {
			return
		}
		ack, _ := wire.NewFrame(wire.TypeHelloAck, wire.HelloAck{Caps: []string{wire.CapDaemonEventAck}})
		if ws.WriteJSON(ack) != nil {
			return
		}
		close(connected)
		waiting := make(map[string]time.Time)
		var lastBeat time.Time
		for {
			_, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			checkBytes(data)
			var frame wire.Frame
			if json.Unmarshal(data, &frame) != nil {
				continue
			}
			switch frame.Type {
			case wire.TypeHeartbeat:
				now := time.Now()
				if !lastBeat.IsZero() {
					mu.Lock()
					heartbeats = append(heartbeats, now.Sub(lastBeat))
					mu.Unlock()
				}
				lastBeat, pingAt = now, now
				if ws.WriteControl(websocket.PingMessage, nil, now.Add(time.Second)) != nil {
					return
				}
			case wire.TypeSessionStarted:
				var event wire.SessionStarted
				if frame.Decode(&event) == nil {
					if at, found := starts.LoadAndDelete(event.RequestID); found {
						waiting[event.SessionID] = at.(time.Time)
					}
				}
			case wire.TypeTermOutput:
				var output wire.TermOutput
				if frame.Decode(&output) == nil {
					raw, _ := base64.StdEncoding.DecodeString(output.DataB64)
					checkBytes(raw)
					if at, found := waiting[output.SessionID]; found && len(raw) > 0 {
						delete(waiting, output.SessionID)
						mu.Lock()
						startup = append(startup, time.Since(at))
						mu.Unlock()
					}
				}
			case wire.TypeSessionDone:
				seenDone.Add(1)
			}
			if frame.DeliveryID != "" {
				ack, _ := wire.NewFrame(wire.TypeDaemonEventAck, wire.DaemonEventAck{DeliveryID: frame.DeliveryID})
				if ws.WriteJSON(ack) != nil {
					return
				}
			}
		}
	}))
	defer server.Close()
	logger := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), secretLogSink{w: zapcore.AddSync(io.Discard)}, zap.InfoLevel))
	link := NewRelayLinkWithProbe(ctx, &Config{MachineID: "soak-fixture", RelayURL: "ws" + strings.TrimPrefix(server.URL, "http"),
		Workspace: dir, AllowShell: true, Heartbeat: 2 * time.Second}, logger,
		func(context.Context, []string, agentDiscoveryFunc) []wire.AgentInfo { return nil })
	installSecretEgress(guard, nil)
	defer installSecretEgress(nil, nil)
	box := link.currentEventOutbox()
	if box == nil {
		t.Fatal("outbox failed to open")
	}
	watermarks := cloneEventOutboxDisk(box.diskSnapshot())
	for i := range 1715 {
		watermarks.NextSessionSeq[fmt.Sprintf("past-%04d", i)] = 2
	}
	if err := box.persistAtomic(watermarks); err != nil {
		t.Fatal(err)
	}
	box.mu.Lock()
	box.disk = watermarks
	box.mu.Unlock()
	if err := os.Mkdir(filepath.Join(dir, "dsh-records"), 0700); err != nil {
		t.Fatal(err)
	}
	for i := range 500 {
		if err := os.MkdirAll(filepath.Join(dir, "session-deliveries", deliveryDigest(fmt.Sprint(i))), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 70 {
		if err := os.WriteFile(filepath.Join(dir, "dsh-records", safeRecordName(fmt.Sprint(i))+".jsonl"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	link.registerOutboxStallSignal()
	cleaned := make(chan error, 1)
	go func() { cleaned <- link.ConnectOnce(ctx) }()
	defer func() { cancel(); <-cleaned }()
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not receive daemon hello")
	}
	baseGoroutines := runtime.NumGoroutine()
	phase, stopPhase := context.WithTimeout(ctx, 4*time.Minute)
	defer stopPhase()
	var workers sync.WaitGroup
	for i := range logSamples {
		workers.Go(func() {
			tick := time.NewTicker(8 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-phase.Done():
					return
				case <-tick.C:
					at := time.Now()
					writing.Add(1)
					logger.Info("soak activity", zap.String("output", variant))
					writing.Add(-1)
					logSamples[i] = append(logSamples[i], time.Since(at))
				}
			}
		})
	}
	workers.Go(func() {
		tick := time.NewTicker(20 * time.Second)
		defer tick.Stop()
		payload := bytes.Repeat([]byte("soak upload line\n"), (8<<20)/17+1)[:8<<20]
		for {
			select {
			case <-phase.Done():
				return
			case <-tick.C:
				if err := link.httpPutURLContext(phase, server.URL+"/upload", "text/plain", payload); err != nil && phase.Err() == nil {
					t.Error(err)
				}
			}
		}
	})
	watch := &stallWatchdog{link: link, now: time.Now, out: io.Discard}
	var heapAtMinute uint64
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var launches sync.WaitGroup
	for second := 0; second < 240; second++ {
		if second%20 == 0 {
			for i := range 20 {
				req := fmt.Sprintf("soak-%d-%d", second, i)
				starts.Store(req, time.Now())
				launches.Go(func() {
					if _, err := link.sup.StartAgent(wire.SessionStart{RequestID: req, Kind: wire.SessionKindShell, Workspace: dir}); err != nil {
						t.Error(err)
					}
				})
			}
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		watch.tick()
		if second == 59 {
			runtime.GC()
			var memory runtime.MemStats
			runtime.ReadMemStats(&memory)
			heapAtMinute = memory.HeapAlloc
		}
	}
	stopPhase()
	workers.Wait()
	logWrites := slices.Concat(logSamples[:]...)
	launches.Wait()
	runtime.GC()
	var final runtime.MemStats
	runtime.ReadMemStats(&final)
	finalGuard, _ := json.Marshal(guard.Export())
	info, err := os.Stat(box.path)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	p99 := func(samples []time.Duration) time.Duration {
		slices.Sort(samples)
		return samples[(len(samples)*99-1)/100]
	}
	if len(heartbeats) < 100 || len(pongs) < 100 || slices.Max(heartbeats) > 4*time.Second || slices.Max(pongs) > time.Second {
		t.Fatal("heartbeat or pong latency exceeded its budget")
	}
	if len(startup) != 240 || seenDone.Load() != 240 || len(logWrites) < 100000 || p99(startup) > 2*time.Second ||
		p99(logWrites) > 50*time.Millisecond || slices.Max(logWrites) > 500*time.Millisecond {
		t.Fatalf("workload or latency out of bounds: starts=%d, ends=%d, log writes=%d", len(startup), seenDone.Load(), len(logWrites))
	}
	t.Logf("heartbeat max %v, pong max %v, CLI p99 %v, log p99 %v, heap %d → %d, watchdog samples %d",
		slices.Max(append(heartbeats, 0)), slices.Max(append(pongs, 0)), p99(startup), p99(logWrites), heapAtMinute, final.HeapAlloc, watch.samples.Load())
	if final.HeapAlloc > heapAtMinute+48<<20 || runtime.NumGoroutine() > baseGoroutines+20 || info.Size() > 256<<10 ||
		len(finalGuard)*100 < len(initialGuard)*95 || len(finalGuard)*100 > len(initialGuard)*105 {
		t.Error("daemon growth exceeded its budget")
	}
	if watch.samples.Load() < 200 || watch.episodes.Load() != 0 || slow.Load() == 0 || overlap.Load() == 0 ||
		masked.Load() == 0 || leaked.Load() != 0 {
		t.Errorf("watchdog or redaction failure: samples=%d episodes=%d slow=%d overlap=%d masked=%d leaked=%d",
			watch.samples.Load(), watch.episodes.Load(), slow.Load(), overlap.Load(), masked.Load(), leaked.Load())
	}
}
