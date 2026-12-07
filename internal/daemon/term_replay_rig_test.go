package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 回放真机录下的终端字节：每收到一段约定的写入，就把下一段录制喂给模拟终端
// （Claude 草稿提交、codex 提问作答共用）。

// writesOf 取出假终端收到的、整次写入恰好是 key 的那几次的时刻；key 为空取全部。
func writesOf(b *promptWriteRecorder, key string) (at []time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, w := range b.writes {
		if key == "" || w.data == key {
			at = append(at, w.at)
		}
	}
	return at
}

type termReplaySegment struct {
	File  string `json:"file"`
	Write string `json:"write"`
	Stall *struct {
		QueryEnd int     `json:"query_end"`
		Freeze   float64 `json:"freeze_s"`
	} `json:"stall"`
	data []byte
}

type termReplayBackend struct {
	promptWriteRecorder
	afterWrite func([]byte)
	mu         sync.Mutex
	ps         *ptySession
	segments   []termReplaySegment
	next       int
	pending    string
	remaining  []byte
	timer      *time.Timer
	stallEnd   time.Time
}

func (b *termReplayBackend) feed(data []byte) {
	b.ps.emuMu.Lock()
	b.ps.modes.scan(data)
	writeSanitized(b.ps.emu, &b.ps.emuSan, data)
	b.ps.emuMu.Unlock()
	select {
	case b.ps.outputTick <- struct{}{}:
	default:
	}
}

func (b *termReplayBackend) releaseLocked() {
	if b.remaining == nil {
		return
	}
	b.feed(b.remaining)
	b.remaining = nil
	b.stallEnd = time.Now()
}

func (b *termReplayBackend) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, _ = b.promptWriteRecorder.Write(data)
	if b.afterWrite != nil {
		b.afterWrite(data)
	}
	if b.remaining != nil && terminalReplyOnly(data) {
		b.timer.Stop()
		b.releaseLocked()
		return len(data), nil
	}
	b.pending += string(data)
	if b.next < len(b.segments) && strings.HasSuffix(b.pending, b.segments[b.next].Write) {
		seg := b.segments[b.next]
		b.next++
		b.pending = ""
		if seg.Stall != nil {
			b.feed(seg.data[:seg.Stall.QueryEnd])
			b.remaining = seg.data[seg.Stall.QueryEnd:]
			b.timer = time.AfterFunc(time.Duration(seg.Stall.Freeze*float64(time.Second)), func() { b.mu.Lock(); defer b.mu.Unlock(); b.releaseLocked() })
		} else {
			b.feed(seg.data)
		}
	}
	return len(data), nil
}

func termReplayRig(t *testing.T, vendorDir, version string) (*ProcSupervisor, *ptySession, *termReplayBackend) {
	t.Helper()
	dir := filepath.Join("testdata", vendorDir, version)
	raw, err := os.ReadFile(filepath.Join(dir, "record.json"))
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		Segments []termReplaySegment `json:"segments"`
		Size     [2]uint16           `json:"size"`
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	for i := range record.Segments {
		record.Segments[i].data, err = os.ReadFile(filepath.Join(dir, record.Segments[i].File))
		if err != nil {
			t.Fatal(err)
		}
	}
	b := &termReplayBackend{segments: record.Segments, next: 1}
	vendor := "codex"
	if vendorDir == "claude_delivery" {
		vendor = "claude-code"
	}
	ctx, cancel := context.WithCancel(context.Background())
	sup := NewProcSupervisor(ctx, &Config{}, func(wire.Frame) {}, nil, zap.NewNop())
	sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "sessions.json")}
	cols, rows := record.Size[0], record.Size[1]
	if cols == 0 || rows == 0 {
		cols, rows = 100, 30
	}
	ps := newPTYSession(sup, "s-term-replay", ttySpecFor(vendor), "", b, cols, rows)
	ps.convVendor = vendor
	sup.sessions[ps.sessionID] = ps
	sup.sessMeta[ps.sessionID] = sessionMeta{agent: vendor, vendor: vendor}
	t.Cleanup(func() { cancel(); closeFixtureEmulator(ps) })
	b.ps = ps
	first := b.segments[0]
	if first.Stall != nil {
		b.feed(first.data[:first.Stall.QueryEnd])
		b.feed(first.data[first.Stall.QueryEnd:])
	} else {
		b.feed(first.data)
	}
	t.Cleanup(func() {
		b.mu.Lock()
		if b.timer != nil {
			b.timer.Stop()
		}
		b.mu.Unlock()
	})
	return sup, ps, b
}
