package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	kitdigest "github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

// action_dossier_service.go —— 代号行动档案的业务层（牵线 J1）。
//
// MCP 工具（J3）与网页接口（J4）都只调这一层：权限、密钥拒收、定稿锁、修订号 CAS、自动运行记录都在这里，
// 两个入口不各写一遍。所有方法按 owner 圈定，别的账号的行动一律当不存在。

// 写档案的身份。
const (
	dossierActorUser       = "user"              // 用户本人（网页）
	dossierActorSession    = "session"           // 会话内的智能体
	dossierActorCredential = "credential"        // 用户的远程智能体凭据
	dossierActorApp        = ext.DossierActorApp // 经过验证的应用客户端
	dossierActorRelay      = "relay"             // relay 自己（自动运行记录）
)

type dossierActor ext.DossierActor

func (d dossierActor) writer() string {
	if d.ID == "" {
		return d.Kind
	}
	return d.Kind + ":" + d.ID
}

func (d dossierActor) machineAllowed(machineID string) bool {
	return d.MachineOK == nil || d.MachineOK(machineID)
}

// needsConfirmError：这次操作要先给用户预览、确认后带 Confirmed 再来。
type needsConfirmError struct{ Reasons []string }

func (e needsConfirmError) Error() string        { return errNeedsConfirm.Error() }
func (e needsConfirmError) Is(target error) bool { return target == errNeedsConfirm }

// secretLikeError：写入内容里出现密钥形态。只带种类，不回显命中的内容。
type secretLikeError struct{ Kind string }

func (e secretLikeError) Error() string        { return errSecretLikeInDoc.Error() }
func (e secretLikeError) Is(target error) bool { return target == errSecretLikeInDoc }

// scanDossierText 拒收含密钥形态的文字。档案是会被换一台机器读出来的东西，密钥值不进档案。
func scanDossierText(parts ...string) error {
	for _, p := range parts {
		if kind, found := redact.FindSecretForm([]byte(p)); found {
			return secretLikeError{Kind: kind}
		}
	}
	return nil
}

// scanDossierBytes keeps the shared rejection API; writes also inspect the
// decompressed log text under the same protected-document contract.
func scanDossierBytes(content []byte) error {
	_, err := inspectDossierBytes(content)
	return err
}

// actionLaunchSpec 是启动设定：「继续」「启动」对话框按它预填。
type actionLaunchSpec ext.ActionLaunchSpec

func (l actionLaunchSpec) valid() bool {
	return utf8.RuneCountInString(l.Tier) <= dispatchTierKeyMaxLen && len(l.MachineID) <= 160 && len(l.Workspace) <= 1000 && len(l.Agent) <= 64 && len(l.Model) <= wire.ModelKeyMaxLen && len(l.Effort) <= 40
}

// encodeLaunch 写入启动设定：模型落成规范键（旧写法按家规则先换成键），不截断。
func encodeLaunch(l *actionLaunchSpec) (string, error) {
	if l == nil {
		return "", nil
	}
	if !l.valid() {
		return "", errors.New("invalid_arguments")
	}
	out := *l
	if key, _, ok := legacyModelKey(out.Agent, out.Model); ok && len(key) <= wire.ModelKeyMaxLen {
		out.Model = key
	}
	raw, err := json.Marshal(out)
	return string(raw), err
}

// decodeLaunch 读出启动设定：0.51 之前存下的模型原值在这里按家规则换成键；其余各家由调用方带目录再换。
func decodeLaunch(raw string) actionLaunchSpec {
	var l actionLaunchSpec
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &l)
	}
	if key, _, ok := legacyModelKey(l.Agent, l.Model); ok && len(key) <= wire.ModelKeyMaxLen {
		l.Model = key
	}
	return l
}

// actionHeadView 是一条代号行动的头部（列表、查找、详情共用）。
type actionHeadView struct {
	Lanes        []resumeLaneView `json:"lanes,omitempty"`
	ID           string           `json:"id"`
	Codename     string           `json:"codename"`
	LaunchClient string           `json:"launchClient,omitempty"`
	// Title：行动的标题。代号行动 = 代号；普通行动是没有代号的那一句话标题（plain=true），可用 rename_action 改名或补代号。
	Title         string            `json:"title,omitempty"`
	Plain         bool              `json:"plain,omitempty"`
	State         string            `json:"state"`
	Brief         string            `json:"brief,omitempty"`
	DossierRev    uint64            `json:"dossierRevision"`
	GoalDoc       string            `json:"goalDoc,omitempty"`
	Launch        *actionLaunchSpec `json:"launch,omitempty"`
	MainSessionID string            `json:"mainSessionId,omitempty"`
	CreatedAt     time.Time         `json:"createdAt"`
	UpdatedAt     time.Time         `json:"updatedAt"`
	EndedAt       *time.Time        `json:"endedAt,omitempty"`
	UnhostedAt    *time.Time        `json:"unhostedAt,omitempty"`
	// StartFailure：主会话没能启动（起不来 / 起来就退）的事实，界面据此写「在 <电脑> 上没能启动」并给换电脑重试。
	StartFailure *actionStartFailure `json:"startFailure,omitempty"`
	// MatchedBy：find 时怎么命中的（codename 现用代号 / alias 30 天内的旧代号 / keyword 关键词）。
	MatchedBy string `json:"matchedBy,omitempty"`
}

func actionHeadOf(t AgentTask) actionHeadView {
	v := actionHeadView{
		ID: t.ID, Codename: t.Codename, LaunchClient: t.LaunchClient, Title: t.Title, State: t.codenameState(), Brief: t.Brief, DossierRev: t.DossierRev, GoalDoc: t.GoalDocPath,
		MainSessionID: t.MainSessionID, CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt, EndedAt: t.EndedAt, UnhostedAt: t.UnhostedAt,
	}
	if t.LaunchJSON != "" {
		l := decodeLaunch(t.LaunchJSON)
		v.Launch = &l
	}
	if !t.hasCodename() {
		// 普通陪同行动：没有生命周期状态机，只分进行中 / 已结束（没人主持这个概念是代号行动才有的）。
		v.Plain, v.State = true, actionStateActive
		if t.EndedAt != nil {
			v.State = actionStateEnded
		}
	}
	return v
}

