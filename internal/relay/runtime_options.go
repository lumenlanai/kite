package relay

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/wire"
)

func safeDefaultModel(v string) string {
	if wire.ConcreteModelValue(v) {
		return v
	}
	return ""
}

func safeDefaultEffort(v string) string {
	if wire.ConcreteEffortValue(v) {
		return v
	}
	return ""
}

// sessionModelView 是模型与深度的唯一读投影：只读会话自己创建时写下的快照，
// 不拿账号默认、档位或机器配置反推。取不到就是「未知」并带原因码。
type sessionModelView struct {
	Model        string `json:"model,omitempty"`
	Effort       string `json:"effort,omitempty"`
	Origin       string `json:"origin,omitempty"`
	Tier         string `json:"tier,omitempty"`
	State        string `json:"state"` // known / unknown
	Reason       string `json:"reason,omitempty"`
	ModelState   string `json:"modelState"`
	EffortState  string `json:"effortState"`
	ModelReason  string `json:"modelReason,omitempty"`
	EffortReason string `json:"effortReason,omitempty"`
}

// sessionModelViewOf 把快照翻成视图。空快照不是「默认」，是「未知」。
func sessionModelViewOf(s Session) sessionModelView {
	v := sessionModelView{State: "unknown", ModelState: "unknown", EffortState: "unknown", ModelReason: wire.RuntimeUnknownEvidencePending, EffortReason: wire.RuntimeUnknownEvidencePending}
	if s.RuntimeOptions == nil {
		v.Reason = wire.RuntimeUnknownEvidencePending
		return v
	}
	o := s.RuntimeOptions
	if o.Model != "" {
		v.ModelState, v.ModelReason = "known", ""
	} else if o.ModelUnknown != "" {
		v.ModelReason = o.ModelUnknown
	}
	if o.Effort != "" {
		v.EffortState, v.EffortReason = "known", o.EffortReason
	} else if o.EffortUnknown != "" {
		v.EffortReason = o.EffortUnknown
	}
	v.Model, v.Effort, v.Origin, v.Tier = o.Model, o.Effort, o.Origin, o.Tier
	switch {
	case o.Source == wire.RuntimeSourceUnknown:
		v.Reason = o.ModelUnknown
		if v.Reason == "" {
			v.Reason = o.EffortUnknown
		}
		if v.Reason == "" {
			v.Reason = wire.RuntimeUnknownEvidencePending
		}
	case o.Model == "" && o.Effort == "":
		v.Reason = o.ModelUnknown
		if v.Reason == "" {
			v.Reason = wire.RuntimeUnknownEvidenceUnavailable
		}
		if v.Origin == "" {
			v.Origin = wire.RuntimeOriginAgentDefault
		}
	default:
		v.State = "known"
		if v.Origin == "" {
			v.Origin = wire.RuntimeOriginExplicit
		}
	}
	return v
}

// snapshotModelLabel 是快照里这个模型给人看的名字：会话自报的显示名（按键查）→ 命名规则（按随快照下发的 provider
// 去掉前缀后的 model 部分查，不从键里反拆）→ 快照里已写下的名字。没有模型就没有名字。
func snapshotModelLabel(agent string, o *wire.RuntimeOptions) string {
	if o == nil || o.Model == "" {
		return ""
	}
	if o.Choices != nil {
		for _, choice := range o.Choices.Models {
			if choice.Value == o.Model && choice.Label != "" {
				return choice.Label
			}
		}
	}
	if label := wire.ModelLabelOf(agent, wire.ModelPartOf(o.Model, o.Provider), nil); label != "" {
		return label
	}
	return o.ModelLabel
}

// applySessionModelView 把视图写回对外结构：Model / Effort 与 origin / state / reason 全部来自同一份快照。
func applySessionModelView(s Session) Session {
	v := sessionModelViewOf(s)
	s.Model, s.Effort = v.Model, v.Effort
	if s.RuntimeOptions != nil {
		o := *s.RuntimeOptions
		o.ModelState, o.EffortState = v.ModelState, v.EffortState
		o.ModelReason, o.EffortReason = v.ModelReason, v.EffortReason
		o.ModelLabel = snapshotModelLabel(s.Agent, &o)
		s.RuntimeOptions = &o
	}
	return s
}

