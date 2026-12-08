package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

type parityRow struct {
	ID, Title, Level string
	Check            map[string]any
	Cells            map[string]struct{ State, Reason string }
}

func parityMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestConversationCarriersMatchParityContract(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		if !filepath.IsLocal(name) {
			t.Fatalf("invalid sample or contract path %q", name)
		}
		data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(name)))
		parityMust(t, err)
		return data
	}
	var contract struct {
		Schema               string
		Version              int
		Carriers             []string
		WorkspacePlaceholder string
		Actions              []struct {
			ID, Text    string
			Attachments []string
			Interrupt   bool
		}
		Samples map[string]struct {
			File, Agent string
			Supplements []struct {
				File, Reason string
				Rows         []string
			}
		}
		Rows       []parityRow
		ACPUpdates []struct{ Type, Use, Reason string }
	}
	parityMust(t, json.Unmarshal(read("contracts/conv-carrier-parity.json"), &contract))
	if contract.Schema != "kite.conv-carrier-parity" || contract.Version != 1 || contract.WorkspacePlaceholder == "" ||
		!slices.Equal(contract.Carriers, []string{"claude-code", "codex", "opencode", "acp"}) || len(contract.Actions) != 4 {
		t.Fatal("invalid carrier parity contract")
	}
	validReason := func(reason string) bool {
		return strings.TrimSpace(reason) != "" && utf8.RuneCountInString(reason) <= 120
	}
	byID := make(map[string]parityRow)
	for _, row := range contract.Rows {
		if byID[row.ID].ID != "" || row.ID == "" || row.Title == "" || len(row.Cells) != len(contract.Carriers) || !validParityCheck(row) {
			t.Fatalf("invalid contract row %+v", row)
		}
		byID[row.ID] = row
		for _, carrier := range contract.Carriers {
			cell := row.Cells[carrier]
			if cell.State != "required" && ((cell.State != "optional" && cell.State != "none") || !validReason(cell.Reason)) {
				t.Fatalf("invalid cell %s/%s: %+v", row.ID, carrier, cell)
			}
		}
	}
	updates := make(map[string]string)
	for _, entry := range contract.ACPUpdates {
		if updates[entry.Type] != "" || entry.Type == "" ||
			(entry.Use != "handled" && entry.Use != "projected" && (entry.Use != "ignored" || !validReason(entry.Reason))) {
			t.Fatalf("invalid ACP update %+v", entry)
		}
		updates[entry.Type] = entry.Use
	}
	codex, acpSample := contract.Samples["codex"], contract.Samples["acp"]
	mainCodex, mainACP := read(codex.File), read(acpSample.File)
	if len(contract.Samples) != 2 || acpSample.Agent != "antigravity" || len(acpSample.Supplements) != 0 ||
		len(mainCodex) > 256<<10 || len(mainACP) > 256<<10 {
		t.Fatal("invalid parity samples")
	}
	supplemented := make(map[string]bool)
	for _, sample := range codex.Supplements {
		read(sample.File)
		if len(sample.Rows) == 0 || !validReason(sample.Reason) {
			t.Fatalf("invalid supplement %+v", sample)
		}
		for _, id := range sample.Rows {
			row, ok := byID[id]
			if !ok || supplemented[id] || row.Cells["codex"].State == "optional" {
				t.Fatalf("invalid supplement row %q", id)
			}
			supplemented[id] = true
		}
	}

	t.Run("codex", func(t *testing.T) {
		t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.conf"))
		var clientIDs []string
		for line := range bytes.SplitSeq(bytes.TrimSpace(mainCodex), []byte("\n")) {
			var record struct {
				Payload struct {
					Item struct {
						Type     string
						ClientID string `json:"client_id"`
					}
				}
			}
			parityMust(t, json.Unmarshal(line, &record))
			if item := record.Payload.Item; item.Type == "UserMessage" {
				clientIDs = append(clientIDs, item.ClientID)
			}
		}
		if len(clientIDs) != len(contract.Actions) || slices.Contains(clientIDs, "") {
			t.Fatalf("recorded delivery IDs: %v", clientIDs)
		}
		sink := &frameSink{}
		p := NewProcSupervisor(t.Context(), &Config{}, sink.emit, nil, zap.NewNop())
		replay := func(id string, data []byte, cwd string, pair bool) (*ptySession, *codexPanelTailer) {
			dir := t.TempDir()
			ps := &ptySession{sup: p, sessionID: id, workspace: dir}
			ps.configureConv("codex")
			p.mu.Lock()
			p.sessions[id], p.sessMeta[id] = ps, sessionMeta{vendor: "codex"}
			p.mu.Unlock()
			if pair {
				for i, action := range contract.Actions {
					cmd := wire.TermDeliver{DeliveryID: clientIDs[i], Text: action.Text}
					for _, name := range action.Attachments {
						cmd.Attachments = append(cmd.Attachments, wire.DeliverAttachment{Path: filepath.Join(dir, name), Name: name, Mime: "image/png"})
					}
					ps.pairExpect(cmd, attachmentSpecFor("codex"), len(cmd.Attachments), nil)
				}
			}
			source, _ := json.Marshal(cwd)
			target, _ := json.Marshal(dir)
			chunk := strings.ReplaceAll(string(data), string(source[1:len(source)-1]), string(target[1:len(target)-1]))
			tailer := &codexPanelTailer{sup: p, sess: ps, sessionID: id, workspace: dir, state: newCodexPanelState()}
			ps.convCatchUp(true)
			tailer.emit(tailer.feed([]byte(chunk)))
			ps.convCatchUp(false)
			return ps, tailer
		}
		ps, tailer := replay("parity-codex", mainCodex, contract.WorkspacePlaceholder, true)
		parityCheckRows(t, p, sink, ps.convProj.Snapshot(wire.ConvSnapshotRequest{}), "codex", contract.Rows, func(id string) bool { return !supplemented[id] })
		probe := `{"type":"event_msg","payload":{"type":"task_started","turn_id":"probe"}}
{"type":"event_msg","payload":{"type":"kite_parity_probe"}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"probe"}}
`
		tailer.emit(tailer.feed([]byte(probe)))
		ps.flushConvLines(true)
		parityCheckProbe(t, p, sink, ps.sessionID, "event_msg:kite_parity_probe")
		for i, sample := range codex.Supplements {
			data := read(sample.File)
			line, _, _ := bytes.Cut(data, []byte("\n"))
			var meta struct {
				Type    string
				Payload struct{ Cwd string }
			}
			parityMust(t, json.Unmarshal(line, &meta))
			if meta.Type != "session_meta" || meta.Payload.Cwd == "" {
				t.Fatalf("supplement %s has no recorded workspace", sample.File)
			}
			ps, _ := replay(fmt.Sprintf("parity-codex-sup%d", i+1), data, meta.Payload.Cwd, false)
			parityCheckRows(t, p, sink, ps.convProj.Snapshot(wire.ConvSnapshotRequest{}), "codex", contract.Rows, func(id string) bool { return slices.Contains(sample.Rows, id) })
		}
	})

	t.Run("acp", func(t *testing.T) {
		dir := t.TempDir()
		self, err := os.Executable()
		parityMust(t, err)
		file, err := filepath.Abs(filepath.Join("..", "..", acpSample.File))
		parityMust(t, err)
		for key, value := range map[string]string{"KITE_DAEMON_CONF_FILE": filepath.Join(dir, "daemon.conf"),
			"KITE_ACP_FAKE_ENTRY": "main", "KITE_ACP_FAKE_MODE": "replay", "KITE_ACP_FAKE_TRACE": filepath.Join(dir, "trace.jsonl"),
			"KITE_ACP_FAKE_REPLAY": file, "KITE_ACP_FAKE_WORKSPACE": dir} {
			t.Setenv(key, value)
		}
		sink := &frameSink{}
		events := make(chan wire.Frame, 512)
		p := NewProcSupervisor(t.Context(), &Config{Workspace: dir, AgentBins: map[string]AgentSpec{acpSample.Agent: {Bin: self}}}, func(f wire.Frame) {
			sink.emit(f)
			if f.Type == wire.TypeConvEvent || f.Type == wire.TypeConvTurn {
				events <- f
			}
		}, nil, zap.NewNop())
		defer p.CloseAll()
		sid, err := p.StartAgent(wire.SessionStart{Agent: "agy", Workspace: dir, Transport: wire.SessionTransportACP, RunID: "parity"})
		parityMust(t, err)
		s := p.acpSessionFor(sid)
		if s == nil {
			t.Fatal("ACP session was not registered")
		}
		var imageData bytes.Buffer
		parityMust(t, png.Encode(&imageData, image.NewRGBA(image.Rect(0, 0, 8, 8))))
		for _, action := range contract.Actions {
			cmd := wire.TermDeliver{SessionID: sid, DeliveryID: "parity-" + action.ID, Text: action.Text}
			cmd.Generation = "d:" + cmd.DeliveryID
			for _, name := range action.Attachments {
				path := filepath.Join(dir, name)
				parityMust(t, os.WriteFile(path, imageData.Bytes(), 0600))
				cmd.Attachments = append(cmd.Attachments, wire.DeliverAttachment{Path: path, Name: name, Mime: "image/png", Size: int64(imageData.Len())})
			}
			if receipt := s.Deliver(cmd); receipt.Outcome == wire.DeliverFailed || receipt.Outcome == wire.DeliverReady {
				t.Fatalf("ACP delivery %s: %+v", action.ID, receipt)
			}
			parityWaitACPTurn(t, events, s, action.ID, action.Interrupt)
		}
		snapshot, ok := p.ConversationSnapshot(sid)
		if !ok {
			t.Fatal("ACP conversation is unavailable")
		}
		parityCheckRows(t, p, sink, snapshot, "acp", contract.Rows, func(string) bool { return true })
		for _, line := range strings.Split(strings.TrimSpace(string(mainACP)), "\n") {
			var rec struct {
				Method string
				Params struct{ Update dshUpdate }
			}
			parityMust(t, json.Unmarshal([]byte(line), &rec))
			if rec.Method == "session/update" && updates[rec.Params.Update.SessionUpdate] == "" {
				t.Fatalf("sample has unlisted update %q", rec.Params.Update.SessionUpdate)
			}
		}
		for name, use := range updates {
			if use == "ignored" {
				s.handleNotification("session/update", json.RawMessage(fmt.Sprintf(`{"update":{"sessionUpdate":%q}}`, name)))
			}
		}
		s.handleNotification("session/update", json.RawMessage(`{"update":{"sessionUpdate":"kite_parity_probe"}}`))
		parityCheckProbe(t, p, sink, sid, "update:kite_parity_probe")
	})
}