// loadCodenameTask 取 owner 的一条代号行动；不存在 / 不是 owner 的 / 不带代号 / 已删除都回 errActionNotFound。
func (a *App) loadCodenameTask(ctx context.Context, owner, taskID string) (AgentTask, error) {
	if a.tasks == nil || a.dossier == nil {
		return AgentTask{}, errors.New("request_unavailable")
	}
	t, found, err := a.tasks.GetTask(ctx, taskID)
	if err != nil {
		return AgentTask{}, errors.New("request_unavailable")
	}
	if !found || t.Owner != owner || t.DeletedAt != nil {
		return AgentTask{}, errActionNotFound
	}
	if !t.hasCodename() {
		return AgentTask{}, errActionNotCodenm
	}
	return t, nil
}

// laneOfDocPath：`<路>.md`（或 `<路>/…`）属于哪一路；其它路径返回空。
func laneOfDocPath(path string) string {
	rest, ok := strings.CutPrefix(path, "报告/")
	if !ok || rest == "" {
		return ""
	}
	seg, _, _ := strings.Cut(rest, "/")
	seg = strings.TrimSuffix(seg, ".md")
	return seg
}

// authorizeDossierWrite：谁可以写这条行动的档案。
//   - 用户本人与用户的远程智能体凭据：可以；
//   - 草稿：账号下的会话都可以（它还没有主持与成员）；
//   - 此刻的主对话：可以；
//   - 任务对话（成员）：只能写自己那一路的报告与待办；
//   - 前任主对话：只读；
//   - 已结束的行动：档案只读。
func (a *App) authorizeDossierWrite(t AgentTask, actor dossierActor, lane string) error {
	if t.codenameState() == actionStateEnded {
		return errActionNotWritable
	}
	switch actor.Kind {
	case dossierActorUser, dossierActorCredential, dossierActorRelay:
		return nil
	case dossierActorSession:
		s, ok := a.sessions.Get(actor.ID)
		if !ok || !a.ownsMachine(t.Owner, s.MachineID) {
			return errActionNotWritable
		}
		// 草稿还没有主持也没有成员：账号下的会话（评审 / 规划阶段的那个会话）可以往里写；定稿的文件另有确认把关。
		if t.codenameState() == actionStateDraft {
			return nil
		}
		if s.TaskID != t.ID {
			return errActionNotWritable
		}
		switch taskRoleOf(t, s) {
		case taskRoleMain:
			return nil
		case taskRoleMember:
			if lane != "" && s.TaskLane == lane {
				return nil
			}
		}
	}
	return errActionNotWritable
}

// newDossierLogEntry is shared by ordinary and explicitly keyed log writes.
func newDossierLogEntry(t AgentTask, kind, body, writer string, refs []string) ActionLogEntry {
	body = strings.TrimSpace(body)
	if utf8.RuneCountInString(body) > actionLogBodyMaxRunes {
		body = textx.TruncRunes(body, actionLogBodyMaxRunes-1) // reserve one rune for the ellipsis
	}
	return ActionLogEntry{TaskID: t.ID, Owner: t.Owner, Kind: kind, Body: body, Writer: writer, Refs: refs, At: time.Now().UTC()}
}

// appendDossierLog 追加一条运行记录（自动条目与 append_action_log 共用）。尽力而为：记录失败不拖垮主流程。
func (a *App) appendDossierLog(ctx context.Context, t AgentTask, kind, body, writer string, refs []string) (ActionLogEntry, error) {
	if a.dossier == nil {
		return ActionLogEntry{}, errors.New("request_unavailable")
	}
	e := newDossierLogEntry(t, kind, body, writer, refs)
	got, err := a.dossier.AppendLog(ctx, e)
	if err != nil {
		a.log.Warn("relay: 行动运行记录写入失败", zap.String("task", t.ID), zap.Error(err))
	}
	return got, err
}

// ── 建草稿 ──────────────────────────────────────────────────────────────────

type createDraftInput struct {
	TaskID            string
	LaunchRequestHash string
	LaunchPending     bool
	Codename          string
	Brief             string
	Goal              string // 目标全文（Markdown），写进档案的「目标.md」
	Launch            *actionLaunchSpec
	Refs              []ActionRef
	LaunchClient      string
}

// createActionDraft 建一条定稿未启动的行动：不起会话、不占名额。智能体建草稿不需要用户确认（只记审计，每账号最多 20 条）。
func (a *App) createActionDraft(ctx context.Context, owner string, actor dossierActor, in createDraftInput) (actionHeadView, error) {
	if _, err := actionDocContract("目标.md", docKindGoal, []byte(in.Goal)); err != nil {
		return actionHeadView{}, err
	}
	if in.Launch != nil {
		unlock := a.dispatchPolicies.lockOwner(owner)
		defer unlock()
	}
	var tierErr error
	in.Launch, tierErr = a.canonicalLaunchTier(ctx, owner, in.Launch)
	if tierErr != nil {
		return actionHeadView{}, tierErr
	}
	if a.tasks == nil || a.dossier == nil {
		return actionHeadView{}, errors.New("request_unavailable")
	}
	display, key, err := normalizeCodename(in.Codename)
	if err != nil {
		return actionHeadView{}, err
	}
	brief := strings.TrimSpace(in.Brief)
	briefLimit := actionBriefMaxRunes
	if in.LaunchClient != "" {
		briefLimit = 200
	}
	if utf8.RuneCountInString(brief) > briefLimit {
		return actionHeadView{}, errBriefTooLong
	}
	if err := scanDossierText(brief, in.Goal); err != nil {
		return actionHeadView{}, err
	}
	launchJSON, err := encodeLaunch(in.Launch)
	if err != nil {
		return actionHeadView{}, err
	}
	now := time.Now().UTC()
	id := in.TaskID
	if id == "" {
		id = newTaskID()
	}
	t := AgentTask{
		ID: id, Origin: "companion", Owner: owner, Title: display, Codename: display, CodenameKey: key, State: actionStateDraft, LaunchClient: in.LaunchClient, LaunchRequestHash: in.LaunchRequestHash, LaunchPending: in.LaunchPending,
		Brief: brief, LaunchJSON: launchJSON, GovernanceJSON: defaultActionGovernanceJSON, CreatedAt: now, UpdatedAt: now,
	}
	if strings.TrimSpace(in.Goal) != "" {
		t.GoalDocPath = "目标.md"
	}
	created, err := a.tasks.CreateCodenameTask(ctx, t)
	if err != nil {
		return actionHeadView{}, err
	}
	a.cacheTask(created)
	writer := actor.writer()
	if t.GoalDocPath != "" {
		if _, err := a.dossier.PutDoc(ctx, ActionDocPut{Owner: owner, TaskID: created.ID, Path: t.GoalDocPath, Kind: docKindGoal, Content: []byte(in.Goal), WriterKind: actor.Kind, WriterID: actor.ID, Now: now}); err != nil {
			return actionHeadView{}, err
		}
	}
	for _, r := range in.Refs {
		if err := a.upsertRef(ctx, created, r); err != nil {
			return actionHeadView{}, err
		}
	}
	a.audit.Log(AuditEntry{Kind: AuditTaskCreate, Actor: owner, Result: "ok", Detail: appAuditDetail(ctx, "task="+created.ID+" via=draft by="+writer)})
	_, _ = a.appendDossierLog(ctx, created, logKindState, "建立草稿", writer, nil)
	current, err := a.loadCodenameTask(ctx, owner, created.ID)
	if err != nil {
		return actionHeadView{}, err
	}
	return actionHeadOf(current), nil
}

