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
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
	const secret = "fixture-q6G1nN3r8Mh7Wkb4X"
	variant := base64.StdEncoding.EncodeToString([]byte(secret + "-0"))
	cli := filepath.Join(dir, "soak-shell")
	check(os.WriteFile(cli, []byte(`#!/bin/sh
n=0
while [ "$n" -lt 1500 ]; do
  printf '%s\n' 'soak terminal output'
  n=$((n+1))
  if [ "$((n%500))" -eq 0 ]; then printf '%s\n' '`+variant+`'; fi
  if [ "$((n%100))" -eq 0 ]; then sleep 1; fi
done
`), 0700))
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
	check(err)
	defer guard.Close()
	for i := range 30 {
		id := fmt.Sprintf("guard-%d", i)
		value := []byte(secret + fmt.Sprintf("-%d", i))
		_, err := guard.Add(fmt.Sprintf("fixture-%d", i%20), id, value)
		check(err)
		if i%2 == 0 {
			guard.DropValue(id)
		}
	}
	initialGuard, _ := json.Marshal(guard.Export())
	var heartbeats, pongs, startup []time.Duration
	var logSamples [4][]time.Duration
	var directoryReplies [3]atomic.Int64
	checkBytes := func(data []byte) {
		leaked.Add(int64(bytes.Count(data, []byte(secret)) + bytes.Count(data, []byte(variant))))
		masked.Add(int64(bytes.Count(data, []byte(secretguard.Mask))))
	}
	connected, relayDone := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			data, _ := io.ReadAll(r.Body)
			checkBytes(data)
			return
		}
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer close(relayDone)
		defer ws.Close()
		var pingAt, lastBeat time.Time
		ws.SetPongHandler(func(string) error {
			pongs = append(pongs, time.Since(pingAt))
			return nil
		})
		if _, _, err := ws.ReadMessage(); err != nil {
			return
		}
		var writeMu sync.Mutex
		send := func(typ wire.Type, payload any) error {
			frame, _ := wire.NewFrame(typ, payload) // reply fixtures are JSON-encodable
			writeMu.Lock()
			defer writeMu.Unlock()
			return ws.WriteJSON(frame)
		}
		caps := []string{wire.CapDaemonEventAck, wire.CapMCPServicesV1, wire.CapConversationToolsV1}
		if send(wire.TypeHelloAck, wire.HelloAck{OK: true, Caps: caps}) != nil {
			return
		}
		waiting := make(map[string]time.Time)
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
				if lastBeat.IsZero() {
					close(connected)
				} else {
					heartbeats = append(heartbeats, now.Sub(lastBeat))
				}
				lastBeat, pingAt = now, now
				if ws.WriteControl(websocket.PingMessage, nil, now.Add(time.Second)) != nil {
					return
				}
			case wire.TypeSessionAppsRequest:
				var req wire.SessionAppsRequest
				if frame.Decode(&req) == nil && send(wire.TypeSessionAppsResponse, wire.SessionAppsResponse{ReqID: req.ReqID, SessionID: req.SessionID}) != nil {
					return
				}
			case wire.TypeRemoteListRequest, wire.TypeActionToolRequest:
				var req wire.ActionToolRequest
				if frame.Decode(&req) != nil {
					continue
				}
				typ, reply := wire.TypeRemoteListResponse, any(wire.RemoteListResponse{ReqID: req.ReqID})
				directory := 0
				if frame.Type == wire.TypeActionToolRequest {
					directory = 1 + slices.Index([]string{wire.MethodMCPServicesList, wire.MethodConversationToolsList}, req.Method)
					if directory == 0 {
						continue
					}
					typ, reply = wire.TypeActionToolResponse, wire.ActionToolResponse{ReqID: req.ReqID, SessionID: req.SessionID,
						Status: wire.ActionToolStatusOK, Data: json.RawMessage(`{"rev":"soak","tools":[]}`)}
				}
				time.AfterFunc(5*time.Second, func() {
					if send(typ, reply) == nil {
						directoryReplies[directory].Add(1)
					}
				})
			case wire.TypeSessionStarted:
				var event wire.SessionStarted
				_ = frame.Decode(&event)
				if at, err := time.Parse(time.RFC3339Nano, event.RequestID); err == nil {
					waiting[event.SessionID] = at
				}
			case wire.TypeTermOutput:
				var output wire.TermOutput
				_ = frame.Decode(&output)
				raw, _ := base64.StdEncoding.DecodeString(output.DataB64)
				checkBytes(raw)
				if at, found := waiting[output.SessionID]; found && len(raw) > 0 {
					delete(waiting, output.SessionID)
					startup = append(startup, time.Since(at))
				}
			case wire.TypeSessionDone:
				seenDone.Add(1)
			}
			if frame.DeliveryID != "" && send(wire.TypeDaemonEventAck, wire.DaemonEventAck{DeliveryID: frame.DeliveryID}) != nil {
				return
			}
		}
	}))
	defer server.Close()
	const machine = "soak-fixture"
	disk := eventOutboxDisk{Version: daemonEventOutboxVersion, MachineID: machine, NextSessionSeq: make(map[string]int64)}
	for i := range 1715 {
		disk.NextSessionSeq[fmt.Sprintf("past-%04d", i)] = 2
	}
	check(saveDurableJSON(dir, "event-outbox", disk))
	logger := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), secretLogSink{w: zapcore.AddSync(io.Discard)}, zap.InfoLevel))
	link := NewRelayLinkWithProbe(ctx, &Config{MachineID: machine, RelayURL: "ws" + strings.TrimPrefix(server.URL, "http"),
		Workspace: dir, AllowShell: true, Heartbeat: 2 * time.Second}, logger,
		func(context.Context, []string, agentDiscoveryFunc) []wire.AgentInfo { return nil })
	installSecretEgress(guard, nil)
	defer installSecretEgress(nil, nil)
	deliveries, records := filepath.Join(dir, "session-deliveries"), filepath.Join(dir, "dsh-records")
	check(os.Mkdir(records, 0700))
	for i := range 500 {
		check(os.MkdirAll(filepath.Join(deliveries, deliveryDigest(fmt.Sprint(i))), 0700))
	}
	for i := range 70 {
		check(os.WriteFile(filepath.Join(records, safeRecordName(fmt.Sprint(i))+".jsonl"), nil, 0600))
	}
	defer link.sup.CloseAll()
	link.registerOutboxStallSignal()
	cleaned := make(chan error, 1)
	go func() { cleaned <- link.ConnectOnce(ctx) }()
	defer func() { cancel(); <-cleaned }()
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not receive daemon heartbeat")
	}
	baseGoroutines := runtime.NumGoroutine()
	phase, stopPhase := context.WithCancel(ctx)
	var workers sync.WaitGroup
	runEvery := func(interval time.Duration, task func()) {
		workers.Go(func() {
			tick := time.NewTicker(interval)
			defer tick.Stop()
			for {
				select {
				case <-phase.Done():
					return
				case <-tick.C:
					task()
				}
			}
		})
	}
	for i := range logSamples {
		runEvery(8*time.Millisecond, func() {
			at := time.Now()
			writing.Add(1)
			logger.Info("soak activity", zap.String("output", variant))
			writing.Add(-1)
			logSamples[i] = append(logSamples[i], time.Since(at))
		})
	}
	payload := bytes.Repeat([]byte("soak upload line\n"), (8<<20)/17+1)[:8<<20]
	runEvery(20*time.Second, func() {
		if err := link.httpPutURLContext(phase, server.URL+"/upload", "text/plain", payload); err != nil && phase.Err() == nil {
			t.Error(err)
		}
	})
	watch := &stallWatchdog{link: link, now: time.Now, out: io.Discard}
	var memory, memoryAtMinute runtime.MemStats
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	catalog := newMCPServer(link, logger)
	for second := 0; second < 240; second++ {
		if second%20 == 0 {
			for range 20 {
				workers.Go(func() {
					id, err := link.sup.StartAgent(wire.SessionStart{RequestID: time.Now().Format(time.RFC3339Nano), Kind: wire.SessionKindShell, Workspace: dir})
					if err != nil {
						t.Error(err)
						return
					}
					catalog.prefetchRemoteCatalog(id)
				})
			}
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			check(ctx.Err())
		}
		watch.tick()
		if second == 7 { // Exercise the heartbeat cache while PTYs are running.
			link.sup.mu.Lock()
			time.AfterFunc(7*time.Second, link.sup.mu.Unlock)
		}
		if second == 59 {
			runtime.GC()
			runtime.ReadMemStats(&memoryAtMinute)
		}
	}
	stopPhase()
	workers.Wait()
	if fleet, services, tools := directoryReplies[0].Load(), directoryReplies[1].Load(), directoryReplies[2].Load(); fleet < 3 || services != 240 || tools != 240 {
		t.Fatalf("slow directory replies: fleet=%d services=%d conversation=%d", fleet, services, tools)
	}
	runtime.GC()
	runtime.ReadMemStats(&memory)
	finalGuard, _ := json.Marshal(guard.Export())
	info, _ := os.Stat(filepath.Join(dir, daemonEventOutboxFile))
	if memory.HeapAlloc > memoryAtMinute.HeapAlloc+48<<20 || runtime.NumGoroutine() > baseGoroutines+20 || info == nil || info.Size() > 256<<10 ||
		len(finalGuard)*100 < len(initialGuard)*95 || len(finalGuard)*100 > len(initialGuard)*105 {
		t.Error("daemon growth exceeded its budget")
	}
	cancel()
	<-relayDone
	p99 := func(samples []time.Duration) time.Duration {
		slices.Sort(samples)
		return samples[(len(samples)*99-1)/100]
	}
	if len(heartbeats) < 100 || len(pongs) < 100 || slices.Max(heartbeats) > 4*time.Second || slices.Max(pongs) > time.Second {
		t.Fatal("heartbeat or pong latency exceeded its budget")
	}
	logWrites := slices.Concat(logSamples[:]...)
	if len(startup) != 240 || seenDone.Load() != 240 || len(logWrites) < 100000 {
		t.Fatalf("workload: starts=%d, ends=%d, log writes=%d", len(startup), seenDone.Load(), len(logWrites))
	}
	startupP99, logP99, logMax := p99(startup), p99(logWrites), slices.Max(logWrites)
	t.Logf("startup p99 %v, log p99 %v, log max %v, heartbeat max %v, pong max %v, heap at 1m/end %d/%d", startupP99, logP99, logMax, slices.Max(heartbeats), slices.Max(pongs), memoryAtMinute.HeapAlloc, memory.HeapAlloc)
	if startupP99 > 2*time.Second || logP99 > 50*time.Millisecond || logMax > 500*time.Millisecond {
		t.Error("startup or log latency exceeded its budget")
	}
	if watch.samples.Load() < 200 || watch.episodes.Load() != 0 || slow.Load() == 0 || overlap.Load() == 0 ||
		masked.Load() == 0 || leaked.Load() != 0 {
		t.Errorf("watchdog or redaction failure: samples=%d episodes=%d slow=%d overlap=%d masked=%d leaked=%d",
			watch.samples.Load(), watch.episodes.Load(), slow.Load(), overlap.Load(), masked.Load(), leaked.Load())
	}
}