// putSessionModelReceipt 把模型 / 深度回执写进工具返回：只说快照里的事实。
// 快照还没到就说「待确认」，不用请求值冒充，也不回 false。
func putSessionModelReceipt(out map[string]any, s Session, requestedModel, requestedEffort string) {
	v := sessionModelViewOf(s)
	if requestedModel = strings.TrimSpace(requestedModel); requestedModel != "" {
		if v.ModelState == "known" {
			out["model"] = v.Model
			// 两边都按键比较：请求值若是原生 model 部分（没带厂商），按快照里随键下发的 provider 去掉前缀后再比。
			provider := ""
			if s.RuntimeOptions != nil {
				provider = s.RuntimeOptions.Provider
			}
			out["modelApplied"] = v.Model == requestedModel || wire.ModelPartOf(v.Model, provider) == requestedModel
			out["modelState"] = "known"
			// 回填用 model（键）；转述给用户用 modelLabel / providerLabel。
			if s.RuntimeOptions != nil {
				if label := snapshotModelLabel(s.Agent, s.RuntimeOptions); label != "" {
					out["modelLabel"] = label
				}
				if provider != "" {
					out["provider"] = provider
					if name := builtinProviderLabels[provider]; name != "" {
						out["providerLabel"] = name
					}
				}
			}
		} else {
			out["modelState"] = "pending"
		}
	}
	if requestedEffort = strings.TrimSpace(requestedEffort); requestedEffort != "" {
		if v.EffortState == "known" {
			out["effort"] = v.Effort
			out["effortApplied"] = v.Effort == requestedEffort
			out["effortState"] = "known"
		} else {
			out["effortState"] = "pending"
		}
	}
	if s.EffortState != "" {
		out["effortState"] = s.EffortState
	}
	if v.ModelReason != "" {
		out["modelReason"] = v.ModelReason
	}
	if v.EffortReason != "" {
		out["effortReason"] = v.EffortReason
	}
	if v.Origin != "" {
		out["origin"] = v.Origin
	}
	if v.Tier != "" {
		out["tier"] = v.Tier
	}
	if v.State == "unknown" && v.Reason != "" {
		out["modelReason"] = v.Reason
	}
}

// Clock skew does not discard a valid snapshot. Persisted snapshots keep their original time.
func receivedRuntimeOptions(options *wire.RuntimeOptions, now time.Time, agent ...string) *wire.RuntimeOptions {
	vendor := ""
	if len(agent) != 0 {
		vendor = agent[0]
	}
	result := wire.CopyRuntimeOptionsForAgent(options, vendor)
	if result != nil && result.At.After(now.Add(5*time.Minute)) {
		result.At = now
	}
	return result
}

// Persist a complete small snapshot in the existing event JSON, without changing SQL schema.
// Its seq is a normal monotonically allocated event seq; older readers ignore its unknown type.
func (s *SessionStore) persistRuntimeOptions(snap Session) error {
	if snap.RuntimeOptions == nil {
		return nil
	}
	frame, err := wire.NewFrame(wire.TypeSessionRuntimeOptions, wire.SessionRuntimeOptions{SessionID: snap.ID, Options: *snap.RuntimeOptions})
	if err != nil {
		return err
	}
	event := StoredEvent{SessionID: snap.ID, Seq: s.nextSeq(), Type: frame.Type, Frame: frame, At: s.now()}
	saved, err := s.repo.SaveEvent(event)
	if err != nil {
		return err
	}
	if !saved {
		return errActionRuntimeInvalid
	}

	if pruner, ok := s.repo.(interface{ PruneRuntimeOptionsSnapshots(string, int64) error }); ok {
		if err := pruner.PruneRuntimeOptionsSnapshots(snap.ID, event.Seq); err != nil {
			s.log.Warn("session options snapshot compaction failed", zap.String("session", snap.ID), zap.Error(err))
		}
	}
	return nil
}

// Compaction is targeted by the existing (session_id,type,seq) index; never scan the global event log.
func (r *mysqlSessionRepo) PruneRuntimeOptionsSnapshots(sessionID string, keepSeq int64) error {
	for {
		ctx, cancel := r.queryCtx()
		result, err := r.pg.db.ExecContext(ctx, `DELETE FROM session_events
			WHERE session_id=? AND type='session.runtime_options' AND seq<? LIMIT ?`, sessionID, keepSeq, pruneBatchLimit)
		cancel()
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count < pruneBatchLimit {
			return nil
		}
	}
}

