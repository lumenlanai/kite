package relay

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

// 对话页变更小条与文件小卡的 relay 侧（打磨 N5，设计 /）。
//
// relay 只做三件事：守门（能不能看这个会话 / 这个目录）、把请求交给会话所在那台电脑的 daemon、把回包只交给
// 发起的那一路；不落库、不缓存、不看内容。唯一多做的一句是同目录别的会话（foreign）：只有 relay 知道一台电脑上
// 有哪些会话，所以在回包经过时补上。网页与 MCP 工具走同一份：同样的守门、同样的 daemon 回包。

// sessionDataWait 是 MCP 工具等 daemon 回包的上限；daemon 自己读 git 的上限是 10 秒。
const sessionDataWait = 15 * time.Second

// maxSessionDataReqIDLen 与其它文件帧一致：网页给的 reqId 只用来对回自己的请求。
const maxSessionDataReqIDLen = 128

// sessionDataTarget 找出调用者能看的会话、它的工作目录与 daemon 要执行的目录策略。
// 会话不在、不可见都回 not_found（不泄露存在性）；没在跑的会话 daemon 已清掉基线，直接回 no_baseline。
func (a *App) sessionDataTarget(actor, sessionID string) (s Session, policy *wire.WorkspacePolicy, code string) {
	s, ok := a.sessions.Get(sessionID)
	if !ok || !a.sessionAccessibleTo(actor, sessionID) {
		return Session{}, nil, "not_found"
	}
	if s.Workspace == "" || !s.Running || s.Kind == wire.SessionKindShell {
		return s, nil, wire.SessionChangesNoBaseline
	}
	policy, allowed := a.fileGuardPolicy(actor, s.MachineID, s.Workspace, "file.read")
	if !allowed {
		return s, nil, "machine_offline"
	}
	return s, policy, ""
}

// ── 网页：session.changes.request / session.file-diff.request ──

// onSessionChangesWeb 处理网页发来的「这个会话改了什么」。回包只回发起的这条连接。
func (a *App) onSessionChangesWeb(actor string, origin *wsConn, cmd wire.SessionChangesRequest) {
	if cmd.ReqID == "" || len(cmd.ReqID) > maxSessionDataReqIDLen {
		return
	}
	s, ok := a.sessions.Get(cmd.SessionID)
	if !ok || !a.sessionAccessibleTo(actor, cmd.SessionID) {
		return
	}
	a.fileReqs.record(cmd.ReqID, origin, actor, s.MachineID, s.Workspace)
	_, policy, code := a.sessionDataTarget(actor, cmd.SessionID)
	if code != "" {
		a.deliverFileError(s.MachineID, cmd.ReqID, wire.TypeSessionChangesResponse, wire.SessionChangesResponse{
			ReqID: cmd.ReqID, SessionID: cmd.SessionID, State: wire.SessionChangesUnavailable, Reason: code,
		})
		return
	}
	cmd.MachineID, cmd.Root, cmd.WorkspacePolicy = s.MachineID, s.Workspace, policy
	if f, err := wire.NewFrame(wire.TypeSessionChangesRequest, cmd); err == nil {
		a.routeToDaemon(s.MachineID, f)
	}
}

// onSessionFileDiffWeb 处理网页发来的「这个文件相对基线的差异」。
func (a *App) onSessionFileDiffWeb(actor string, origin *wsConn, cmd wire.SessionFileDiffRequest) {
	if cmd.ReqID == "" || len(cmd.ReqID) > maxSessionDataReqIDLen || len(cmd.Path) > 4096 {
		return
	}
	s, ok := a.sessions.Get(cmd.SessionID)
	if !ok || !a.sessionAccessibleTo(actor, cmd.SessionID) {
		return
	}
	a.fileReqs.record(cmd.ReqID, origin, actor, s.MachineID, s.Workspace)
	_, policy, code := a.sessionDataTarget(actor, cmd.SessionID)
	if code != "" {
		a.deliverFileError(s.MachineID, cmd.ReqID, wire.TypeSessionFileDiffResponse, wire.SessionFileDiffResponse{
			ReqID: cmd.ReqID, SessionID: cmd.SessionID, Path: cmd.Path, Status: wire.FileStatusError, Error: code,
		})
		return
	}
	cmd.MachineID, cmd.Root, cmd.WorkspacePolicy = s.MachineID, s.Workspace, policy
	if f, err := wire.NewFrame(wire.TypeSessionFileDiffRequest, cmd); err == nil {
		a.routeToDaemon(s.MachineID, f)
	}
}