func validParityCheck(row parityRow) bool {
	c := row.Check
	switch row.Level {
	case "edit":
		return len(c) == 1 && c["edit"] == true
	case "frame":
		frame, _ := c["frame"].(string)
		return len(c) == 1 && frame != ""
	case "diagnostics":
		return len(c) == 1 && c["diagnostics"] == "empty"
	case "session", "offsample":
		return len(c) == 0
	case "item":
		kind, _ := c["kind"].(string)
		path, _ := c["path"].(string)
		_, equals := c["equals"]
		return kind != "" && (len(c) == 1 || path != "" && (len(c) == 2 && !equals || len(c) == 3 && equals))
	default:
		return false
	}
}

func parityWaitACPTurn(t *testing.T, events <-chan wire.Frame, s *acpSession, id string, interrupt bool) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case f := <-events:
			var turn wire.ConvTurn
			if f.Type == wire.TypeConvTurn && f.Decode(&turn) == nil && turn.State != wire.ConvTurnRunning {
				return
			}
			var delta wire.ConvDelta
			if interrupt && f.Type == wire.TypeConvEvent && f.Decode(&delta) == nil && delta.Item != nil && delta.Item.Kind == wire.ConvKindText {
				parityMust(t, s.Cancel())
				interrupt = false
			}
		case <-deadline:
			t.Fatalf("no terminal ACP turn frame for %s", id)
		}
	}
}

