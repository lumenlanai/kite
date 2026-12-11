package daemon

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

func waitingOf(items []wire.ConvItem) *wire.ConvItem {
	for i := range items {
		if items[i].Kind == wire.ConvKindWaiting {
			return &items[i]
		}
	}
	return nil
}

func TestClaudeCompactScreenReadsStatusRowOnly(t *testing.T) {
	for _, tt := range []struct {
		sample, status string
		height         int
		want           convproj.CompactScreen
	}{
		{"compact_short_120x40", "Compacting conversation…", 40, convproj.CompactScreenCompacting},
		{"compact_big_120x30", "Garnishing…", 30, convproj.CompactScreenOther},
	} {
		t.Run(tt.sample, func(t *testing.T) {
			stem := filepath.Join("testdata", "term_compact", tt.sample)
			raw, err := os.ReadFile(stem + ".pty")
			if err != nil {
				t.Fatal(err)
			}
			cuts, err := os.ReadFile(stem + ".cuts")
			if err != nil {
				t.Fatal(err)
			}
			emu := drainedEmu(t, 120, tt.height)
			pos := 0
			for _, cut := range strings.Fields(string(cuts)) {
				end, err := strconv.Atoi(cut)
				if err != nil || end <= pos || end > len(raw) {
					t.Fatalf("录制切点 %q 无效：%v", cut, err)
				}
				if _, err := emu.Write(raw[pos:end]); err != nil {
					t.Fatal(err)
				}
				pos = end
				screen := convCanonicalScreen([]byte(convViewport(emu)))
				rows := strings.Split(screen, "\n")
				if _, _, ok := inputBoxRows("claude-code", rows); !ok || !strings.Contains(screen, tt.status) {
					continue
				}
				if got := claudeCompactScreen(screen); got != tt.want {
					t.Fatalf("真实状态屏应识别为 %v，得到 %v：\n%s", tt.want, got, screen)
				}
				// 构造正文行，保留短语和真实帧的输入框。
				for i, row := range rows {
					if strings.Contains(row, tt.status) {
						rows[i] = "Compacting conversation… 是这次要修的字样"
					}
				}
				if got := claudeCompactScreen(strings.Join(rows, "\n")); got != convproj.CompactScreenUnknown {
					t.Fatalf("正文里的字样不应当成状态行：%v", got)
				}
				return
			}
			t.Fatalf("录制里未见输入框与状态 %q 同时出现", tt.status)
		})
	}
}

// reopenLargeLine is one record of the real Claude Code transcript fixture,
// with the identifiers that must differ between copies.
type reopenLargeLine struct {
	raw       []byte
	ids       []string
	timestamp string
}