// deleteActionDraft 软删除一条草稿；代号保留 30 天。
func (a *App) deleteActionDraft(ctx context.Context, owner string, actor dossierActor, taskID string) error {
	t, err := a.loadCodenameTask(ctx, owner, taskID)
	if err != nil {
		return err
	}
	if t.codenameState() != actionStateDraft {
		return errActionState
	}
	if !actor.Confirmed {
		return needsConfirmError{Reasons: []string{"delete_draft"}}
	}
	if _, changed, err := a.tasks.DeleteDraft(ctx, owner, taskID, time.Now()); err != nil {
		return err
	} else if !changed {
		return errActionState
	}
	a.invalidateTaskCA2(taskID)
	a.audit.Log(AuditEntry{Kind: AuditTaskDossier, Actor: owner, Result: "ok", Detail: "task=" + taskID + " draft_deleted by=" + actor.writer()})
	return nil
}

// ── 引用 ────────────────────────────────────────────────────────────────────

func (a *App) upsertRef(ctx context.Context, t AgentTask, r ActionRef) error {
	var err error
	r, err = normalizeDossierRef(r)
	if err != nil {
		return err
	}
	r.TaskID, r.Owner, r.CreatedAt = t.ID, t.Owner, time.Now().UTC()
	return a.dossier.UpsertRef(ctx, r)
}

func normalizeDossierRef(r ActionRef) (ActionRef, error) {
	r.Kind, r.Ref, r.Label, r.Pin = strings.TrimSpace(r.Kind), strings.TrimSpace(r.Ref), textx.TruncRunes(strings.TrimSpace(r.Label), 100), strings.TrimSpace(r.Pin)
	if !validRefKind(r.Kind) || r.Ref == "" || len(r.Ref) > 255 || len(r.Pin) > 64 {
		return r, errors.New("invalid_arguments")
	}
	if err := scanDossierText(r.Ref, r.Label); err != nil {
		return r, err
	}
	return r, nil
}

// ── 改档案 ──────────────────────────────────────────────────────────────────

// 档案操作名。
const (
	dossierOpSetBrief   = "set_brief"
	dossierOpSetGoal    = "set_goal"
	dossierOpRename     = "rename"
	dossierOpSetLaunch  = "set_launch"
	dossierOpAddRef     = "add_ref"
	dossierOpRemoveRef  = "remove_ref"
	dossierOpUpsertLane = "upsert_lane"
	dossierOpUpsertTodo = "upsert_todo"
	dossierOpFinalize   = "finalize"
)

type dossierTodoIn struct {
	ID         int64    `json:"id,omitempty"`
	Body       string   `json:"body"`
	Who        string   `json:"who"`
	State      string   `json:"state,omitempty"`
	LaneKey    string   `json:"laneKey,omitempty"`
	DecisionID string   `json:"decisionId,omitempty"`
	Refs       []string `json:"refs,omitempty"`
	// 行动概览：种类（do / external / decide，空 = 沿用）、关联入口（会话 / 等你决定 / 档案文件 / https 链接）、
	// 期望版本（非零则必须等于该条现在的版本：主持改自己写的待办时防止盖掉用户刚做的改动）。
	Kind            string     `json:"kind,omitempty"`
	Links           []TodoLink `json:"links,omitempty"`
	ExpectedVersion int        `json:"expectedVersion,omitempty"`
}

type dossierLaneIn struct {
	PreloadTools []string    `json:"preloadTools,omitempty"`
	Role         *string     `json:"role,omitempty"`
	Coordinator  *string     `json:"coordinator,omitempty"`
	Kind         string      `json:"kind,omitempty"`
	Scenes       []string    `json:"scenes,omitempty"`
	Tags         []string    `json:"tags,omitempty"`
	Covers       []LaneCover `json:"covers,omitempty"`
	DependsOn    []string    `json:"dependsOn,omitempty"`
	Git          *LaneGit    `json:"git,omitempty"`
	Carrier      *struct {
		Planned *LaneCarrier `json:"planned,omitempty"`
	} `json:"carrier,omitempty"`
	Brief *struct {
		Path string `json:"path"`
	} `json:"brief,omitempty"`
	DeclaredStatus string `json:"declaredStatus,omitempty"`

	Contract  *LaneContract `json:"-"`
	LaneKey   string        `json:"laneKey"`
	Title     string        `json:"title,omitempty"`
	Agent     string        `json:"agent,omitempty"`
	Model     string        `json:"model,omitempty"`
	Effort    string        `json:"effort,omitempty"`
	BriefDoc  string        `json:"briefDoc,omitempty"`
	ReportDoc string        `json:"reportDoc,omitempty"`
	Status    string        `json:"status,omitempty"`
	SortOrder int           `json:"sortOrder,omitempty"`
}