func parityCheckRows(t *testing.T, p *ProcSupervisor, sink *frameSink, snap wire.ConvSnapshot, carrier string, rows []parityRow, include func(string) bool) {
	t.Helper()
	var items []map[string]any
	b, err := json.Marshal(snap.Items)
	if err != nil || json.Unmarshal(b, &items) != nil {
		t.Fatal("parity items cannot be converted to JSON")
	}
	for _, row := range rows {
		state := row.Cells[carrier].State
		if !include(row.ID) || state == "optional" || row.Level == "session" || row.Level == "offsample" {
			continue
		}
		has := false
		switch row.Level {
		case "item":
			path, _ := row.Check["path"].(string)
			has = slices.ContainsFunc(items, func(item map[string]any) bool {
				return item["kind"] == row.Check["kind"] && (path == "" || parityValue(item, strings.Split(path, "."), row.Check))
			})
		case "frame":
			has = len(parityFrames(sink, snap.SessionID, wire.Type(row.Check["frame"].(string)))) > 0
		case "diagnostics":
			p.mu.Lock()
			meta, ok := p.sessMeta[snap.SessionID]
			has = ok && len(meta.convShapes) == 0
			p.mu.Unlock()
			has = has && len(parityFrames(sink, snap.SessionID, wire.TypeConvShape)) == 0
		case "edit":
			for _, item := range snap.Items {
				if i := slices.IndexFunc(item.Changes, func(c wire.ConvChange) bool { return c.Diffable }); i >= 0 {
					p.EditConv(wire.ConvEditRequest{SessionID: snap.SessionID, RequestID: "parity-edit", ActionID: item.ID, Index: i})
					var reply wire.ConvEdit
					frames := parityFrames(sink, snap.SessionID, wire.TypeConvEdit)
					has = len(frames) == 1 && frames[0].Decode(&reply) == nil && reply.OK && reply.Patch != ""
					break
				}
			}
		}
		if has != (state == "required") {
			t.Errorf("%s/%s (%s): got %t", carrier, row.ID, state, has)
		}
	}
}

