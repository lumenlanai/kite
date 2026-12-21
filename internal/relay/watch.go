package relay

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/redact"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

// watch.go —— 托管观察与有限次定时器（relay 侧）。
//
// 观察：成员把命令交给云鸢，在它自己的电脑上代跑，结束时叫醒它。relay 只做落库和转发，从不执行（W0）：
// command、steps、输出、进度一律当数据处理，不解析、不展开模板、不当作工具调用。
// 定时器：只存在 relay；每个对话同时最多 2 个，次数 1～6，用完即停并通知派发者。

const (
	AuditWatchStart          AuditKind = "watch.start"
	AuditWatchCancel         AuditKind = "watch.cancel"
	AuditWatchEnd            AuditKind = "watch.end"
	AuditWatchReportRejected AuditKind = "watch.report_rejected"
	AuditWatchLateResult     AuditKind = "watch.late_result"
	AuditTimerSet            AuditKind = "timer.set"
	AuditTimerCancel         AuditKind = "timer.cancel"
)

// watchService 聚合观察与定时器的运行态。库不可用（内存模式）时 App.watch 为 nil，工具回 watch_unsupported。
type watchService struct {
	a  *App
	st *watchStore

	mu    sync.Mutex
	proj  map[string]wire.SessionWatchlist // 界面投影：sid → 最近一次发布的快照（只在 rev 更大时替换）
	prog  map[string]watchProgressMark     // watchId → 最近一次接受的进度
	inbox map[string]*watchInbox           // 机器 → 有界入站队列
	cand  map[string]map[string]bool       // 机器 → 握手时冻结的未结观察候选
	// wakeCur 是补投扫描的游标：投不出去的行排在前面，也不会挡住后面的。
	wakeCur wakeCursor
	due     *schedule.Handle
}

type watchProgressMark struct{ at int64 }

func newWatchService(a *App, db *sql.DB) *watchService {
	return &watchService{a: a, st: newWatchStore(db), proj: map[string]wire.SessionWatchlist{},
		prog: map[string]watchProgressMark{}, inbox: map[string]*watchInbox{}, cand: map[string]map[string]bool{}}
}

func watchCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 20*time.Second)
}

// hasHolds 是派发者侧「此刻有没有等待项」的统一判据：从库里读一次，三类任一为真即成立。
func (a *App) hasHolds(sid string) bool {
	if a.watch == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return a.watch.st.hasHolds(ctx, sid)
}

// holdsSummary 把等待项并入轮末的后台项清单：watch/running、watch/pending、timer/pending。
func (a *App) holdsSummary(sid string) []wire.BackgroundTask {
	if a.watch == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	running, wakes, timers, err := a.watch.st.holdsCounts(ctx, sid)
	if err != nil {
		return nil
	}
	var out []wire.BackgroundTask
	for i := 0; i < running; i++ {
		out = append(out, wire.BackgroundTask{Type: "watch", Status: "running"})
	}
	for i := 0; i < wakes; i++ {
		out = append(out, wire.BackgroundTask{Type: "watch", Status: "pending"})
	}
	for i := 0; i < timers; i++ {
		out = append(out, wire.BackgroundTask{Type: "timer", Status: "pending"})
	}
	return out
}

// watchlistView 是 Session 视图里的 watchlist：与界面同源（投影），没有等待项时不带这个字段。
func (a *App) watchlistView(sid string) *wire.SessionWatchlist {
	if a.watch == nil {
		return nil
	}
	a.watch.mu.Lock()
	defer a.watch.mu.Unlock()
	p, ok := a.watch.proj[sid]
	if !ok || (len(p.Watches) == 0 && len(p.Timers) == 0 && p.PendingWakes == 0) {
		return nil
	}
	cp := p
	return &cp
}

// refreshProjection 在提交之后、锁外读出「rev + 当前项」，只有 rev 更大时才替换并发布；迟到的旧版本直接丢弃。
func (w *watchService) refreshProjection(sid string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	list, err := w.st.loadWatchlist(ctx, sid)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 对话行已经没了：本实例里残留的投影一并清掉，别再被对账反复拉起。
			w.mu.Lock()
			delete(w.proj, sid)
			w.mu.Unlock()
		}
		return
	}
	w.mu.Lock()
	old, had := w.proj[sid]
	if had && old.Rev >= list.Rev {
		w.mu.Unlock()
		return
	}
	empty := len(list.Watches) == 0 && len(list.Timers) == 0 && list.PendingWakes == 0
	if empty {
		delete(w.proj, sid)
	} else {
		w.proj[sid] = list
	}
	w.mu.Unlock()
	if empty && !had {
		return
	}
	if f, err := wire.NewFrame(wire.TypeSessionWatchlist, list); err == nil {
		w.a.broadcastSessionEvent(sid, f)
	}
}

func newWatchID(prefix string) string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