func decodeRuntimeOptionsSnapshot(raw []byte, sessionID string, agent ...string) *wire.RuntimeOptions {
	if len(raw) == 0 {
		return nil
	}
	var frame wire.Frame
	var event wire.SessionRuntimeOptions
	if json.Unmarshal(raw, &frame) != nil || frame.Type != wire.TypeSessionRuntimeOptions || frame.Decode(&event) != nil || event.SessionID != sessionID {
		return nil
	}
	vendor := ""
	if len(agent) != 0 {
		vendor = agent[0]
	}
	return wire.CopyRuntimeOptionsForAgent(&event.Options, vendor)
}

func sameBoolPtr(a, b *bool) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

// resetPermissionReadback 用于续接：进程重新启动，读回值清空；按新建规则解析过权限的续接
// （只有它带着来由发 user_switch 快照）把新的档与来由取回来。
func resetPermissionReadback(next, started *wire.RuntimeOptions) {
	next.PermissionLive, next.PermissionTracked = "", nil
	if started != nil && started.Source == wire.RuntimeSourceUserSwitch && started.PermissionSource != "" {
		next.Permission, next.PermissionSource = started.Permission, started.PermissionSource
	}
}

func (s *SessionStore) SetRuntimeOptions(sessionID string, options wire.RuntimeOptions) (bool, error) {
	lock := s.sessionWriteLock(sessionID)
	lock.Lock()
	defer lock.Unlock()
	snap, exists := s.Get(sessionID)
	if !exists {
		return false, nil
	}
	// This full effort readback (including empty) belongs exclusively to OpenCode.
	if options.Source == "opencode_readback" && wire.VendorOf(snap.Vendor) != "opencode" {
		return false, nil
	}
	// 图片能力帧只带 ImageInput：并进已有快照，不动模型、深度、来源与时间；还没有快照就丢（启动帧会带上它）。
	if options.Source == wire.RuntimeSourceSendNow {
		if !wire.ValidSendNowMode(options.SendNowMode) || !isACPSession(snap) {
			return false, nil
		}
		next := wire.CopyRuntimeOptionsForAgent(snap.RuntimeOptions, snap.Agent)
		if next == nil {
			next = receivedRuntimeOptions(&wire.RuntimeOptions{Source: wire.RuntimeSourceUnknown, SendNowMode: options.SendNowMode, At: s.now()}, s.now(), snap.Agent)
		} else if next.SendNowMode == options.SendNowMode {
			return false, nil
		}
		next.SendNowMode = options.SendNowMode
		snap.RuntimeOptions = next
		if err := s.persistRuntimeOptions(snap); err != nil {
			return false, err
		}
		s.mu.Lock()
		if current := s.sessions[sessionID]; current != nil {
			current.RuntimeOptions = next
		}
		s.mu.Unlock()
		return true, nil
	}
	if options.Source == "image_capability" {
		if snap.RuntimeOptions == nil || sameBoolPtr(snap.RuntimeOptions.ImageInput, options.ImageInput) {
			return false, nil
		}
		next := wire.CopyRuntimeOptionsForAgent(snap.RuntimeOptions, snap.Agent)
		if next == nil {
			return false, nil
		}
		next.ImageInput = copyBoolPtr(options.ImageInput)
		if options.ImageConn != nil {
			next.ImageConn = copyBoolPtr(options.ImageConn)
		}
		snap.RuntimeOptions = next
		if err := s.persistRuntimeOptions(snap); err != nil {
			return false, err
		}
		s.mu.Lock()
		if current := s.sessions[sessionID]; current != nil {
			current.RuntimeOptions = next
		}
		s.mu.Unlock()
		return true, nil
	}
	next := receivedRuntimeOptions(&options, s.now(), snap.Agent)
	if next == nil {
		return false, nil
	}
	if snap.RuntimeOptions != nil {
		next.Origin, next.Tier = snap.RuntimeOptions.Origin, snap.RuntimeOptions.Tier
		next.Permission, next.PermissionSource = snap.RuntimeOptions.Permission, snap.RuntimeOptions.PermissionSource
		// 读回帧没提到就两个都沿用。
		if next.PermissionTracked == nil {
			next.PermissionLive, next.PermissionTracked = snap.RuntimeOptions.PermissionLive, snap.RuntimeOptions.PermissionTracked
		}
	}
	// OpenCode 读回：帧里带了模型（换模型 / 起会话读回，KZ2 Q1、C8）就用帧里的，只读回深度的帧沿用旧模型。
	if next.Source == "opencode_readback" && next.Model == "" && snap.RuntimeOptions != nil {
		next.Model = snap.RuntimeOptions.Model
	}
	// A user switch carries only changed fields; preserve the other session-owned values.
	if next.Source == "user_switch" && snap.RuntimeOptions != nil {
		if next.Model == "" {
			next.Model = snap.RuntimeOptions.Model
		}
		// clearEffort：新模型不能调深度，快照里的深度随之清空（只有换模型那一刻的帧会带它）。
		if next.Effort == "" && !next.ClearEffort {
			next.Effort = snap.RuntimeOptions.Effort
		}
	}
	// 帧里有当前模型的图片能力就用帧里的，缺省时沿用旧值。
	if next.ImageConn == nil && snap.RuntimeOptions != nil {
		next.ImageConn = copyBoolPtr(snap.RuntimeOptions.ImageConn)
	}
	if next.SendNowMode == "" && snap.RuntimeOptions != nil {
		next.SendNowMode = snap.RuntimeOptions.SendNowMode
	}
	if next.Commands == nil && snap.RuntimeOptions != nil {
		next.Commands = snap.RuntimeOptions.Commands
	}
	if !isACPSession(snap) {
		next.Choices = nil
	} else if next.Choices == nil && snap.RuntimeOptions != nil {
		next.Choices = snap.RuntimeOptions.Choices
	}
	next = wire.CopyRuntimeOptionsForAgent(next, snap.Agent)
	next.ClearEffort = false // 一次性指令，用完不进快照、不进库
	if snap.RuntimeOptions != nil && snap.RuntimeOptions.Model == next.Model && snap.RuntimeOptions.Effort == next.Effort && snap.RuntimeOptions.Source == next.Source && snap.RuntimeOptions.ModelUnknown == next.ModelUnknown && snap.RuntimeOptions.EffortUnknown == next.EffortUnknown && snap.RuntimeOptions.Permission == next.Permission && snap.RuntimeOptions.PermissionSource == next.PermissionSource && snap.RuntimeOptions.PermissionLive == next.PermissionLive && sameBoolPtr(snap.RuntimeOptions.PermissionTracked, next.PermissionTracked) && sameBoolPtr(snap.RuntimeOptions.ImageInput, next.ImageInput) && sameBoolPtr(snap.RuntimeOptions.ImageConn, next.ImageConn) && snap.RuntimeOptions.SendNowMode == next.SendNowMode && slices.Equal(snap.RuntimeOptions.Commands, next.Commands) && sameRuntimeChoices(snap.RuntimeOptions.Choices, next.Choices) {
		return false, nil // A replay or a confirmation without a value change is not a new snapshot.
	}
	snap.RuntimeOptions = next
	if err := s.persistRuntimeOptions(snap); err != nil {
		return false, err
	}
	s.mu.Lock()
	if current := s.sessions[sessionID]; current != nil {
		current.RuntimeOptions = next
	}
	s.mu.Unlock()
	return true, nil
}

