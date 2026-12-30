package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/wire"
)

// debug_tools.go —— 8 件调试页工具的入口与三层边界。
//
// 三层依次判，任一层不过就停：调用方作用域与演示账号在 workbenchToolCall / 凭据层判；
// 机器归属与凭据机器范围在本文件判（别人的、范围外的、不存在的统一 not_found，不触发跨电脑申请）；
// 跨电脑授权交给 debug_authz.go 的统一判断。网页接口与工具共用 tunnel_service.go 的服务函数。

const debugEnterValidForSec = 60

type debugListPagesArgs struct {
	Groups []string `json:"groups,omitempty"`
	After  string   `json:"after,omitempty"`
	Limit  int      `json:"limit,omitempty"`
}

type debugMachineArgs struct {
	MachineID string `json:"machineId,omitempty"`
}

type debugOpenPageArgs struct {
	MachineID string `json:"machineId,omitempty"`
	Port      int    `json:"port,omitempty"`
	Path      string `json:"path,omitempty"`
	Title     string `json:"title,omitempty"`
}

type debugPageArgs struct {
	PageID string `json:"pageId,omitempty"`
}

type debugEnterArgs struct {
	PageID string `json:"pageId,omitempty"`
	Path   string `json:"path,omitempty"`
}

type debugCheckArgs struct {
	PageID    string `json:"pageId,omitempty"`
	RequestID string `json:"requestId,omitempty"`
}

type debugDismissArgs struct {
	RequestID string `json:"requestId,omitempty"`
}

func decodeDebugArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	if jsonx.DecodeStrict(raw, dst) != nil {
		return errors.New("invalid_arguments")
	}
	return nil
}

func debugFailureErr(f *tunnelFailure) error {
	if f == nil {
		return nil
	}
	return mcpError{code: f.Code}
}

// debugOwnedMachine 取一台自己拥有的电脑；不存在、别人的、共享来的都按 not_found 回。
func (a *App) debugOwnedMachine(owner, machineID string) error {
	machineID = strings.TrimSpace(machineID)
	if machineID == "" || len(machineID) > 128 {
		return errors.New("invalid_arguments")
	}
	if _, err := a.ownedMachine(owner, machineID); err != nil {
		if err.Error() == "invalid_arguments" {
			return errors.New("invalid_arguments")
		}
		return errors.New("not_found")
	}
	return nil
}

func (a *App) debugScopedOwnedMachine(ctx context.Context, owner, machineID string) error {
	if err := a.debugOwnedMachine(owner, machineID); err != nil {
		return err
	}
	if !machineInCredentialScope(ctx, machineID) {
		return errors.New("not_found")
	}
	return nil
}

