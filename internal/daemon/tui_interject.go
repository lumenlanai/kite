package daemon

import (
	"bufio"
	"encoding/json"
	"net"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

const (
	interjectPendingStage = "pending_hook"
	interjectClaimedStage = "claiming_hook"
	interjectLimit        = 32
	interjectWait         = time.Second
)

type interjectPull struct {
	SessionID  string `json:"sessionId"`
	SessionKey string `json:"sessionKey"`
	Token      string `json:"token"`
}

func interjectInboxFits(inbox []wire.TermDeliver, incoming wire.TermDeliver) bool {
	if len(inbox) >= interjectLimit || strings.HasPrefix(incoming.Text, "[kite-interject:") || strings.Contains(incoming.Text, "\n[kite-interject:") {
		return false
	}
	// JSON may escape one byte into six. Leave room for the JSON envelope
	// and keep the entire atomic batch within the hook client's line limit.
	budget := (tuiEventMaxPayloadBytes - 128) / 6
	for _, cmd := range inbox {
		budget -= len(cmd.Text) + len(cmd.DeliveryID) + 32
	}
	return budget >= len(incoming.Text)+len(incoming.DeliveryID)+32
}

func readInterjectPull(line []byte) (interjectPull, bool) {
	var request struct {
		Pull *interjectPull `json:"kiteInterjectPull"`
	}
	if json.Unmarshal(line, &request) != nil || request.Pull == nil {
		return interjectPull{}, false
	}
	return *request.Pull, true
}

func pullTUIInterject(socket string, request interjectPull) string {
	if socket == "" || request.SessionID == "" || request.SessionKey == "" || request.Token == "" {
		return ""
	}
	conn, err := net.DialTimeout("unix", socket, interjectWait)
	if err != nil {
		return ""
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(interjectWait))
	if json.NewEncoder(conn).Encode(map[string]interjectPull{"kiteInterjectPull": request}) != nil {
		return ""
	}
	b, err := readTUIBridgeLine(bufio.NewReader(conn))
	if err != nil {
		return ""
	}
	var reply struct {
		Context string `json:"context"`
	}
	if json.Unmarshal(b, &reply) != nil {
		return ""
	}
	return reply.Context
}

func (srv *mcpServer) serveInterjectPull(conn net.Conn, request interjectPull, acceptedAt time.Time) {
	_ = conn.SetWriteDeadline(time.Now().Add(interjectWait))
	reply := func(text string) bool {
		return json.NewEncoder(conn).Encode(map[string]string{"context": text}) == nil
	}
	if _, err := srv.identities.verifyAt(request.SessionID, request.SessionKey, conn, acceptedAt); err != nil {
		reply("")
		return
	}
	link, ok := srv.del.(*RelayLink)
	if !ok || link.sup == nil {
		reply("")
		return
	}
	link.sup.claimInterjects(request.SessionID, request.Token, reply)
}

func (p *ProcSupervisor) claimInterjects(sessionID, token string, send func(string) bool) {
	p.mu.Lock()
	ps, _ := p.sessions[sessionID].(*ptySession)
	meta := p.sessMeta[sessionID]
	p.mu.Unlock()
	if ps == nil || !ps.hookInterject || token == "" || meta.completionToken != token {
		send("")
		return
	}
	ps.deliveryMu.Lock()
	defer ps.deliveryMu.Unlock()
	dir := p.deliveryDir(sessionID)
	ledger, err := loadDeliveryLedger(dir)
	if err != nil {
		send("")
		return
	}
	var text strings.Builder
	var indices []int
	var expired []wire.TermDelivered
	for _, cmd := range ps.interjectInbox {
		at, e := ledger.entry(cmd.DeliveryID)
		if e == nil || e.Stage != interjectPendingStage {
			continue
		}
		if !e.Deadline.IsZero() && !p.deliveryTime().Before(e.Deadline) {
			advanceDelivery(e, wire.DeliverFailed, "timeout", p.deliveryTime(), false)
			expired = append(expired, e.report(sessionID))
			continue
		}
		if text.Len() > 0 {
			text.WriteString("\n")
		}
		text.WriteString("[kite-interject:" + e.ID + "]\n")
		text.WriteString(e.Text)
		indices = append(indices, at)
		e.Stage = interjectClaimedStage
	}
	if len(indices)+len(expired) == 0 || saveDeliveryLedger(dir, ledger) != nil {
		send("")
		return
	}
	for _, result := range expired {
		p.emitDeliveryResult(result)
	}
	if len(indices) == 0 {
		ps.interjectInbox = nil
		send("")
		return
	}
	if !send(text.String()) {
		for _, at := range indices {
			ledger.Entries[at].Stage = interjectPendingStage
		}
		_ = saveDeliveryLedger(dir, ledger)
		return
	}
	for _, at := range indices {
		e := &ledger.Entries[at]
		advanceDelivery(e, wire.DeliverDelivered, "", p.deliveryTime(), true)
		e.Stage, e.Via, e.Text = "entered", "hook", ""
	}
	if saveDeliveryLedger(dir, ledger) == nil {
		for _, at := range indices {
			result := ledger.Entries[at].report(sessionID)
			result.Via = "hook"
			p.emitDeliveryResult(result)
		}
	}
	ps.interjectInbox = nil
}

func (p *ProcSupervisor) settlePendingInterjects(ps *ptySession, ended bool, onlyGen string) {
	if !ps.hookInterject {
		return
	}
	ps.deliveryMu.Lock()
	dir := p.deliveryDir(ps.sessionID)
	ledger, err := loadDeliveryLedger(dir)
	if err != nil {
		ps.deliveryMu.Unlock()
		return
	}
	var fallback, remaining []wire.TermDeliver
	var results []wire.TermDelivered
	changed := false
	for _, cmd := range ps.interjectInbox {
		_, entry := ledger.entry(cmd.DeliveryID)
		gen := cmd.Generation
		if entry != nil {
			gen = entry.Generation
		}
		if onlyGen != "" && gen != onlyGen {
			remaining = append(remaining, cmd)
			continue
		}
		if entry == nil || entry.Stage != interjectPendingStage {
			continue
		}
		changed = true
		expired := !entry.Deadline.IsZero() && !p.deliveryTime().Before(entry.Deadline)
		if ended || expired {
			reason := "session_ended"
			if expired && !ended {
				reason = "timeout"
			}
			advanceDelivery(entry, wire.DeliverFailed, reason, p.deliveryTime(), false)
			entry.Stage, entry.Text = "entered", ""
			results = append(results, entry.report(ps.sessionID))
		} else {
			if entry.Generation != "" {
				entry.DroppedGeneration = entry.Generation
			}
			entry.Stage, entry.Outcome, entry.Reason, entry.Generation = "waiting", "", "", ""
			// 成员提醒不进用户消息的队列：插入时已向云端回过 busy，由云端等对话空闲后重送。
			// 队列里没人给它补轮次标记，进去就会永远堵在队首。
			if cmd.Source == memberNoticeSource {
				continue
			}
			cmd.Join, cmd.NativeQueue, cmd.WhenBusy = false, false, ""
			cmd.Generation = ""
			if !entry.Deadline.IsZero() {
				remaining := entry.Deadline.Sub(p.deliveryTime()).Milliseconds()
				cmd.DeadlineInMs = &remaining
			}
			fallback = append(fallback, cmd)
			results = append(results, entry.report(ps.sessionID))
		}
	}
	if changed && saveDeliveryLedger(dir, ledger) != nil {
		ps.deliveryMu.Unlock()
		return
	}
	ps.interjectInbox = remaining
	ps.deliveryMu.Unlock()
	for _, result := range results {
		p.emitDeliveryResult(result)
	}
	if p.interjectFallback != nil {
		for _, cmd := range fallback {
			p.interjectFallback(cmd)
		}
	}
}