func watchHash(parts ...string) string {
	h := sha256.New()
	for i, p := range parts {
		if i > 0 {
			h.Write([]byte{0})
		}
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ── 工具入口 ─────────────────────────────────────────────────────────────

// agentWatchTool 是六个工具的统一入口。身份与权限在各处理函数里再判。
func (a *App) agentWatchTool(ctx context.Context, c agentCredential, name string, raw json.RawMessage) (any, error) {
	w := a.watch
	if w == nil {
		return nil, errors.New("watch_unsupported")
	}
	switch name {
	case sessiontools.StartWatch:
		return w.startWatch(ctx, c, raw)
	case sessiontools.GetWatch:
		return w.getWatchTool(ctx, c, raw)
	case sessiontools.CancelWatch:
		return w.cancelWatchTool(ctx, c, raw)
	case sessiontools.ResumeWatch:
		return w.resumeWatchTool(ctx, c, raw)
	case sessiontools.SetTimer:
		return w.setTimerTool(ctx, c, raw)
	case sessiontools.CancelTimer:
		return w.cancelTimerTool(ctx, c, raw)
	}
	return nil, errors.New("unknown_tool")
}

type watchStepArg struct {
	Label          string `json:"label"`
	Command        string `json:"command"`
	File           string `json:"file"`
	Shell          string `json:"shell"`
	TimeoutSeconds int    `json:"timeoutSeconds"`
	OnSuccess      string `json:"onSuccess"`
	OnFailure      string `json:"onFailure"`
}

type watchStartArgs struct {
	Command        string         `json:"command"`
	Steps          []watchStepArg `json:"steps"`
	Label          string         `json:"label"`
	TimeoutSeconds int            `json:"timeoutSeconds"`
	Shell          string         `json:"shell"`
	Workdir        string         `json:"workdir"`
	LogPath        string         `json:"logPath"`
	IdempotencyKey string         `json:"idempotencyKey"`
}

func validText(s string, maxBytes int) bool {
	return len(s) <= maxBytes && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// watchCaller 校验「对话本人」：已认证的本对话、正在运行。参数里不接受目标会话或电脑。
func (w *watchService) watchCaller(c agentCredential) (Session, error) {
	a := w.a
	sid := callerSessionOf(c)
	if sid == "" {
		return Session{}, errors.New("session_required")
	}
	sess, ok := a.sessions.Get(sid)
	if !ok || !a.sessionAccessibleTo(c.Owner, sid) || strings.TrimSpace(sess.StartedBy) != strings.TrimSpace(c.Owner) {
		return Session{}, errors.New("session_required")
	}
	if !sess.Running || sess.EndedAt != nil || wire.IsTerminalKind(sess.Kind) {
		return Session{}, errors.New("session_not_running")
	}
	return sess, nil
}

func (w *watchService) startWatch(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	a := w.a
	var p watchStartArgs
	if len(raw) > 128<<10 || jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errors.New("invalid_arguments")
	}
	sess, err := w.watchCaller(c)
	if err != nil {
		return nil, err
	}
	if err := validateWatchArgs(&p); err != nil {
		return nil, err
	}
	machine := sess.MachineID
	m, known := a.registry.Get(machine)
	if !known {
		return nil, errors.New("machine_offline")
	}
	// 工作目录：只限制起点，必须落在会话启动目录或同级 <启动目录>-artifacts 之内。
	fold := strings.Contains(strings.ToLower(m.OS), "windows")
	base := sess.Workspace
	roots := []string{base, strings.TrimRight(strings.ReplaceAll(base, "\\", "/"), "/") + "-artifacts"}
	workdir, ok := resolvePortableWorkspacePath(base, p.Workdir, true)
	if !ok || !watchPathWithin(workdir, roots, fold) {
		return nil, errors.New("workdir_outside_session")
	}
	logPath := ""
	if strings.TrimSpace(p.LogPath) != "" {
		logPath, ok = resolvePortableWorkspacePath(workdir, p.LogPath, true)
		if !ok || !watchPathWithin(logPath, roots, fold) {
			return nil, errors.New("log_path_invalid")
		}
	}
	specs := make([]wire.WatchStepSpec, 0, len(p.Steps))
	for _, s := range p.Steps {
		spec := wire.WatchStepSpec{Label: s.Label, Command: s.Command, Shell: s.Shell, TimeoutMs: int64(s.TimeoutSeconds) * 1000, OnSuccess: s.OnSuccess, OnFailure: s.OnFailure}
		if strings.TrimSpace(s.File) != "" {
			file, ok := resolvePortableWorkspacePath(workdir, s.File, true)
			if !ok || !watchPathWithin(file, roots, fold) {
				return nil, errors.New("steps_invalid")
			}
			spec.File = file
		}
		specs = append(specs, spec)
	}
	stepsJSON := ""
	if len(specs) > 0 {
		b, _ := json.Marshal(specs)
		stepsJSON = string(b)
	}
	argsHash := watchHash(p.Command, stepsJSON, p.Label, p.Shell, workdir, logPath, itoa(p.TimeoutSeconds))
	// 同一幂等键、同一份参数的重放先于授权门：直接回原结果，不再要求（也不再消耗）单次批准。
	if hit, herr := w.idemWatch(ctx, w.st.db, sess.ID, p.IdempotencyKey, argsHash); herr != nil {
		return nil, watchToolError(herr)
	} else if hit != nil {
		return idemWatchResult(*hit), nil
	}
	conn, err := a.watchMachineReady(machine, &p)
	if err != nil {
		return nil, err
	}
	_, policy, allowed, scopeErr := a.remoteTargetWithinEffectiveScope(c.Owner, machine, wire.SessionKindShell, workdir, base, false, false)
	if scopeErr != nil {
		return nil, errors.New("request_unavailable")
	}
	if !allowed {
		return nil, errors.New("workdir_outside_session")
	}
	if !a.daemonCanEnforceWorkspacePolicy(machine, policy) {
		return nil, errors.New("watch_unsupported")
	}
	permissionKind, gateErr := w.watchGate(c, sess, conn, m, workdir, p.Shell, p.Command+"\x00"+stepsJSON)
	if gateErr != nil {
		return nil, gateErr
	}

	now := w.st.nowMs()
	id := newWatchID("w_")
	deadline := now + int64(p.TimeoutSeconds)*1000
	notAfter := now + int64(wire.WatchStartConfirmSeconds)*1000
	label := strings.TrimSpace(p.Label)
	var existing *watchRow
	err = w.st.inSessionTx(ctx, sess.ID, func(tx *sql.Tx) (bool, error) {
		cur, found := a.sessions.Get(sess.ID)
		if !found || !cur.Running || cur.EndedAt != nil || cur.RunID != sess.RunID || sess.RunID == "" { // 没有运行号就没法核对回报归属
			return false, errors.New("session_not_running")
		}
		if hit, herr := w.idemWatch(ctx, tx, sess.ID, p.IdempotencyKey, argsHash); herr != nil {
			return false, herr
		} else if hit != nil {
			existing = hit
			return false, nil
		}
		var open, total int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_watches WHERE session_id=? AND state IN ('starting','running','paused')`, sess.ID).Scan(&open); err != nil {
			return false, err
		}
		if open >= wire.WatchMaxPerSession {
			return false, errors.New("watch_limit")
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_watches WHERE session_id=?`, sess.ID).Scan(&total); err != nil {
			return false, err
		}
		useLabel := label
		if useLabel == "" {
			useLabel = agenttext.T(a.agentLocaleOf(sess.ID), "watch.label.default", agenttext.P{"n": total + 1})
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO session_watches(id,owner,session_id,run_id,action_id,machine_id,label,command,steps,shell,workdir,log_path,state,reason,step_n,idem_key,args_hash,created_at_ms,deadline_at_ms,not_after_ms,permission_kind)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,'starting','',?,?,?,?,?,?,?)`,
			id, c.Owner, sess.ID, sess.RunID, nullIfEmpty(sess.TaskID), machine, useLabel, nullIfEmpty(p.Command), nullIfEmpty(stepsJSON), p.Shell, workdir, nullIfEmpty(logPath),
			len(specs), nullIfEmpty(p.IdempotencyKey), argsHash, now, deadline, notAfter, permissionKind)
		if err != nil {
			return false, err
		}
		label = useLabel
		return true, nil
	})
	if err != nil {
		return nil, watchToolError(err)
	}
	if existing != nil {
		return idemWatchResult(*existing), nil
	}
	a.audit.Log(AuditEntry{Kind: AuditWatchStart, MachineID: machine, Actor: c.Owner, SessionID: sess.ID, Target: id, Result: "accepted", Detail: "kind=" + permissionKind + " steps=" + itoa(len(specs))})
	w.refreshProjection(sess.ID)
	if w.due != nil {
		w.due.WakeAt(time.UnixMilli(notAfter))
	}
	start := wire.WatchStart{WatchID: id, SessionID: sess.ID, RunID: sess.RunID, Shell: p.Shell, Command: p.Command, Steps: specs, Workdir: workdir, LogPath: logPath,
		DeadlineAt: deadline, NotAfter: notAfter, PermissionKind: permissionKind, WorkspacePolicy: policy}
	if err := w.dispatchWatchStart(c.Owner, sess, base, start); err != nil {
		return nil, err
	}
	return map[string]any{"watchId": id, "state": string(wire.WatchStarting), "label": label, "deadlineAt": msRFC3339(deadline)}, nil
}

// idemWatch 按 (对话, 幂等键) 找已有的观察：参数摘要一致就回原行，不一致回 idempotency_conflict；没有回 nil。
func (w *watchService) idemWatch(ctx context.Context, q watchQuerier, sid, key, argsHash string) (*watchRow, error) {
	if key == "" {
		return nil, nil
	}
	var rid string
	if err := q.QueryRowContext(ctx, `SELECT id FROM session_watches WHERE session_id=? AND idem_key=?`, sid, key).Scan(&rid); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	row, found, err := getWatch(ctx, q, rid, false)
	if err != nil || !found {
		return nil, err
	}
	if row.ArgsHash != argsHash {
		return nil, errors.New("idempotency_conflict")
	}
	return &row, nil
}

func idemWatchResult(row watchRow) map[string]any {
	return map[string]any{"watchId": row.ID, "state": row.State, "label": row.Label, "deadlineAt": msRFC3339(row.DeadlineAt)}
}

func containsString(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func msRFC3339(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339) }

// watchToolError 把事务里的错误收成对外的错误码：已知码原样，其余一律 request_unavailable，不带库里的细节。
func watchToolError(err error) error {
	if err == nil {
		return nil
	}
	switch err.Error() {
	case "session_not_running", "watch_limit", "idempotency_conflict", "timer_active_limit", "timer_not_found", "watch_not_found", "not_allowed", "session_required":
		return err
	}
	if errors.Is(err, errWatchSessionGone) {
		return errors.New("session_not_running")
	}
	return errors.New("request_unavailable")
}

// watchPathWithin 判断路径是否落在任一根目录之内。Windows 不区分大小写，盘符、UNC 与 \\?\ 前缀按同一路径对待。
func watchPathWithin(p string, roots []string, fold bool) bool {
	norm := func(s string) string {
		s = strings.ReplaceAll(s, "\\", "/")
		s = strings.TrimPrefix(s, "//?/")
		if fold {
			s = strings.ToLower(s)
		}
		return strings.TrimRight(s, "/")
	}
	pn := norm(p)
	for _, r := range roots {
		rn := norm(r)
		if rn == "" {
			continue
		}
		if pn == rn || strings.HasPrefix(pn, rn+"/") {
			return true
		}
	}
	return false
}

// watchGate 按对话当前的实际权限档决定过哪道门（两次复核的第一次；daemon 收到后还要再核）。
func (w *watchService) watchGate(c agentCredential, sess Session, conn *wsConn, m Machine, workdir, shell, content string) (string, error) {
	a := w.a
	vendor := firstNonEmptyStr(sess.Vendor, sess.Agent)
	allowAll := wire.PermissionModeAllowAll(vendor, sess.PermissionMode) && a.permissionSwitchView(sess.ID) == nil
	if m.ShellEnabled != nil && !*m.ShellEnabled {
		return "", errors.New("shell_disabled")
	}
	if allowAll {
		// 全部放行档：本机终端开关打开、非容器模式即可。
		if conn.containerMode || m.ContainerID != "" {
			return "", errors.New("shell_disabled")
		}
		return wire.WatchPermissionKindAllowAll, nil
	}
	// 其余一律走远程终端那道门：机器设置里允许智能体使用终端，并经授权中心批准。
	owned, err := a.ownsMachineStrictChecked(c.Owner, sess.MachineID)
	if err != nil {
		return "", errors.New("request_unavailable")
	}
	if !owned || isDevEscapeActor(c.Owner) {
		return "", errors.New("shell_owner_only")
	}
	scope, active, err := a.effectiveScope(c.Owner, sess.MachineID)
	if err != nil || !active {
		return "", errors.New("request_unavailable")
	}
	if !scope.AgentShellAllowed() {
		return "", errors.New("agent_shell_not_allowed")
	}
	// 单次批准绑定「会话 + 运行号 + 工作目录/shell/命令」的摘要，不与 kite_run_remote_shell 的批准互通。
	key := "watch:" + sess.ID + ":" + sess.RunID + ":" + watchHash(workdir, shell, content)
	req := CrossMachineReq{Owner: c.Owner, OriginMachine: sess.MachineID, TargetMachine: sess.MachineID, Action: wire.RemoteActionExec, Command: key}
	decided := a.crossAuthz.DecidePark(req, PendingSnapshot{Source: pendingSourceMCP, Asker: c.Name})
	if decided.Decision == CrossAllow {
		return wire.WatchPermissionKindRemoteShell, nil
	}
	// 遇到挂起时不挂起：直接回 op_password_required，等用户批准后原样重试同一条。
	if decided.Fresh && decided.Pending != nil {
		a.pushAuthzPending(c.Owner, decided.Pending)
		a.onAccessPendingCreated(c.Owner, accessCommandRef(decided.Pending.ID))
		a.outbound.DispatchAuthzPending(c.Owner, decided.Pending)
	}
	return "", errors.New("op_password_required")
}

// ── 读取、取消、继续 ──────────────────────────────────────────────────────

type watchArgsID struct {
	WatchID   string `json:"watchId"`
	TailLines int    `json:"tailLines"`
	Step      int    `json:"step"`
}

// watchActor 判断调用者对这条观察的权限：self=对话本人；host=当前主持或协理；user=用户凭据（本账号、机器范围内）。
func (w *watchService) watchActor(ctx context.Context, c agentCredential, row watchRow) (self, host, user bool) {
	a := w.a
	if c.Owner != row.Owner {
		return false, false, false
	}
	if caller := callerSessionOf(c); caller != "" {
		if caller == row.SessionID {
			return true, false, false
		}
		if target, ok := a.sessions.Get(row.SessionID); ok && w.controlsSession(ctx, c, target) {
			return false, true, false
		}
		return false, false, false
	}
	return false, false, a.agentMachineAllowed(c, row.MachineID)
}

// controlsSession：另一个对话的智能体能不能管这个对话的等待项——只有派它的会话、牵头它的会话或协理，
// 且目标本来就是被派出来的成员；没有派发关系的对话互相管不到。
func (w *watchService) controlsSession(ctx context.Context, c agentCredential, target Session) bool {
	if c.Owner == "" || target.DispatchedBySession == "" && !(target.TaskID != "" && target.TaskRole == taskRoleMember) {
		return false
	}
	return w.a.memberControlAllowed(withSessionToolAgent(ctx, c), target)
}

func (w *watchService) loadOwnedWatch(ctx context.Context, c agentCredential, id string) (watchRow, bool, bool, bool, error) {
	if !wire.ValidWatchID(id) {
		return watchRow{}, false, false, false, errors.New("watch_not_found")
	}
	row, found, err := getWatch(ctx, w.st.db, id, false)
	if err != nil {
		return watchRow{}, false, false, false, errors.New("request_unavailable")
	}
	if !found {
		return watchRow{}, false, false, false, errors.New("watch_not_found")
	}
	self, host, user := w.watchActor(ctx, c, row)
	if !self && !host && !user {
		return watchRow{}, false, false, false, errors.New("watch_not_found")
	}
	return row, self, host, user, nil
}

func (w *watchService) getWatchTool(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p watchArgsID
	if jsonx.DecodeStrict(raw, &p) != nil || p.TailLines < 0 || p.TailLines > wire.WatchGetTailMaxLines {
		return nil, errors.New("invalid_arguments")
	}
	row, self, _, user, err := w.loadOwnedWatch(ctx, c, p.WatchID)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"watchId": row.ID, "label": row.Label, "state": row.State, "reason": row.Reason, "deadlineAt": msRFC3339(row.DeadlineAt)}
	if row.ExitCode.Valid {
		out["exitCode"] = row.ExitCode.Int64
	}
	if row.StepN > 0 {
		out["step"] = map[string]any{"k": row.StepK, "n": row.StepN, "label": stepLabelAt(row.Steps.String, row.StepK)}
		if row.StepsResult.Valid {
			var res any
			if json.Unmarshal([]byte(row.StepsResult.String), &res) == nil {
				out["stepsResult"] = res
			}
		}
	}
	if row.Progress.Valid {
		out["progress"] = row.Progress.String
	}
	if !self && !user {
		return out, nil // 主持或协理只看摘要：不含命令、尾部
	}
	if row.Command.Valid {
		out["command"] = row.Command.String
	}
	if row.Steps.Valid {
		var steps any
		if json.Unmarshal([]byte(row.Steps.String), &steps) == nil {
			out["steps"] = steps
		}
	}
	lines := p.TailLines
	if lines == 0 {
		lines = wire.WatchWakeTailLines
	}
	tail, _ := lastLines(row.Tail, lines, wire.WatchTailMaxBytes)
	out["tail"] = tail
	out["notExecuted"] = row.NotExecuted
	out["redacted"] = row.Redacted
	out["logTruncated"] = row.LogTruncated
	out["tailTruncated"] = row.TailTruncated
	return out, nil
}

func (w *watchService) cancelWatchTool(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p watchArgsID
	if jsonx.DecodeStrict(raw, &p) != nil || p.TailLines != 0 || p.Step != 0 {
		return nil, errors.New("invalid_arguments")
	}
	row, self, host, _, err := w.loadOwnedWatch(ctx, c, p.WatchID)
	if err != nil {
		return nil, err
	}
	by, reason := "user", wire.WatchReasonByUser
	switch {
	case self:
		by, reason = "member", wire.WatchReasonByMember
	case host:
		by, reason = "host", wire.WatchReasonByHost
	}
	return w.cancelWatch(ctx, row, by, reason, c.Owner)
}

// cancelWatch 是网页与 MCP 共用的停止入口：同一个服务端函数、同一套权限。
func (w *watchService) cancelWatch(ctx context.Context, row watchRow, by, reason, actor string) (any, error) {
	o := watchOutcome{State: wire.WatchCancelled, Reason: reason, By: by, NoWake: by == "member"}
	_, changed, err := w.finish(ctx, row.ID, o)
	if err != nil {
		return nil, watchToolError(err)
	}
	if changed {
		w.sendCancelFrame(row.MachineID, row.ID, reason)
		w.a.audit.Log(AuditEntry{Kind: AuditWatchCancel, MachineID: row.MachineID, Actor: actor, SessionID: row.SessionID, Target: row.ID, Result: "cancelled", Detail: "by=" + by})
	}
	cur, _, _ := getWatch(ctx, w.st.db, row.ID, false)
	state := cur.State
	if state == "" {
		state = row.State
	}
	return map[string]any{"state": state, "changed": changed, "exitConfirmed": false}, nil
}

func (w *watchService) sendCancelFrame(machine, id, reason string) {
	if f, err := wire.NewFrame(wire.TypeWatchCancel, wire.WatchCancel{WatchID: id, Reason: reason}); err == nil {
		w.a.hub.SendToDaemon(machine, f)
	}
}

func (w *watchService) sendResumeFrame(machine, id string, step int) {
	if f, err := wire.NewFrame(wire.TypeWatchResume, wire.WatchResume{WatchID: id, K: step}); err == nil {
		w.a.hub.SendToDaemon(machine, f)
	}
}

func (w *watchService) resumeWatchTool(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p watchArgsID
	if jsonx.DecodeStrict(raw, &p) != nil || p.Step < 1 || p.Step > wire.WatchMaxSteps {
		return nil, errors.New("invalid_arguments")
	}
	row, self, _, _, err := w.loadOwnedWatch(ctx, c, p.WatchID)
	if err != nil {
		return nil, err
	}
	if !self {
		return nil, errors.New("not_allowed")
	}
	changed, resend := false, false
	state := row.State
	err = w.st.inSessionTx(ctx, row.SessionID, func(tx *sql.Tx) (bool, error) {
		cur, found, gerr := getWatch(ctx, tx, row.ID, true)
		if gerr != nil || !found {
			return false, errors.New("watch_not_found")
		}
		state = cur.State
		if cur.State == string(wire.WatchPaused) && cur.StepK == p.Step {
			if _, uerr := tx.ExecContext(ctx, `UPDATE session_watches SET state='running', paused_until_ms=NULL WHERE id=? AND state='paused'`, cur.ID); uerr != nil {
				return false, uerr
			}
			state, changed = string(wire.WatchRunning), true
			return true, nil
		}
		// 同一步重复继续：库里已是运行中而那一帧可能没送到，补发一次（daemon 对已放行的步骤忽略）。
		resend = cur.State == string(wire.WatchRunning) && cur.StepK == p.Step
		return false, nil
	})
	if err != nil {
		return nil, watchToolError(err)
	}
	if changed || resend {
		w.sendResumeFrame(row.MachineID, row.ID, p.Step)
	}
	if changed {
		w.refreshProjection(row.SessionID)
	}
	return map[string]any{"state": state, "changed": changed}, nil
}

// ── 定时器 ───────────────────────────────────────────────────────────────

type timerArgs struct {
	DelaySeconds   int    `json:"delaySeconds"`
	MaxWakes       int    `json:"maxWakes"`
	EverySeconds   int    `json:"everySeconds"`
	Note           string `json:"note"`
	IdempotencyKey string `json:"idempotencyKey"`
	TimerID        string `json:"timerId"`
}

func (w *watchService) setTimerTool(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p timerArgs
	if jsonx.DecodeStrict(raw, &p) != nil || p.TimerID != "" || len(p.IdempotencyKey) > 80 || strings.ContainsAny(p.IdempotencyKey, "\x00\r\n") {
		return nil, errors.New("invalid_arguments")
	}
	sess, err := w.watchCaller(c)
	if err != nil {
		return nil, err
	}
	note := strings.TrimSpace(p.Note)
	if note == "" || utf8.RuneCountInString(note) > wire.TimerNoteMaxRunes || !utf8.ValidString(note) || strings.ContainsRune(note, 0) {
		return nil, errors.New("invalid_arguments")
	}
	if p.MaxWakes < 1 || p.MaxWakes > wire.TimerMaxWakes {
		return nil, errors.New("timer_wakes_over_cap")
	}
	if p.DelaySeconds < wire.TimerMinDelaySeconds || p.DelaySeconds > wire.TimerMaxDelaySeconds {
		return nil, errors.New("invalid_arguments")
	}
	if p.MaxWakes > 1 && (p.EverySeconds < wire.TimerMinEverySeconds || p.EverySeconds > wire.TimerMaxEverySeconds) {
		return nil, errors.New("invalid_arguments")
	}
	if p.MaxWakes == 1 && p.EverySeconds != 0 && (p.EverySeconds < wire.TimerMinEverySeconds || p.EverySeconds > wire.TimerMaxEverySeconds) {
		return nil, errors.New("invalid_arguments")
	}
	argsHash := watchHash(note, itoa(p.DelaySeconds), itoa(p.MaxWakes), itoa(p.EverySeconds))
	id := newWatchID("tm_")
	now := w.st.nowMs()
	next := now + int64(p.DelaySeconds)*1000
	var existing *timerRow
	err = w.st.inSessionTx(ctx, sess.ID, func(tx *sql.Tx) (bool, error) {
		if cur, ok := w.a.sessions.Get(sess.ID); !ok || !cur.Running || cur.EndedAt != nil {
			return false, errors.New("session_not_running")
		}
		if p.IdempotencyKey != "" {
			var rid string
			if qerr := tx.QueryRowContext(ctx, `SELECT id FROM session_timers WHERE session_id=? AND idem_key=?`, sess.ID, p.IdempotencyKey).Scan(&rid); qerr == nil {
				t, _, gerr := getTimer(ctx, tx, rid, false)
				if gerr != nil {
					return false, gerr
				}
				if t.ArgsHash != argsHash {
					return false, errors.New("idempotency_conflict")
				}
				existing = &t
				return false, nil
			} else if !errors.Is(qerr, sql.ErrNoRows) {
				return false, qerr
			}
		}
		var active int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_timers WHERE session_id=? AND state='active'`, sess.ID).Scan(&active); err != nil {
			return false, err
		}
		if active >= wire.TimerMaxActive {
			return false, errors.New("timer_active_limit")
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO session_timers(id,owner,session_id,action_id,note,delay_s,every_s,max_wakes,fired,next_at_ms,state,end_reason,idem_key,args_hash,created_at_ms)
			VALUES(?,?,?,?,?,?,?,?,0,?,'active','',?,?,?)`, id, c.Owner, sess.ID, nullIfEmpty(sess.TaskID), note, p.DelaySeconds, p.EverySeconds, p.MaxWakes, next, nullIfEmpty(p.IdempotencyKey), argsHash, now)
		return err == nil, err
	})
	if err != nil {
		return nil, watchToolError(err)
	}
	if existing != nil {
		return map[string]any{"timerId": existing.ID, "nextAt": msRFC3339(existing.NextAt), "maxWakes": existing.MaxWakes}, nil
	}
	w.a.audit.Log(AuditEntry{Kind: AuditTimerSet, Actor: c.Owner, SessionID: sess.ID, Target: id, Result: "accepted", Detail: "maxWakes=" + itoa(p.MaxWakes)})
	w.refreshProjection(sess.ID)
	if w.due != nil {
		w.due.WakeAt(time.UnixMilli(next))
	}
	return map[string]any{"timerId": id, "nextAt": msRFC3339(next), "maxWakes": p.MaxWakes}, nil
}

func (w *watchService) cancelTimerTool(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p timerArgs
	if jsonx.DecodeStrict(raw, &p) != nil || !wire.ValidTimerID(p.TimerID) || p.DelaySeconds != 0 || p.MaxWakes != 0 || p.Note != "" {
		return nil, errors.New("invalid_arguments")
	}
	t, found, err := getTimer(ctx, w.st.db, p.TimerID, false)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !found || t.Owner != c.Owner {
		return nil, errors.New("timer_not_found")
	}
	// 本人、当前主持或协理、用户凭据。
	if caller := callerSessionOf(c); caller != "" && caller != t.SessionID {
		target, ok := w.a.sessions.Get(t.SessionID)
		if !ok || !w.controlsSession(ctx, c, target) {
			return nil, errors.New("timer_not_found")
		}
	} else if caller == "" {
		if sess, ok := w.a.sessions.Get(t.SessionID); !ok || !w.a.agentMachineAllowed(c, sess.MachineID) {
			return nil, errors.New("timer_not_found")
		}
	}
	changed, err := w.cancelTimer(ctx, t, "cancelled")
	if err != nil {
		return nil, watchToolError(err)
	}
	if changed {
		w.a.audit.Log(AuditEntry{Kind: AuditTimerCancel, Actor: c.Owner, SessionID: t.SessionID, Target: t.ID, Result: "cancelled"})
	}
	state := timerCancelled
	if !changed {
		cur, _, _ := getTimer(ctx, w.st.db, t.ID, false)
		state = cur.State
	}
	return map[string]any{"state": state, "changed": changed}, nil
}

// cancelTimer：CAS 条件是 state='active'。取消成功后，已经选中的触发 CAS 会失败，不会越过取消再触发。
func (w *watchService) cancelTimer(ctx context.Context, t timerRow, reason string) (bool, error) {
	changed := false
	err := w.st.inSessionTx(ctx, t.SessionID, func(tx *sql.Tx) (bool, error) {
		res, err := tx.ExecContext(ctx, `UPDATE session_timers SET state='cancelled', end_reason=?, ended_at_ms=? WHERE id=? AND state='active'`, reason, w.st.nowMs(), t.ID)
		if err != nil {
			return false, err
		}
		n, _ := res.RowsAffected()
		changed = n > 0
		return changed, nil
	})
	if err != nil {
		return false, err
	}
	if changed {
		w.refreshProjection(t.SessionID)
		w.clearedCheck(t.Owner, t.SessionID)
	}
	return changed, nil
}

// clearedCheck：最后一个等待项被撤掉、又没有新一轮接手时，补一次 idle（提交之后、锁外调用）。
func (w *watchService) clearedCheck(owner, sid string) {
	if w.a.hasHolds(sid) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	w.a.reportIdleAfterHoldsCleared(ctx, owner, sid)
}

// ── 结局 ─────────────────────────────────────────────────────────────────

// watchOutcome 描述一次把观察推向新状态的变更（relay 自己判定或 daemon 回报）。
type watchOutcome struct {
	State         wire.WatchState
	Reason        string
	NotExecuted   bool
	ExitCode      *int
	Tail          []byte
	TailBytes     int
	TailTruncated bool
	LogTruncated  bool
	Redacted      bool
	StepsResult   string
	Seq           int64
	StartedAt     int64
	EndedAt       int64
	By            string // cancelled 时：member / host / user
	NoWake        bool
	// Only 在持有行锁时复核「这一行此刻还该不该被这样处理」：扫描先选出、再落库之间状态变了，就什么都不写。
	Only func(watchRow) bool
}

// finish 把一条未结观察推到终态：状态、结局和「待叫醒」行在同一个事务里提交（W5）。
// 已经是终态则不改库，changed=false。提交之后才刷新投影、调送达。
func (w *watchService) finish(ctx context.Context, id string, o watchOutcome) (watchRow, bool, error) {
	a := w.a
	first, found, err := getWatch(ctx, w.st.db, id, false)
	if err != nil || !found {
		return watchRow{}, false, err
	}
	var wake *wakeRow
	var done watchRow
	changed := false
	err = w.st.inSessionTx(ctx, first.SessionID, func(tx *sql.Tx) (bool, error) {
		row, ok, gerr := getWatch(ctx, tx, id, true)
		if gerr != nil || !ok {
			return false, gerr
		}
		if row.terminal() || (o.Only != nil && !o.Only(row)) {
			done = row
			return false, nil
		}
		now := w.st.nowMs()
		ended := o.EndedAt
		if ended == 0 {
			ended = now
		}
		var exit any
		if o.ExitCode != nil {
			exit = *o.ExitCode
		}
		started := row.StartedAt
		if !started.Valid && o.StartedAt > 0 {
			started = sql.NullInt64{Int64: o.StartedAt, Valid: true}
		}
		seq := row.Seq
		if o.Seq > seq {
			seq = o.Seq
		}
		var tail any
		if len(o.Tail) > 0 {
			tail = o.Tail
		}
		stepsRes := row.StepsResult
		if o.StepsResult != "" {
			stepsRes = sql.NullString{String: o.StepsResult, Valid: true}
		}
		_, uerr := tx.ExecContext(ctx, `UPDATE session_watches SET state=?, reason=?, not_executed=?, exit_code=?, tail=?, tail_bytes=?, tail_truncated=?, redacted=?, log_truncated=?, steps_result=?, seq=?, started_at_ms=?, ended_at_ms=?, paused_until_ms=NULL, idem_key=IF(?, NULL, idem_key) WHERE id=?`,
			string(o.State), o.Reason, o.NotExecuted, exit, tail, o.TailBytes, o.TailTruncated, o.Redacted, o.LogTruncated, stepsRes, seq, started, ended, o.NotExecuted, id)
		if uerr != nil {
			return false, uerr
		}
		row.State, row.Reason, row.NotExecuted, row.Tail, row.StartedAt, row.StepsResult = string(o.State), o.Reason, o.NotExecuted, o.Tail, started, stepsRes
		row.TailTruncated, row.Redacted, row.LogTruncated, row.TailBytes = o.TailTruncated, o.Redacted, o.LogTruncated, o.TailBytes
		if o.ExitCode != nil {
			row.ExitCode = sql.NullInt64{Int64: int64(*o.ExitCode), Valid: true}
		}
		row.EndedAt = sql.NullInt64{Int64: ended, Valid: true}
		done = row
		if !o.NoWake {
			text := w.renderOutcomeWake(row, o, ended)
			wake = &wakeRow{Owner: row.Owner, SessionID: row.SessionID, DeliveryID: "watch:" + row.ID, Kind: watchWakeKindWatch, RefID: row.ID, Text: text, CreatedAt: now}
			if ierr := insertWake(ctx, tx, *wake); ierr != nil {
				return false, ierr
			}
		}
		changed = true
		return true, nil
	})
	if errors.Is(err, errWatchSessionGone) {
		return w.finishOrphan(ctx, first, o)
	}
	if err != nil {
		return watchRow{}, false, err
	}
	if !changed {
		return done, false, nil
	}
	a.audit.Log(AuditEntry{Kind: AuditWatchEnd, MachineID: done.MachineID, Actor: done.Owner, SessionID: done.SessionID, Target: done.ID, Result: string(o.State), Detail: "reason=" + o.Reason})
	w.mu.Lock()
	delete(w.prog, id)
	w.mu.Unlock()
	w.refreshProjection(done.SessionID)
	if wake != nil {
		w.deliverWake(context.Background(), *wake)
	} else {
		w.clearedCheck(done.Owner, done.SessionID)
	}
	return done, true, nil
}

// finishOrphan：对话行已经不在了（回退期间被删除之类），没有会话可锁也没有人可叫醒：只做条件更新把观察收成终态。
func (w *watchService) finishOrphan(ctx context.Context, first watchRow, o watchOutcome) (watchRow, bool, error) {
	if first.terminal() || (o.Only != nil && !o.Only(first)) {
		return first, false, nil
	}
	ended := o.EndedAt
	if ended == 0 {
		ended = w.st.nowMs()
	}
	res, err := w.st.db.ExecContext(ctx, `UPDATE session_watches SET state=?, reason=?, not_executed=?, ended_at_ms=?, paused_until_ms=NULL, idem_key=NULL WHERE id=? AND state IN ('starting','running','paused')`,
		string(o.State), o.Reason, o.NotExecuted, ended, first.ID)
	if err != nil {
		return watchRow{}, false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return first, false, nil
	}
	first.State, first.Reason, first.NotExecuted = string(o.State), o.Reason, o.NotExecuted
	first.EndedAt = sql.NullInt64{Int64: ended, Valid: true}
	w.mu.Lock()
	delete(w.prog, first.ID)
	w.mu.Unlock()
	return first, true, nil
}

// onSessionEnded 是对话真正结束（resumable=false）时的收口：等待项一律结束；可恢复的结束全部保留。
func (a *App) watchOnSessionEnded(sid string, resumable bool) {
	w := a.watch
	if w == nil || resumable {
		return
	}
	go w.endSessionHolds(sid)
}

func (w *watchService) endSessionHolds(sid string) {
	ctx, cancel := watchCtx()
	defer cancel()
	type stopped struct{ machine, id string }
	var stops []stopped
	err := w.st.inSessionTx(ctx, sid, func(tx *sql.Tx) (bool, error) {
		// 持行锁时复核：对话仍是已结束且不可恢复（也没被重新续接）才收口，否则什么都不做。
		if cur, ok := w.a.sessions.Get(sid); !ok || cur.EndedAt == nil || cur.Resumable || cur.resumableUnconfirmed {
			return false, nil
		}
		now := w.st.nowMs()
		rows, qerr := tx.QueryContext(ctx, `SELECT id, machine_id FROM session_watches WHERE session_id=? AND state IN ('starting','running','paused') FOR UPDATE`, sid)
		if qerr != nil {
			return false, qerr
		}
		for rows.Next() {
			var s stopped
			if serr := rows.Scan(&s.id, &s.machine); serr != nil {
				rows.Close()
				return false, serr
			}
			stops = append(stops, s)
		}
		rows.Close()
		changed := false
		for _, s := range stops {
			if _, uerr := tx.ExecContext(ctx, `UPDATE session_watches SET state='cancelled', reason=?, ended_at_ms=?, paused_until_ms=NULL WHERE id=? AND state IN ('starting','running','paused')`, wire.WatchReasonSessionEnded, now, s.id); uerr != nil {
				return false, uerr
			}
			changed = true
		}
		for _, q := range []string{
			`UPDATE session_timers SET state='ended', end_reason='session_ended', ended_at_ms=? WHERE session_id=? AND state='active'`,
			`UPDATE session_hold_wakes SET state='skipped', settled_at_ms=? WHERE session_id=? AND state='pending'`,
		} {
			res, uerr := tx.ExecContext(ctx, q, now, sid)
			if uerr != nil {
				return false, uerr
			}
			if n, _ := res.RowsAffected(); n > 0 {
				changed = true
			}
		}
		return changed, nil
	})
	if err != nil {
		if !errors.Is(err, errWatchSessionGone) {
			w.a.log.Warn("relay: 对话结束时收口等待项失败", zap.String("session", sid), zap.Error(err))
		}
		return
	}
	w.mu.Lock()
	for _, s := range stops {
		delete(w.prog, s.id)
	}
	w.mu.Unlock()
	for _, s := range stops {
		w.sendCancelFrame(s.machine, s.id, wire.WatchReasonSessionEnded)
	}
	w.refreshProjection(sid)
}

// ── 对账：握手冻结候选、快照后判定 ────────────────────────────────────────

// freezeCandidates 在握手时冻结这台电脑在旧连接上未结的观察，读循环照常启动；快照到了再判定。
func (a *App) watchFreezeCandidates(machineID string) {
	w := a.watch
	if w == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := w.st.db.QueryContext(ctx, `SELECT id FROM session_watches WHERE machine_id=? AND state IN ('starting','running','paused')`, machineID)
	if err != nil {
		return
	}
	defer rows.Close()
	set := map[string]bool{}
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			set[id] = true
		}
	}
	w.mu.Lock()
	w.cand[machineID] = set
	w.mu.Unlock()
}

// reconcileSnapshot 先应用结局（daemon 会按原编号重发），再把快照里没有的候选判为 interrupted/daemon_restarted。
// 没有快照时不推断任何东西，交给截止判定兜底。
func (w *watchService) reconcileSnapshot(machineID string, snap wire.WatchSnapshot) {
	w.mu.Lock()
	cand := w.cand[machineID]
	delete(w.cand, machineID)
	w.mu.Unlock()
	if len(cand) == 0 {
		return
	}
	known := map[string]bool{}
	for _, item := range snap.Items {
		known[item.WatchID] = true
	}
	for id := range cand {
		if known[id] {
			continue
		}
		ctx, cancel := watchCtx()
		if _, _, err := w.finish(ctx, id, watchOutcome{State: wire.WatchInterrupted, Reason: wire.WatchReasonDaemonRestarted}); err != nil {
			w.a.log.Warn("relay: 对账判定观察中断失败", zap.String("watch", id), zap.Error(err))
		}
		cancel()
	}
}

// validateWatchArgs 检查入参的形状：命令 / 步骤二选一、标签、时长、shell、检查点个数、密钥形态。
func validateWatchArgs(p *watchStartArgs) error {
	// 命令 / 步骤、标签、时长、shell 的形状。
	hasCommand, hasSteps := strings.TrimSpace(p.Command) != "", len(p.Steps) > 0
	if hasCommand == hasSteps || !validText(p.Command, wire.WatchMaxCommandBytes) || utf8.RuneCountInString(p.Label) > wire.WatchMaxLabelRunes || strings.ContainsAny(p.Label, "\x00\r\n") ||
		len(p.IdempotencyKey) > 80 || strings.ContainsAny(p.IdempotencyKey, "\x00\r\n") || !validText(p.Workdir, 1024) || !validText(p.LogPath, 1024) {
		return errors.New("invalid_arguments")
	}
	if p.TimeoutSeconds == 0 {
		p.TimeoutSeconds = wire.WatchDefaultTimeoutSecond
	}
	if p.TimeoutSeconds < wire.WatchMinTimeoutSeconds || p.TimeoutSeconds > wire.WatchMaxTimeoutSeconds {
		return errors.New("watch_timeout_invalid")
	}
	if p.Shell == "" {
		p.Shell = "auto"
	}
	if !wire.ValidWatchShell(p.Shell) {
		return errors.New("invalid_arguments")
	}
	if len(p.Steps) > wire.WatchMaxSteps {
		return errors.New("steps_invalid")
	}
	checkpoints := 0
	for i := range p.Steps {
		s := &p.Steps[i]
		if strings.TrimSpace(s.Label) == "" || utf8.RuneCountInString(s.Label) > wire.WatchMaxLabelRunes || strings.ContainsAny(s.Label, "\x00\r\n") ||
			(strings.TrimSpace(s.Command) == "") == (strings.TrimSpace(s.File) == "") || !validText(s.Command, wire.WatchMaxCommandBytes) || !validText(s.File, 1024) {
			return errors.New("steps_invalid")
		}
		if s.Shell != "" && !wire.ValidWatchShell(s.Shell) {
			return errors.New("steps_invalid")
		}
		if s.TimeoutSeconds < 0 || s.TimeoutSeconds > wire.WatchMaxTimeoutSeconds {
			return errors.New("steps_invalid")
		}
		switch s.OnSuccess {
		case "":
			s.OnSuccess = wire.WatchOnSuccessContinue
		case wire.WatchOnSuccessContinue:
		case wire.WatchOnSuccessNotify, wire.WatchOnSuccessPause:
			checkpoints++
		default:
			return errors.New("steps_invalid")
		}
		switch s.OnFailure {
		case "":
			s.OnFailure = wire.WatchOnFailureStop
		case wire.WatchOnFailureStop, wire.WatchOnFailureContinue:
		default:
			return errors.New("steps_invalid")
		}
	}
	if checkpoints > wire.WatchMaxCheckpoints {
		return errors.New("checkpoint_limit")
	}
	// 密钥形态的命令同步拒绝；输出和进度在落库前打码，不整条拒收。
	if _, found := redact.FindSecretForm([]byte(p.Command)); found {
		return errors.New("secret_like_command")
	}
	for _, s := range p.Steps {
		if _, found := redact.FindSecretForm([]byte(s.Command)); found {
			return errors.New("secret_like_command")
		}
	}
	return nil
}

// watchMachineReady 复核这台电脑在线、认得观察、有所选的 shell，且命令不是在停止或重启接入程序。
func (a *App) watchMachineReady(machine string, p *watchStartArgs) (*wsConn, error) {
	conn, online := a.hub.DaemonConn(machine)
	if !online {
		return nil, errors.New("machine_offline")
	}
	if !conn.watchCap {
		return nil, errors.New("watch_unsupported")
	}
	if p.Shell != "auto" && !containsString(conn.watchShells, p.Shell) {
		return nil, actionError("shell_unavailable", strings.Join(conn.watchShells, ","))
	}
	for _, s := range p.Steps {
		if s.Shell != "" && s.Shell != "auto" && !containsString(conn.watchShells, s.Shell) {
			return nil, actionError("shell_unavailable", strings.Join(conn.watchShells, ","))
		}
	}
	// 命令里停止 / 重启云鸢接入程序的写法一律拒绝，与远程终端同一条规则。
	if isDaemonControlCommand(p.Command, nil) {
		return nil, errors.New("daemon_control_denied")
	}
	for _, s := range p.Steps {
		if s.Command != "" && isDaemonControlCommand(s.Command, nil) {
			return nil, errors.New("daemon_control_denied")
		}
	}
	return conn, nil
}

// dispatchWatchStart 在派发前于机器生命周期锁里再复核一次连接、授权和有效范围，放锁之后发帧；发不出去就把观察收成「没有执行」。
func (w *watchService) dispatchWatchStart(owner string, sess Session, base string, start wire.WatchStart) error {
	a, machine, id := w.a, sess.MachineID, start.WatchID
	// 派发前在机器生命周期锁里再复核一次连接、授权和有效范围，然后放锁发帧。
	unlock := a.lockMachineLifecycles([]string{machine})
	reCheck := a.hub.DaemonOnline(machine)
	if reCheck {
		_, reScope, reAllowed, reErr := a.remoteTargetWithinEffectiveScope(owner, machine, wire.SessionKindShell, start.Workdir, base, false, false)
		reCheck = reErr == nil && reAllowed && a.daemonCanEnforceWorkspacePolicy(machine, reScope)
		// 发帧用复核后的策略；非全部放行的观察还要看机器此刻是否仍允许智能体使用终端。
		start.WorkspacePolicy = reScope
		if reCheck && start.PermissionKind != wire.WatchPermissionKindAllowAll {
			scope, active, serr := a.effectiveScope(owner, machine)
			reCheck = serr == nil && active && scope.AgentShellAllowed()
		}
		if cur, found := a.sessions.Get(sess.ID); !found || !cur.Running || cur.RunID != sess.RunID {
			reCheck = false
		}
	}
	unlock()
	sendErr := errors.New("machine_offline")
	if reCheck {
		if f, ferr := wire.NewFrame(wire.TypeWatchStart, start); ferr == nil {
			sendErr = a.hub.SendToDaemonChecked(machine, f)
		}
	}
	if sendErr != nil {
		_, _, _ = w.finish(context.Background(), id, watchOutcome{State: wire.WatchFailed, Reason: wire.WatchReasonMachineOffline, NotExecuted: true, NoWake: true}) // 对方已经不在线：结局写不进去也只是留给截止判定
		return errors.New("machine_offline")
	}
	return nil
}