func (a *App) debugListPagesTool(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var p debugListPagesArgs
	if err := decodeDebugArgs(raw, &p); err != nil {
		return nil, err
	}
	requested := map[string]bool{}
	for _, group := range p.Groups {
		switch group {
		case "waiting", "open", "ended":
			requested[group] = true
		default:
			return nil, errors.New("invalid_arguments")
		}
	}
	if len(requested) == 0 {
		requested["waiting"], requested["open"], requested["ended"] = true, true, true
	}
	if p.Limit != 0 && (p.Limit < 1 || p.Limit > endedDebugAskLimit) {
		return nil, errors.New("invalid_arguments")
	}
	if p.After != "" {
		if _, err := decodeEndedDebugAskCursor(p.After); err != nil {
			return nil, errors.New("invalid_arguments")
		}
	}
	limit := p.Limit
	if limit == 0 {
		limit = endedDebugAskLimit
	}

	out := map[string]any{
		"waiting": []map[string]any{},
		"open":    []map[string]any{},
		"ended":   []map[string]any{},
	}
	if requested["waiting"] {
		views, err := a.views.List(ctx, owner, viewFilterPending, 100)
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		waiting := make([]map[string]any, 0, len(views))
		for _, v := range views {
			if !machineInCredentialScope(ctx, v.MachineID) {
				continue
			}
			waiting = append(waiting, map[string]any{
				"id": v.ID, "machine": a.machineLabelFor(v.MachineID), "machineId": v.MachineID,
				"agent": v.Agent, "port": v.Port, "path": v.Path, "title": v.Title,
				"note": v.Note, "requestedAt": v.CreatedAt, "reviewFocus": v.ReviewFocus,
			})
		}
		out["waiting"] = waiting
	}
	if requested["open"] {
		recs := a.tunnelStore.ListByOwner(owner)
		open := make([]map[string]any, 0, len(recs))
		for i := range recs {
			rec := &recs[i]
			if !machineInCredentialScope(ctx, rec.MachineID) {
				continue
			}
			entry := map[string]any{
				"id": rec.ID, "machine": a.machineLabelFor(rec.MachineID), "machineId": rec.MachineID,
				"agent": rec.Agent, "port": int(rec.Port), "path": rec.Path, "title": rec.Title,
				"openedAt": rec.CreatedAt, "expiresAt": rec.ExpiresAt, "reviewFocus": rec.Focus,
			}
			if rec.FocusKey != "" {
				entry["requestId"] = rec.FocusKey
			}
			open = append(open, entry)
		}
		out["open"] = open
	}
	if requested["ended"] {
		asks, err := a.listEndedDebugAsks(notifyCompatContext(ctx, "mcp"), owner)
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		scoped := make([]endedDebugAskView, 0, len(asks))
		for _, e := range asks {
			if machineInCredentialScope(ctx, e.MachineID) {
				scoped = append(scoped, e)
			}
		}
		page, nextAfter, err := sliceEndedDebugAsks(scoped, p.After, limit)
		if err != nil {
			return nil, errors.New("invalid_arguments")
		}
		ended := make([]map[string]any, 0, len(page))
		for _, e := range page {
			ended = append(ended, map[string]any{
				"id": e.ID, "machine": e.MachineLabel, "machineId": e.MachineID, "agent": e.Agent,
				"port": e.Port, "path": e.Path, "title": e.Title, "note": e.Note,
				"requestedAt": e.CreatedAt, "handledAt": e.HandledAt, "outcome": e.Outcome, "reviewFocus": e.ReviewFocus,
			})
		}
		out["ended"] = ended
		if nextAfter != "" {
			out["nextAfter"] = nextAfter
		}
	}
	return out, nil
}

func (a *App) debugListListeningPortsTool(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var p debugMachineArgs
	if err := decodeDebugArgs(raw, &p); err != nil {
		return nil, err
	}
	machineID := strings.TrimSpace(p.MachineID)
	if err := a.debugScopedOwnedMachine(ctx, owner, machineID); err != nil {
		return nil, err
	}
	who := a.debugCallerOf(ctx, owner)
	if err := a.debugTargetAllowed(ctx, owner, who, machineID, 0); err != nil {
		return nil, err
	}
	status, ports, fail := a.listeningPortsFor(ctx, owner, machineID)
	if fail != nil {
		return nil, debugFailureErr(fail)
	}
	out := make([]map[string]any, 0, len(ports))
	for _, port := range ports {
		out = append(out, map[string]any{
			"port": port.Port, "command": port.Command, "openable": port.Openable, "reason": port.Reason,
		})
	}
	return map[string]any{"status": status, "ports": out}, nil
}

