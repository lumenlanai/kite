package fullrelay

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/daemon/daemontest"
	"github.com/lumenlanai/kite/internal/relay"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

type backlogEntry struct {
	SessionID string     `json:"sessionId"`
	Frame     wire.Frame `json:"frame"`
}

type backlogDaemon struct {
	machine string
	path    string
	start   func()
}

func newBacklogDaemon(t *testing.T, auth *relay.MySQLStore, url string, streams int) backlogDaemon {
	t.Helper()
	machine := "backlog-" + uuid.NewString()
	token, err := relay.NewMysqlAuthn(auth, "", "", relay.MachineScope{}).IssueOwnedChecked(machine, "", relay.MachineScope{})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "event-outbox.json")
	disk := struct {
		Version        int              `json:"version"`
		MachineID      string           `json:"machineId"`
		NextSessionSeq map[string]int64 `json:"nextSessionSeq"`
		Entries        []backlogEntry   `json:"entries"`
	}{Version: 1, MachineID: machine, NextSessionSeq: make(map[string]int64, streams)}
	for i := range streams {
		session := fmt.Sprintf("pending-%03d", i)
		frame, err := wire.NewFrame(wire.TypeSessionDone, wire.SessionDone{SessionID: session, Code: "ok"})
		if err != nil {
			t.Fatal(err)
		}
		frame.DeliveryID, frame.SessionSeq = "delivery-"+session, 1
		disk.NextSessionSeq[session] = 1
		disk.Entries = append(disk.Entries, backlogEntry{SessionID: session, Frame: frame})
	}
	raw, err := json.Marshal(disk)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	link := daemontest.NewRelayLinkWithProbe(ctx, &daemontest.Config{
		RelayURL: "ws" + strings.TrimPrefix(url, "http") + "/v1/daemon/connect",
		Token:    token.Token, MachineID: machine, Hostname: machine, Workspace: dir,
		Heartbeat: 100 * time.Millisecond, ReconnectMin: 100 * time.Millisecond, ReconnectMax: time.Second,
	}, zap.NewNop(), func(context.Context, []string, daemontest.AgentDiscovery) []wire.AgentInfo { return nil })
	start := func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			link.Run(ctx)
		}()
		t.Cleanup(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("daemon did not stop after cancellation")
			}
		})
	}
	return backlogDaemon{machine: machine, path: path, start: start}
}

func backlogAuth(t *testing.T) *relay.MySQLStore {
	t.Helper()
	pg, err := relay.OpenMySQL(t.Context(), relaytest.RequireMySQLDSN(t), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pg.Close)
	return pg
}

func (d backlogDaemon) count(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile(d.path)
	if err != nil {
		t.Fatal(err)
	}
	var disk struct{ Entries []backlogEntry }
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatal(err)
	}
	return len(disk.Entries)
}

func (d backlogDaemon) assertAdmissions(t *testing.T, logs *observer.ObservedLogs, want int) {
	t.Helper()
	got := logs.FilterMessage("daemon 接入").FilterField(zap.String("machine", d.machine)).Len()
	if got != want {
		t.Fatalf("machine %s admitted %d times, want %d", d.machine, got, want)
	}
}

func assertBacklogNoOverload(t *testing.T, logs *observer.ObservedLogs) {
	t.Helper()
	closed := logs.FilterMessage("relay: terminal inbox ingress 并发已满，断开让 daemon 重投").Len()
	queued := logs.FilterMessage("relay: 可靠事件入站排队已满，暂停读取").Len()
	if closed != 0 || queued != 0 {
		t.Fatalf("reliable ingress became overloaded: slot disconnects=%d, queue warnings=%d", closed, queued)
	}
}