// dossierOp 是一次提交里的一条操作；按 Op 取用对应的字段。
type dossierOp struct {
	CriterionRefs      []ActionCriterionRef `json:"criterionRefs,omitempty"`
	IncludeAllCriteria bool                 `json:"includeAllCriteria,omitempty"`
	Policy             *actionReviewPolicy  `json:"policy,omitempty"`
	Binding            *ActionBinding       `json:"binding,omitempty"`
	Op                 string               `json:"op"`
	Text               string               `json:"text,omitempty"` // set_brief 简介 / set_goal 目标全文 / rename 新代号
	Launch             *actionLaunchSpec    `json:"launch,omitempty"`
	Ref                *ActionRef           `json:"ref,omitempty"`
	Lane               *dossierLaneIn       `json:"lane,omitempty"`
	Todo               *dossierTodoIn       `json:"todo,omitempty"`
	Paths              []string             `json:"paths,omitempty"`
}

type dossierUpdateResult struct {
	Objects   []dossierObjectRevision `json:"objects,omitempty"`
	Warnings  []string                `json:"warnings,omitempty"`
	Revision  uint64                  `json:"revision"`
	Applied   int                     `json:"applied"`
	Codename  string                  `json:"codename"`
	Finalized []string                `json:"finalized,omitempty"`
}

// opLane 返回一条操作涉及的路（成员只能动自己那一路）。
func opLane(op dossierOp) string {
	switch {
	case op.Lane != nil:
		return op.Lane.LaneKey
	case op.Todo != nil:
		return op.Todo.LaneKey
	}
	return ""
}

