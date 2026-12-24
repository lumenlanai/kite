package relay

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// PermissionRequest supplies the inbox metadata; the enclosing ConvItem is
// still the only durable waiting item.
func (a *App) saveCommonPermission(req wire.PermissionRequest, carrier string) error {
	if req.SessionID == "" || req.ReqID == "" || len(req.ReqID) > 160 || strings.TrimSpace(req.ReqID) != req.ReqID {
		return errors.New("invalid permission wait")
	}
	lock := a.questionInputLock(req.SessionID)
	lock.Lock()
	defer lock.Unlock()
	rows, err := a.sessions.repo.LoadSessionWaits(req.SessionID)
	if err != nil {
		return err
	}
	var previous *sessionWait
	var item wire.ConvItem
	for _, row := range rows {
		if row.WaitID != req.ReqID {
			continue
		}
		if row.Kind != "permission" || row.State != "open" || row.PayloadKind != "conv_item" {
			return errors.New("permission wait is not open")
		}
		copy := row
		previous = &copy
		if err := json.Unmarshal(row.Payload, &item); err != nil {
			return err
		}
		break
	}
	if previous == nil {
		item = wire.ConvItem{Kind: "waiting", State: "open", WaitKind: wire.ConvWaitApproval, MenuID: req.ReqID, Prompt: req.Command, At: a.sessions.now().UnixMilli()}
	}
	item.Permission = &req
	payload, err := json.Marshal(item)
	if err != nil {
		return err
	}
	next := sessionWait{SessionID: req.SessionID, WaitID: req.ReqID, Kind: "permission", Carrier: carrier, Rev: 1, PayloadKind: "conv_item", Payload: payload, State: "open"}
	if previous != nil {
		next = *previous
		next.Rev++
		next.Payload = payload
	} else {
		position, err := a.sessions.repo.LoadSessionWaitPosition(req.SessionID)
		if err != nil {
			return err
		}
		if position != nil {
			next.Epoch = position.Epoch
		}
		if next.Epoch == "" {
			next.Epoch = "unprojected:" + req.ReqID
		}
	}
	return a.sessions.repo.SaveSessionWaits(req.SessionID, []sessionWaitChange{{Previous: previous, Next: next}}, nil)
}

func (a *App) loadCommonPendingPermissions() ([]PendingApproval, error) {
	rows, err := a.sessions.repo.LoadOpenSessionWaits()
	if err != nil {
		return nil, err
	}
	byID, err := a.waitSessions(rows)
	if err != nil {
		return nil, err
	}
	var out []PendingApproval
	for _, row := range rows {
		if row.Kind != "permission" || !isACPWaitCarrier(row.Carrier) || row.PayloadKind != "conv_item" {
			continue
		}
		var item wire.ConvItem
		if json.Unmarshal(row.Payload, &item) != nil || item.Permission == nil {
			continue
		}
		s, ok := byID[row.SessionID]
		if !ok {
			continue
		}
		req := *item.Permission
		req.SessionID, req.MachineID, req.ReqID = row.SessionID, s.MachineID, row.WaitID
		out = append(out, PendingApproval{Req: req, MachineID: s.MachineID, Agent: s.Agent, At: time.UnixMilli(item.At)})
	}
	return out, nil
}

func (s *ApprovalStore) commonPending() []PendingApproval {
	items, err := s.common.loadCommonPendingPermissions()
	if err != nil {
		s.common.log.Error("load common permission waits", zap.Error(err))
		s.commonCacheMu.Lock()
		defer s.commonCacheMu.Unlock()
		return append([]PendingApproval(nil), s.commonPendingCache...)
	}
	s.commonCacheMu.Lock()
	s.commonPendingCache = append([]PendingApproval(nil), items...)
	s.commonCacheMu.Unlock()
	return append([]PendingApproval(nil), items...)
}

func (s *ApprovalStore) findCommonPermission(id string) (PendingApproval, bool) {
	var found PendingApproval
	count := 0
	for _, p := range s.commonPending() {
		if p.Req.ReqID == id {
			found = p
			count++
		}
	}
	return found, count == 1
}

func (a *App) loadCommonResolvedPermissions(limit int) ([]ResolvedApproval, error) {
	rows, err := a.sessions.repo.LoadAnsweredPermissionWaits(limit)
	if err != nil {
		return nil, err
	}
	byID, err := a.waitSessions(rows)
	if err != nil {
		return nil, err
	}
	var out []ResolvedApproval
	for _, row := range rows {
		if row.Kind != "permission" || !isACPWaitCarrier(row.Carrier) || row.State != "answered" || row.PayloadKind != "conv_item" {
			continue
		}
		var item wire.ConvItem
		if json.Unmarshal(row.Payload, &item) != nil || item.Permission == nil || !item.PermissionDecision.Valid() {
			continue
		}
		s, ok := byID[row.SessionID]
		if !ok {
			continue
		}
		out = append(out, ResolvedApproval{ReqID: row.WaitID, MachineID: s.MachineID, Agent: s.Agent, Command: item.Permission.Command, Decision: item.PermissionDecision, At: time.UnixMilli(item.EndedAt)})
	}
	return out, nil
}