func (a *App) debugOpenPageTool(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var p debugOpenPageArgs
	if err := decodeDebugArgs(raw, &p); err != nil {
		return nil, err
	}
	machineID := strings.TrimSpace(p.MachineID)
	if err := a.debugScopedOwnedMachine(ctx, owner, machineID); err != nil {
		return nil, err
	}
	if p.Port < 1 || p.Port > 65535 {
		return nil, mcpError{code: "tunnel.port_invalid"}
	}
	if p.Path != "" {
		path, ok := wire.SafeDebugPath(p.Path)
		if !ok {
			return nil, mcpError{code: "tunnel.path_invalid"}
		}
		p.Path = path
	}
	who := a.debugCallerOf(ctx, owner)
	// 端口策略先判：特权端口不该先出一张待授权卡再拒绝。
	if code, ok := portAllowedForTunnel(p.Port, a.cfg.TunnelBlockedPorts); !ok {
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelDenied, MachineID: machineID, Actor: owner,
			Target: fmt.Sprintf("port=%d", p.Port), Result: "denied",
			Detail: appAuditDetail(ctx, code+" by="+who.debugBy()),
		})
		return nil, mcpError{code: "tunnel." + code}
	}
	req := tunnelOpenRequest{Port: p.Port, Path: p.Path, Title: p.Title}
	requiredID := ""
	if rec, found := a.tunnelStore.FindLive(owner, machineID, uint16(p.Port)); found && !who.User && rec.openedFor.matches(who.Origin, machineID, p.Port) {
		requiredID = rec.ID
	}
	authzDone := false
	if requiredID == "" {
		if err := a.debugTargetAllowed(ctx, owner, who, machineID, p.Port); err != nil {
			return nil, err
		}
		authzDone = true
	}
	var view tunnelView
	var fail *tunnelFailure
	if requiredID != "" {
		var lost bool
		view, fail, lost = a.openTunnelForReuse(ctx, owner, req, machineID, who.debugBy(), requiredID)
		if lost {
			// 已匹配的隧道在刷新前关闭 / 到期：绝不静默 Create，补走授权后再开。
			if err := a.debugTargetAllowed(ctx, owner, who, machineID, p.Port); err != nil {
				return nil, err
			}
			authzDone = true
		}
	}
	if authzDone {
		view, fail = a.openTunnelFor(ctx, owner, req, machineID, who.debugBy())
	}
	if fail != nil {
		return nil, debugFailureErr(fail)
	}
	if !who.User {
		a.tunnelStore.SetOpenedFor(view.ID, who.Origin, machineID, p.Port)
	}
	return map[string]any{
		"pageId": view.ID, "machine": view.MachineLabel, "port": view.Port,
		"path": view.Path, "expiresAt": view.ExpiresAt, "reused": view.reused,
	}, nil
}

func (a *App) debugEnterPageTool(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var p debugEnterArgs
	if err := decodeDebugArgs(raw, &p); err != nil {
		return nil, err
	}
	pageID := strings.TrimSpace(p.PageID)
	if pageID == "" || len(pageID) > 128 {
		return nil, errors.New("invalid_arguments")
	}
	path := ""
	if p.Path != "" {
		var ok bool
		path, ok = wire.SafeDebugPath(p.Path)
		if !ok {
			return nil, mcpError{code: "tunnel.path_invalid"}
		}
	}
	who := a.debugCallerOf(ctx, owner)
	if isViewRef(pageID) {
		return a.debugEnterView(ctx, owner, who, pageID, path)
	}
	rec, ok := a.tunnelStore.Get(pageID)
	if !ok || rec.Owner != owner || !machineInCredentialScope(ctx, rec.MachineID) {
		return nil, errors.New("not_found")
	}
	allowed := !who.User && rec.openedFor.matches(who.Origin, rec.MachineID, int(rec.Port))
	if !allowed {
		if err := a.debugTargetAllowed(ctx, owner, who, rec.MachineID, int(rec.Port)); err != nil {
			return nil, err
		}
	}
	view, _, code := a.reissueDebugTunnelTicketBy(ctx, owner, pageID, path, who.debugBy())
	if code != "" {
		if code == "tunnel.not_found" {
			return nil, errors.New("not_found")
		}
		return nil, mcpError{code: code}
	}
	return map[string]any{"enterUrl": view.EnterURL, "validForSec": debugEnterValidForSec}, nil
}

func debugViewOpenError(oerr *viewOpenErr) error {
	if oerr == nil {
		return nil
	}
	switch oerr.Code {
	case viewCodeNotFound:
		return errors.New("not_found")
	case viewCodeGone:
		return mcpError{code: "tunnel.not_found"}
	case viewCodeStoreDown:
		return errors.New("request_unavailable")
	case viewCodeUnconfigure:
		return mcpError{code: "tunnel.unconfigured"}
	case viewCodeTunnelFail:
		return mcpError{code: "tunnel.create_failed"}
	case viewCodeBusy:
		return mcpError{code: oerr.Code}
	default:
		if oerr.Code == "" {
			return errors.New("request_unavailable")
		}
		return mcpError{code: oerr.Code}
	}
}

