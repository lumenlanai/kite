package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// Bounded in-memory bridge: queue live events while the public export supplies
// the baseline. No event journal; a missed/oversize event requests another export.
type openCodeConvState struct {
	done       chan struct{}
	closed     bool
	mu         sync.Mutex
	native     string
	pending    [][]byte
	bytes      int
	loading    bool
	ready      bool
	missing    bool
	rebuilding bool
	export     func(context.Context, string) ([]byte, error)

	// 插件桥（opencode_input_state.go）：与上面的投影状态分开加锁，送达事务读它时不等导出。
	bmu         sync.Mutex
	bridge      *openCodeBridge
	enqueued    uint64
	switchWaits map[string]chan openCodeSwitchReply
}

func (p *ProcSupervisor) observeOpenCodeConv(sessionID string, raw json.RawMessage) {
	p.mu.Lock()
	s, ok := p.sessions[sessionID].(*ptySession)
	meta := p.sessMeta[sessionID]
	p.mu.Unlock()
	if !ok || s.convVendor != convproj.VendorOpenCode || s.convProj == nil || s.openCodeConv == nil {
		return
	}
	var ev struct {
		SessionID string          `json:"sessionID"`
		Replay    bool            `json:"replay"`
		Event     json.RawMessage `json:"event"`
	}
	if json.Unmarshal(raw, &ev) != nil || ev.SessionID == "" {
		return
	}
	var head struct {
		Type string `json:"type"`
	}
	enqueued := len(ev.Event) > 0 && json.Unmarshal(ev.Event, &head) == nil && head.Type == "session.inbox.enqueued"
	// 根会话收下了一条：送达事务据此确认已提交（②）。2.x 的根会话在首条消息时才建，它的 id 经
	// native-session 另起进程登记、比桥上这一行晚到；还没登记时照样计数（此刻不可能有子会话），登记后只认根会话。
	if enqueued && (ev.SessionID == meta.archiveID || meta.archiveID == "" && openCode2SessionIDRe.MatchString(ev.SessionID)) {
		s.openCodeConv.noteEnqueued()
	}
	if ev.SessionID != meta.archiveID {
		return
	}
	s.acceptOpenCodeConv(ev.SessionID, ev.Event, ev.Replay)
}
func (s *ptySession) acceptOpenCodeConv(native string, event []byte, replay bool) {
	st := s.openCodeConv
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	if st.native != "" && st.native != native {
		st.ready = false
		st.pending = nil
		st.bytes = 0
		st.rebuilding = true
		s.convStream.noteChange()
		s.convRebuild()
	}
	st.native = native
	if replay {
		st.ready = false
	}
	if st.ready && !st.loading {
		if len(event) > 0 {
			s.convProj.FeedBatchNoDefer([]convproj.Line{{Data: event}}, time.Now().UnixMilli())
		}
		st.mu.Unlock()
		return
	}
	if len(event) > 0 && st.bytes+len(event) <= tuiEventMaxPayloadBytes && len(st.pending) < 256 {
		st.pending = append(st.pending, append([]byte(nil), event...))
		st.bytes += len(event)
	} else if len(event) > 0 {
		st.missing = true
	}
	if st.loading {
		st.mu.Unlock()
		return
	}
	st.loading = true
	st.done = make(chan struct{})
	st.mu.Unlock()
	go func() { _ = s.loadOpenCodeConv(native, false) }()
}

// loadOpenCodeConv replays the export and the buffered events. ended lets the
// resync of a session that already ended replay its export once more.
func (s *ptySession) loadOpenCodeConv(native string, ended bool) error {
	st := s.openCodeConv
	ctx, cancel := context.WithTimeout(s.sup.ctx, opencodeSessionListTimeout)
	defer cancel()
	raw, err := st.export(ctx, native)
	st.mu.Lock()
	done := st.done
	defer close(done)
	if st.closed && !ended {
		st.mu.Unlock()
		return nil
	}
	if st.native != native {
		st.loading = false
		next := st.native
		st.mu.Unlock()
		go s.acceptOpenCodeConv(next, nil, true)
		return nil
	}
	if err == nil {
		err = s.convProj.ReplayOpenCodeExport(raw)
	}
	if err != nil && s.sup.log != nil {
		s.sup.log.Warn("OpenCode 历史补齐暂不可用", zap.String("session", s.sessionID))
	}
	s.convProj.FeedBatchNoDefer(toOpenCodeLines(st.pending), time.Now().UnixMilli())
	st.pending = nil
	st.bytes = 0
	st.loading = false
	st.ready = err == nil && !st.missing
	st.missing = false
	// A failed export keeps the rebuild open: settling it would hide every
	// committed item of the old generation. The next event exports again.
	rebuilt := st.rebuilding && err == nil
	if rebuilt {
		st.rebuilding = false
		s.convRebuildSettled()
		s.convReplayDone()
		s.convProj.Muted(false)
		s.convProj.FlushUnknown()
		s.convStream.markCaughtUp()
	}
	s.convStream.open(s.convProj, s.convProj.ItemCount() != 0, 0)
	st.mu.Unlock()
	if rebuilt && s.convWatched.Load() {
		s.emitConvSnapshot(wire.ConvSnapshotRequest{SessionID: s.sessionID})
	}
	return err
}