// onFileStatRequest 处理对话里路径的批量判断：守门（与文件页同一道）后交给 daemon。
func (a *App) onFileStatRequest(actor string, cmd wire.FileStatRequest) {
	reject := func(code string) {
		a.deliverFileError(cmd.MachineID, cmd.ReqID, wire.TypeFileStatResponse, wire.FileStatResponse{
			ReqID: cmd.ReqID, Status: wire.FileStatusError, Error: code,
		})
	}
	if len(cmd.Paths) == 0 || len(cmd.Paths) > wire.MaxFileStatPaths {
		reject("invalid_paths")
		return
	}
	policy, allowed := a.fileGuardPolicy(actor, cmd.MachineID, cmd.Root, "file.read")
	if !allowed {
		reject("无权限或机器离线")
		return
	}
	if cmd.SessionID != "" {
		if len(policy.AllowedRoots) > 0 || !a.fileStatSessionMatches(actor, cmd) {
			cmd.SessionID = ""
		}
	}
	cmd.WorkspacePolicy = policy
	if f, err := wire.NewFrame(wire.TypeFileStatRequest, cmd); err == nil {
		a.routeToDaemon(cmd.MachineID, f)
	}
}

func (a *App) fileStatSessionMatches(actor string, cmd wire.FileStatRequest) bool {
	if s, ok := a.sessions.Get(cmd.SessionID); ok {
		return s.MachineID == cmd.MachineID && s.Workspace == cmd.Root && a.sessionAccessibleTo(actor, cmd.SessionID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rec, _, code := a.recordForActor(ctx, actor, cmd.SessionID)
	return code == "" && rec != nil && rec.MachineID == cmd.MachineID && rec.Workspace == cmd.Root && a.sessionAccessibleTo(actor, cmd.SessionID)
}

// ── daemon 回包 ──

func (a *App) onFileStatResponse(machineID string, ev wire.FileStatResponse) {
	ev.MachineID = machineID
	a.deliverFileResponse(machineID, ev.ReqID, wire.TypeFileStatResponse, ev, true)
}

func (a *App) onSessionChangesResponse(machineID string, ev wire.SessionChangesResponse) {
	if ev.State == wire.SessionChangesOK {
		if s, ok := a.sessions.Get(ev.SessionID); ok && s.MachineID == machineID {
			ev.Foreign = a.sessions.HasOverlappingInWorkspace(s, time.Now())
		}
	}
	a.deliverFileResponse(machineID, ev.ReqID, wire.TypeSessionChangesResponse, ev, true)
}

func (a *App) onSessionFileDiffResponse(machineID string, ev wire.SessionFileDiffResponse) {
	a.deliverFileResponse(machineID, ev.ReqID, wire.TypeSessionFileDiffResponse, ev, true)
}

// HasOverlappingInWorkspace 回答「同一台电脑的同一个目录，在 self 存活的这段时间里，还有没有别的云鸢会话在跑」。
// 两段存活时间有重叠就算：别的会话先于 self 结束前后、self 开始后才开始，都可能往这个目录里写。
func (s *SessionStore) HasOverlappingInWorkspace(self Session, now time.Time) bool {
	if self.Workspace == "" {
		return false
	}
	ws := filepath.Clean(self.Workspace)
	selfEnd := now
	if self.EndedAt != nil {
		selfEnd = *self.EndedAt
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for id, o := range s.sessions {
		if id == self.ID || o.MachineID != self.MachineID || o.Workspace == "" || filepath.Clean(o.Workspace) != ws {
			continue
		}
		otherEnd := now
		switch {
		case o.EndedAt != nil:
			otherEnd = *o.EndedAt
		case o.SuspendedAt != nil:
			otherEnd = o.UpdatedAt
		}
		if o.StartedAt.Before(selfEnd) && otherEnd.After(self.StartedAt) {
			return true
		}
	}
	return false
}

// ── MCP：get_session_changes / get_session_file_diff ──

// sessionDataRoundTrip 向会话所在 daemon 发一条请求并等回包（与网页同一份守门与回包）。
func (a *App) sessionDataRoundTrip(ctx context.Context, owner string, s Session, policy *wire.WorkspacePolicy, send func(id string, policy *wire.WorkspacePolicy)) (wire.Frame, error) {
	id := uuid.NewString()
	reply := make(chan wire.Frame, 1)
	if !a.fileReqs.recordAgent(id, owner, s.MachineID, s.Workspace, func(f wire.Frame) {
		select {
		case reply <- f:
		default:
		}
	}) {
		return wire.Frame{}, errors.New("request_unavailable")
	}
	defer a.fileReqs.consume(id)
	send(id, policy)
	timer := time.NewTimer(sessionDataWait)
	defer timer.Stop()
	select {
	case f := <-reply:
		return f, nil
	case <-ctx.Done():
		return wire.Frame{}, ctx.Err()
	case <-timer.C:
		return wire.Frame{}, errors.New("daemon_timeout")
	}
}

func sessionChangesTool(resp wire.SessionChangesResponse) map[string]any {
	out := map[string]any{
		"sessionId": resp.SessionID, "state": resp.State,
		"source": "daemon_workspace_baseline", "complete": resp.State == wire.SessionChangesOK,
	}
	if resp.State != wire.SessionChangesOK {
		out["reason"] = resp.Reason
		return out
	}
	files := resp.Files
	if files == nil {
		files = []wire.SessionChangeFile{}
	}
	out["files"], out["added"], out["removed"], out["foreign"] = files, resp.Added, resp.Removed, resp.Foreign
	if resp.BaseAtMs > 0 {
		out["baselineAt"] = time.UnixMilli(resp.BaseAtMs).UTC()
	}
	return out
}

// readSessionChanges 是 get_session_changes。
func (a *App) readSessionChanges(ctx context.Context, owner string, sessionID string) (any, error) {
	s, policy, code := a.sessionDataTarget(owner, sessionID)
	switch code {
	case "not_found":
		return nil, errors.New("not_found")
	case "machine_offline":
		return nil, errors.New("machine_offline")
	case wire.SessionChangesNoBaseline:
		return sessionChangesTool(wire.SessionChangesResponse{SessionID: sessionID, State: wire.SessionChangesUnavailable, Reason: code}), nil
	}
	f, err := a.sessionDataRoundTrip(ctx, owner, s, policy, func(id string, policy *wire.WorkspacePolicy) {
		cmd := wire.SessionChangesRequest{ReqID: id, SessionID: s.ID, MachineID: s.MachineID, Root: s.Workspace, WorkspacePolicy: policy}
		if rf, e := wire.NewFrame(wire.TypeSessionChangesRequest, cmd); e == nil {
			a.routeToDaemon(s.MachineID, rf)
		}
	})
	if err != nil {
		return nil, err
	}
	var resp wire.SessionChangesResponse
	if f.Decode(&resp) != nil {
		return nil, errors.New("daemon_response_invalid")
	}
	return sessionChangesTool(resp), nil
}

// readSessionFileDiff 是 get_session_file_diff。
func (a *App) readSessionFileDiff(ctx context.Context, owner string, sessionID, path string) (any, error) {
	if path == "" {
		return nil, errors.New("invalid_arguments")
	}
	s, policy, code := a.sessionDataTarget(owner, sessionID)
	switch code {
	case "not_found":
		return nil, errors.New("not_found")
	case "machine_offline":
		return nil, errors.New("machine_offline")
	case wire.SessionChangesNoBaseline:
		return nil, errors.New(wire.SessionChangesNoBaseline)
	}
	f, err := a.sessionDataRoundTrip(ctx, owner, s, policy, func(id string, policy *wire.WorkspacePolicy) {
		cmd := wire.SessionFileDiffRequest{ReqID: id, SessionID: s.ID, Path: path, MachineID: s.MachineID, Root: s.Workspace, WorkspacePolicy: policy}
		if rf, e := wire.NewFrame(wire.TypeSessionFileDiffRequest, cmd); e == nil {
			a.routeToDaemon(s.MachineID, rf)
		}
	})
	if err != nil {
		return nil, err
	}
	var resp wire.SessionFileDiffResponse
	if f.Decode(&resp) != nil {
		return nil, errors.New("daemon_response_invalid")
	}
	if resp.Status != wire.FileStatusOK {
		return nil, errors.New(resp.Error)
	}
	return map[string]any{
		"sessionId": resp.SessionID, "path": resp.Path, "state": resp.FileState,
		"added": resp.Added, "removed": resp.Removed, "binary": resp.Binary, "truncated": resp.Truncated,
		"diff": resp.Diff, "source": "daemon_workspace_baseline",
	}, nil
}