// Hold a batch of streams on MySQL row locks until its round can drain them.
func holdBacklog(t *testing.T, db *sql.DB, machine string, from, to int) *sql.Tx {
	t.Helper()
	ctx := dbpolicytest.FixtureContext(t.Context())
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	for i := from; i < to; i++ {
		_, err := tx.ExecContext(ctx, `INSERT INTO terminal_inbox_watermarks
			(machine_id,session_id,w_seq,w_delivery_id,w_type,w_payload_sha,updated_at)
			VALUES (?,?,0,'','','',?)`, machine, fmt.Sprintf("pending-%03d", i), time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
	}
	return tx
}

func TestDaemonBacklogDrainsAcrossRelayRestart(t *testing.T) {
	t.Setenv("KITE_RELAY_INBOX_WATERMARK_ONLY", "true")
	const streams = 120
	auth := backlogAuth(t)
	core, logs := observer.New(zap.DebugLevel)
	opts := Options{Edition: "solo", MySQL: true, Log: zap.New(core)}
	r := New(t, opts)
	var current atomic.Pointer[Relay]
	current.Store(r)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r := current.Load(); r != nil {
			r.Handler().ServeHTTP(w, req)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(server.Close)
	d := newBacklogDaemon(t, auth, server.URL, streams)
	db := auth.SqlDB()
	batches := []*sql.Tx{
		holdBacklog(t, db, d.machine, 0, 16),
		holdBacklog(t, db, d.machine, 16, streams-1),
		holdBacklog(t, db, d.machine, streams-1, streams),
	}
	// A single 16-frame window cannot exercise the old 32-slot global limit.
	daemons := []backlogDaemon{d}
	for range 2 {
		peer := newBacklogDaemon(t, auth, server.URL, 16)
		batches = append(batches, holdBacklog(t, db, peer.machine, 0, 16))
		daemons = append(daemons, peer)
	}
	closeRelay := func() {
		current.Store(nil)
		for _, daemon := range daemons {
			r.Host().(*relay.App).DisconnectMachineStreams(daemon.machine)
		}
		r.Close()
	}
	defer closeRelay()
	started := time.Now()
	for _, daemon := range daemons {
		daemon.start()
	}
	deadline := time.NewTimer(5 * time.Minute)
	defer deadline.Stop()
	sample := time.NewTicker(time.Second)
	defer sample.Stop()
	previous := streams
	next := func() int {
		t.Helper()
		select {
		case <-deadline.C:
			t.Fatalf("outbox still has %d entries after five minutes", previous)
		case <-sample.C:
		}
		assertBacklogNoOverload(t, logs)
		remaining := d.count(t)
		if remaining > previous {
			t.Fatalf("outbox grew from %d to %d entries", previous, remaining)
		}
		previous = remaining
		return remaining
	}
	if next() != streams {
		t.Fatal("relay ACKed a delivery while every watermark was locked")
	}
	deliveries := make(map[string]struct{})
	for _, entry := range logs.FilterMessage("relay: 收到可靠事件").FilterField(zap.String("machine", d.machine)).All() {
		deliveries[entry.ContextMap()["delivery"].(string)] = struct{}{}
	}
	if got := len(deliveries); got < 1 || got > 16 {
		t.Fatalf("blocked relay received %d distinct delivery IDs, want 1..16", got)
	}
	for _, peerBatch := range batches[3:] {
		if err := peerBatch.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	for round, blocked := range batches[:3] {
		for logs.FilterMessage("daemon 接入").FilterField(zap.String("machine", d.machine)).Len() <= round {
			next()
		}
		roundStart := next()
		if roundStart == 0 {
			t.Fatalf("relay round %d began with no backlog", round+1)
		}
		if err := blocked.Rollback(); err != nil {
			t.Fatal(err)
		}
		for next() == roundStart {
		}
		if round < 2 {
			closeRelay()
			r = New(t, opts)
			current.Store(r)
		}
	}
	for previous != 0 {
		next()
	}
	raw, err := os.ReadFile(d.path)
	if err != nil {
		t.Fatal(err)
	}
	var disk struct {
		Epoch          string
		NextSessionSeq map[string]int64
	}
	if err := json.Unmarshal(raw, &disk); err != nil || disk.Epoch == "" || len(disk.NextSessionSeq) != 0 {
		t.Fatalf("negotiated outbox retained watermarks after restart: %d, %v", len(disk.NextSessionSeq), err)
	}
	d.assertAdmissions(t, logs, 3)
	t.Logf("drained %d streams across three relay connections in %s", streams, time.Since(started))
}

func TestReliableIngressFairAcrossMachines(t *testing.T) {
	auth := backlogAuth(t)
	core, logs := observer.New(zap.InfoLevel)
	r := New(t, Options{Edition: "solo", MySQL: true, Log: zap.New(core)})
	server := httptest.NewServer(r.Handler())
	t.Cleanup(server.Close)
	var daemons []backlogDaemon
	for range 3 {
		d := newBacklogDaemon(t, auth, server.URL, 60)
		defer r.Host().(*relay.App).DisconnectMachineStreams(d.machine)
		daemons = append(daemons, d)
	}
	for _, d := range daemons {
		d.start()
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	deadline := time.NewTimer(5 * time.Minute)
	defer deadline.Stop()
	for {
		select {
		case <-deadline.C:
			for _, d := range daemons {
				t.Logf("machine %s has %d outbox entries", d.machine, d.count(t))
			}
			t.Fatal("outboxes did not drain")
		case <-tick.C:
		}
		assertBacklogNoOverload(t, logs)
		remaining := 0
		for _, d := range daemons {
			remaining += d.count(t)
		}
		if remaining == 0 {
			for _, d := range daemons {
				d.assertAdmissions(t, logs, 1)
			}
			return
		}
	}
}