func debugViewVia(who debugCaller) string {
	switch who.debugBy() {
	case "app":
		return viewViaDelegate
	case "user":
		return viewViaWeb
	default:
		return viewViaMCP
	}
}

func (a *App) debugEnterView(ctx context.Context, owner string, who debugCaller, viewID, path string) (any, error) {
	v, ok, err := a.views.Get(ctx, owner, viewID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !ok {
		return nil, errors.New("not_found")
	}
	if code, _ := a.checkMachineOwner(v.MachineID, owner); code != 0 {
		return nil, errors.New("not_found")
	}
	if !machineInCredentialScope(ctx, v.MachineID) {
		return nil, errors.New("not_found")
	}
	if v.EffectiveStatus() == decisionWithdrawn || v.EffectiveStatus() == decisionExpired {
		return nil, mcpError{code: "tunnel.not_found"}
	}
	via := debugViewVia(who)
	requiredID := ""
	if rec, found := a.tunnelStore.FindLive(owner, v.MachineID, uint16(v.Port)); found && !who.User && rec.openedFor.matches(who.Origin, v.MachineID, v.Port) {
		requiredID = rec.ID
	}
	if requiredID == "" {
		if err := a.debugTargetAllowed(ctx, owner, who, v.MachineID, v.Port); err != nil {
			return nil, err
		}
	}
	res, oerr := a.openView(ctx, viewOpenIn{Actor: owner, ViewID: viewID, Via: via, RequiredTunnelID: requiredID})
	if requiredID != "" && oerr != nil && oerr.Code == viewCodeTunnelGone {
		// 已匹配的隧道在打开前关闭 / 到期：补走授权后再开，不让 openView 静默新建。
		if err := a.debugTargetAllowed(ctx, owner, who, v.MachineID, v.Port); err != nil {
			return nil, err
		}
		res, oerr = a.openView(ctx, viewOpenIn{Actor: owner, ViewID: viewID, Via: via})
	}
	if oerr != nil {
		return nil, debugViewOpenError(oerr)
	}
	if !who.User {
		a.tunnelStore.SetOpenedFor(res.Rec.ID, who.Origin, v.MachineID, v.Port)
	}
	landing := res.View.Path
	if path != "" {
		landing = path
	}
	return map[string]any{
		"enterUrl": a.tunnelEnterURLAt(res.Rec, res.Ticket, landing), "validForSec": debugEnterValidForSec,
	}, nil
}

func (a *App) debugRenewPageTool(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var p debugPageArgs
	if err := decodeDebugArgs(raw, &p); err != nil {
		return nil, err
	}
	pageID := strings.TrimSpace(p.PageID)
	if pageID == "" || len(pageID) > 128 {
		return nil, errors.New("invalid_arguments")
	}
	rec, ok := a.tunnelStore.Get(pageID)
	if !ok || rec.Owner != owner || !machineInCredentialScope(ctx, rec.MachineID) {
		return nil, errors.New("not_found")
	}
	who := a.debugCallerOf(ctx, owner)
	allowed := !who.User && rec.openedFor.matches(who.Origin, rec.MachineID, int(rec.Port))
	if !allowed {
		if err := a.debugTargetAllowed(ctx, owner, who, rec.MachineID, int(rec.Port)); err != nil {
			return nil, err
		}
	}
	view, fail := a.renewTunnelFor(ctx, owner, pageID, who.debugBy())
	if fail != nil {
		if fail.Code == "tunnel.not_found" {
			return nil, errors.New("not_found")
		}
		return nil, debugFailureErr(fail)
	}
	return map[string]any{"pageId": view.ID, "expiresAt": view.ExpiresAt}, nil
}

func (a *App) debugCheckPageTool(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var p debugCheckArgs
	if err := decodeDebugArgs(raw, &p); err != nil {
		return nil, err
	}
	pageID, requestID := strings.TrimSpace(p.PageID), strings.TrimSpace(p.RequestID)
	if (pageID == "") == (requestID == "") {
		return nil, errors.New("invalid_arguments")
	}
	who := a.debugCallerOf(ctx, owner)
	if pageID != "" {
		if len(pageID) > 128 {
			return nil, errors.New("invalid_arguments")
		}
		rec, ok := a.tunnelStore.Get(pageID)
		if !ok || rec.Owner != owner || !machineInCredentialScope(ctx, rec.MachineID) {
			return nil, errors.New("not_found")
		}
		allowed := !who.User && rec.openedFor.matches(who.Origin, rec.MachineID, int(rec.Port))
		if !allowed {
			if err := a.debugTargetAllowed(ctx, owner, who, rec.MachineID, int(rec.Port)); err != nil {
				return nil, err
			}
		}
		return map[string]any{"status": a.checkDebugPort(ctx, owner, rec.MachineID, int(rec.Port))}, nil
	}
	if len(requestID) > 128 {
		return nil, errors.New("invalid_arguments")
	}
	if !isViewRef(requestID) {
		return nil, errors.New("not_found")
	}
	v, ok, err := a.views.Get(ctx, owner, requestID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !ok {
		return nil, errors.New("not_found")
	}
	if code, _ := a.checkMachineOwner(v.MachineID, owner); code != 0 {
		return nil, errors.New("not_found")
	}
	if !machineInCredentialScope(ctx, v.MachineID) {
		return nil, errors.New("not_found")
	}
	if v.Status == decisionWithdrawn || v.EffectiveStatus() == decisionExpired {
		return map[string]any{"status": "ended"}, nil
	}
	rec, found := a.tunnelStore.FindLive(owner, v.MachineID, uint16(v.Port))
	allowed := found && !who.User && rec.openedFor.matches(who.Origin, v.MachineID, v.Port)
	if !allowed {
		if err := a.debugTargetAllowed(ctx, owner, who, v.MachineID, v.Port); err != nil {
			return nil, err
		}
	}
	return map[string]any{"status": a.checkDebugPort(ctx, owner, v.MachineID, v.Port)}, nil
}

func (a *App) debugClosePageTool(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var p debugPageArgs
	if err := decodeDebugArgs(raw, &p); err != nil {
		return nil, err
	}
	pageID := strings.TrimSpace(p.PageID)
	if pageID == "" || len(pageID) > 128 {
		return nil, errors.New("invalid_arguments")
	}
	who := a.debugCallerOf(ctx, owner)
	appBridge := who.debugBy() == "app"
	formatOK := validTunnelID(pageID)
	if appBridge && !formatOK {
		return nil, errors.New("invalid_arguments")
	}
	rec, ok := a.tunnelStore.Get(pageID)
	if !ok || rec.Owner != owner || !machineInCredentialScope(ctx, rec.MachineID) {
		if appBridge && formatOK {
			// 目标状态幂等：格式合法的编号对不存在 / 非本人统一成功、零副作用，不泄露跨租户存在性。
			return map[string]any{"status": "closed"}, nil
		}
		return nil, errors.New("not_found")
	}
	if fail := a.closeTunnelFor(ctx, owner, pageID, who.debugBy()); fail != nil {
		if appBridge && formatOK && fail.Code == "tunnel.not_found" {
			return map[string]any{"status": "closed"}, nil
		}
		if fail.Code == "tunnel.not_found" {
			return nil, errors.New("not_found")
		}
		return nil, debugFailureErr(fail)
	}
	return map[string]any{"status": "closed"}, nil
}

func (a *App) debugDismissRequestTool(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var p debugDismissArgs
	if err := decodeDebugArgs(raw, &p); err != nil {
		return nil, err
	}
	requestID := strings.TrimSpace(p.RequestID)
	if requestID == "" || len(requestID) > 128 {
		return nil, errors.New("invalid_arguments")
	}
	if !isViewRef(requestID) {
		return nil, errors.New("not_found")
	}
	v, ok, err := a.views.Get(ctx, owner, requestID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !ok || !machineInCredentialScope(ctx, v.MachineID) {
		return nil, errors.New("not_found")
	}
	who := a.debugCallerOf(ctx, owner)
	res, err := a.skipViewAs(ctx, owner, requestID, debugViewVia(who), who.debugBy())
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	switch res.Kind {
	case viewOpNotFound:
		return nil, errors.New("not_found")
	case viewOpBusyOpening:
		return nil, mcpError{code: "view.busy_opening"}
	}
	return map[string]any{"requestId": requestID, "outcome": "ignored"}, nil
}

func debugPageSubject(title, label string) string {
	if s := strings.TrimSpace(title); s != "" {
		return s
	}
	return strings.TrimSpace(label)
}

func (a *App) debugMachineFactName(owner, machineID string) string {
	name := strings.TrimSpace(a.machineLabelFor(machineID))
	if name == "" || name == machineID {
		return agenttext.T(a.accountAgentLocale(owner), "debug.card.machine_unknown", nil)
	}
	return name
}

func debugCardFacts(a *App, owner, machineID string, port int) []ext.DecisionApprovalFact {
	return []ext.DecisionApprovalFact{
		{Code: "machine", Params: map[string]string{"name": a.debugMachineFactName(owner, machineID)}},
		{Code: "port", Params: map[string]string{"port": strconv.Itoa(port)}},
	}
}

func debugPageCard(a *App, actor string, ctx context.Context, call appWriteCall, variant string) (appCardFace, error) {
	switch variant {
	case appActionDebugDismiss:
		var p debugDismissArgs
		if err := decodeDebugArgs(call.args, &p); err != nil {
			return appCardFace{}, err
		}
		requestID := strings.TrimSpace(p.RequestID)
		if requestID == "" || len(requestID) > 128 {
			return appCardFace{}, errors.New("invalid_arguments")
		}
		if !isViewRef(requestID) {
			return appCardFace{}, errors.New("not_found")
		}
		v, ok, err := a.views.Get(ctx, actor, requestID)
		if err != nil {
			return appCardFace{}, errors.New("request_unavailable")
		}
		if !ok {
			return appCardFace{}, errors.New("not_found")
		}
		return appCardFace{
			Variant: variant, Subject: debugPageSubject(v.Title, ""),
			Facts: debugCardFacts(a, actor, v.MachineID, v.Port),
		}, nil
	default:
		var p debugPageArgs
		if err := decodeDebugArgs(call.args, &p); err != nil {
			return appCardFace{}, err
		}
		pageID := strings.TrimSpace(p.PageID)
		if pageID == "" || len(pageID) > 128 {
			return appCardFace{}, errors.New("invalid_arguments")
		}
		rec, ok := a.tunnelStore.Get(pageID)
		if !ok || rec.Owner != actor {
			return appCardFace{}, errors.New("not_found")
		}
		return appCardFace{
			Variant: variant, Subject: debugPageSubject(rec.Title, rec.Label),
			Facts: debugCardFacts(a, actor, rec.MachineID, int(rec.Port)),
		}, nil
	}
}

func appDebugCard(variant string) func(*App, context.Context, appWriteCall) (appCardFace, error) {
	return func(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
		return debugPageCard(a, call.actor, ctx, call, variant)
	}
}

func init() {
	appWriteRegisterAll(map[string]appWrite{
		wbRenewDebugPage: {
			class: appWriteDirect,
			run: func(a *App, ctx context.Context, call appWriteCall) (any, error) {
				return a.debugRenewPageTool(ctx, call.actor, call.args)
			},
			card: appDebugCard(appActionDebugRenew),
		},
		wbCloseDebugPage: {
			class: appWriteDirect,
			run: func(a *App, ctx context.Context, call appWriteCall) (any, error) {
				return a.debugClosePageTool(ctx, call.actor, call.args)
			},
			card: appDebugCard(appActionDebugClose),
		},
		wbDismissDebugRequest: {
			class: appWriteDirect,
			run: func(a *App, ctx context.Context, call appWriteCall) (any, error) {
				return a.debugDismissRequestTool(ctx, call.actor, call.args)
			},
			card: appDebugCard(appActionDebugDismiss),
		},
	})
}