func sameRuntimeChoices(left, right *wire.RuntimeChoices) bool {
	return left == right || left != nil && right != nil &&
		slices.Equal(left.Models, right.Models) && slices.Equal(left.Efforts, right.Efforts)
}

func (a *App) handleRuntimeOptions(machineID string, f wire.Frame) {
	var event wire.SessionRuntimeOptions
	if f.Decode(&event) != nil {
		return
	}
	before, ok := a.daemonSessionForLateFrame(machineID, event.SessionID, f.Type)
	if !ok {
		return
	}
	// 收入口统一换算：旧 daemon 的模型与可选项是原生写法，在这里一次性换成键（并建 Native）；超限的留空显示未知。
	a.canonRuntimeOptionsIn(context.Background(), machineID, before.Agent, &event.Options)
	changed, err := a.sessions.SetRuntimeOptions(event.SessionID, event.Options)
	if err != nil {
		a.reportSessionPersistenceFailure(machineID, event.SessionID, err)
		return
	}
	if sess, ok := a.sessions.Get(event.SessionID); ok {
		if changed && a.sessionSendNowMode(before) != a.sessionSendNowMode(sess) {
			a.pushBusyStaged(sess)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := a.recordActionCarrier(ctx, sess, "runtime_options", digest.JSON(event), event.Options.At); err != nil {
			a.noteActionTelemetryFailure(err)
		}
		cancel()
	}
	if changed {
		a.broadcastFleet()
	}
	if event.Options.Source == "user_switch" {
		a.switchOnUserSwitchSnapshot(event.SessionID) // 迟到的回显可能把 unconfirmed 转成 applied
	}
}