func (s *ApprovalStore) commonResolved() []ResolvedApproval {
	items, err := s.common.loadCommonResolvedPermissions(s.resolvedCap)
	if err != nil {
		s.common.log.Error("load resolved permission waits", zap.Error(err))
		s.commonCacheMu.Lock()
		defer s.commonCacheMu.Unlock()
		return append([]ResolvedApproval(nil), s.commonResolvedCache...)
	}
	s.commonCacheMu.Lock()
	s.commonResolvedCache = append([]ResolvedApproval(nil), items...)
	s.commonCacheMu.Unlock()
	return append([]ResolvedApproval(nil), items...)
}

// Normally sessions are already hydrated; use the repository only for startup
// hydration or cold sessions instead of loading every session for each inbox.
func (a *App) waitSessions(rows []sessionWait) (map[string]Session, error) {
	out := make(map[string]Session)
	missing := false
	for _, row := range rows {
		if row.Kind != "permission" || !isACPWaitCarrier(row.Carrier) {
			continue
		}
		if _, exists := out[row.SessionID]; exists {
			continue
		}
		if s, ok := a.sessions.Get(row.SessionID); ok {
			out[row.SessionID] = s
		} else {
			missing = true
		}
	}
	if !missing {
		return out, nil
	}
	sessions, err := a.sessions.repo.LoadSessions()
	if err != nil {
		return nil, err
	}
	for _, s := range sessions {
		out[s.ID] = s
	}
	return out, nil
}

func (a *App) permissionAnswerEpoch(sid, waitID string) (string, error) {
	if !strings.HasPrefix(waitID, "acp:") {
		return "", nil
	}
	rows, err := a.sessions.repo.LoadSessionWaits(sid)
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if row.WaitID == waitID && row.Kind == "permission" && row.State == "open" {
			return row.Epoch, nil
		}
	}
	return "", nil
}

func (a *App) recordCommonCardAnswer(sid, waitID, epoch string, index int) (wire.Decision, error) {
	lock := a.questionInputLock(sid)
	lock.Lock()
	defer lock.Unlock()
	rows, err := a.sessions.repo.LoadSessionWaits(sid)
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if row.WaitID != waitID || row.Kind != "permission" || row.State == "retired" {
			continue
		}
		if row.Epoch != epoch {
			return "", errSessionWaitConflict
		}
		var item wire.ConvItem
		if err := json.Unmarshal(row.Payload, &item); err != nil {
			return "", err
		}
		if item.PermissionDecision.Valid() {
			return item.PermissionDecision, nil
		}
		for _, option := range item.Options {
			if option.Index == index {
				item.PermissionDecision = option.Decision
				break
			}
		}
		item.State = "answered"
		item.EndedAt = a.sessions.now().UnixMilli()
		payload, err := json.Marshal(item)
		if err != nil {
			return "", err
		}
		next := row
		next.Rev++
		next.State, next.Payload = "answered", payload
		if err := a.sessions.repo.SaveSessionWaits(sid, []sessionWaitChange{{Previous: &row, Next: next}}, nil); err != nil {
			return "", err
		}
		return item.PermissionDecision, nil
	}
	return "", errors.New("permission wait not found")
}

func (a *App) resolveCommonPermission(p PendingApproval, state string, decision wire.Decision) (string, bool, error) {
	lock := a.questionInputLock(p.Req.SessionID)
	lock.Lock()
	defer lock.Unlock()
	if state == "answered" {
		session, ok := a.sessions.Get(p.Req.SessionID)
		if !ok || session.EndedAt != nil {
			return "", false, errors.New(wire.ConvReasonSessionEnded)
		}
		if _, claimed := a.convAnswerWaits.Load(questionAnswerClaimKey(p.Req.SessionID, p.Req.ReqID)); claimed {
			return "", false, nil
		}
	}
	rows, err := a.sessions.repo.LoadSessionWaits(p.Req.SessionID)
	if err != nil {
		return "", false, err
	}
	position, err := a.sessions.repo.LoadSessionWaitPosition(p.Req.SessionID)
	if err != nil {
		return "", false, err
	}
	for _, row := range rows {
		if row.WaitID != p.Req.ReqID || row.Kind != "permission" || row.State != "open" {
			continue
		}
		if state == "answered" && position != nil && row.Epoch != "" && row.Epoch != position.Epoch {
			return "", false, errors.New(wire.ConvReasonSessionEnded)
		}
		var item wire.ConvItem
		if err := json.Unmarshal(row.Payload, &item); err != nil {
			return "", false, err
		}
		item.State = state
		if state == "answered" {
			item.PermissionDecision = decision
			item.EndedAt = a.sessions.now().UnixMilli()
		}
		payload, err := json.Marshal(item)
		if err != nil {
			return "", false, err
		}
		next := row
		next.Rev++
		next.State, next.Payload = state, payload
		if err := a.sessions.repo.SaveSessionWaits(row.SessionID, []sessionWaitChange{{Previous: &row, Next: next}}, nil); err != nil {
			return "", false, err
		}
		return p.MachineID, true, nil
	}
	return "", false, nil
}
