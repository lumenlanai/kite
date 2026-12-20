package daemon

import (
	"os"
	"slices"

	"github.com/lumenlanai/kite/wire"
)

type sessionCommons struct {
	sup       *ProcSupervisor
	sessionID string
	fresh     bool
	kept      bool
}

func (p *ProcSupervisor) beginSessionCommons(sessionID string, meta sessionMeta) *sessionCommons {
	c := &sessionCommons{sup: p, sessionID: sessionID}
	if meta.kind != wire.SessionKindShell {
		c.fresh = p.ensureSessionBaseline(sessionID, meta.workspace)
	}
	return c
}

func (c *sessionCommons) keep() { c.kept = true }

func (c *sessionCommons) abort() {
	if c.fresh && !c.kept {
		c.sup.endSessionCommons(c.sessionID, false)
	}
}

func (p *ProcSupervisor) endSessionCommons(sessionID string, keepForReattach bool) {
	if !keepForReattach {
		p.removeSessionBaseline(sessionID)
	}
}

type nativeIDSource interface {
	nativeSessionIDs() (vendor, workspace string, ids []string)
}

func (p *ProcSupervisor) sessionFileRoots(sessionID, workspace string) []string {
	p.mu.Lock()
	sess := p.sessions[sessionID]
	p.mu.Unlock()
	var vendor, sessionWorkspace string
	var ids []string
	if sess != nil {
		source, ok := sess.(nativeIDSource)
		if !ok {
			return nil
		}
		vendor, sessionWorkspace, ids = source.nativeSessionIDs()
	} else {
		st, ok, err := p.dshResumeState(sessionID)
		if err != nil || !ok {
			return nil
		}
		vendor, sessionWorkspace = wire.VendorOf(st.Agent), st.Workspace
		ids = append(st.NativeIDs, st.NativeID)
	}
	row, _ := rowFor(vendor)
	if sessionWorkspace != workspace || row.filesDir == nil {
		return nil
	}
	home := homeDir()
	var roots []string
	for _, id := range ids {
		root := row.filesDir(home, id)
		if root == "" || slices.Contains(roots, root) {
			continue
		}
		// The native session directory itself cannot be a link to another session's directory.
		if info, err := os.Lstat(root); err == nil && info.IsDir() {
			roots = append(roots, root)
		}
	}
	return roots
}

func (p *ProcSupervisor) noteConvShape(c wire.ConvShape) {
	f, err := wire.NewFrame(wire.TypeConvShape, c)
	if err != nil {
		return
	}
	// Keep the reconnect copy behind the same secret filter as the live frame.
	sf := scanEgress(f, secretExitScreen)
	var safe wire.ConvShape
	if err := sf.frame.Decode(&safe); err != nil {
		return
	}
	p.mu.Lock()
	if meta, ok := p.sessMeta[c.SessionID]; ok {
		if meta.convShapes == nil {
			meta.convShapes = make(map[string]wire.ConvShape)
		}
		key := safe.RecordType + "\x00" + safe.Field
		prev, exists := meta.convShapes[key]
		if !exists || safe.Fatal && !prev.Fatal || safe.Fatal == prev.Fatal && safe.Count > prev.Count {
			meta.convShapes[key] = safe
		}
		p.sessMeta[c.SessionID] = meta
	}
	p.mu.Unlock()
	if p.emitScanned != nil {
		p.emitConvScanned(sf)
	} else {
		p.emit(sf.frame)
	}
}

type convEditSource interface {
	EditPatch(actionID string, index int) (path, patch, reason string)
	emitConvFrame(t wire.Type, v any)
}

// EditConv 回应「这一次编辑」的差异请求，只从这个会话留存的改动里取。
func (p *ProcSupervisor) EditConv(cmd wire.ConvEditRequest) {
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	p.mu.Unlock()
	reply := wire.ConvEdit{SessionID: cmd.SessionID, RequestID: cmd.RequestID, ActionID: cmd.ActionID, Index: cmd.Index}
	if source, ok := sess.(convEditSource); ok {
		path, patch, reason := source.EditPatch(cmd.ActionID, cmd.Index)
		if reason != "" {
			reply.Reason = reason
		} else {
			reply.OK, reply.Path, reply.Patch = true, path, patch
		}
		source.emitConvFrame(wire.TypeConvEdit, reply)
		return
	}
	reply.Reason = wire.ConvEditUnavailable
	if f, err := wire.NewFrame(wire.TypeConvEdit, reply); err == nil {
		p.emitConv(f)
	}
}