func parityValue(value any, path []string, check map[string]any) bool {
	if list, ok := value.([]any); ok && len(path) > 0 {
		return slices.ContainsFunc(list, func(item any) bool { return parityValue(item, path, check) })
	}
	if len(path) > 0 {
		fields, ok := value.(map[string]any)
		return ok && parityValue(fields[path[0]], path[1:], check)
	}
	if expected, ok := check["equals"]; ok {
		return reflect.DeepEqual(value, expected)
	}
	switch v := value.(type) {
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	default:
		r := reflect.ValueOf(value)
		return r.IsValid() && !r.IsZero()
	}
}

func parityFrames(sink *frameSink, sessionID string, kind wire.Type) []wire.Frame {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	var frames []wire.Frame
	for _, f := range sink.frames {
		if f.Type == kind && frameSessionID(f.Payload) == sessionID {
			frames = append(frames, f)
		}
	}
	return frames
}

func parityCheckProbe(t *testing.T, p *ProcSupervisor, sink *frameSink, id, key string) {
	t.Helper()
	p.mu.Lock()
	stored := p.sessMeta[id].convShapes[key+"\x00"]
	p.mu.Unlock()
	frames := parityFrames(sink, id, wire.TypeConvShape)
	var shape wire.ConvShape
	if stored.Count != 1 || len(frames) != 1 || frames[0].Decode(&shape) != nil || shape.RecordType != key || shape.Count != 1 {
		t.Fatalf("diagnostic probe %q: cached %+v, frames %+v", key, stored, frames)
	}
}