// updateActionDossier validates input then atomically compares only the objects being changed.
func (a *App) updateActionDossier(ctx context.Context, owner string, actor dossierActor, taskID string, expectedRev uint64, ops []dossierOp) (dossierUpdateResult, error) {
	if out, handled, err := a.updateDossierSpecialOp(ctx, owner, actor, taskID, expectedRev, ops); handled {
		return out, err
	}

	for _, op := range ops {
		if op.Op == dossierOpUpsertLane && op.Lane != nil && (op.Lane.Role != nil || op.Lane.Coordinator != nil) && a.memberQueue != nil {
			a.memberQueue.routeMu.Lock()
			defer a.memberQueue.routeMu.Unlock()
			break
		}
	}
	for _, op := range ops {
		if op.Op == dossierOpSetLaunch {
			unlock := a.dispatchPolicies.lockOwner(owner)
			defer unlock()
			break
		}
	}
	t, err := a.loadCodenameTask(ctx, owner, taskID)
	if err != nil {
		return dossierUpdateResult{}, err
	}
	if len(ops) == 0 || len(ops) > 50 {
		return dossierUpdateResult{}, errors.New("invalid_arguments")
	}
	res := dossierUpdateResult{Revision: t.DossierRev, Codename: t.Codename}
	var (
		patch               DossierMetaPatch
		renameTo, renameKey string
		goalText            *string
		reasons             []string
		refAdds, refRemoves []ActionRef
		lanes               []ActionLane
		todos               []ActionTodo
		finalizePaths       []string
		now                 = time.Now().UTC()
		goalDocLocked       bool
		goalDocSHA          string
	)
	if t.GoalDocPath != "" {
		d, ok, err := a.dossier.GetDoc(ctx, owner, t.ID, t.GoalDocPath, 0)
		if err != nil {
			return res, errors.New("request_unavailable")
		}
		goalDocLocked = ok && d.FinalizedAt != nil
		goalDocSHA = d.SHA256
	}
	// 改已有待办要按待办原属的那一路判权限（不能靠改 laneKey 把别人的待办挪到自己名下再改）。
	existingTodos := map[int64]ActionTodo{}
	for _, op := range ops {
		if op.Op == dossierOpUpsertTodo && op.Todo != nil && op.Todo.ID != 0 {
			all, err := a.dossier.ListTodos(ctx, owner, t.ID, false)
			if err != nil {
				return res, errors.New("request_unavailable")
			}
			for _, td := range all {
				existingTodos[td.ID] = td
			}
			break
		}
	}
	for opIndex, op := range ops {
		if err := a.authorizeDossierWrite(t, actor, opLane(op)); err != nil {
			return res, err
		}
		if op.Op == dossierOpUpsertTodo && op.Todo != nil && op.Todo.ID != 0 {
			old, ok := existingTodos[op.Todo.ID]
			if !ok {
				return res, errors.New("todo_not_found")
			}
			if err := a.authorizeDossierWrite(t, actor, old.LaneKey); err != nil {
				return res, err
			}
		}
		switch op.Op {
		case dossierOpSetBrief:
			brief := strings.TrimSpace(op.Text)
			if utf8.RuneCountInString(brief) > actionBriefMaxRunes {
				return res, errBriefTooLong
			}
			if err := scanDossierText(brief); err != nil {
				return res, err
			}
			patch.Brief = &brief
		case dossierOpSetGoal:
			if _, err := actionDocContract("目标.md", docKindGoal, []byte(op.Text)); err != nil {
				return res, err
			}
			if err := scanDossierText(op.Text); err != nil {
				return res, err
			}
			if len(op.Text) > actionDocMaxBytes {
				return res, errDocTooLarge
			}
			text := op.Text
			goalText = &text
			if goalDocLocked && goalDocSHA != kitdigest.Bytes([]byte(op.Text)) && !actor.Confirmed {
				reasons = append(reasons, "overwrite_finalized:"+t.GoalDocPath)
			}
		case dossierOpRename:
			display, key, err := normalizeCodename(op.Text)
			if err != nil {
				return res, err
			}
			renameTo, renameKey = display, key
		case dossierOpSetLaunch:
			launch, err := a.canonicalLaunchTier(ctx, owner, op.Launch)
			if err != nil {
				return res, err
			}
			encoded, err := encodeLaunch(launch)
			if err != nil {
				return res, err
			}
			if err := scanDossierText(encoded); err != nil {
				return res, err
			}
			patch.LaunchJSON = &encoded
		case dossierOpAddRef:
			if op.Ref == nil {
				return res, errors.New("invalid_arguments")
			}
			if err := scanDossierText(op.Ref.Ref, op.Ref.Label, op.Ref.Pin); err != nil {
				return res, err
			}
			ref, err := normalizeDossierRef(*op.Ref)
			if err != nil {
				return res, err
			}
			refAdds = append(refAdds, ref)
		case dossierOpRemoveRef:
			if op.Ref == nil {
				return res, errors.New("invalid_arguments")
			}
			refRemoves = append(refRemoves, *op.Ref)
		case dossierOpUpsertLane:
			if op.Lane != nil && (op.Lane.Role != nil || op.Lane.Coordinator != nil || op.Lane.Git != nil || op.Lane.Contract != nil && op.Lane.Contract.Git != nil) {
				if _, err := a.requireActionHost(ctx, owner, actor, t.ID, "lane_coordinator"); err != nil {
					return res, err
				}
			}
			lane, err := a.normalizeDossierLane(ctx, t, actor, op.Lane, now)
			if err != nil {
				var input laneInputError
				if errors.As(err, &input) {
					for i := range input.Problems {
						p := &input.Problems[i]
						p.Path = strings.TrimSuffix(fmt.Sprintf("ops[%d].lane.%s", opIndex, p.Path), ".")
					}
					return res, input
				}
				return res, err
			}
			lanes = append(lanes, lane)
		case dossierOpUpsertTodo:
			in := op.Todo
			if in == nil || strings.TrimSpace(in.Body) == "" || (in.Who != "user" && in.Who != "host") || (in.State != "" && in.State != "open" && in.State != "done" && in.State != "dropped") {
				return res, errors.New("invalid_arguments")
			}
			if len(in.DecisionID) > 160 || len(in.LaneKey) > 64 || len(in.Refs) > 20 {
				return res, errors.New("invalid_arguments")
			}
			for _, r := range in.Refs {
				if len(r) > 255 {
					return res, errors.New("invalid_arguments")
				}
			}
			if err := scanDossierText(append([]string{in.Body, in.DecisionID, in.LaneKey}, in.Refs...)...); err != nil {
				return res, err
			}
			state := in.State
			if state == "" {
				state = "open"
			}
			// 网页上改待办状态只走单条接口 POST /tasks/:id/todos/:todoId/state（带这一条的版本号，并告诉主持）；
			// 这里不再让网页借整份档案的修订号改 state。新增待办、改正文照旧。
			if actor.Kind == dossierActorUser && in.State != "" {
				if old, ok := existingTodos[in.ID]; in.ID != 0 && ok && old.State == in.State {
					// 状态没变，不算改 state。
				} else if in.ID != 0 || in.State != "open" {
					return res, hintedError{code: "invalid_arguments", hint: "网页上改待办状态请走 POST /tasks/:id/todos/:todoId/state（带 expectedVersion），不要用 upsert_todo 改 state。"}
				}
			}
			if in.Kind != "" && !validTodoKind(in.Kind) {
				return res, errors.New("invalid_arguments")
			}
			links, err := validateTodoLinks(in.Links)
			if err != nil {
				return res, err
			}
			if err := scanDossierText(todoLinkTexts(links)...); err != nil {
				return res, err
			}
			if err := a.checkTodoLinks(ctx, t, links); err != nil {
				return res, err
			}
			// 要用户答复或动手的事只走统一决策卡：开着的 who=user 必须挂着一张还在等用户的决策卡（标完成 / 放弃不用）。
			if in.Who == "user" && state == "open" {
				if err := a.checkTodoDecision(ctx, t, in.DecisionID); err != nil {
					return res, err
				}
			}
			if in.ExpectedVersion < 0 || (in.ExpectedVersion != 0 && in.ID == 0) {
				return res, errors.New("invalid_arguments")
			}
			doneBy := ""
			if state == "done" {
				doneBy = actor.writer() // 完成者只记“把它标成完成的人”，开着的待办不带
			}
			todos = append(todos, ActionTodo{
				ID: in.ID, TaskID: t.ID, Owner: owner, Body: textx.TruncRunes(strings.TrimSpace(in.Body), actionTodoBodyMaxRunes), Who: in.Who, State: state,
				LaneKey: in.LaneKey, DecisionID: in.DecisionID, Refs: in.Refs, CreatedAt: now, UpdatedAt: now,
				Kind: in.Kind, Links: links, ExpectedVersion: in.ExpectedVersion, DoneBy: doneBy,
			})
		case dossierOpFinalize:
			if len(op.Paths) == 0 || len(op.Paths) > 100 {
				return res, errors.New("invalid_arguments")
			}
			for _, p := range op.Paths {
				if !validDocPath(p) {
					return res, errDocPathInvalid
				}
			}
			finalizePaths = append(finalizePaths, op.Paths...)
			if !actor.Confirmed {
				for _, path := range op.Paths {
					doc, found, err := a.dossier.GetDoc(ctx, owner, t.ID, path, 0)
					if err != nil {
						return res, err
					}
					if !found || doc.FinalizedAt == nil {
						reasons = append(reasons, "finalize")
						break
					}
				}
			}
		default:
			return res, errors.New("invalid_arguments")
		}
	}
	if len(reasons) > 0 {
		return res, needsConfirmError{Reasons: reasons}
	}

	if err := a.precheckDossierOps(ctx, t, goalText != nil, lanes, refAdds, finalizePaths); err != nil {
		return res, err
	}

	coverageRefs := []string{}
	for _, op := range ops {
		if op.Op == dossierOpUpsertLane && op.Lane != nil && op.Lane.Covers != nil {
			coverageRefs = append(coverageRefs, "lane:"+op.Lane.LaneKey)
		}
	}
	if len(coverageRefs) > 0 {
		patch.Log = &ActionLogEntry{Owner: owner, TaskID: t.ID, Kind: logKindState, Body: agenttext.T(agenttext.ZH, "dossier_correction.coverage_log", nil), Writer: actor.writer(), Refs: coverageRefs, At: now}
	}
	batch := dossierBatch{AllowFinalized: actor.Confirmed, Expected: &expectedRev, Patch: patch, Rename: renameTo, RenameKey: renameKey, RefAdds: refAdds, RefRemoves: refRemoves, Lanes: lanes, Todos: todos, Finalize: finalizePaths, Writer: actor.writer(), Now: now, Guard: dossierWriteGuard(t, actor)}
	if goalText != nil {
		goal := "目标.md"
		batch.Patch.GoalDocPath = &goal
		batch.Docs = []ActionDocPut{{Owner: owner, TaskID: t.ID, Path: goal, Kind: docKindGoal, Content: []byte(*goalText), WriterKind: actor.Kind, WriterID: actor.ID, AllowFinalized: actor.Confirmed, Now: now}}
	}
	var beforeCoordinator []ActionLane
	for _, lane := range lanes {
		if lane.RoleUpdate != nil || lane.CoordinatorUpdate != nil {
			var readErr error
			beforeCoordinator, readErr = a.dossier.ListLanes(ctx, owner, t.ID)
			if readErr != nil {
				return res, readErr
			}
			break
		}
	}
	got, err := a.commitDossierBatch(ctx, owner, t.ID, batch)
	if err != nil {
		res.Revision = got.Task.DossierRev
		return res, err
	}
	if beforeCoordinator != nil {
		after, readErr := a.dossier.ListLanes(ctx, owner, t.ID)
		if readErr == nil {
			for _, lane := range after {
				var previous ActionLane
				for _, old := range beforeCoordinator {
					if old.LaneKey == lane.LaneKey {
						previous = old
						break
					}
				}
				if previous.Role != lane.Role || previous.Coordinator != lane.Coordinator {
					a.auditOverview(ctx, owner, actor, t.ID, "lane_coordinator", "ok", "", fmt.Sprintf("lane=%q role=%q->%q coordinator=%q->%q", lane.LaneKey, previous.Role, lane.Role, previous.Coordinator, lane.Coordinator))
				}
			}
		}
	}
	res.Revision, res.Applied, res.Codename = got.Task.DossierRev, len(ops), got.Task.Codename
	res.Objects, res.Finalized = got.Objects, got.Finalized
	return res, nil
}