func loadReopenLarge(t *testing.T) []reopenLargeLine {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "convproj", "testdata", "claude", "reopen-large.jsonl.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	var out []reopenLargeLine
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var rec struct {
			Type      string  `json:"type"`
			UUID      string  `json:"uuid"`
			Parent    *string `json:"parentUuid"`
			Timestamp string  `json:"timestamp"`
			Origin    *struct {
				Kind string `json:"kind"`
			} `json:"origin"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		// Scrubbing also masked the origin.kind enum. The 5-byte value on typed
		// user prompts is "human" (the 17-byte one is "task-notification");
		// restore it so these 43 real prompts count as user messages again.
		var prompt string
		if rec.Type == "user" && rec.Origin != nil && rec.Origin.Kind == "xxxxx" && json.Unmarshal(rec.Message.Content, &prompt) == nil {
			line = bytes.Replace(line, []byte(`"origin":{"kind":"xxxxx"}`), []byte(`"origin":{"kind":"human"}`), 1)
		}
		ids := []string{rec.UUID}
		if rec.Parent != nil {
			ids = append(ids, *rec.Parent)
		}
		var blocks []struct {
			Type      string `json:"type"`
			ID        string `json:"id"`
			ToolUseID string `json:"tool_use_id"`
		}
		if json.Unmarshal(rec.Message.Content, &blocks) == nil {
			for _, b := range blocks {
				if b.Type == "tool_use" {
					ids = append(ids, b.ID)
				}
				if b.Type == "tool_result" {
					ids = append(ids, b.ToolUseID)
				}
			}
		}
		ids = slices.DeleteFunc(ids, func(id string) bool { return id == "" })
		slices.Sort(ids)
		out = append(out, reopenLargeLine{raw: line, ids: slices.Compact(ids), timestamp: rec.Timestamp})
	}
	return out
}

// copyOf rewrites one record for copy k: record and tool identifiers get a copy
// prefix so copies never overwrite each other, and copy k starts k*shift after
// copy 0. The whole timeline moves a year back so every copy stays history.
func (l reopenLargeLine) copyOf(t *testing.T, k int, shift time.Duration) []byte {
	out := l.raw
	for _, id := range l.ids {
		out = bytes.ReplaceAll(out, []byte(`"`+id+`"`), []byte(fmt.Sprintf(`"c%d-%s"`, k, id)))
	}
	if l.timestamp != "" {
		at, err := time.Parse(time.RFC3339Nano, l.timestamp)
		if err != nil {
			t.Fatal(err)
		}
		moved := at.Add(time.Duration(k)*shift - 365*24*time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
		out = bytes.Replace(out, []byte(`"timestamp":"`+l.timestamp+`"`), []byte(`"timestamp":"`+moved+`"`), 1)
	}
	return out
}

// C5: a long, still running Claude Code session opens with a light first
// window, and building the navigation index does not stall transcript intake.
func TestConvSnapshotLongClaudeSessionFirstPaint(t *testing.T) {
	const sid, minItems, copyShift = "s-first-paint", 50000, 48 * time.Hour
	began := time.Now()
	source := loadReopenLarge(t)
	sup, sink := hardeningSup(t)
	ps := newPTYSession(sup, sid, ttySpecFor("claude-code"), "", &promptWriteRecorder{}, 100, 35)
	ps.configureConv("claude-code")
	sup.mu.Lock()
	sup.sessions[sid] = ps
	sup.mu.Unlock()
	t.Cleanup(func() {
		sup.mu.Lock()
		delete(sup.sessions, sid)
		sup.mu.Unlock()
		closeFixtureEmulator(ps)
	})

	var offset int64
	linesOf := func(k int) []convproj.Line {
		out := make([]convproj.Line, 0, len(source))
		for _, l := range source {
			data := l.copyOf(t, k, copyShift)
			out = append(out, convproj.Line{Data: data, Off: offset, End: offset + int64(len(data)) + 1})
			offset += int64(len(data)) + 1
		}
		return out
	}
	itemCount := func() int { return len(ps.convProj.RecordNoFinalize(convproj.RecordOptions{}).Items) }
	ps.convProj.FeedBatchNoDefer(linesOf(0), time.Now().UnixMilli())
	perCopy := itemCount()
	if perCopy == 0 {
		t.Fatal("fixture projected no items")
	}
	copies := (minItems + perCopy - 1) / perCopy
	for k := 1; k < copies; k++ {
		ps.convProj.FeedBatchNoDefer(linesOf(k), time.Now().UnixMilli())
	}
	items := itemCount()
	loaded := time.Since(began)
	if items < minItems {
		t.Fatalf("fixture invalid: %d copies projected %d items, need %d", copies, items, minItems)
	}

	// The session keeps running: later records arrive 20 lines at a time.
	tail := linesOf(copies)
	var tailMu sync.Mutex
	// feed returns how long the appender waited for the projection lock, and
	// how long the whole append took. The wait is probed with a no-op under the
	// same lock right before FeedBatch, so parsing the 20 records (slow under
	// -race) does not count as waiting.
	feed := func() (wait, total time.Duration) {
		tailMu.Lock()
		defer tailMu.Unlock()
		if len(tail) < 20 {
			t.Error("tail records exhausted")
			return 0, 0
		}
		batch := tail[:20]
		tail = tail[20:]
		start := time.Now()
		ps.convProj.Epoch()
		wait = time.Since(start)
		ps.convProj.FeedBatch(batch, time.Now().UnixMilli())
		return wait, time.Since(start)
	}
	frameFor := func(requestID string) wire.Frame {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		for i := len(sink.frames) - 1; i >= 0; i-- {
			var env struct {
				RequestID string `json:"requestId"`
			}
			f := sink.frames[i]
			if f.Type == wire.TypeConvSnapshot && f.Decode(&env) == nil && env.RequestID == requestID {
				return f
			}
		}
		t.Fatalf("no snapshot frame for %s", requestID)
		return wire.Frame{}
	}

	// ① and ②: first-paint requests while the transcript keeps growing.
	stop := make(chan struct{})
	fed := make(chan struct{})
	go func() {
		defer close(fed)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				feed()
			}
		}
	}()
	var paint []time.Duration
	maxBytes := 0
	for i := range 20 {
		id := fmt.Sprintf("first-%d", i)
		start := time.Now()
		sup.SnapshotConv(wire.ConvSnapshotRequest{SessionID: sid, RequestID: id, Limit: 60})
		paint = append(paint, time.Since(start))
		maxBytes = max(maxBytes, len(frameFor(id).Payload))
		time.Sleep(10 * time.Millisecond)
	}
	close(stop)
	<-fed
	slices.Sort(paint)
	p95 := paint[18]

	// ③: an index rebuild runs while the next records arrive.
	var maxWait, maxFeed time.Duration
	for i := range 20 {
		done := make(chan struct{})
		go func() {
			defer close(done)
			sup.SnapshotConv(wire.ConvSnapshotRequest{SessionID: sid, RequestID: fmt.Sprintf("index-%d", i), IndexOnly: true})
		}()
		time.Sleep(2 * time.Millisecond)
		wait, total := feed()
		maxWait, maxFeed = max(maxWait, wait), max(maxFeed, total)
		<-done
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("C5 items=%d copies=%d load=%v firstPaintP95=%v firstPaintMaxBytes=%d maxLockWaitDuringIndex=%v maxFeedDuringIndex=%v",
		items, copies, loaded, p95, maxBytes, maxWait, maxFeed)
	if p95 > 200*time.Millisecond {
		t.Errorf("first paint p95 = %v, want <= 200ms", p95)
	}
	if maxBytes > 128<<10 {
		t.Errorf("first paint payload = %d bytes, want <= 128KiB", maxBytes)
	}
	// Half of the baseline measured on CI with the cache removed (13.714ms).
	if limit := 13714 * time.Microsecond / 2; maxWait > limit {
		t.Errorf("transcript intake waited %v during index builds, want <= %v", maxWait, limit)
	}

	// ④: the index from the cached path equals a full recount of every item.
	sup.SnapshotConv(wire.ConvSnapshotRequest{SessionID: sid, RequestID: "index-final", IndexOnly: true})
	var got wire.ConvSnapshot
	if err := frameFor("index-final").Decode(&got); err != nil || got.Index == nil {
		t.Fatalf("index snapshot: %v", err)
	}
	all := ps.convProj.RecordNoFinalize(convproj.RecordOptions{}).Items
	order := make([]*wire.ConvItem, len(all))
	for i := range all {
		order[i] = &all[i]
	}
	raw, err := json.Marshal(convproj.BuildNavIndex(order, 0))
	if err != nil {
		t.Fatal(err)
	}
	var want wire.ConvIndex
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if len(want.Entries) == 0 || !reflect.DeepEqual(*got.Index, want) {
		t.Fatalf("index differs from full recount: got %d entries total %d, want %d entries total %d",
			len(got.Index.Entries), got.Index.Total, len(want.Entries), want.Total)
	}
}
