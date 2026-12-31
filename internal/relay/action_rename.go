package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/textx"
)

// action_rename.go —— 行动改名与补代号（牵线续接 · PENDING 147）。
//
// 任何行动（普通陪同 / 代号行动；进行中 / 没人主持 / 已结束）都能改名：
//   - 代号行动改的是代号（规则同 normalizeCodename：1–12 字、永久唯一、旧代号 30 天别名）；
//   - 普通行动改的是标题；
//   - 普通行动还可以补一个代号，升级为代号行动：行动编号、主对话、成员会话都不动，此后可按「路」派会话、按代号续接。
//
// 谁能改：用户本人（网页）、用户的远程智能体凭据、此刻的主对话；成员与前任主持只读。草稿还没有主持，账号下的会话都可以。
// 与档案写入（updateActionDossier）不同的是：已结束的行动也能改名。名字不是档案内容，不走定稿 / 确认那套。

const (
	// actionTitleMaxRunes：普通行动标题的上限。界面输入框按它截；比库里的上限（200）严一些，列表与标签里放得下。
	actionTitleMaxRunes = 60
	// 补代号时拿旧标题当简介 / 目标的上限沿用 actionBriefMaxRunes。
)

// renameActionInput 是一次改名。
type renameActionInput struct {
	Name string
	// AsCodename：对普通行动，把 Name 当代号补上去（升级为代号行动）。代号行动忽略它（改名本来就是改代号）。
	AsCodename bool
	// ExpectedRev：代号行动的档案修订号 CAS；nil = 以读到的现状为准（并发改名仍只有一个赢）。
	ExpectedRev *uint64
	// ExpectedTitle：普通行动的标题 CAS；nil = 以读到的现状为准。
	ExpectedTitle *string
}

// renameActionResult 是改名之后的现状。
type renameActionResult struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Codename   string `json:"codename,omitempty"`
	State      string `json:"state"`
	DossierRev uint64 `json:"dossierRevision"`
	Rev        uint64 `json:"rev"`
	// Changed：名字确实变了；名字和现在一样时为 false（幂等，不写审计、不涨修订号）。
	Changed bool `json:"changed"`
	// Promoted：这次把普通行动升级成了代号行动。
	Promoted bool `json:"promoted,omitempty"`
}

// loadRenameTask 取 owner 的一条行动（含已结束、含普通行动）；不存在 / 不是 owner 的 / 已删除的草稿都回 errActionNotFound。
func (a *App) loadRenameTask(ctx context.Context, owner, taskID string) (AgentTask, error) {
	if a.tasks == nil {
		return AgentTask{}, errors.New("request_unavailable")
	}
	t, found, err := a.tasks.GetTask(ctx, taskID)
	if err != nil {
		return AgentTask{}, errors.New("request_unavailable")
	}
	if !found || t.Owner != owner || t.DeletedAt != nil {
		return AgentTask{}, errActionNotFound
	}
	return t, nil
}

// authorizeRename：谁可以给这条行动改名。
func (a *App) authorizeRename(t AgentTask, actor dossierActor) error {
	switch actor.Kind {
	case dossierActorCredential:
		if actor.MachineOK != nil {
			s, ok := a.sessions.Get(t.MainSessionID)
			if !ok || !actor.machineAllowed(s.MachineID) {
				return errActionNotWritable
			}
		}
		return nil
	case dossierActorUser, dossierActorRelay:
		return nil
	case dossierActorSession:
		s, ok := a.sessions.Get(actor.ID)
		if !ok || !a.ownsMachine(t.Owner, s.MachineID) {
			return errActionNotWritable
		}
		if t.codenameState() == actionStateDraft {
			return nil // 草稿还没有主持也没有成员
		}
		if s.TaskID == t.ID && taskRoleOf(t, s) == taskRoleMain {
			return nil
		}
	}
	return errActionNotWritable
}

// normalizeActionTitle：普通行动的标题。去首尾空白、内部连续空白收成一个空格；不许控制字符；1–actionTitleMaxRunes 字。
func normalizeActionTitle(raw string) (string, error) {
	title := strings.Join(strings.Fields(raw), " ")
	n := utf8.RuneCountInString(title)
	if n < 1 || n > actionTitleMaxRunes {
		return "", errTitleInvalid
	}
	for _, r := range title {
		if unicode.IsControl(r) || r == '​' || r == '‎' || r == '‏' || r == '‮' {
			return "", errTitleInvalid
		}
	}
	if err := scanDossierText(title); err != nil {
		return "", err
	}
	return title, nil
}