// ── 文件 ────────────────────────────────────────────────────────────────────

// putActionDoc 写一个文件的新版本。内容相同视为同一版本（重试幂等）；最新版本已定稿的，没确认就拒绝。
func (a *App) putActionDoc(ctx context.Context, owner string, actor dossierActor, taskID, path, kind string, content []byte, expectedRev *uint64, attribution *docPathAttribution, expectedVersions ...*int) (ActionDoc, uint64, error) {
	t, err := a.loadCodenameTask(ctx, owner, taskID)
	if err != nil {
		return ActionDoc{}, 0, err
	}
	if !validDocPath(path) {
		return ActionDoc{}, t.DossierRev, errDocPathInvalid
	}
	if err := a.authorizeDossierWrite(t, actor, laneOfDocPath(path)); err != nil {
		return ActionDoc{}, t.DossierRev, err
	}
	if path == generatedActionPlanPath || path == legacyActionPlanPath {
		return ActionDoc{}, t.DossierRev, errors.New("generated_doc_readonly")
	}
	if len(content) > actionDocMaxBytes {
		return ActionDoc{}, t.DossierRev, errDocTooLarge
	}
	if err := scanDossierText(path, kind); err != nil {
		return ActionDoc{}, t.DossierRev, err
	}
	expanded, err := inspectDossierBytes(content)
	if err != nil {
		return ActionDoc{}, t.DossierRev, err
	}
	var docWarnings []string
	var pathMachine *string
	for _, body := range [][]byte{content, expanded} {
		if attribution == nil {
			warnings, err := actionDocContract(path, kind, body)
			if err != nil {
				return ActionDoc{}, t.DossierRev, err
			}
			if len(warnings) > 0 {
				docWarnings = warnings
			}
		} else if localActionPath.Match(body) {
			if attribution.machineID == "" && hasUnqualifiedDocPaths(body) {
				return ActionDoc{}, t.DossierRev, attribution.missing()
			}
			docWarnings = []string{"local_path_reference"}
			pathMachine = &attribution.overrideID
		}
	}

	var expectedVersion *int
	if len(expectedVersions) > 0 {
		expectedVersion = expectedVersions[0]
	}
	if expectedVersion != nil && *expectedVersion < 0 {
		return ActionDoc{}, t.DossierRev, errInvalidArguments
	}
	now := time.Now().UTC()
	got, err := a.commitDossierBatch(ctx, owner, t.ID, dossierBatch{docPathMachine: pathMachine, Expected: expectedRev, ExpectedVersion: expectedVersion, Writer: actor.writer(), Now: now, Guard: dossierWriteGuard(t, actor), Docs: []ActionDocPut{{Owner: owner, TaskID: t.ID, Path: path, Kind: kind, Content: content, WriterKind: actor.Kind, WriterID: actor.ID, AllowFinalized: actor.Confirmed, Now: now}}})
	if errors.Is(err, errDocFinalized) {
		return ActionDoc{}, got.Task.DossierRev, needsConfirmError{Reasons: []string{"overwrite_finalized:" + path}}
	}
	if err != nil {
		return ActionDoc{}, got.Task.DossierRev, err
	}
	doc := got.Docs[0]
	doc.Content = nil
	doc.Warnings = docWarnings
	cur := got.Task
	a.audit.Log(AuditEntry{Kind: AuditTaskDossier, Actor: owner, Result: "ok", Detail: appAuditDetail(ctx, fmt.Sprintf("task=%s doc=%s v=%d by=%s", t.ID, path, doc.Version, actor.writer()))})
	return doc, cur.DossierRev, nil
}

type docSlice = ext.DocSlice

const docReadDefaultRunes, docReadMaxRunes = 20000, 60000