func (s *ptySession) resyncOpenCodeConv(state wire.ConvStreamState) {
	st := s.openCodeConv
	st.mu.Lock()
	for st.loading {
		done := st.done
		st.mu.Unlock()
		select {
		case <-done:
		case <-s.sup.ctx.Done():
			return
		}
		st.mu.Lock()
	}
	ended := st.closed
	// The Seed below drops a native session change that the relay has not
	// accepted in full; the export replayed after it rebuilds the change again.
	rebuild := s.convStream.changeUnconfirmed()
	s.convStream.beginResync()
	cursor := wire.ConvCursor{Gen: state.Gen}
	if state.Cursor != nil {
		cursor = *state.Cursor
	}
	s.convProj.Seed(state.MaxSeq, cursor, state.Committed)
	if rebuild {
		st.rebuilding = true
		s.convStream.noteChange()
		s.convRebuild()
	}
	st.ready, st.loading = false, true
	native := st.native
	st.done = make(chan struct{})
	st.mu.Unlock()
	err := s.loadOpenCodeConv(native, ended)
	st.mu.Lock()
	// The session may have exited during the export with the change still unreplayed.
	abandoned := !ended && st.closed && st.rebuilding
	st.mu.Unlock()
	if ended && err != nil || abandoned {
		// The ended session cannot be replayed onto the relay's sequence; the
		// uploader stops and the relay seals the stream as incomplete.
		s.convStream.closeIncomplete()
		return
	}
	if ended {
		s.convProj.ProcessExited(time.Now().UnixMilli())
	}
	s.convStream.markCaughtUp()
	s.convStream.finishResync(state)
}

// openCodeRebuildPending reports a native session change whose export has not been replayed yet.
func (s *ptySession) openCodeRebuildPending() bool {
	st := s.openCodeConv
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.rebuilding
}
func toOpenCodeLines(events [][]byte) []convproj.Line {
	lines := make([]convproj.Line, len(events))
	for i, b := range events {
		lines[i].Data = b
	}
	return lines
}
func (s *ptySession) configureOpenCodeConv(version string) {
	s.openCodeConv = &openCodeConvState{}
	if s.convStream != nil {
		s.convStream.resyncWith = s.resyncOpenCodeConv
	}
	s.openCodeConv.export = func(ctx context.Context, id string) ([]byte, error) {
		if !openCode2SessionIDRe.MatchString(id) {
			return nil, errors.New("invalid native identity")
		}
		s.sup.mu.Lock()
		meta := s.sup.sessMeta[s.sessionID]
		s.sup.mu.Unlock()
		spec := s.sup.cfg.AgentSpecFor("opencode")
		features := opencodeFeatures{Standalone: opencodeStandaloneYes, Version: version, Major: 2}
		args, ok := opencodeArgv(opencodeSiteSessionExport, features, "session", "export", id)
		if !ok {
			return nil, errors.New("OpenCode export launch unavailable")
		}
		if err := opencodeStartGate.wait(ctx, features); err != nil {
			return nil, err
		}
		cmd := newSysCmd(ctx, spec.Bin, args...)
		cmd.Dir = meta.workspace
		var output bytes.Buffer
		cmd.Stdout = &openCodeExportWriter{buffer: &output, remaining: maxArchiveRawBytes}
		cmd.Stderr = io.Discard
		if err := cmd.Run(); err != nil {
			return nil, err
		}
		var doc struct {
			Info struct {
				ID string `json:"id"`
			} `json:"info"`
		}
		if json.Unmarshal(output.Bytes(), &doc) != nil || doc.Info.ID != id {
			return nil, errors.New("export identity mismatch")
		}
		return output.Bytes(), nil
	}
}

type openCodeExportWriter struct {
	buffer    *bytes.Buffer
	remaining int
}

func (w *openCodeExportWriter) Write(b []byte) (int, error) {
	if len(b) > w.remaining {
		return 0, errors.New("OpenCode export exceeds archive budget")
	}
	n, err := w.buffer.Write(b)
	w.remaining -= n
	return n, err
}
func (s *ptySession) finishOpenCodeConv() bool {
	st := s.openCodeConv
	if st == nil {
		return true
	}
	st.closeBridge()
	st.mu.Lock()
	done, loading := st.done, st.loading
	st.mu.Unlock()
	if loading {
		select {
		case <-done:
		case <-time.After(opencodeSessionListTimeout): // poll-ok: export completion channel is the primary signal; bounded shutdown fallback
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.closed = true
	if len(st.pending) > 0 {
		s.convProj.FeedBatchNoDefer(toOpenCodeLines(st.pending), time.Now().UnixMilli())
		st.pending = nil
		st.bytes = 0
	}
	return st.ready && !st.loading
}

func supportsOpenCodeConv(version string) bool {
	return strings.HasPrefix(version, "2.")
}

func configureOpenCodeConvIfV2(s *ptySession, version string) {
	if supportsOpenCodeConv(version) {
		s.configureOpenCodeConv(version)
	}
}
