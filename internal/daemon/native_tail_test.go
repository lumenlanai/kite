package daemon

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// nativeB64 造一段确定性伪随机字节的标准 base64（首字节取 PNG 头），长度恰为 n。
func nativeB64(n int, seed int64) string {
	raw := make([]byte, n*3/4+3)
	r := rand.New(rand.NewSource(seed))
	for i := range raw {
		raw[i] = byte(r.Intn(256))
	}
	copy(raw, "\x89PNG")
	return base64.StdEncoding.EncodeToString(raw)[:n]
}

func nativeRecord(t *testing.T, fields map[string]any) []byte {
	t.Helper()
	fields["timestamp"] = time.Now().UTC().Format(time.RFC3339Nano)
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func nativeUserImages(t *testing.T, uuid, text string, sizes []int) []byte {
	blocks := []any{map[string]any{"type": "text", "text": text}}
	for i, n := range sizes {
		blocks = append(blocks, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": nativeB64(n, int64(i))}})
	}
	return nativeRecord(t, map[string]any{"type": "user", "uuid": uuid, "parentUuid": "seed", "isSidechain": false, "userType": "external",
		"promptId": "p-" + uuid, "origin": map[string]any{"kind": "human"}, "message": map[string]any{"role": "user", "content": blocks}})
}

type nativeRigCase struct {
	ps     *ptySession
	tail   *claudeTodoTailer
	path   string
	frames chan wire.Frame
}

// newNativeRig：录好的 Claude 2.1.330 终端 + 对话投影 + 真实的原生记录读取器（同 F-PAIR 取证用例的搭法）。
func newNativeRig(t *testing.T) *nativeRigCase {
	t.Helper()
	sup, ps, _, _, _ := claudeRecordedRig(t, "2.1.330/image-only")
	ps.configureConv("claude-code", "2.1.330")
	r := &nativeRigCase{ps: ps, frames: make(chan wire.Frame, 64), path: filepath.Join(t.TempDir(), "native.jsonl")}
	sup.emit = func(f wire.Frame) {
		if f.Type == wire.TypeTermDelivered || f.Type == wire.TypeConvShape {
			r.frames <- f
		}
	}
	seed := nativeRecord(t, map[string]any{"type": "user", "uuid": "seed", "origin": map[string]any{"kind": "human"}, "message": map[string]any{"role": "user", "content": "开始"}})
	if err := os.WriteFile(r.path, append(seed, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	r.tail = &claudeTodoTailer{sup: sup, sess: ps, sessionID: ps.sessionID, transcript: "native", state: newClaudeTodoState()}
	r.tail.usageTail = &usageTranscriptTail{nativeTail: nativeTail{path: r.path}}
	r.tail.attach(r.path)
	r.tail.drainAndEmit()
	return r
}

// add 追加一行并让读取器追到文件尾；每次读完断言单个句柄持有的内存与行长无关（字面值 9 MiB）。
func (r *nativeRigCase) add(t *testing.T, line []byte) {
	t.Helper()
	f, err := os.OpenFile(r.path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write(append(line, '\n'))
	_ = f.Close()
	st, _ := os.Stat(r.path)
	for i := 0; i < 64 && r.tail.offset < st.Size(); i++ {
		r.tail.drainAndEmit()
		held := len(r.tail.partial)
		if r.tail.slim != nil {
			held += len(r.tail.slim.out) + len(r.tail.slim.strBuf)
		}
		if held > 9<<20 {
			t.Fatalf("reader holds %d bytes", held)
		}
	}
	r.tail.drainAndEmit()
}

func (r *nativeRigCase) expect(t *testing.T, id, text string, images int) {
	t.Helper()
	cmd := wire.TermDeliver{SessionID: r.ps.sessionID, DeliveryID: id, Text: text, Generation: "g-" + id, Source: "web"}
	dir := r.ps.sup.deliveryDir(r.ps.sessionID)
	led, err := loadDeliveryLedger(dir)
	if err != nil {
		t.Fatal(err)
	}
	e := newDeliveryEntry(cmd, deliveryHashOf(cmd), time.Now())
	e.Stage, e.Outcome = "entered", wire.DeliverWritten
	led.Entries = append(led.Entries, e)
	if err := saveDeliveryLedger(dir, led); err != nil {
		t.Fatal(err)
	}
	r.ps.pairExpect(cmd, attachmentSpecFor("claude-code"), images, nil)
	r.ps.sup.watchDAB1DeliveryPair(r.ps, cmd, cmd.Generation, wire.DeliverWritten, "", "pty")()
}

func (r *nativeRigCase) receipt(t *testing.T, id string) wire.TermDelivered {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case f := <-r.frames:
			var got wire.TermDelivered
			if f.Type == wire.TypeTermDelivered && f.Decode(&got) == nil && got.DeliveryID == id {
				return got
			}
		case <-deadline:
			t.Fatalf("no receipt for %s", id)
		}
	}
}

func (r *nativeRigCase) item(id string) *wire.ConvItem {
	for _, it := range r.ps.convProj.Snapshot(wire.ConvSnapshotRequest{Limit: convproj.MaxSnapshotItems}).Items {
		if it.ID == id || it.DeliveryID == id {
			return &it
		}
	}
	return nil
}

func TestNativeReadersKeepOversizedRecords(t *testing.T) {
	old := deliverPairTimeout
	deliverPairTimeout = 1500 * time.Millisecond // 生产 15 秒；只为跑得快，判定分支不变
	t.Cleanup(func() { deliverPairTimeout = old })
	const text = "这是google的插件逻辑，对我们有帮助么？"
	delivered := func(t *testing.T, r *nativeRigCase, id string) {
		t.Helper()
		if got := r.receipt(t, id); got.Outcome != wire.DeliverDelivered || got.Reason != "" {
			t.Fatalf("receipt %+v", got)
		}
		n := 0
		for _, it := range r.ps.convProj.Snapshot(wire.ConvSnapshotRequest{Limit: convproj.MaxSnapshotItems}).Items {
			if it.Kind == wire.ConvKindUser && it.DeliveryID == id {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("paired user items=%d", n)
		}
	}
	for _, tc := range []struct {
		name  string
		sizes []int
	}{
		{"claude-incident-8-images", []int{334632, 111880, 177792, 93412, 203344, 181340, 109824, 196220}}, // C1：当晚整行 1,410,010 字节
		{"claude-image-over-16MiB", []int{17000000}},                                                       // C2
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newNativeRig(t)
			line := nativeUserImages(t, "u-"+tc.name, text, tc.sizes)
			r.expect(t, tc.name, text, len(tc.sizes))
			r.add(t, line)
			delivered(t, r, tc.name)
		})
	}
	t.Run("claude-queued-image-over-16MiB", func(t *testing.T) { // C3
		r := newNativeRig(t)
		r.expect(t, "queued", text, 1)
		r.add(t, nativeRecord(t, map[string]any{"type": "queue-operation", "operation": "enqueue", "content": text}))
		if got := r.receipt(t, "queued"); got.Outcome != wire.DeliverWritten || got.Reason != "native_queued" {
			t.Fatalf("first receipt %+v", got)
		}
		prompt := []any{map[string]any{"type": "text", "text": text}, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": nativeB64(17000000, 9)}}}
		r.add(t, nativeRecord(t, map[string]any{"type": "attachment", "uuid": "att-1", "parentUuid": "seed",
			"attachment": map[string]any{"type": "queued_command", "prompt": prompt, "origin": map[string]any{"kind": "human"}}}))
		delivered(t, r, "queued")
		if it := r.item("queued"); it == nil || !it.Queued {
			t.Fatalf("queued user item %+v", it)
		}
	})
	toolUse := func(t *testing.T, r *nativeRigCase, id, name string, input map[string]any) {
		r.add(t, nativeRecord(t, map[string]any{"type": "assistant", "uuid": "a-" + id, "parentUuid": "seed",
			"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}}}}))
	}
	toolResult := func(t *testing.T, r *nativeRigCase, id string, content any, result map[string]any) {
		r.add(t, nativeRecord(t, map[string]any{"type": "user", "uuid": "r-" + id, "parentUuid": "a-" + id,
			"message":       map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": content}}},
			"toolUseResult": result}))
	}
	t.Run("claude-read-screenshot-result", func(t *testing.T) { // C4
		r := newNativeRig(t)
		toolUse(t, r, "toolu_shot", "Read", map[string]any{"file_path": "x.png"})
		data := nativeB64(663476, 3)
		toolResult(t, r, "toolu_shot", []any{map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": data}}},
			map[string]any{"type": "image", "file": map[string]any{"base64": data, "type": "image/png"}})
		it := r.item(r.ps.sessionID + ":toolu_shot")
		if it == nil || it.State != wire.ConvActionDone || it.ActionKind != wire.ConvActionImage || it.Image == nil || it.Image.Path != "x.png" {
			t.Fatalf("screenshot action %+v", it)
		}
	})
	t.Run("claude-write-truncated", func(t *testing.T) { // C5
		r := newNativeRig(t)
		toolUse(t, r, "toolu_write", "Write", map[string]any{"file_path": "big.txt", "content": "x"})
		body := strings.Repeat("一行文字\n", 3<<20/13)
		toolResult(t, r, "toolu_write", "File created successfully at: big.txt", map[string]any{"type": "create", "filePath": "big.txt", "content": body})
		it := r.item(r.ps.sessionID + ":toolu_write")
		if it == nil || len(it.Changes) != 1 || it.Changes[0].Diffable || it.Changes[0].Added != nil || it.Result == nil || it.Result.Bytes != 0 {
			t.Fatalf("truncated write %+v", it)
		}
		r.ps.convProj.FlushUnknown()
		for found := false; !found; {
			select {
			case f := <-r.frames:
				var shape wire.ConvShape
				found = f.Type == wire.TypeConvShape && f.Decode(&shape) == nil && shape.RecordType == "truncated_text" && shape.Field == "user" && shape.Count == 1
			case <-time.After(2 * time.Second):
				t.Fatal("no truncated_text diagnostic")
			}
		}
	})
	t.Run("codex-user-image-over-16MiB", func(t *testing.T) { // C6
		sup, ps, _, _ := drivingRig(t, codexAsyncTurnEnded)
		pairing := convproj.NewPairing()
		pairing.Expect(convproj.Delivery{ID: "codex-d1", Text: text})
		ps.convProj = convproj.New(convproj.Options{SessionID: ps.sessionID, Vendor: convproj.VendorCodex, Epoch: "e", Pairing: pairing})
		dir := t.TempDir()
		id := "44444444-4444-4444-8444-444444444444"
		path := filepath.Join(dir, "rollout-2026-12-16T00-00-00-"+id+".jsonl")
		meta, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": dir, "originator": "o"}})
		started, _ := json.Marshal(map[string]any{"type": "event_msg", "ordinal": 1, "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "payload": map[string]any{"type": "task_started", "turn_id": "t1"}})
		if err := os.WriteFile(path, append(append(meta, '\n'), append(started, '\n')...), 0o600); err != nil {
			t.Fatal(err)
		}
		attachCodexProtoPhase(ps, false)
		tail := &codexPanelTailer{sup: sup, sess: ps, sessionID: ps.sessionID, workspace: dir, origin: "o", state: newCodexPanelState()}
		tail.follow([]string{path}, true)
		tail.drainAndEmit()
		user, _ := json.Marshal(map[string]any{"type": "event_msg", "ordinal": 2, "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "payload": map[string]any{
			"type": "item_completed", "turn_id": "t1", "item": map[string]any{"type": "UserMessage", "id": "um1", "client_id": "codex-d1",
				"content": []any{map[string]any{"type": "text", "text": text}, map[string]any{"type": "image", "image_url": "data:image/png;base64," + nativeB64(17000000, 6)}}}}})
		f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		_, _ = f.Write(append(user, '\n'))
		_ = f.Close()
		for i := 0; i < 16; i++ {
			tail.drainAndEmit()
		}
		got := ps.convProj.Snapshot(wire.ConvSnapshotRequest{Limit: convproj.MaxSnapshotItems})
		n := 0
		for _, it := range got.Items {
			if it.Kind == wire.ConvKindUser && it.DeliveryID == "codex-d1" {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("codex user item paired=%d items=%d", n, len(got.Items))
		}
	})
}

type nativeSinkRecord struct {
	lines []nativeLine
	drops []nativeDrop
}

func (s *nativeSinkRecord) nativeLine(l nativeLine) {
	l.Data = bytes.Clone(l.Data)
	s.lines = append(s.lines, l)
}
func (s *nativeSinkRecord) nativeDrop(d nativeDrop) { s.drops = append(s.drops, d) }

func TestNativeTailSlimsOversizedLines(t *testing.T) {
	small := []byte(`{"type":"user","uuid":"s1","message":{"content":"短"}}`)
	image := []byte(`{"message":{"content":[{"type":"text","text":"看图"},{"type":"image","source":{"data":"` + nativeB64(1200000, 1) + `"}}]},"type":"user","uuid":"img"}`)
	dataURL := []byte(`{"type":"event_msg","payload":{"image_url":"data:image/png;base64,` + nativeB64(1100000, 2) + `","n":[1,true,null]}}`)
	// 「中」之后全是两字节转义：256 KiB 截断点恰好落在一个反斜杠之后。
	text := []byte(`{"type":"assistant","text":"中` + strings.Repeat(`\n`, 600000) + `","uuid":"txt"}`)
	var structure bytes.Buffer
	structure.WriteString(`{"type":"s","a":[`)
	for structure.Len() < 11<<20 {
		structure.WriteString(`"abcdefghij",`)
	}
	structure.WriteString(`"z"]}`)
	broken := []byte(`{"type":"user","a":"` + nativeB64(1100000, 4))
	lines := [][]byte{small, image, dataURL, text, structure.Bytes(), broken, small}
	var input []byte
	var offs []int64
	for _, l := range lines {
		offs = append(offs, int64(len(input)))
		input = append(append(input, l...), '\n')
	}
	offs = append(offs, int64(len(input)))
	feed := func(size int) *nativeSinkRecord {
		sink := &nativeSinkRecord{}
		var tail nativeTail
		for i := 0; i < len(input); i += size {
			chunk := input[i:min(i+size, len(input))]
			tail.offset += int64(len(chunk))
			tail.splitLines(chunk, sink)
		}
		return sink
	}
	want := feed(512 << 10)
	for _, size := range []int{1, 7} {
		if got := feed(size); !reflect.DeepEqual(got, want) {
			t.Fatalf("chunk size %d changed the output", size)
		}
	}
	if len(want.lines) != 5 || len(want.drops) != 2 {
		t.Fatalf("lines=%d drops=%d", len(want.lines), len(want.drops))
	}
	for i, l := range want.lines {
		if !json.Valid(l.Data) {
			t.Fatalf("line %d invalid JSON", i)
		}
	}
	at := []int{0, 1, 2, 3, 6}
	for i, l := range want.lines {
		if l.Start != offs[at[i]] || l.End != offs[at[i]+1] {
			t.Fatalf("line %d offsets %d-%d", i, l.Start, l.End)
		}
	}
	if !bytes.Equal(want.lines[0].Data, small) || want.lines[0].Slim != nil || !bytes.Equal(want.lines[4].Data, small) {
		t.Fatal("short line not passed through byte for byte")
	}
	var img struct {
		UUID    string
		Message struct {
			Content []struct {
				Source struct{ Data *string }
			}
		}
	}
	_ = json.Unmarshal(want.lines[1].Data, &img)
	if img.UUID != "img" || len(img.Message.Content) != 2 || img.Message.Content[1].Source.Data == nil || *img.Message.Content[1].Source.Data != "" ||
		want.lines[1].Slim.Binary != 1 || want.lines[1].Slim.RecordType != "user" {
		t.Fatalf("image line %s %+v", want.lines[1].Data[:min(200, len(want.lines[1].Data))], want.lines[1].Slim)
	}
	if !bytes.Contains(want.lines[2].Data, []byte(`"image_url":""`)) || want.lines[2].Slim.Binary != 1 {
		t.Fatal("data URL not emptied")
	}
	var txt struct{ Text, UUID string }
	if json.Unmarshal(want.lines[3].Data, &txt) != nil || txt.UUID != "txt" || !strings.HasPrefix(txt.Text, "中\n\n") || len(txt.Text) >= 600000 || want.lines[3].Slim.Text != 1 {
		t.Fatalf("text line slim %+v", want.lines[3].Slim)
	}
	if want.drops[0].Reason != "too_large" || want.drops[1].Reason != "invalid" || want.drops[0].Start != offs[4] || want.drops[1].Start != offs[5] {
		t.Fatalf("drops %+v", want.drops)
	}
	// 瘦身到一半克隆：原句柄与克隆从同一处喂完，交出的行相同。
	half := offs[1] + 1100000
	var tail nativeTail
	tail.offset = half
	tail.splitLines(input[:half], &nativeSinkRecord{})
	clone := tail.clone()
	a, b := &nativeSinkRecord{}, &nativeSinkRecord{}
	tail.offset = int64(len(input))
	tail.splitLines(input[half:], a)
	clone.offset = int64(len(input))
	clone.splitLines(input[half:], b)
	if !reflect.DeepEqual(a, b) || len(a.lines) != 4 || a.lines[0].Start != offs[1] {
		t.Fatalf("clone diverged: %d vs %d lines", len(a.lines), len(b.lines))
	}
}