// renameAction 给一条行动改名 / 补代号。
func (a *App) renameAction(ctx context.Context, owner string, actor dossierActor, taskID string, in renameActionInput) (renameActionResult, error) {
	t, err := a.loadRenameTask(ctx, owner, taskID)
	if err != nil {
		return renameActionResult{}, err
	}
	if err := a.authorizeRename(t, actor); err != nil {
		return renameActionResult{}, err
	}
	now := time.Now().UTC()
	switch {
	case t.hasCodename():
		if in.AsCodename && in.ExpectedTitle != nil {
			// 发起方看到的还是普通行动，这期间别处已经补了代号：按冲突处理，让它读现状再决定。
			return renameResultOf(t, false, false), errDossierConflict
		}
		return a.renameCodenameAction(ctx, t, actor, in, now)
	case in.AsCodename:
		return a.promoteAction(ctx, t, actor, in, now)
	}
	return a.renamePlainAction(ctx, t, actor, in, now)
}

func renameResultOf(t AgentTask, changed, promoted bool) renameActionResult {
	state := t.codenameState()
	if state == "" {
		state = actionStateActive
		if t.EndedAt != nil {
			state = actionStateEnded
		}
	}
	return renameActionResult{ID: t.ID, Title: t.Title, Codename: t.Codename, State: state, DossierRev: t.DossierRev, Rev: t.CodenameRev, Changed: changed, Promoted: promoted}
}

func (a *App) auditRename(ctx context.Context, t AgentTask, actor dossierActor, what, from, to string) {
	a.audit.Log(AuditEntry{Kind: AuditTaskDossier, Actor: t.Owner, Result: "ok",
		Detail: appAuditDetail(ctx, fmt.Sprintf("task=%s %s from=%q to=%q by=%s", t.ID, what, from, to, actor.writer()))})
}

func (a *App) renameCodenameAction(ctx context.Context, t AgentTask, actor dossierActor, in renameActionInput, now time.Time) (renameActionResult, error) {
	display, key, err := normalizeCodename(in.Name)
	if err != nil {
		return renameActionResult{}, err
	}
	rev := t.DossierRev
	if in.ExpectedRev != nil {
		rev = *in.ExpectedRev
	}
	got, err := a.commitDossierBatch(ctx, t.Owner, t.ID, dossierBatch{Expected: &rev, Rename: display, RenameKey: key, Writer: actor.writer(), Now: now})
	renamed := got.Task
	if err != nil {
		return renameResultOf(renamed, false, false), err
	}
	if len(got.Objects) == 0 {
		return renameResultOf(renamed, false, false), nil
	}
	a.cacheTask(renamed)
	a.auditRename(ctx, t, actor, "codename_renamed", t.Codename, renamed.Codename)
	return renameResultOf(renamed, true, false), nil
}

func (a *App) renamePlainAction(ctx context.Context, t AgentTask, actor dossierActor, in renameActionInput, now time.Time) (renameActionResult, error) {
	title, err := normalizeActionTitle(in.Name)
	if err != nil {
		return renameActionResult{}, err
	}
	expected := t.Title
	if in.ExpectedTitle != nil {
		expected = *in.ExpectedTitle
	}
	if title == t.Title {
		if expected != t.Title {
			return renameResultOf(t, false, false), errDossierConflict
		}
		return renameResultOf(t, false, false), nil
	}
	renamed, err := a.tasks.RenamePlainTask(ctx, t.Owner, t.ID, expected, title, now)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return renameActionResult{}, errActionNotFound
		}
		return renameResultOf(renamed, false, false), err
	}
	a.cacheTask(renamed)
	a.auditRename(ctx, t, actor, "title_renamed", t.Title, renamed.Title)
	return renameResultOf(renamed, true, false), nil
}

// promoteAction 给普通行动补代号。旧标题留作简介与「目标.md」的初稿（目标、简介可以之后再补），不丢。
func (a *App) promoteAction(ctx context.Context, t AgentTask, actor dossierActor, in renameActionInput, now time.Time) (renameActionResult, error) {
	if a.dossier == nil {
		return renameActionResult{}, errors.New("request_unavailable")
	}
	display, key, err := normalizeCodename(in.Name)
	if err != nil {
		return renameActionResult{}, err
	}
	expected := t.Title
	if in.ExpectedTitle != nil {
		expected = *in.ExpectedTitle
	}
	oldTitle := strings.TrimSpace(t.Title)
	brief := ""
	if oldTitle != "" && oldTitle != display && scanDossierText(oldTitle) == nil {
		brief = textx.TruncRunes(oldTitle, actionBriefMaxRunes)
	}
	promoted, err := a.tasks.PromoteToCodename(ctx, t.Owner, t.ID, expected, CodenamePromotion{Display: display, Key: key, Brief: brief, At: now})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return renameActionResult{}, errActionNotFound
		}
		return renameResultOf(promoted, false, false), err
	}
	a.cacheTask(promoted)
	a.auditRename(ctx, t, actor, "codename_promoted", t.Title, promoted.Codename)
	cur := a.seedGoalFromBrief(ctx, promoted, actor, brief, now)
	_, _ = a.appendDossierLog(ctx, cur, logKindState, fmt.Sprintf("给会话起了代号「%s」", cur.Codename), actor.writer(), nil)
	return renameResultOf(cur, true, true), nil
}