// actionDocAt 取文件的某个版本（version=0 取最新）：读与下载同源。计划.md 是按名册当下生成的那一份（只有第 1 版），
// 旧版计划.md 是早先手写、存在 计划.md 路径下的原件。
func (a *App) actionDocAt(ctx context.Context, owner, taskID, path string, version int) (ActionDoc, bool, error) {
	if path == generatedActionPlanPath {
		if version > 1 {
			return ActionDoc{}, false, nil
		}
		t, err := a.loadCodenameTask(ctx, owner, taskID)
		if err != nil {
			return ActionDoc{}, false, err
		}
		doc, err := a.generatedActionPlan(ctx, t)
		return doc, err == nil, err
	}
	storedPath := path
	if path == legacyActionPlanPath {
		storedPath = generatedActionPlanPath
	}
	doc, ok, err := a.dossier.GetDoc(ctx, owner, taskID, storedPath, version)
	if path == legacyActionPlanPath {
		doc.Path = legacyActionPlanPath
	}
	return doc, ok, err
}

// readActionDoc 读文件的某个版本（version=0 取最新）的一段。读不要求主持身份：账号下的会话与凭据都能读。
func (a *App) readActionDoc(ctx context.Context, owner, taskID, path string, version, offset, limit int) (docSlice, error) {
	if _, err := a.loadCodenameTask(ctx, owner, taskID); err != nil {
		return docSlice{}, err
	}
	doc, ok, err := a.actionDocAt(ctx, owner, taskID, path, version)
	if err != nil {
		return docSlice{}, errors.New("request_unavailable")
	}
	if !ok {
		return docSlice{}, errDocNotFound
	}
	f := viewActionFile(doc)
	out := docSlice{ActionDoc: doc, Link: f.Link, DownloadPath: f.DownloadPath}
	out.Content = nil
	if dossierIsBinary(doc.Content) {
		return binaryDocSlice(doc, offset, limit)
	}
	if limit <= 0 {
		limit = docReadDefaultRunes
	}
	if limit > docReadMaxRunes {
		limit = docReadMaxRunes
	}
	runes := []rune(string(doc.Content))
	out.TotalRunes = len(runes)
	if offset < 0 {
		return docSlice{}, errors.New("invalid_arguments")
	}
	if offset > len(runes) {
		out.Offset = offset
		return out, nil
	}
	end := offset + limit
	if end > len(runes) {
		end = len(runes)
	}
	out.Text, out.Offset, out.Returned = string(runes[offset:end]), offset, end-offset
	if end < len(runes) {
		out.Truncated, out.NextOffset = true, end
	}
	return out, nil
}

// ── 运行记录 ────────────────────────────────────────────────────────────────

// appendActionLog 追加一条运行记录。
func (a *App) appendActionLog(ctx context.Context, owner string, actor dossierActor, taskID, kind, body string, refs []string, keys ...string) (ActionLogEntry, error) {
	t, err := a.loadCodenameTask(ctx, owner, taskID)
	if err != nil {
		return ActionLogEntry{}, err
	}
	if !validLogKind(kind) || strings.TrimSpace(body) == "" || len(refs) > 20 {
		return ActionLogEntry{}, errors.New("invalid_arguments")
	}
	// 成员也能记自己那一路的进展；laneOfSession 取调用者所在的路。
	lane := ""
	if actor.Kind == dossierActorSession {
		if s, ok := a.sessions.Get(actor.ID); ok {
			lane = s.TaskLane
		}
	}
	if err := a.authorizeDossierWrite(t, actor, lane); err != nil {
		return ActionLogEntry{}, err
	}
	if err := scanDossierText(append([]string{body}, refs...)...); err != nil {
		return ActionLogEntry{}, err
	}
	if len(keys) == 0 || keys[0] == "" {
		return a.appendDossierLog(ctx, t, kind, body, actor.writer(), refs)
	}
	if len(keys[0]) > 160 {
		return ActionLogEntry{}, errInvalidArguments
	}
	args, _ := json.Marshal(struct {
		Kind, Body, Writer string
		Refs               []string
	}{kind, body, actor.writer(), refs})
	digest := sha256.Sum256(args)
	e := newDossierLogEntry(t, kind, body, actor.writer(), refs)
	e.Idem = &WriteKeyClaim{Key: kitdigest.SHA256Hex(actor.writer() + ":" + keys[0]), Op: "append_action_log", ArgsSHA: hex.EncodeToString(digest[:])}
	return a.dossier.AppendLog(ctx, e)
}

// ── 查找 ────────────────────────────────────────────────────────────────────

// findAction 按代号（含 30 天内的旧代号）或关键词查行动。代号精确命中时只回那一条；没找到就如实回空。
func (a *App) findAction(ctx context.Context, owner, query string, includes ...string) ([]actionHeadView, error) {
	return a.findActionForActor(ctx, owner, dossierActor{Kind: dossierActorUser}, query, includes...)
}
func (a *App) findActionForActor(ctx context.Context, owner string, actor dossierActor, query string, includes ...string) ([]actionHeadView, error) {
	include := "codename"
	if len(includes) > 0 {
		include = includes[0]
	}
	if include == "" {
		include = "codename"
	}
	if !validActionKind(include) {
		return nil, errors.New("invalid_arguments")
	}
	if a.tasks == nil {
		return nil, errors.New("request_unavailable")
	}
	query = strings.TrimSpace(query)
	if query == "" || len(query) > 200 {
		return nil, errors.New("invalid_arguments")
	}
	if _, key, err := normalizeCodename(query); err == nil {
		t, viaAlias, found, err := a.tasks.FindTaskByCodename(ctx, owner, key, time.Now())
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		if found && include != "light" {
			v := actionHeadOf(t)
			lanes, err := a.dossier.ListLanes(ctx, owner, t.ID)
			if err != nil {
				return nil, errors.New("request_unavailable")
			}
			v.Lanes = a.projectActionLanes(t, lanes, time.Now())
			v.MatchedBy = "codename"
			if viaAlias {
				v.MatchedBy = "alias"
			}
			return []actionHeadView{v}, nil
		}
	}
	list, err := a.tasks.ListCodenameTasks(ctx, owner)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if include == "light" {
		list = nil
	}
	if include == "light" || include == "all" {
		plain, err := a.tasks.ListTasksByKind(ctx, owner, "light", taskListMaxLimit)
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		list = append(list, plain...)
	}
	needle := strings.ToLower(query)
	out := []actionHeadView{}
	for _, t := range list {
		if !t.hasCodename() && actor.Kind == dossierActorCredential && actor.MachineOK != nil {
			main, found := a.sessions.Get(t.MainSessionID)
			if !found || main.MachineID == "" || !actor.MachineOK(main.MachineID) {
				continue
			}
		}
		if strings.Contains(strings.ToLower(t.Codename), needle) || strings.Contains(strings.ToLower(t.Brief), needle) ||
			(!t.hasCodename() && strings.Contains(strings.ToLower(t.Title), needle)) {
			v := actionHeadOf(t)
			v.MatchedBy = "keyword"
			if t.hasCodename() {
				lanes, err := a.dossier.ListLanes(ctx, owner, t.ID)
				if err != nil {
					return nil, errors.New("request_unavailable")
				}
				v.Lanes = a.projectActionLanes(t, lanes, time.Now())
			}
			out = append(out, v)
			if len(out) >= 10 {
				break
			}
		}
	}
	return out, nil
}