// seedGoalFromBrief 把一句简介留作「目标.md」的初稿（目标之后可以再补）；写不进去不影响行动本身，原样回 t。
func (a *App) seedGoalFromBrief(ctx context.Context, t AgentTask, actor dossierActor, brief string, now time.Time) AgentTask {
	if brief == "" || a.dossier == nil {
		return t
	}
	if _, err := actionDocContract("目标.md", docKindGoal, []byte(brief)); err != nil {
		return t
	}
	goal := "目标.md"
	out, err := a.commitDossierBatch(ctx, t.Owner, t.ID, dossierBatch{Patch: DossierMetaPatch{GoalDocPath: &goal}, Docs: []ActionDocPut{{Owner: t.Owner, TaskID: t.ID, Path: goal, Kind: docKindGoal, Content: []byte(brief), WriterKind: actor.Kind, WriterID: actor.ID, Now: now}}, Writer: actor.writer(), Now: now})
	if err != nil {
		return t
	}
	return out.Task
}

// renameConversationAction 是「按会话起代号 / 改名」：改「这条对话所在的行动」。MCP 里会话内智能体不指定行动、
// 网页上用户在会话上点「起代号」，走的都是它；区别只在 actor（会话本身 / 用户本人）。
//
// 对话已经属于某条行动（含成员会话）就走 renameAction，权限按 actor 判（会话身份下成员与前任主持改不了）。
// 对话还没有行动记录（用户直接开的会话、还没派过活）时，name 就是代号：代号占用与建行动在同一个事务里
// （CreateCodenameTask），撞名什么都不建，并发下两条会话抢同一个名字也只有一条建得出来，不会留下孤儿行动。
func (a *App) renameConversationAction(ctx context.Context, owner string, actor dossierActor, sessionID string, in renameActionInput) (renameActionResult, error) {
	if a.tasks == nil || a.dossier == nil {
		return renameActionResult{}, errors.New("request_unavailable")
	}
	s, ok := a.sessions.Get(sessionID)
	if !ok || !a.ownsMachine(owner, s.MachineID) {
		return renameActionResult{}, errActionNotWritable
	}
	if s.TaskID != "" {
		return a.renameAction(ctx, owner, actor, s.TaskID, in)
	}
	display, key, err := normalizeCodename(in.Name)
	if err != nil {
		return renameActionResult{}, err
	}
	// 同一条会话的并发调用只建一次：拿到锁后再看一眼它是不是已经有行动了。
	a.taskCreateMu.Lock()
	defer a.taskCreateMu.Unlock()
	if again, found := a.sessions.Get(sessionID); !found {
		return renameActionResult{}, errActionNotWritable
	} else if again.TaskID != "" {
		return a.renameAction(ctx, owner, actor, again.TaskID, in)
	}
	now := time.Now().UTC()
	brief := ""
	if old := strings.TrimSpace(taskTitleFrom(s.Title)); old != "" && old != display && scanDossierText(old) == nil {
		brief = textx.TruncRunes(old, actionBriefMaxRunes)
	}
	created, err := a.tasks.CreateCodenameTask(ctx, AgentTask{
		ID: newTaskID(), Owner: owner, Title: display, Codename: display, CodenameKey: key, State: actionStateActive,
		MainSessionID: sessionID, Brief: brief, GovernanceJSON: defaultActionGovernanceJSON, CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		return renameActionResult{}, err
	}
	// 建好之后的两步写库失败要回滚（连同刚占的代号一起释放），不能留下一条没人主持的孤儿行动。
	rollback := func(cause error) (renameActionResult, error) {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		grantErr := a.actionGrants.deleteDispatcher(cleanup, owner, created.ID)
		taskErr := a.tasks.DeleteTask(cleanup, owner, created.ID)
		return renameActionResult{}, errors.Join(cause, grantErr, taskErr)
	}
	if err := a.actionGrants.setDispatcher(ctx, created.ID, owner, actionDispatcher{BySession: sessionID}); err != nil {
		return rollback(err)
	}
	if found, err := a.sessions.SetTask(sessionID, created.ID, taskRoleMain); err != nil {
		return rollback(err)
	} else if !found {
		return rollback(errSessionNotFound)
	}
	a.cacheTask(created)
	a.audit.Log(AuditEntry{Kind: AuditTaskCreate, Actor: owner, SessionID: sessionID, MachineID: s.MachineID, Result: "ok", Detail: "task=" + created.ID + " via=codename"})
	cur := a.seedGoalFromBrief(ctx, created, actor, brief, now)
	_, _ = a.appendDossierLog(ctx, cur, logKindState, fmt.Sprintf("这条对话所在的会话起了代号「%s」", cur.Codename), actor.writer(), nil)
	return renameResultOf(cur, true, true), nil
}