// listCodenameActions 列出账号下的代号行动（按状态分组由调用方做）。
func (a *App) listCodenameActions(ctx context.Context, owner string) ([]actionHeadView, error) {
	if a.tasks == nil {
		return nil, errors.New("request_unavailable")
	}
	list, err := a.tasks.ListCodenameTasks(ctx, owner)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	out := make([]actionHeadView, 0, len(list))
	for _, t := range list {
		out = append(out, actionHeadOf(t))
	}
	return out, nil
}

// The session already has its dispatch attribution. Publish the roster entry on
// the daemon's readiness fact, even when the caller has stopped waiting.
func (a *App) attachReadyLane(s Session) {
	if s.TaskLane == "" || s.TaskRole != taskRoleMember || a.dossier == nil {
		return
	}
	t, ok := a.codenameTaskOfSession(s)
	if !ok || !a.ownsMachine(t.Owner, s.MachineID) {
		return
	}
	ctx, cancel := context.WithTimeout(a.backgroundParent(), 5*time.Second)
	defer cancel()
	lane, found, err := a.dossier.GetLane(ctx, t.Owner, t.ID, s.TaskLane)
	if err != nil {
		a.log.Warn("relay: 会话挂路读取失败", zap.String("task", t.ID), zap.String("lane", s.TaskLane), zap.Error(err))
		return
	}
	if !found || lane.SessionID == s.ID || lane.Contract == nil || lane.Contract.DispatchKey != s.ID ||
		lane.Status == laneStatusDone || lane.Status == laneStatusDropped {
		return
	}
	now := time.Now().UTC()
	actual := &LaneCarrier{Agent: s.Agent, Model: s.Model, Effort: s.Effort, MachineID: s.MachineID, Workspace: s.Workspace, Source: "session"}
	a.stampCarrier(ctx, t.Owner, actual)
	_, err = a.commitDossierBatch(ctx, t.Owner, t.ID, dossierBatch{
		Lanes: []ActionLane{{TaskID: t.ID, Owner: t.Owner, LaneKey: s.TaskLane, Status: laneStatusRunning, SessionID: s.ID, UpdatedAt: now}},
		LaneFacts: []LaneFact{{Owner: t.Owner, TaskID: t.ID, LaneKey: s.TaskLane, SessionID: s.ID,
			Actual: actual, At: now}},
		Writer: "relay", Now: now, Guard: TaskGuard{Writable: true},
	})
	if err != nil {
		a.log.Warn("relay: 会话挂路失败", zap.String("task", t.ID), zap.String("lane", s.TaskLane), zap.Error(err))
		return
	}
	body := agenttext.T(a.agentLocaleOf(t.MainSessionID), "lane.dispatch_started", agenttext.P{"lane": s.TaskLane, "session": s.ID, "agent": s.Agent})
	_, _ = a.appendDossierLog(ctx, t, logKindDispatch, body, "relay", nil)
}

// precheckDossierOps：写之前把「写了才发现不行」的情形先挡掉（上限、定稿的文件是否存在），
// 这样提交一旦开始，剩下能失败的只有基础设施错误，不会因为第 7 条操作超限而留下前 6 条。
func (a *App) precheckDossierOps(ctx context.Context, t AgentTask, setsGoal bool, lanes []ActionLane, refAdds []ActionRef, finalizePaths []string) error {
	if len(lanes) > 0 {
		existing, err := a.dossier.ListLanes(ctx, t.Owner, t.ID)
		if err != nil {
			return errors.New("request_unavailable")
		}
		keys := map[string]bool{}
		for _, l := range existing {
			keys[l.LaneKey] = true
		}
		for _, l := range lanes {
			keys[l.LaneKey] = true
		}
		if len(keys) > actionLanesMax {
			return dossierFullError{Reason: "lanes"}
		}
	}
	if len(refAdds) > 0 {
		all, err := a.dossier.ListRefs(ctx, t.Owner, t.ID)
		if err != nil {
			return errors.New("request_unavailable")
		}
		keys := map[string]bool{}
		for _, r := range all {
			keys[r.Kind+":"+r.Ref] = true
		}
		for _, r := range refAdds {
			keys[r.Kind+":"+r.Ref] = true
		}
		if len(keys) > actionRefsMax {
			return dossierFullError{Reason: "refs"}
		}
		for _, r := range refAdds {
			if !validRefKind(strings.TrimSpace(r.Kind)) || strings.TrimSpace(r.Ref) == "" || len(r.Ref) > 255 {
				return errors.New("invalid_arguments")
			}
		}
	}
	if len(finalizePaths) > 0 {
		docs, err := a.dossier.ListDocs(ctx, t.Owner, t.ID)
		if err != nil {
			return errors.New("request_unavailable")
		}
		have := map[string]bool{}
		for _, d := range docs {
			have[d.Path] = true
		}
		if setsGoal {
			have["目标.md"] = true
		}
		for _, p := range finalizePaths {
			if !have[p] {
				return errDocNotFound
			}
		}
	}
	return nil
}

func dossierWriteGuard(t AgentTask, actor dossierActor) TaskGuard {
	g := TaskGuard{Writable: true}
	if actor.Kind == dossierActorSession && t.State != actionStateDraft && actor.ID == t.MainSessionID {
		g.Host = actor.ID
	}
	return g
}
