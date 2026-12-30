package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// 行动代号与续接的 MCP 入口。
//
// 与网页同一份服务端状态：这里只做参数校验、身份落成 dossierActor、预览票、把服务层结果投影成给智能体看的视图，
// 权限 / 密钥拒收 / 定稿锁 / CAS 都在服务层（action_dossier_service.go、action_resume.go），不在这里重写一遍。
//
// **Confirmed 只由预览票驱动**：服务层的 dossierActor.Confirmed 是布尔，这里没有任何参数能把它置真——
// 工具面不收 confirmed 之类的字段（jsonx.DecodeStrict 拒未知字段），只有 confirmAgentPreviewOnce 验过票之后 relay 自己置位。

// dossierArgMaxBytes：本组工具一次调用的参数上限（content ≤ 512 KB 加信封）。
const dossierArgMaxBytes = 700 << 10

// actionDossierPreview 是本组预览下来、确认时原样执行的那次操作。
type actionDossierPreview = ext.ActionDossierPreview

// adoptSnapshotOf 把收编预览的影响压成可比对的一行（成员列表排序，免得遍历顺序造成假差异）。
func adoptSnapshotOf(items []adoptAffected) string {
	norm := make([]adoptAffected, len(items))
	for i, it := range items {
		it.ReleasedOthers = append([]string(nil), it.ReleasedOthers...)
		sort.Strings(it.ReleasedOthers)
		norm[i] = it
	}
	b, _ := json.Marshal(norm)
	return string(b)
}

// 缺参数时告诉调用方缺哪一项、从哪个工具取；码仍是 invalid_arguments。
func invalidArgs(hint string) error {
	return invalidArgsError{hintedError{code: "invalid_arguments", hint: hint}}
}

// invalidArgsError 仍然满足 errors.Is(err, errInvalidArguments)：按种类判断的调用方不受影响。
type invalidArgsError struct{ hintedError }

func (e invalidArgsError) Unwrap() []error { return []error{e.hintedError, errInvalidArguments} }

var (
	errConfirmTokenOnly     = invalidArgs("带 confirmationToken 确认时不能再带别的参数：只带 confirmationToken 再调一次；要改内容就不带票，重新预览。")
	errActionTargetRequired = errors.New("invalid_arguments")
	errActionTargetBoth     = errors.New("invalid_arguments")
	errActionTargetTooLong  = invalidArgs("actionId 不超过 64 个字符，codename 不超过 200 个字符；先用 find_action 取准确的编号或代号。")
	errAdoptItemsRequired   = invalidArgs("缺少 items：至少给一项，每项写 sessionId（要收编的对话）和 laneKey（归到哪个成员），最多 50 项。")
)

// dossierTarget：行动编号或代号二选一。
type dossierTarget struct {
	ActionID string `json:"actionId"`
	Codename string `json:"codename"`
}

func (a *App) resolveDossierTask(ctx context.Context, owner string, tg dossierTarget) (AgentTask, error) {
	switch {
	case tg.ActionID == "" && strings.TrimSpace(tg.Codename) == "":
		return AgentTask{}, errActionTargetRequired
	case tg.ActionID != "" && strings.TrimSpace(tg.Codename) != "":
		return AgentTask{}, errActionTargetBoth
	case len(tg.ActionID) > 64 || len(tg.Codename) > 200:
		return AgentTask{}, errActionTargetTooLong
	}
	if tg.ActionID != "" {
		return a.loadCodenameTask(ctx, owner, tg.ActionID)
	}
	if a.tasks == nil {
		return AgentTask{}, errors.New("request_unavailable")
	}
	_, key, err := normalizeCodename(tg.Codename)
	if err != nil {
		return AgentTask{}, errActionNotFound
	}
	t, _, found, err := a.tasks.FindTaskByCodename(ctx, owner, key, time.Now())
	if err != nil {
		return AgentTask{}, errors.New("request_unavailable")
	}
	if !found {
		return AgentTask{}, errActionNotFound
	}
	return a.loadCodenameTask(ctx, owner, t.ID)
}

// dossierActorOf 把调用身份落成档案写入身份：会话里的智能体按会话，远程凭据按凭据（机器范围随凭据）。
// Confirmed 永远是 false；确认路径由 dossierConfirm 在验过票之后单独置位。
func (a *App) dossierActorOf(c agentCredential) dossierActor {
	if c.App != nil {
		// The application bridge acts as the owner: no machine narrowing.
		return dossierActor{Kind: dossierActorCredential, ID: c.ID}
	}
	if c.ClientID != "" {
		return dossierActor{Kind: dossierActorApp, ID: c.ClientID}
	}
	if sid := callerSessionOf(c); sid != "" {
		return dossierActor{Kind: dossierActorSession, ID: sid}
	}
	return dossierActor{Kind: dossierActorCredential, ID: c.ID, MachineOK: func(machineID string) bool { return a.agentMachineAllowed(c, machineID) }}
}

// dossierMCPError 把服务层错误落成稳定码：已知形态带上下一步提示；不是「码」形态的（带内部细节的）一律收成 request_unavailable。
func (a *App) dossierMCPError(err error) error {
	var failure mcpError
	if errors.As(err, &failure) {
		return err
	}
	var full dossierFullError
	if errors.As(err, &full) {
		return dossierFullMCPHint(full)
	}
	var storageFailure *storageFileError
	if errors.As(err, &storageFailure) {
		return err
	}
	if len(toolArgumentDetail(err)) > 0 {
		return err
	}
	var objectConflict *dossierConflictError
	if errors.As(err, &objectConflict) {
		return err
	}
	var he hintedError
	if errors.As(err, &he) {
		return err
	}
	var secret secretLikeError
	if errors.As(err, &secret) {
		return hintedError{code: "secret_like_content", hint: "内容里有「" + secret.Kind + "」形态的密钥或令牌。档案会被换一台电脑读出来，不收密钥值：把它换成占位（如 <token>），真正的值请用户自己保管，在用到它的那台电脑上配置。"}
	}
	var taken codenameTakenError
	if errors.As(err, &taken) {
		return hintedError{code: "codename_taken", hint: "这个代号已被会话 " + taken.TaskID + " 占用（代号永久唯一，已结束的也占着）。要接着做那个会话，用 get_action_resume_pack；要用这个名字，先给旧会话改名。"}
	}
	var unmet dependencyUnmetError
	if errors.As(err, &unmet) {
		return hintedError{code: "dependency_unmet", hint: dependencyUnmetHint(unmet.Items, a.textOverlay)}
	}
	var exited startExitedError
	if errors.As(err, &exited) {
		where := exited.Machine
		if where == "" {
			where = exited.MachineID
		}
		return hintedError{code: "start_session_exited", hint: "新主持在「" + where + "」上没能启动（原因：" + startFailureReasonText(exited.Code) + "），会话没有换到它名下，原样停着。" +
			"把这件事用人话告诉用户，建议换一台在线的电脑（list_machines 看哪些在线），用新的 machineId 重新预览、再确认；同一台电脑不要反复重试。get_action 的 startFailure 也能读到这次失败的电脑与原因。"}
	}
	switch {
	case errors.Is(err, errDependencyCycle):
		return hintedError{code: "dependency_cycle", hint: "这样加会让草稿之间绕成一圈（或草稿在等自己）：A 等 B、B 又等 A，谁都启动不了。用 list_action_dependencies 看对方现在在等什么，换一个不构成环的依赖。"}
	case errors.Is(err, errDependencyChanged):
		return hintedError{code: "dependency_changed", hint: "确认启动的这一刻，草稿刚被加了新的依赖，这次启动已作废（没有起主持的对话）。重新用 launch_action 预览：会按现在的依赖重新核对，还在等的会列出来。"}
	case errors.Is(err, errDependencyLimit):
		return hintedError{code: "dependency_limit_reached", hint: "一条草稿最多 20 个依赖。去掉已经不需要的，或把几件事合并成一个更晚的依赖。"}
	case errors.Is(err, errDependencyNotFound):
		return hintedError{code: "dependency_not_found", hint: "这条草稿没有这个依赖（可能已被去掉）。用 list_action_dependencies 看现有的。"}
	case errors.Is(err, errDependencyTargetNotFound):
		return hintedError{code: "dependency_target_not_found", hint: agenttext.T(agenttext.ZH, "runtime.dossier.target_not_found", agenttext.P{
			"source": a.textOverlay.Unit("eco.rt.dossier.target_source", nil),
		})}
	case errors.Is(err, errDependencyTargetInvalid):
		return hintedError{code: "dependency_target_invalid", hint: "这个里程碑已经被放弃，不会再关闭，等它等于永远启动不了。换成真正要等的里程碑或判据。"}
	case errors.Is(err, errRobinUnavailable):
		return hintedError{code: "robin_unavailable", hint: agenttext.T(agenttext.ZH, "runtime.dossier.source_unavailable", agenttext.P{
			"reason": a.textOverlay.Unit("eco.rt.dossier.robin_unavailable", nil),
		})}
	case errors.Is(err, errCompressedContent):
		return hintedError{code: "compressed_content", hint: "只支持 gzip UTF-8 纯文本日志（展开后 ≤ 8 MiB）。其它压缩包、压缩二进制或损坏的数据请先解开，只把需要留档的文件逐个传上来。"}
	case errors.Is(err, errMachineDenied):
		return hintedError{code: "machine_denied", hint: "这条凭据没有授权用到那台电脑：新主持要起的电脑，或者换主持时原来的主持所在的电脑，都得在凭据的机器范围内。请用户在云鸢里操作，或换一枚授权了这些电脑的凭据。"}
	case errors.Is(err, errDossierConflict):
		return hintedError{code: "conflict", hint: agenttext.T(agenttext.ZH, "runtime.dossier.conflict_reload", nil)}
	case errors.Is(err, errActionNotWritable):
		return hintedError{code: "dossier_not_writable", hint: "你现在没有资格这样做：只有此刻的主持的对话能写档案和启动 / 换主持；成员只能写自己的报告与交付；前任主持交接后只读；已结束的会话档案只读。需要的话请用户在云鸢里操作。"}
	case errors.Is(err, errNotActionHost):
		return hintedError{code: "not_action_host", hint: "达成条件的状态和进度只能由这个会话现在的主持更新。你不是它现在的主持（可能是成员、别的会话的主持，或主持已经换人）。" +
			"是成员就把进展写进你那一个成员的报告，由主持来更新；要改条件本身，请主持用 propose_action_criteria_change 申请，用户确认后才生效" +
			"（你是用户的远程智能体的话，条件本身同样用 propose_action_criteria_change 申请，用户确认后才生效，状态和进度你写不了）。"}
	case errors.Is(err, errNotForHost):
		return hintedError{code: "not_for_host", hint: "这个工具是替用户回话用的。你是主持，没必要回自己的待办：要给用户留话，要用户答复就用 request_review 发决策卡，只是告知用 notify_user。"}
	case errors.Is(err, errCriteriaNeedsApproval):
		return hintedError{code: "criteria_needs_approval", hint: "改达成条件本身（名称、口径、增删、排序）任何智能体都不能直接改，对话里的和用户的远程智能体一样。你是主持或用户的远程智能体，就用 propose_action_criteria_change 申请，用户在「等你决定」里同意才生效；你是成员就把建议写进你那一个成员的报告交给主持。"}
	case errors.Is(err, errIdempotencyClash):
		return hintedError{code: "idempotency_conflict", hint: "这个 idempotencyKey 已经用在另一次内容不同的调用上。同一次操作重试用同一个键和同样的参数；换了内容就换一个新键。"}
	case errors.Is(err, errProposalLimit):
		return hintedError{code: "proposal_limit_reached", hint: "这个会话已经有 3 条申请在等用户确认。等用户处理（或用 withdraw_decision 撤回不要的）再申请，把相关的改动合并进同一条。"}
	case errors.Is(err, errCriteriaStale):
		return hintedError{code: "criteria_stale", hint: agenttext.T(agenttext.ZH, "runtime.dossier.criteria_stale_reload", nil)}
	case errors.Is(err, errCriterionNotFound):
		return hintedError{code: "criterion_not_found", hint: agenttext.T(agenttext.ZH, "runtime.dossier.criterion_not_found_reload", nil)}
	case errors.Is(err, errTodoNotFound):
		return hintedError{code: "todo_not_found", hint: "没有这条待办。用 list_action_todos 看现有的。"}
	case errors.Is(err, errTodoStateInvalid):
		return hintedError{code: "todo_state_invalid", hint: "这条待办不能这样操作：替用户只能动「等用户」的待办，且只能标完成或重新打开。"}
	case errors.Is(err, errCriteriaLimit):
		return hintedError{code: "criteria_limit_reached", hint: "一个会话最多 30 条达成条件。合并或删掉不再需要的再加。"}
	case errors.Is(err, errReplyLimit):
		return hintedError{code: "reply_limit_reached", hint: "这条待办下的回复已满 50 条。"}
	case errors.Is(err, errActionNotCodenm):
		return hintedError{code: "action_not_codename", hint: "这个会话还没有代号，档案和续接包只对有代号的会话开放。用 rename_action 起个代号即可（asCodename=true；你是这个会话的主持时不用传 actionId）。"}
	case errors.Is(err, errActionState):
		return hintedError{code: "action_state_invalid", hint: "会话此刻的状态不适用这个工具：草稿用 launch_action，其余用 resume_action；已结束的会话不能写档案。先用 find_action 看 state。"}
	case err.Error() == "intake_decline_rounds_exhausted":
		return hintedError{code: "intake_decline_rounds_exhausted", hint: agenttext.T(agenttext.ZH, "intake.decline_rounds_exhausted", nil)}
	}
	// 末尾一步与网页接口共用 dossierErrorCode（action_dossier_errcode.go）：码形态原样放行，其余收成 request_unavailable 并记日志。
	return errors.New(a.dossierErrorCode(err))
}

func (a *App) agentDossierTool(ctx context.Context, c agentCredential, name string, raw json.RawMessage) (any, error) {
	if name == sessiontools.GetNoticeRefs {
		return a.getNoticeRefs(ctx, c, raw)
	}
	if sessiontools.IsStorageTool(name) {
		if !sessiontools.IsDossierRead(name) && a.isDemoActor(c.Owner) {
			return nil, errors.New("demo_denied")
		}
		return a.agentStorageTool(ctx, c, name, raw)
	}
	if a.tasks == nil || a.dossier == nil {
		return nil, errors.New("request_unavailable")
	}
	if !sessiontools.IsDossierRead(name) && a.isDemoActor(c.Owner) {
		return nil, errors.New("demo_denied")
	}
	out, err := a.agentDossierDispatch(ctx, c, name, raw)
	if err != nil {
		if err.Error() == "invalid_arguments" || err.Error() == "invalid_confirmation" || err.Error() == errPreviewInProgress.Error() {
			return nil, a.filterActionError(c, err)
		}
		return nil, a.filterActionError(c, a.dossierMCPError(err))
	}
	return out, nil
}

func (a *App) productSkill() sessiontools.ProductSkill {
	skill := sessiontools.KiteSkillWith(a.textOverlay)
	if a.personalVault() != nil {
		for i, section := range skill.Sections {
			if section.PersonalBody != "" {
				skill.Sections[i].Body = section.PersonalBody
			}
		}
	}
	if a.extraSkill != nil {
		skill = a.extraSkill(skill)
	}
	return skill
}

func (a *App) skillSectionIDs() []string {
	sections := a.productSkill().Sections
	ids := make([]string, 0, len(sections))
	for _, section := range sections {
		ids = append(ids, section.ID)
	}
	return ids
}

func (a *App) presentSkillTool(tool sessiontools.Tool) sessiontools.Tool {
	if tool.Name != sessiontools.GetSkill {
		return tool
	}
	schema := maps.Clone(tool.InputSchema)
	props, _ := schema["properties"].(map[string]any)
	section, _ := props["section"].(map[string]any)
	if section == nil {
		return tool
	}
	props = maps.Clone(props)
	section = maps.Clone(section)
	section["enum"] = a.skillSectionIDs()
	props["section"] = section
	schema["properties"] = props
	tool.InputSchema = schema
	return tool
}

func (a *App) agentDossierDispatch(ctx context.Context, c agentCredential, name string, raw json.RawMessage) (any, error) {
	owner := c.Owner
	switch name {
	case sessiontools.GetSkill:
		var p struct {
			Section string `json:"section"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil {
			return nil, errInvalidArguments
		}
		skill := a.productSkill()
		_, _, httpMCP := sessiontools.MCPOriginFromContext(ctx)
		skill.Sections = slices.Clone(skill.Sections)
		for i, section := range skill.Sections {
			switch {
			case httpMCP && section.ID == "attachments":
				skill.Sections[i].Body = agenttext.T(agenttext.ZH, "runtime.skill.attachments_http", nil)
			case !httpMCP && section.DaemonNote != "":
				skill.Sections[i].Body += "\n\n" + section.DaemonNote
			}
		}
		if p.Section != "" {
			found := false
			for _, section := range skill.Sections {
				if section.ID == p.Section {
					skill.Sections = []sessiontools.SkillSection{section}
					found = true
					break
				}
			}
			if !found {
				return nil, errInvalidArguments
			}
		}
		return skill, nil
	case sessiontools.GetActionRetroFacts:
		return a.getActionRetroFacts(ctx, c, raw)
	case sessiontools.GetUsageReport:
		return a.getUsageReport(ctx, c, raw)
	case sessiontools.RequestDossierExpansion:
		return a.requestDossierExpansion(ctx, c, raw)
	case sessiontools.RequestActionForceEnd:
		return a.requestActionForceEnd(ctx, c, raw)
	case sessiontools.RequestActionCriterionDrop:
		return a.requestActionCriterionDrop(ctx, c, raw)
	case sessiontools.SubmitForReview:
		return a.submitForReview(ctx, c, raw)
	case sessiontools.DecideSubmission:
		return a.decideSubmission(ctx, c, raw)
	case sessiontools.RecordIntake:
		return a.recordIntake(ctx, c, raw)
	case sessiontools.TriageIntake, sessiontools.RetriageIntake:
		call := a.triageIntake
		if name == sessiontools.RetriageIntake {
			call = a.retriageIntake
		}
		return a.teamToolFilter().TeamIntakeTool(raw, func(input json.RawMessage) (any, error) { return call(ctx, c, input) })
	case sessiontools.GetActionDigest:
		return a.getActionDigest(ctx, c, raw)
	case sessiontools.GetBatchBoard:
		return a.getBatchBoardMCP(ctx, c, raw)
	case sessiontools.BindActionProject, sessiontools.UnbindActionProject:
		return a.bindAction(ctx, c, name, raw)
	case sessiontools.AddActionCriteriaRefs, sessiontools.RemoveActionCriterionRef:
		return a.changeCriterionRefsTool(ctx, c, name, raw)
	case sessiontools.ListActionSync, sessiontools.RetryActionSync:
		return a.actionSyncTool(ctx, c, name, raw)
	case sessiontools.DispatchLane:
		return a.dispatchLane(ctx, c, raw)
	case sessiontools.FindAction:
		return a.agentFindAction(ctx, c, owner, raw)
	case sessiontools.GetActionResumePack:
		var p struct {
			dossierTarget
			Section string `json:"section"`
			After   string `json:"after"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil || p.After != "" && p.Section == "" {
			return nil, errInvalidArguments
		}
		t, err := a.resolveDossierTask(ctx, owner, p.dossierTarget)
		if err != nil {
			return nil, err
		}
		if p.Section != "" {
			return a.resumePackSection(ctx, t, p.Section, p.After)
		}
		pack, err := a.buildResumePack(ctx, owner, t.ID)
		if err != nil {
			return nil, err
		}
		// 过滤工具名后文字可能变长，再装一次箱；重渲染的文字同样要过滤。
		pack.Text = a.filterActionToolMentions(c, pack.Text)
		if render := pack.renderText; render != nil {
			pack.renderText = func(o resumeTextOpts) string {
				return a.filterActionToolMentions(c, render(o))
			}
		}
		if err = boundActionResumePack(&pack); err != nil {
			return nil, err
		}
		if callerSessionOf(c) == t.MainSessionID && t.MainSessionID != "" && pack.Rules != nil {
			if err := a.recordRuleInjections(ctx, t, "host", t.MainSessionID, ruleBlock{Items: pack.Rules.Items}, nil); err != nil {
				pack.RulesWarning = "rules_event_unavailable"
			}
		}
		return pack, nil
	case sessiontools.ListActionInsights:
		return a.listActionInsights(ctx, c, raw)
	case sessiontools.ListActionFiles:
		var p struct {
			dossierTarget
			After  string  `json:"after"`
			Prefix string  `json:"prefix"`
			Dir    *string `json:"dir"`
			Kinds  string  `json:"kinds"`
			Limit  int     `json:"limit"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil {
			return nil, errInvalidArguments
		}
		t, err := a.resolveDossierTask(ctx, owner, p.dossierTarget)
		if err != nil {
			return nil, err
		}
		usage, err := a.dossierUsage(ctx, owner, t.ID)
		if err != nil {
			return nil, err
		}
		if p.Dir != nil {
			page, err := a.listActionFilesLayer(ctx, owner, t.ID, *p.Dir, p.After, p.Limit, p.Kinds)
			if err != nil {
				return nil, err
			}
			return struct {
				storageFilePage
				Dossier ext.DossierUsage `json:"dossier"`
			}{page, usage}, nil
		}
		page, err := a.listActionFiles(ctx, owner, t.ID, p.After, p.Limit, p.Prefix)
		page.Dossier = &usage
		return page, err
	case sessiontools.ListActionLog:
		return a.listActionLogTool(ctx, c, raw)
	case sessiontools.ReadActionDoc:
		return a.agentReadActionDoc(ctx, c, raw)
	case sessiontools.ListActionDocVersions:
		return a.listActionDocVersionsTool(ctx, c, raw)
	case sessiontools.CreateActionDraft:
		var p struct {
			Codename string            `json:"codename"`
			Brief    string            `json:"brief"`
			Goal     string            `json:"goal"`
			Launch   *actionLaunchSpec `json:"launch"`
			Refs     []ActionRef       `json:"refs"`
		}
		if jsonx.DecodeStrictMax(raw, &p, dossierArgMaxBytes) != nil || len(p.Goal) > sessiontools.DossierContentMaxBytes || len(p.Refs) > 50 {
			return nil, errInvalidArguments
		}
		head, err := a.createActionDraft(ctx, owner, a.dossierActorOf(c), createDraftInput{Codename: p.Codename, Brief: p.Brief, Goal: p.Goal, Launch: p.Launch, Refs: p.Refs, LaunchClient: c.ClientID})
		if err != nil {
			return nil, err
		}
		return map[string]any{"action": head, "next": agenttext.T(agenttext.ZH, "runtime.dossier.draft_launch", nil)}, nil
	case sessiontools.AppendActionLog:
		var p struct {
			dossierTarget
			Key  string   `json:"idempotencyKey"`
			Kind string   `json:"kind"`
			Body string   `json:"body"`
			Refs []string `json:"refs"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil {
			return nil, errInvalidArguments
		}
		t, err := a.resolveDossierTask(ctx, owner, p.dossierTarget)
		if err != nil {
			return nil, err
		}
		entry, err := a.appendActionLog(ctx, owner, a.dossierActorOf(c), t.ID, p.Kind, p.Body, p.Refs, p.Key)
		if err != nil {
			return nil, err
		}
		return map[string]any{"status": "appended", "entry": entry}, nil
	case sessiontools.UpdateActionDossier:
		return a.agentUpdateDossier(ctx, c, raw)
	case sessiontools.PutActionDoc:
		return a.agentPutDoc(ctx, c, raw)
	case sessiontools.LaunchAction, sessiontools.ResumeAction:
		return a.agentStartAction(ctx, c, name, raw)
	case sessiontools.AdoptActionMembers:
		return a.agentAdoptMembers(ctx, c, raw)
	case sessiontools.AddActionDependency:
		return a.agentAddDependency(ctx, c, raw)
	case sessiontools.RemoveActionDependency:
		return a.agentRemoveDependency(ctx, c, raw)
	case sessiontools.ListActionDependencies:
		return a.agentListDependencies(ctx, c, raw)
	case sessiontools.ListActionProjects:
		return a.agentListActionProjects(ctx, c, raw)
	case sessiontools.RenameAction:
		return a.agentRenameAction(ctx, c, raw)
	case sessiontools.UpdateActionCriteriaStatus, sessiontools.ListActionTodos, sessiontools.SetActionTodoState, sessiontools.ReplyActionTodo,
		sessiontools.ProposeActionCriteriaChange:
		return a.agentOverviewTool(ctx, c, name, raw)
	}
	return nil, errors.New("unknown_tool")
}

// ── 改名 / 补代号 ───────────────────────────────────────────────────────────

type renameActionArgs struct {
	dossierTarget
	Name             string  `json:"name"`
	AsCodename       bool    `json:"asCodename"`
	ExpectedRevision *uint64 `json:"expectedRevision"`
	ExpectedTitle    *string `json:"expectedTitle"`
}

// resolveRenameTask：与 resolveDossierTask 的区别是普通行动（没有代号）也认，只能按编号找。
func (a *App) resolveRenameTask(ctx context.Context, owner string, tg dossierTarget) (AgentTask, error) {
	if tg.ActionID != "" && strings.TrimSpace(tg.Codename) == "" && len(tg.ActionID) <= 64 {
		return a.loadRenameTask(ctx, owner, tg.ActionID)
	}
	t, err := a.resolveDossierTask(ctx, owner, tg)
	if err != nil {
		return AgentTask{}, err
	}
	return t, nil
}

func (a *App) agentRenameAction(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p renameActionArgs
	if jsonx.DecodeStrictMax(raw, &p, 16<<10) != nil || strings.TrimSpace(p.Name) == "" {
		return nil, errInvalidArguments
	}
	var res renameActionResult
	if p.ActionID == "" && strings.TrimSpace(p.Codename) == "" {
		// 不指定行动 = 「我这条对话所在的行动」：只有会话里的智能体能这样用（远程凭据没有「自己」）。
		sid := callerSessionOf(c)
		if sid == "" {
			return nil, errInvalidArguments
		}
		var err error
		res, err = a.renameConversationAction(ctx, c.Owner, dossierActor{Kind: dossierActorSession, ID: sid}, sid, renameActionInput{
			Name: p.Name, AsCodename: p.AsCodename, ExpectedRev: p.ExpectedRevision, ExpectedTitle: p.ExpectedTitle,
		})
		if err != nil {
			return nil, err
		}
	} else {
		t, err := a.resolveRenameTask(ctx, c.Owner, p.dossierTarget)
		if err != nil {
			return nil, err
		}
		res, err = a.renameAction(ctx, c.Owner, a.dossierActorOf(c), t.ID, renameActionInput{
			Name: p.Name, AsCodename: p.AsCodename, ExpectedRev: p.ExpectedRevision, ExpectedTitle: p.ExpectedTitle,
		})
		if err != nil {
			return nil, err
		}
	}
	if res.Changed {
		a.broadcastFleet()
	}
	status := "unchanged"
	switch {
	case res.Promoted:
		status = "promoted"
	case res.Changed:
		status = "renamed"
	}
	out := map[string]any{"status": status, "actionId": res.ID, "title": res.Title, "codename": res.Codename, "state": res.State, "dossierRevision": res.DossierRev}
	if res.Promoted {
		out["next"] = agenttext.T(agenttext.ZH, "runtime.dossier.named_action_next", nil)
	}
	return out, nil
}

// ── 预览票 ──────────────────────────────────────────────────────────────────

// dossierPreview 存一张预览票并回给智能体「请用户确认」的信封。
func (a *App) dossierPreview(ctx context.Context, c agentCredential, tool string, spec actionDossierPreview, extra map[string]any) (any, error) {
	token, err := ids.Random("")
	if err != nil {
		return nil, errors.New("preview_unavailable")
	}
	preview := agentStartPreview{Credential: c.ID, Expires: a.agentAuth.now().Add(5 * time.Minute), Tool: tool, ActionDossier: &spec}
	if err := a.storeAgentPreview(ctx, digest.SHA256Hex(token), preview); err != nil {
		return nil, errors.New("preview_unavailable")
	}
	out := map[string]any{"status": "confirmation_required", "confirmationToken": token, "expiresAt": preview.Expires, "actionId": spec.TaskID}
	for k, v := range extra {
		out[k] = v
	}
	return out, nil
}

// dossierConfirm：凭确认票执行。只有这里会把 Confirmed 置真，且只在票验过（属于本凭据、本工具、未过期、第一次占用）之后。
func (a *App) dossierConfirm(ctx context.Context, c agentCredential, tool, token string,
	run func(key string, spec actionDossierPreview, actor dossierActor) (any, error)) (any, error) {
	return a.confirmAgentPreviewOnce(ctx, c.ID, token, tool, func(key string, preview agentStartPreview) (any, error) {
		if preview.ActionDossier == nil {
			return nil, errors.New("invalid_confirmation")
		}
		actor := a.dossierActorOf(c)
		actor.Confirmed = true
		return run(key, *preview.ActionDossier, actor)
	})
}

func reasonsOf(err error) []string {
	var nc needsConfirmError
	if errors.As(err, &nc) {
		return nc.Reasons
	}
	return nil
}

func (a *App) listActionDocVersionsTool(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		dossierTarget
		Path   string `json:"path"`
		Before int    `json:"before"`
		Limit  int    `json:"limit"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errInvalidArguments
	}
	p.Path = strings.TrimSpace(p.Path)
	if p.Path == "" || !validDocPath(p.Path) || p.Before < 0 || p.Limit < 0 || p.Limit > 100 {
		return nil, errInvalidArguments
	}
	if p.Limit == 0 {
		p.Limit = 20
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	return a.actionDocVersions(ctx, c.Owner, t, p.Path, p.Before, p.Limit)
}

// ── 改档案 ──────────────────────────────────────────────────────────────────

type updateDossierArgs struct {
	dossierTarget
	ExpectedRevision  *uint64     `json:"expectedRevision"`
	Ops               []dossierOp `json:"ops"`
	ConfirmationToken string      `json:"confirmationToken"`
}

func updateResultView(taskID string, res dossierUpdateResult) map[string]any {
	return map[string]any{"status": "updated", "actionId": taskID, "revision": res.Revision, "dossierRevision": res.Revision, "objects": res.Objects, "applied": res.Applied, "codename": res.Codename, "finalized": res.Finalized}
}

func (a *App) updateResultWithLaneWarnings(ctx context.Context, t AgentTask, args updateDossierArgs, res dossierUpdateResult) map[string]any {
	out := updateResultView(t.ID, res)
	t.DossierRev = res.Revision
	var warnings []*laneCoverageError
	for _, op := range args.Ops {
		if op.Op != dossierOpUpsertLane || op.Lane == nil {
			continue
		}
		lane, found, err := a.dossier.GetLane(ctx, t.Owner, t.ID, strings.TrimSpace(op.Lane.LaneKey))
		if err != nil || !found || lane.Contract != nil && len(lane.Contract.Covers) > 0 {
			continue
		}
		governance, err := governanceOf(t)
		if err != nil {
			continue
		}
		warnings = append(warnings, a.laneCoverageReceipt(ctx, t, lane.LaneKey, "lane_coverage_required", governance.Binding,
			[]laneCoverageProblem{{Field: "covers", Issue: "coverage_missing"}}))
	}
	if len(warnings) > 0 {
		out["warnings"] = warnings
	}
	return out
}

func (a *App) agentUpdateDossier(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p updateDossierArgs
	var input consentInput
	var consentID string
	if c.App != nil {
		// Application bridge: the bridge's key is the card key; a confirmation
		// ticket is never accepted from an application and nothing is written.
		var err error
		input, err = a.consentToolInput(ctx, c, sessiontools.UpdateActionDossier, raw)
		if err != nil {
			return nil, err
		}
		var replay map[string]any
		consentID, replay, err = a.lookupConsent(ctx, c, approvalDossierChange, input)
		if err != nil || replay != nil {
			return replay, err
		}
		if jsonx.DecodeStrictMax(input.Raw, &p, dossierArgMaxBytes) != nil {
			return nil, errInvalidArguments
		}
	} else {
		if jsonx.DecodeStrictMax(raw, &p, dossierArgMaxBytes) != nil {
			return nil, errInvalidArguments
		}
	}
	if p.ConfirmationToken != "" {
		if p.ActionID != "" || p.Codename != "" || p.ExpectedRevision != nil || len(p.Ops) > 0 {
			return nil, errConfirmTokenOnly
		}
		return a.dossierConfirm(ctx, c, sessiontools.UpdateActionDossier, p.ConfirmationToken, func(_ string, spec actionDossierPreview, actor dossierActor) (any, error) {
			var q updateDossierArgs
			if jsonx.DecodeStrictMax(spec.Args, &q, dossierArgMaxBytes) != nil || q.ExpectedRevision == nil {
				return nil, errors.New("invalid_confirmation")
			}
			res, err := a.updateActionDossier(ctx, c.Owner, actor, spec.TaskID, *q.ExpectedRevision, q.Ops)
			if err != nil {
				return nil, dossierUpdateExample(err, q)
			}
			t, err := a.loadCodenameTask(ctx, c.Owner, spec.TaskID)
			if err != nil {
				return updateResultView(spec.TaskID, res), nil
			}
			return a.updateResultWithLaneWarnings(ctx, t, q, res), nil
		})
	}
	if p.ExpectedRevision == nil || len(p.Ops) == 0 {
		return nil, errInvalidArguments
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	if c.App != nil && c.App.AskFirst {
		needs, err := a.dossierUpdateNeedsOwnCard(ctx, t, p.Ops)
		if err != nil {
			return nil, err
		}
		if !needs {
			return nil, errAppMustAsk
		}
	}
	res, err := a.updateActionDossier(ctx, c.Owner, a.dossierActorOf(c), t.ID, *p.ExpectedRevision, p.Ops)
	if err == nil {
		return a.updateResultWithLaneWarnings(ctx, t, p, res), nil
	}
	reasons := reasonsOf(err)
	if !errors.Is(err, errNeedsConfirm) || len(reasons) == 0 {
		return nil, dossierUpdateExample(err, p)
	}
	// 重放用的参数里把行动固定成编号（预览之后代号可能被改）；要定稿的文件不存在时直接报。
	willLock, lockErr := a.finalizeTargets(ctx, c.Owner, t.ID, p.Ops)
	if lockErr != nil {
		return nil, lockErr
	}
	p.dossierTarget = dossierTarget{ActionID: t.ID}
	if c.App != nil {
		p.ConfirmationToken = ""
		frozen := frozenDossierChange{Tool: sessiontools.UpdateActionDossier, TaskID: t.ID, Revision: *p.ExpectedRevision, Update: &p}
		return a.requestDossierChangeApproval(ctx, c, t, consentID, input, frozen, map[string]any{
			"codename": t.Codename, "reasons": reasons, "willLock": willLock,
		})
	}
	stored, _ := json.Marshal(p)
	return a.dossierPreview(ctx, c, sessiontools.UpdateActionDossier, actionDossierPreview{TaskID: t.ID, Args: stored}, map[string]any{
		"codename": t.Codename, "reasons": reasons, "willLock": willLock,
		"next": "这些改动要用户确认。用人话告诉用户：要把哪些文件定稿（willLock 里有文件和当前版本；定稿后就锁住那一刻的版本，之后要改还得再确认），或要改哪份已定稿的内容。不要把 reasons 之类的字段名原样念给用户。用户明确同意后只带 confirmationToken 再调一次。",
	})
}

// dossierUpdateNeedsOwnCard predicts whether an update makes the tool's own
// confirmation card. It is used only for third-party applications that must
// stop before a direct write and let the bridge send an application card.
func (a *App) dossierUpdateNeedsOwnCard(ctx context.Context, t AgentTask, ops []dossierOp) (bool, error) {
	for _, op := range ops {
		switch op.Op {
		case dossierOpFinalize:
			targets, err := a.finalizeTargets(ctx, t.Owner, t.ID, []dossierOp{op})
			if err != nil {
				return false, err
			}
			for _, target := range targets {
				doc, found, err := a.dossier.GetDoc(ctx, t.Owner, t.ID, target.Path, 0)
				if err != nil {
					return false, errors.New("request_unavailable")
				}
				if !found {
					return false, errDocNotFound
				}
				if doc.FinalizedAt == nil {
					return true, nil
				}
			}
		case dossierOpSetGoal:
			if t.GoalDocPath == "" {
				continue
			}
			doc, found, err := a.dossier.GetDoc(ctx, t.Owner, t.ID, t.GoalDocPath, 0)
			if err != nil {
				return false, errors.New("request_unavailable")
			}
			if found && doc.FinalizedAt != nil && doc.SHA256 != digest.Bytes([]byte(op.Text)) {
				return true, nil
			}
		case "set_policy":
			return true, nil
		case "set_binding", "set_criteria_refs":
			docs, err := a.dossier.ListDocs(ctx, t.Owner, t.ID)
			if err != nil {
				return false, errors.New("request_unavailable")
			}
			for _, doc := range docs {
				if doc.Kind == docKindGoal && doc.FinalizedAt != nil {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

// ── 写文件 ──────────────────────────────────────────────────────────────────

type putDocArgs struct {
	dossierTarget
	Path             string  `json:"path"`
	MachineID        string  `json:"machineId"`
	Kind             string  `json:"kind"`
	Content          *string `json:"content"`
	LocalPath        string  `json:"localPath"`
	UploadID         string  `json:"uploadId"`
	ExpectedRevision *uint64 `json:"expectedRevision"`
	ExpectedVersion  *int    `json:"expectedVersion,omitempty"`
}

const approvalDossierChange = "dossier_change"

type frozenDossierChange struct {
	Tool     string                `json:"tool"`
	TaskID   string                `json:"taskId"`
	Revision uint64                `json:"revision"`
	Doc      *putDocArgs           `json:"doc,omitempty"`
	Update   *updateDossierArgs    `json:"update,omitempty"`
	Binding  *ActionBinding        `json:"binding,omitempty"`
	Removal  *ActionCriterionRef   `json:"removal,omitempty"`
	Refs     []ActionCriterionRef  `json:"refs"`
	AllOf    *frozenMilestoneCodes `json:"allOf,omitempty"`
}

func (a *App) agentPutDoc(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	input, err := a.consentToolInput(ctx, c, sessiontools.PutActionDoc, raw)
	if err != nil {
		return nil, err
	}
	if c.App != nil {
		var fields map[string]json.RawMessage
		if json.Unmarshal(input.Raw, &fields) == nil {
			if _, found := fields["localPath"]; found {
				return nil, errInvalidArguments
			}
			if _, found := fields["machineId"]; found {
				return nil, errInvalidArguments
			}
			if _, found := fields["uploadId"]; found {
				return nil, errInvalidArguments
			}
		}
	}
	id, replay, err := a.lookupConsent(ctx, c, approvalDossierChange, input)
	if err != nil || replay != nil {
		return replay, err
	}
	var p putDocArgs
	if jsonx.DecodeStrictMax(input.Raw, &p, dossierArgMaxBytes) != nil {
		return nil, errInvalidArguments
	}
	if p.LocalPath != "" {
		return nil, hintedError{code: "local_path_unavailable", hint: "localPath 只有对话内的本地 MCP 能用（由那台电脑上的 daemon 读文件上传）；远程调用请把文本放进 content（≤ 512 KB）。"}
	}
	if p.Path == "" || (p.Content == nil) == (p.UploadID == "") {
		return nil, errInvalidArguments
	}
	if p.Content != nil && len(*p.Content) > sessiontools.DossierContentMaxBytes {
		return nil, hintedError{code: "doc_too_large", hint: "content 最多 512 KB。更大的文件只有对话内的本地 MCP 能用 localPath 上传；或者拆成几个文件。"}
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	if c.App != nil && c.App.AskFirst {
		needs, err := a.putDocNeedsOwnCard(ctx, t, p)
		if err != nil {
			return nil, err
		}
		if !needs {
			return nil, errAppMustAsk
		}
	}
	out, err := a.writeMCPActionDoc(ctx, c, t.ID, p, a.dossierActorOf(c))
	if err == nil {
		return out, nil
	}
	reasons := reasonsOf(err)
	if !errors.Is(err, errNeedsConfirm) || len(reasons) == 0 {
		return nil, err
	}
	p.dossierTarget = dossierTarget{ActionID: t.ID}
	current, exists, err := a.dossier.GetDoc(ctx, c.Owner, t.ID, p.Path, 0)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	version := 0
	if exists {
		version = current.Version
	}
	if p.ExpectedVersion == nil {
		p.ExpectedVersion = &version
	}
	if p.ExpectedRevision == nil {
		p.ExpectedRevision = &t.DossierRev
	}
	frozen := frozenDossierChange{Tool: sessiontools.PutActionDoc, TaskID: t.ID, Revision: *p.ExpectedRevision, Doc: &p}
	return a.requestDossierChangeApproval(ctx, c, t, id, input, frozen,
		map[string]any{"codename": t.Codename, "path": p.Path, "reasons": reasons, "version": version})
}

func (a *App) putDocNeedsOwnCard(ctx context.Context, t AgentTask, p putDocArgs) (bool, error) {
	if p.Content == nil {
		return true, nil
	}
	doc, found, err := a.dossier.GetDoc(ctx, t.Owner, t.ID, p.Path, 0)
	if err != nil {
		return false, errors.New("request_unavailable")
	}
	if !found || doc.FinalizedAt == nil {
		return false, nil
	}
	kind := p.Kind
	if kind == "" {
		kind = docKindOf(p.Path)
	}
	return doc.Kind != kind || !bytes.Equal(doc.Content, []byte(*p.Content)), nil
}

func (a *App) writeMCPActionDoc(ctx context.Context, c agentCredential, taskID string, args putDocArgs, actor dossierActor) (any, error) {
	content, err := a.mcpActionDocContent(c, args)
	if err != nil {
		return nil, err
	}
	kind := args.Kind
	if kind == "" {
		kind = docKindOf(args.Path)
	}
	if !validDocKind(kind) {
		return nil, errInvalidArguments
	}
	attribution, err := a.putDocAttribution(c, taskID, args)
	if err != nil {
		if args.UploadID != "" && !actor.Confirmed {
			a.dropDocUpload(c.Owner, args.UploadID)
		}
		return nil, err
	}
	doc, rev, err := a.putActionDoc(ctx, c.Owner, actor, taskID, args.Path, kind, content, args.ExpectedRevision, &attribution, args.ExpectedVersion)
	if err != nil {
		if args.UploadID != "" && !actor.Confirmed && !errors.Is(err, errNeedsConfirm) {
			a.dropDocUpload(c.Owner, args.UploadID)
		}
		if errors.Is(err, errActionNotWritable) && actor.Kind == dossierActorSession {
			if session, ok := a.sessions.Get(actor.ID); ok && session.TaskID == taskID && session.TaskLane != "" {
				return nil, hintedError{code: "dossier_not_writable", hint: agenttext.T(a.agentLocaleOf(actor.ID), "dossier.member_path", agenttext.P{"lane": session.TaskLane, "prefix": agenttext.T(agenttext.ZH, "dossier.report_prefix", nil)})}
			}
		}
		return nil, err
	}
	if args.UploadID != "" && !actor.Confirmed {
		a.dropDocUpload(c.Owner, args.UploadID)
	}
	usage, err := a.dossierUsage(ctx, c.Owner, taskID)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"status": "written", "actionId": taskID, "doc": viewActionFile(doc), "dossierRevision": rev, "dossier": usage}
	warnings := append([]string(nil), doc.Warnings...)
	if len(doc.Warnings) > 0 {
		machine, err := a.docMachine(ctx, c, doc)
		if err != nil {
			return nil, err
		}
		if machine != nil {
			out["pathMachine"] = machine
			out["pathWarning"] = agenttext.T(a.agentLocaleOf(callerSessionOf(c)), "dossier.local_path.warning", agenttext.P{"id": machine.ID, "name": machine.Name})
		}
	}
	if usage.State == "near" || usage.State == "full" {
		warnings = append(warnings, "dossier_near_full")
	}
	if usage.EssentialBytes > usage.LimitBytes/2 {
		warnings = append(warnings, "dossier_essential_large")
	}
	if len(warnings) > 0 {
		out["warnings"] = warnings
	}
	return out, nil
}

func (a *App) mcpActionDocContent(c agentCredential, args putDocArgs) ([]byte, error) {
	switch {
	case args.UploadID != "" && args.Content == nil:
		return a.takeDocUpload(c.Owner, callerSessionOf(c), args.UploadID)
	case args.Content != nil && args.UploadID == "":
		return []byte(*args.Content), nil
	}
	return nil, errInvalidArguments
}

func uniqueDossierPaths(paths []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, path := range paths {
		if path == "" || seen[path] {
			continue
		}
		seen[path] = true
		out = append(out, path)
	}
	return out
}

func dossierFileListFacts(paths []string) []ext.DecisionApprovalFact {
	paths = uniqueDossierPaths(paths)
	if len(paths) == 0 {
		return nil
	}
	if len(paths) > 5 {
		return []ext.DecisionApprovalFact{{Code: approvalFactFileListMore, Params: map[string]string{
			"paths": strings.Join(paths[:5], "、"), "n": strconv.Itoa(len(paths)),
		}}}
	}
	return []ext.DecisionApprovalFact{{Code: approvalFactFileList, Params: map[string]string{"paths": strings.Join(paths, "、")}}}
}

func dossierOverwritesFinalFact(path string) ext.DecisionApprovalFact {
	return ext.DecisionApprovalFact{Code: "overwritesFinal", Params: map[string]string{"path": path}}
}

func (a *App) dossierChangeApprovalFace(ctx context.Context, t AgentTask, frozen frozenDossierChange) (string, agenttext.P, []ext.DecisionApprovalFact, error) {
	variant := "binding"
	params := agenttext.P{"action": trimLine(t.Title)}
	var facts []ext.DecisionApprovalFact
	if frozen.Update != nil {
		var finalizeOps []dossierOp
		var overwritePaths []string
		governanceChange := false
		for _, op := range frozen.Update.Ops {
			switch op.Op {
			case dossierOpFinalize:
				finalizeOps = append(finalizeOps, op)
			case dossierOpSetGoal:
				if t.GoalDocPath != "" {
					doc, found, err := a.dossier.GetDoc(ctx, t.Owner, t.ID, t.GoalDocPath, 0)
					if err != nil {
						return "", nil, nil, errors.New("request_unavailable")
					}
					if found && doc.FinalizedAt != nil && doc.SHA256 != digest.Bytes([]byte(op.Text)) {
						overwritePaths = append(overwritePaths, t.GoalDocPath)
					}
				}
			case "set_binding", "set_policy":
				governanceChange = true
			}
		}
		pendingFinalize := []string{}
		if len(finalizeOps) > 0 {
			targets, err := a.finalizeTargets(ctx, t.Owner, t.ID, finalizeOps)
			if err != nil {
				return "", nil, nil, err
			}
			for _, target := range targets {
				doc, found, err := a.dossier.GetDoc(ctx, t.Owner, t.ID, target.Path, 0)
				if err != nil {
					return "", nil, nil, errors.New("request_unavailable")
				}
				if !found {
					return "", nil, nil, errDocNotFound
				}
				if doc.FinalizedAt == nil {
					pendingFinalize = append(pendingFinalize, target.Path)
				}
			}
			pendingFinalize = uniqueDossierPaths(pendingFinalize)
		}
		overwritePaths = uniqueDossierPaths(overwritePaths)
		if len(pendingFinalize) > 0 {
			variant = "finalize"
			facts = append(facts, ext.DecisionApprovalFact{Code: "locksFiles", Params: map[string]string{"n": strconv.Itoa(len(pendingFinalize))}, Tone: "warn"})
			facts = append(facts, dossierFileListFacts(pendingFinalize)...)
			for _, path := range overwritePaths {
				facts = append(facts, dossierOverwritesFinalFact(path))
			}
		} else if len(overwritePaths) > 0 {
			variant = "doc"
			params["path"] = overwritePaths[0]
			for _, path := range overwritePaths {
				facts = append(facts, dossierOverwritesFinalFact(path))
			}
		} else if governanceChange {
			variant = "binding"
		} else {
			variant = "criterion_refs"
		}
	} else if frozen.Doc != nil {
		variant = "doc"
		params["path"] = frozen.Doc.Path
		doc, found, err := a.dossier.GetDoc(ctx, t.Owner, t.ID, frozen.Doc.Path, 0)
		if err != nil {
			return "", nil, nil, errors.New("request_unavailable")
		}
		overwrites := frozen.Doc.Content == nil
		if found && doc.FinalizedAt != nil && frozen.Doc.Content != nil {
			kind := frozen.Doc.Kind
			if kind == "" {
				kind = docKindOf(frozen.Doc.Path)
			}
			overwrites = doc.Kind != kind || !bytes.Equal(doc.Content, []byte(*frozen.Doc.Content))
		}
		if found && doc.FinalizedAt != nil && overwrites {
			facts = append(facts, dossierOverwritesFinalFact(frozen.Doc.Path))
		}
	} else if frozen.Binding == nil {
		variant = "criterion_refs"
	}
	return variant, params, facts, nil
}

func (a *App) requestDossierChangeApproval(ctx context.Context, c agentCredential, t AgentTask, id string, input consentInput,
	frozen frozenDossierChange, preview map[string]any) (any, error) {
	variant, params, facts, err := a.dossierChangeApprovalFace(ctx, t, frozen)
	if err != nil {
		return nil, err
	}
	payload := actionApprovalPayload{Kind: approvalDossierChange, Subject: t.Title, Variant: variant, Facts: facts}
	if frozen.Doc != nil {
		payload.UploadID = frozen.Doc.UploadID
	}
	question := approvalAsk(approvalDossierChange, payload.Variant, params)
	ap := actionApproval{Kind: approvalDossierChange, TaskID: t.ID, Payload: payload}
	return a.createConsent(ctx, c, id, input, ap, frozen, preview, question, "")
}

func (a *App) executeDossierChangeApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	frozen, err := decodeFrozenApproval[frozenDossierChange](ap)
	if err != nil {
		return approvalFailure(err)
	}
	caller := approvalCaller(d, ap)
	actor := a.dossierActorOf(caller)
	actor.Confirmed = true
	task, err := a.loadCodenameTask(ctx, d.Owner, frozen.TaskID)
	if err != nil {
		return approvalFailure(err)
	}
	if task.DossierRev != frozen.Revision {
		return approvalFailure(errors.New("preview_stale"))
	}
	if frozen.AllOf != nil {
		changed, err := a.milestoneCodesChanged(ctx, task, frozen.AllOf)
		if err != nil {
			return approvalFailure(a.dossierMCPError(err))
		}
		if changed {
			return actionApprovalOutcome{Status: "failed", Code: "preview_stale", Cause: "criteria_changed"}
		}
	}
	switch {
	case frozen.Doc != nil:
		content, readErr := a.mcpActionDocContent(caller, *frozen.Doc)
		if readErr != nil {
			return approvalFailure(readErr)
		}
		kind := frozen.Doc.Kind
		if kind == "" {
			kind = docKindOf(frozen.Doc.Path)
		}
		attribution, attributionErr := a.putDocAttribution(caller, task.ID, *frozen.Doc)
		if attributionErr != nil {
			return approvalFailure(attributionErr)
		}
		_, _, err = a.putActionDoc(ctx, d.Owner, actor, task.ID, frozen.Doc.Path, kind, content, frozen.Doc.ExpectedRevision, &attribution, frozen.Doc.ExpectedVersion)
	case frozen.Update != nil:
		expected := frozen.Revision
		if frozen.Update.ExpectedRevision != nil {
			expected = *frozen.Update.ExpectedRevision
		}
		_, err = a.updateActionDossier(ctx, d.Owner, actor, task.ID, expected, frozen.Update.Ops)
	case frozen.Binding != nil:
		_, _, err = a.changeActionBindingWithCriteria(ctx, d.Owner, actor, task.ID, frozen.Revision, *frozen.Binding, false, &frozen.Refs)
	case frozen.Removal != nil:
		_, _, err = a.removeActionCriterionRef(ctx, d.Owner, actor, task.ID, &frozen.Revision, *frozen.Removal)
	default:
		_, _, err = a.setActionCriterionRefs(ctx, d.Owner, actor, task.ID, frozen.Revision, frozen.Refs)
	}
	if errors.Is(err, errDossierConflict) {
		return actionApprovalOutcome{Status: "failed", Code: "preview_stale", Cause: "conflict"}
	}
	if err != nil {
		return approvalFailure(a.dossierMCPError(err))
	}
	return actionApprovalOutcome{Status: "applied", Receipt: map[string]string{"taskId": task.ID}}
}

func (a *App) reconcileDossierChangeApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[frozenDossierChange](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	t, err := a.loadCodenameTask(ctx, d.Owner, frozen.TaskID)
	if err != nil {
		return actionApprovalOutcome{}, false
	}
	if frozen.Update != nil {
		if t.DossierRev <= frozen.Revision {
			return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
		}
		var paths []string
		verifiedWrite := false
		for _, op := range frozen.Update.Ops {
			verifiedWrite = true
			switch op.Op {
			case dossierOpFinalize:
				paths = append(paths, op.Paths...)
			case dossierOpSetGoal:
				if t.GoalDocPath == "" {
					return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
				}
				doc, found, err := a.dossier.GetDoc(ctx, d.Owner, t.ID, t.GoalDocPath, 0)
				if err != nil {
					return actionApprovalOutcome{}, false
				}
				if !found || doc.SHA256 != digest.Bytes([]byte(op.Text)) {
					return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
				}
			default:
				return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
			}
		}
		if !verifiedWrite {
			return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
		}
		for _, path := range uniqueDossierPaths(paths) {
			doc, found, err := a.dossier.GetDoc(ctx, d.Owner, t.ID, path, 0)
			if err != nil {
				return actionApprovalOutcome{}, false
			}
			if !found || doc.FinalizedAt == nil {
				return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
			}
		}
		return actionApprovalOutcome{Status: "applied", Receipt: map[string]string{"taskId": t.ID}}, true
	}
	var equal bool
	if frozen.Doc != nil {
		caller := agentCredential{ID: ap.Payload.Initiator.ID, Owner: d.Owner}
		content, err := a.mcpActionDocContent(caller, *frozen.Doc)
		if err != nil {
			return approvalFailure(err), true
		}
		current, found, err := a.dossier.GetDoc(ctx, d.Owner, t.ID, frozen.Doc.Path, 0)
		if err != nil {
			return actionApprovalOutcome{}, false
		}
		equal = found && bytes.Equal(current.Content, content)
	} else {
		governance, err := governanceOf(t)
		if err != nil {
			return actionApprovalOutcome{}, false
		}
		equal = slices.Equal(governance.CriterionRefs, frozen.Refs) &&
			(frozen.Binding == nil || digest.JSON(governance.Binding) == digest.JSON(*frozen.Binding))
	}
	if equal {
		return actionApprovalOutcome{Status: "applied", Receipt: map[string]string{"taskId": t.ID}}, true
	}
	return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
}

// ── 启动 / 续接 / 换主持 ─────────────────────────────────────────────────────

const (
	approvalActionLaunch = "action_launch"
	approvalActionResume = "action_resume"
)

type startActionArgs struct {
	Tier string `json:"tier,omitempty"`
	dossierTarget
	MachineID    string `json:"machineId"`
	Workspace    string `json:"workspace"`
	Agent        string `json:"agent"`
	Model        string `json:"model"`
	Effort       string `json:"effort"`
	KeepPrevious bool   `json:"keepPrevious"`
	AskPrevious  *bool  `json:"askPrevious"`
}

type frozenActionStart struct {
	Params      actionStartParams `json:"params"`
	DossierRev  uint64            `json:"dossierRevision"`
	LaunchRev   uint64            `json:"launchRevision"`
	Defaults    actionDefaults    `json:"defaults"`
	AskPrevious bool              `json:"askPrevious"`
}

func (a *App) agentStartAction(ctx context.Context, c agentCredential, name string, raw json.RawMessage) (any, error) {
	input, err := a.consentToolInput(ctx, c, name, raw)
	if err != nil {
		return nil, err
	}
	kind := approvalActionResume
	if name == sessiontools.LaunchAction {
		kind = approvalActionLaunch
	}
	id, replay, err := a.lookupConsent(ctx, c, kind, input)
	if err != nil || replay != nil {
		return replay, err
	}
	var p startActionArgs
	if jsonx.DecodeStrict(input.Raw, &p) != nil {
		return nil, errInvalidArguments
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	actor := a.dossierActorOf(c)
	// 身份在预览阶段就核一遍（成员、前任主持不行），不让用户去确认一个注定失败的请求；确认时服务层还会再核。
	probe := actor
	probe.Confirmed = true
	if err := a.authorizeStart(t, probe); err != nil {
		return nil, err
	}
	mode := startModeOf(t)
	if (name == sessiontools.LaunchAction) != (mode == startModeLaunch) {
		return nil, errActionState
	}
	params := actionStartParams{
		TaskID: t.ID, Tier: p.Tier, MachineID: p.MachineID, Workspace: p.Workspace, Agent: p.Agent, Model: p.Model, Effort: p.Effort,
		KeepPrevious: p.KeepPrevious, By: handoffByAgent,
	}
	plan, err := a.planActionStart(ctx, c.Owner, actor, params)
	if err != nil {
		return nil, err
	}
	defaults, err := a.actionGrants.getDefaults(ctx, c.Owner)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	plan.executionParams.ExpectedMode, plan.executionParams.ExpectedMain = plan.Mode, t.MainSessionID
	frozen := frozenActionStart{
		Params: plan.executionParams, DossierRev: t.DossierRev, LaunchRev: t.LaunchRev, Defaults: defaults,
		AskPrevious: p.AskPrevious == nil || *p.AskPrevious,
	}
	machines := []string{frozen.Params.MachineID}
	if previous, ok := a.sessions.Get(t.MainSessionID); ok && plan.Mode == startModeHandover {
		machines = append(machines, previous.MachineID)
	}
	payload := actionApprovalPayload{Kind: kind, Subject: t.Title, Variant: plan.Mode, MachineIDs: machines}
	variant := plan.Mode
	if kind == approvalActionLaunch {
		variant = ""
	}
	ap := actionApproval{TaskID: t.ID, Kind: kind, Payload: payload}
	return a.createConsent(ctx, c, id, input, ap, frozen, plan, approvalAsk(kind, variant, agenttext.P{"action": trimLine(t.Title)}), plan.MachineName)
}

func (a *App) executeActionStartApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[frozenActionStart](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	t, err := a.loadCodenameTask(ctx, d.Owner, frozen.Params.TaskID)
	if err != nil {
		return approvalFailure(err), true
	}
	defaults, err := a.actionGrants.getDefaults(ctx, d.Owner)
	if err != nil {
		return approvalFailure(errors.New("storage_unavailable")), true
	}
	if t.MainSessionID != frozen.Params.ExpectedMain || t.DossierRev != frozen.DossierRev ||
		t.LaunchRev != frozen.LaunchRev || defaults.Revision != frozen.Defaults.Revision {
		return approvalFailure(errors.New("preview_stale")), true
	}
	actor := a.dossierActorOf(approvalCaller(d, ap))
	actor.Confirmed = true
	ctx = context.WithValue(withDispatchResolved(ctx), approvalDefaultsKey{}, frozen.Defaults)
	params := frozen.Params
	params.Key, params.By = d.ID, handoffByAgent
	var out map[string]any
	if params.ExpectedMode == startModeHandover {
		out, err = a.requestActionHandover(ctx, d.Owner, actor, params, frozen.AskPrevious)
	} else {
		out, err = a.executeActionStart(ctx, d.Owner, actor, params)
	}
	if err != nil {
		return approvalFailure(err), true
	}
	status, _ := out["status"].(string)
	if status == "dispatch_unconfirmed" {
		return actionApprovalOutcome{}, false
	}
	switch status {
	case "started", "asked", "resuming":
		receipt := map[string]string{"taskId": params.TaskID}
		for _, field := range []string{"sessionId", "requestId"} {
			if value, ok := out[field].(string); ok && value != "" {
				receipt[field] = value
			}
		}
		return actionApprovalOutcome{Status: "started", SessionID: receipt["sessionId"], Receipt: receipt}, true
	}
	return approvalFailure(errors.New("request_unavailable")), true
}

func (a *App) reconcileActionStartApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[frozenActionStart](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	t, err := a.loadCodenameTask(ctx, d.Owner, frozen.Params.TaskID)
	if err != nil {
		return actionApprovalOutcome{}, false
	}
	if frozen.Params.ExpectedMode == startModeHandover {
		requests, err := a.handoffRequests.list(ctx, d.Owner, t.ID)
		if err != nil {
			return actionApprovalOutcome{}, false
		}
		for _, request := range requests {
			if request.Spec.Target != nil && request.Spec.Target.Key == d.ID {
				return actionApprovalOutcome{Status: "started", Receipt: map[string]string{"taskId": t.ID, "requestId": request.ID}}, true
			}
		}
	}
	planned := sessionCommandSessionID(d.Owner, "action-start:"+t.ID+":"+d.ID)
	if frozen.Params.ExpectedMode == startModeContinue {
		planned = frozen.Params.ExpectedMain
	}
	if t.MainSessionID == planned {
		if _, running := a.sessionRowState(ctx, planned); running {
			return actionApprovalOutcome{Status: "started", SessionID: planned, Receipt: map[string]string{"taskId": t.ID, "sessionId": planned}}, true
		}
	}
	return actionApprovalOutcome{}, false
}

// ── 收编 ────────────────────────────────────────────────────────────────────

const approvalActionAdopt = "action_adopt"

type frozenActionAdopt struct {
	TaskID   string      `json:"taskId"`
	Items    []adoptItem `json:"items"`
	Snapshot string      `json:"snapshot"`
	Sessions string      `json:"sessions"`
	// Members：发卡时目标会话的成员会话（排序后）；执行前重算比对，有新成员加入就不收编。
	Members []string `json:"members,omitempty"`
}

func (a *App) adoptTargetMembers(taskID string) []string {
	members := []string{}
	for _, s := range a.taskSessions(taskID) {
		members = append(members, s.ID)
	}
	slices.Sort(members)
	return members
}

func (a *App) agentAdoptMembers(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	input, err := a.consentToolInput(ctx, c, sessiontools.AdoptActionMembers, raw)
	if err != nil {
		return nil, err
	}
	id, replay, err := a.lookupConsent(ctx, c, approvalActionAdopt, input)
	if err != nil || replay != nil {
		return replay, err
	}
	var p struct {
		dossierTarget
		Items []adoptItem `json:"items"`
	}
	if jsonx.DecodeStrict(input.Raw, &p) != nil {
		return nil, errInvalidArguments
	}
	if len(p.Items) == 0 {
		return nil, errAdoptItemsRequired
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	plan, err := a.previewAdoptMembers(ctx, c.Owner, a.dossierActorOf(c), t.ID, p.Items)
	if err != nil {
		return nil, err
	}
	affected := a.adoptAffectedSessions(plan)
	machines := make([]string, 0, len(affected))
	for _, member := range affected {
		if !a.agentMachineAllowed(c, member.MachineID) {
			return nil, errMachineDenied
		}
		machines = append(machines, member.MachineID)
	}
	frozen := frozenActionAdopt{TaskID: t.ID, Items: p.Items, Snapshot: adoptSnapshotOf(plan.Items), Sessions: approvalSessionBasis(affected), Members: a.adoptTargetMembers(t.ID)}
	ap := actionApproval{TaskID: t.ID, Kind: approvalActionAdopt, Payload: actionApprovalPayload{
		Kind: approvalActionAdopt, Subject: t.Title, MachineIDs: machines,
	}}
	preview := map[string]any{"codename": t.Codename, "items": plan.Items}
	return a.createConsent(ctx, c, id, input, ap, frozen, preview, approvalAsk(approvalActionAdopt, "", agenttext.P{"action": trimLine(t.Title)}), "")
}

func (a *App) adoptAffectedSessions(plan adoptPlan) []Session {
	var sessions []Session
	for _, item := range plan.plans {
		sessions = append(sessions, item.sess)
		if item.old != nil {
			sessions = append(sessions, a.taskSessions(item.old.ID)...)
		}
	}
	return sessions
}

func (a *App) executeActionAdoptApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	frozen, err := decodeFrozenApproval[frozenActionAdopt](ap)
	if err != nil {
		return approvalFailure(err)
	}
	actor := a.dossierActorOf(approvalCaller(d, ap))
	actor.Confirmed = true
	current, err := a.previewAdoptMembers(ctx, d.Owner, actor, frozen.TaskID, frozen.Items)
	if err != nil || adoptSnapshotOf(current.Items) != frozen.Snapshot ||
		approvalSessionBasis(a.adoptAffectedSessions(current)) != frozen.Sessions {
		return approvalFailure(errors.New("preview_stale"))
	}
	if frozen.Members != nil && !slices.Equal(a.adoptTargetMembers(frozen.TaskID), frozen.Members) {
		return actionApprovalOutcome{Status: "failed", Code: "preview_stale", Cause: "members_changed"}
	}
	if _, err := a.adoptActionMembers(ctx, d.Owner, actor, frozen.TaskID, frozen.Items); err != nil {
		return approvalFailure(err)
	}
	return actionApprovalOutcome{Status: "applied", Receipt: map[string]string{"taskId": frozen.TaskID}}
}

func (a *App) reconcileActionAdoptApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[frozenActionAdopt](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	for _, item := range frozen.Items {
		s, found := a.sessions.Get(item.SessionID)
		if !found || s.TaskID != frozen.TaskID || s.TaskLane != item.LaneKey {
			return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
		}
	}
	return actionApprovalOutcome{Status: "applied", Receipt: map[string]string{"taskId": frozen.TaskID}}, true
}

// ── 大文件上传（会话内本地 MCP 的 localPath）─────────────────────────────────

const (
	docUploadMaxBytes   = 8 << 20
	docUploadMaxPerUser = 4

	docUploadTTL = 15 * time.Minute
	// DocUploadChunkBytes 是 daemon 每块原始字节数（base64 后约 256 KB，低于单次调用上限）。
	docUploadChunkBytes = 192 << 10
)

// docUploadGlobalMax：全机暂存的声明总量上限（所有账号合计）。多开账号不能线性堆内存（var 只为让测试能改小）。
var docUploadGlobalMax = 256 << 20

type docUpload struct {
	owner, session string
	total          int // 块数
	next           int
	size           int
	sha            string
	buf            bytes.Buffer
	ready          bool
	expires        time.Time
}

func (a *App) docUploadKey(owner, id string) string { return owner + "\x00" + id }

// dossierUploadChunk 收 daemon 替会话内智能体上传的一块（内部方法，不是工具）。块必须按序到；最后一块到齐后核对 sha256，通过才算就绪。
func (a *App) dossierUploadChunk(owner, sessionID string, raw json.RawMessage) (any, error) {
	var p struct {
		UploadID string `json:"uploadId"`
		Index    int    `json:"index"`
		Total    int    `json:"total"`
		Size     int    `json:"size"`
		SHA256   string `json:"sha256"`
		Data     string `json:"data"`
	}
	if jsonx.DecodeStrictMax(raw, &p, 300<<10) != nil || p.UploadID == "" || len(p.UploadID) > 64 || p.Total < 1 || p.Index < 0 || p.Index >= p.Total ||
		p.Size < 1 || p.Size > docUploadMaxBytes || p.Total > docUploadMaxBytes/(docUploadChunkBytes/2)+1 || len(p.SHA256) != 64 {
		return nil, errInvalidArguments
	}
	data, err := base64.StdEncoding.DecodeString(p.Data)
	if err != nil || len(data) == 0 || len(data) > docUploadChunkBytes {
		return nil, errInvalidArguments
	}
	now := time.Now()
	key := a.docUploadKey(owner, p.UploadID)
	a.docUploadMu.Lock()
	defer a.docUploadMu.Unlock()
	if a.docUploads == nil {
		a.docUploads = map[string]*docUpload{}
	}
	mine, held := 0, 0
	for k, u := range a.docUploads {
		if now.After(u.expires) {
			delete(a.docUploads, k)
			continue
		}
		held += u.size
		if u.owner == owner {
			mine++
		}
	}
	u := a.docUploads[key]
	if u == nil {
		if p.Index != 0 || mine >= docUploadMaxPerUser || held+p.Size > docUploadGlobalMax {
			return nil, errors.New("upload_unavailable")
		}
		u = &docUpload{owner: owner, session: sessionID, total: p.Total, size: p.Size, sha: strings.ToLower(p.SHA256)}
		u.buf.Grow(p.Size) // 声明的大小已核 ≤ 8 MB：一次分配到位，不随块数倍增
		a.docUploads[key] = u
	}
	if u.session != sessionID || u.total != p.Total || u.size != p.Size || u.sha != strings.ToLower(p.SHA256) || p.Index != u.next || u.ready {
		return nil, errors.New("upload_out_of_order")
	}
	if u.buf.Len()+len(data) > u.size {
		delete(a.docUploads, key)
		return nil, errInvalidArguments
	}
	u.buf.Write(data)
	u.next++
	u.expires = now.Add(docUploadTTL)
	if u.next == u.total {
		sum := sha256.Sum256(u.buf.Bytes())
		if u.buf.Len() != u.size || hex.EncodeToString(sum[:]) != u.sha {
			delete(a.docUploads, key)
			return nil, errors.New("upload_integrity_failed")
		}
		u.ready = true
	}
	return map[string]any{"uploadId": p.UploadID, "received": u.next, "total": u.total, "ready": u.ready}, nil
}

// takeDocUpload 取走一份就绪的上传内容（必须是同一个会话传的）。写入成功前不删，预览 → 确认之间还要用。
func (a *App) takeDocUpload(owner, sessionID, id string) ([]byte, error) {
	a.docUploadMu.Lock()
	defer a.docUploadMu.Unlock()
	u := a.docUploads[a.docUploadKey(owner, id)]
	if u == nil || !u.ready || u.session != sessionID || time.Now().After(u.expires) {
		return nil, hintedError{code: "upload_expired", hint: "上传的内容已过期或不属于这个对话，请重新用 localPath 上传。"}
	}
	return append([]byte(nil), u.buf.Bytes()...), nil
}

func (a *App) dropDocUpload(owner, id string) {
	a.docUploadMu.Lock()
	delete(a.docUploads, a.docUploadKey(owner, id))
	a.docUploadMu.Unlock()
}

func (a *App) pinDocUpload(owner, id string, expires time.Time) {
	a.docUploadMu.Lock()
	defer a.docUploadMu.Unlock()
	if upload := a.docUploads[a.docUploadKey(owner, id)]; upload != nil && upload.expires.Before(expires) {
		upload.expires = expires
	}
}

// ── start_session 的 lane ──────────────────────────────────────────────

func laneRequiresCodename() error {
	return hintedError{code: "lane_requires_codename_action", hint: "`lane` 字段只给「带代号的会话」的主持用：你得是那个会话此刻的主持的对话。成员、普通对话、远程凭据都不能用；不带 `lane` 字段照常派成员即可。"}
}

func validLaneKey(lane string) bool {
	if lane == "" || len(lane) > 64 {
		return false
	}
	for _, r := range lane {
		if unicode.IsControl(r) {
			return false
		}
	}
	return scanDossierText(lane) == nil
}

// laneTaskFor：lane 派发只给代号行动的此刻主对话。返回那条行动的编号。
func (a *App) laneTaskFor(owner, bySession, lane string) (string, error) {
	if !validLaneKey(lane) {
		return "", errInvalidArguments
	}
	if bySession == "" {
		return "", laneRequiresCodename()
	}
	s, ok := a.sessions.Get(bySession)
	if !ok || !a.ownsMachine(owner, s.MachineID) {
		return "", laneRequiresCodename()
	}
	t, ok := a.taskOf(s.TaskID)
	if !ok || t.Owner != owner || t.Codename == "" || t.EndedAt != nil || taskRoleOf(t, s) != taskRoleMain {
		return "", laneRequiresCodename()
	}
	return t.ID, nil
}

// checkStartLane 在预览阶段先核 lane，不让用户去确认一个注定失败的派发。
func (a *App) checkStartLane(ctx context.Context, c agentCredential, p *sessionToolArgs) error {
	t, inAction, err := a.startCaller(ctx, c)
	if err != nil {
		return err
	}
	if !inAction || t.Codename == "" {
		if p.Lane != "" {
			_, err = a.laneTaskFor(c.Owner, callerSessionOf(c), p.Lane)
		}
		return err
	}
	if p.Key != "" && a.sessionCommands.finished(ctx, c.Owner, grantedStartKey(callerSessionOf(c), p.Key)) {
		return nil
	}
	lane, _, err := a.validateLaneDispatch(ctx, t, strings.TrimSpace(p.Lane), p.OverrideReason)
	if err == nil && p.Lane != "" && lane.Contract != nil {
		if len(p.PreloadTools) == 0 {
			p.PreloadTools = append([]string(nil), lane.Contract.PreloadTools...)
		}
		p.LaneSnapshot = &laneStartSnapshot{BriefPath: lane.BriefDoc, BriefVersion: lane.Contract.BriefVersion, DeclarationSHA: laneDeclarationSHA(lane)}
	}
	return err
}

type lockTarget struct {
	Path    string `json:"path"`
	Version int    `json:"version"`
	Size    int    `json:"size"`
}

// finalizeTargets 列出 finalize 要锁住的文件和此刻的版本，让用户看准要定稿什么（而不是只听智能体转述）。
// 文件不存在直接报 doc_not_found。
func (a *App) finalizeTargets(ctx context.Context, owner, taskID string, ops []dossierOp) ([]lockTarget, error) {
	out := []lockTarget{}
	for _, op := range ops {
		if op.Op != dossierOpFinalize {
			continue
		}
		for _, path := range op.Paths {
			doc, ok, err := a.dossier.GetDoc(ctx, owner, taskID, path, 0)
			if err != nil {
				return nil, errors.New("request_unavailable")
			}
			if !ok {
				return nil, errDocNotFound
			}
			out = append(out, lockTarget{Path: doc.Path, Version: doc.Version, Size: doc.Size})
		}
	}
	return out, nil
}

// ── 行动概览：达成条件与「等你处理」（W3）──────────────────────────────────

func (a *App) agentOverviewTool(ctx context.Context, c agentCredential, name string, raw json.RawMessage) (any, error) {
	owner := c.Owner
	actor := a.dossierActorOf(c)
	switch name {
	case sessiontools.UpdateActionCriteriaStatus:
		var p struct {
			dossierTarget
			Items          []criteriaStatusItem `json:"items"`
			IdempotencyKey string               `json:"idempotencyKey"`
		}
		if jsonx.DecodeStrictMax(raw, &p, dossierArgMaxBytes) != nil {
			return nil, errInvalidArguments
		}
		t, err := a.resolveDossierTask(ctx, owner, p.dossierTarget)
		if err != nil {
			return nil, err
		}
		res, err := a.updateCriteriaStatus(ctx, owner, actor, t.ID, p.Items, p.IdempotencyKey)
		if err != nil {
			return nil, err
		}
		a.broadcastFleet()
		out := map[string]any{"status": "updated", "actionId": t.ID, "items": res.Items, "criteriaRev": res.CriteriaRev, "dossierRevision": res.Revision}
		if res.Replayed {
			out["status"], out["replayed"] = "already_applied", true
		}
		if len(res.Next) > 0 {
			out["next"] = res.Next
		}
		return out, nil
	case sessiontools.ProposeActionCriteriaChange:
		var p struct {
			dossierTarget
			Changes        []proposalChangeIn `json:"changes"`
			Reason         string             `json:"reason"`
			IdempotencyKey string             `json:"idempotencyKey"`
		}
		if jsonx.DecodeStrictMax(raw, &p, dossierArgMaxBytes) != nil {
			return nil, errInvalidArguments
		}
		t, err := a.resolveDossierTask(ctx, owner, p.dossierTarget)
		if err != nil {
			return nil, err
		}
		res, err := a.proposeCriteriaChange(ctx, owner, actor, t.ID, p.Changes, p.Reason, p.IdempotencyKey)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"status": "proposed", "actionId": t.ID, "decisionId": res.Proposal.ID, "expiresAt": res.Proposal.ExpiresAt,
			"changes": proposalItems(res.Proposal), "criteriaRev": res.Proposal.CriteriaRevAt,
			"next": agenttext.T(agenttext.ZH, "runtime.dossier.criteria_pending_decision", nil)}
		if res.Replayed {
			out["status"], out["replayed"] = "already_proposed", true
		}
		return out, nil
	case sessiontools.ListActionTodos:
		var p struct {
			dossierTarget
			Who   string `json:"who"`
			State string `json:"state"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil {
			return nil, errInvalidArguments
		}
		if p.Who == "" {
			p.Who = "user"
		}
		if p.State == "" {
			p.State = "open"
		}
		if (p.Who != "user" && p.Who != "host" && p.Who != "all") || (p.State != "open" && p.State != "done" && p.State != "dropped" && p.State != "all") {
			return nil, errInvalidArguments
		}
		t, err := a.resolveDossierTask(ctx, owner, p.dossierTarget)
		if err != nil {
			return nil, err
		}
		views, err := a.todoViews(ctx, owner, t.ID, nil)
		if err != nil {
			return nil, err
		}
		counts := map[string]map[string]int{
			"user": {"open": 0, "done": 0, "dropped": 0},
			"host": {"open": 0, "done": 0, "dropped": 0},
		}
		filtered := views[:0]
		for _, td := range views {
			if byState := counts[td.Who]; byState != nil {
				if _, known := byState[td.State]; known {
					byState[td.State]++
				}
			}
			if (p.Who == "all" || td.Who == p.Who) && (p.State == "all" || td.State == p.State) {
				filtered = append(filtered, td)
			}
		}
		out := map[string]any{"actionId": t.ID, "filter": map[string]string{"who": p.Who, "state": p.State}, "todos": filtered, "counts": counts}
		if len(filtered) == 0 {
			if hint := actionTodoEmptyHint(a.agentLocaleOf(callerSessionOf(c)), counts, p.Who, p.State); hint != "" {
				out["hint"] = hint
			}
		}
		return out, nil
	case sessiontools.SetActionTodoState:
		var p struct {
			dossierTarget
			TodoID          int64  `json:"todoId"`
			State           string `json:"state"`
			ExpectedVersion int    `json:"expectedVersion"`
			IdempotencyKey  string `json:"idempotencyKey"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil || p.TodoID <= 0 {
			return nil, errInvalidArguments
		}
		t, err := a.resolveDossierTask(ctx, owner, p.dossierTarget)
		if err != nil {
			return nil, err
		}
		res, err := a.setTodoState(ctx, owner, actor, t.ID, p.TodoID, p.State, p.ExpectedVersion, p.IdempotencyKey)
		if err != nil {
			return nil, err
		}
		a.broadcastFleet()
		return map[string]any{"status": map[bool]string{true: "updated", false: "unchanged"}[res.Changed], "actionId": t.ID, "todo": res.Todo, "replayed": res.Replayed}, nil
	case sessiontools.ReplyActionTodo:
		var p struct {
			dossierTarget
			TodoID         int64  `json:"todoId"`
			Text           string `json:"text"`
			IdempotencyKey string `json:"idempotencyKey"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil || p.TodoID <= 0 {
			return nil, errInvalidArguments
		}
		t, err := a.resolveDossierTask(ctx, owner, p.dossierTarget)
		if err != nil {
			return nil, err
		}
		res, err := a.replyTodo(ctx, owner, actor, t.ID, p.TodoID, p.Text, p.IdempotencyKey)
		if err != nil {
			return nil, err
		}
		a.broadcastFleet()
		return map[string]any{"status": "sent", "actionId": t.ID, "reply": res.Reply, "delivery": res.Reply.Delivery, "replayed": res.Replayed}, nil
	}
	return nil, errors.New("unknown_tool")
}

// todoViews 取待办加上用户对它们的回复（网页档案与 list_action_todos 共用）。
func actionTodoEmptyHint(loc agenttext.Locale, counts map[string]map[string]int, who, state string) string {
	for _, otherState := range []string{"open", "done", "dropped"} {
		for _, otherWho := range []string{"host", "user"} {
			n := counts[otherWho][otherState]
			if n == 0 {
				continue
			}
			return agenttext.T(loc, "action.todos.empty_filter", agenttext.P{
				"who":        agenttext.T(loc, "action.todos.who_"+who, nil),
				"state":      agenttext.T(loc, "action.todos.state_"+state, nil),
				"otherWho":   agenttext.T(loc, "action.todos.who_"+otherWho, nil),
				"otherState": agenttext.T(loc, "action.todos.state_"+otherState, nil),
				"n":          n, "w": otherWho, "s": otherState,
			})
		}
	}
	return ""
}

func (a *App) todoViews(ctx context.Context, owner, taskID string, keep func(ActionTodo) bool) ([]actionTodoView, error) {
	todos, err := a.dossier.ListTodos(ctx, owner, taskID, false)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	replies, err := a.dossier.ListTodoReplies(ctx, owner, taskID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	todos = presentTodos(todos)
	if keep != nil {
		kept := todos[:0:0]
		for _, td := range todos {
			if keep(td) {
				kept = append(kept, td)
			}
		}
		todos = kept
	}
	return groupTodoReplies(todos, replies), nil
}

func groupTodoReplies(todos []ActionTodo, replies []ActionTodoReply) []actionTodoView {
	out := make([]actionTodoView, 0, len(todos))
	for _, td := range todos {
		v := actionTodoView{ActionTodo: td, Replies: []ActionTodoReply{}}
		for _, r := range replies {
			if r.TodoID == td.ID {
				v.Replies = append(v.Replies, r)
			}
		}
		out = append(out, v)
	}
	return out
}

func (a *App) agentFindAction(ctx context.Context, c agentCredential, owner string, raw json.RawMessage) (any, error) {
	var p struct {
		Query *string `json:"query"`
		Kind  string  `json:"kind,omitempty"`
		Limit *int    `json:"limit,omitempty"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errInvalidArguments
	}
	query := ""
	if p.Query != nil {
		query = strings.TrimSpace(*p.Query)
	}
	kind, err := actionKindArgument(raw, p.Kind, "codename")
	if err != nil {
		return nil, err
	}
	if p.Limit != nil && (*p.Limit < 1 || *p.Limit > 30) {
		return nil, errInvalidArguments
	}
	if query == "" {
		if kind != "codename" {
			return nil, errInvalidArguments
		}
		limit := 10
		if p.Limit != nil {
			limit = *p.Limit
		}
		recent, err := a.findRecentActions(ctx, owner, c, limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{"actions": recent}, nil
	}
	var list []actionHeadView
	if len(c.Machines) == 0 {
		list, err = a.findAction(ctx, owner, query, kind)
	} else {
		list, err = a.findActionForActor(ctx, owner, a.dossierActorOf(c), query, kind)
	}
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []actionHeadView{}
	}
	return map[string]any{"actions": list}, nil
}

// findActionRecentView is one recent action row for kite_find_action without a query.
type findActionRecentView struct {
	ID       string     `json:"id"`
	Codename string     `json:"codename"`
	State    string     `json:"state"`
	EndedAt  *time.Time `json:"endedAt"`
}

// findRecentActions lists recent codename actions (in progress and ended, not
// deleted) in creation order for the empty-query branch. Machine-scoped
// credentials keep the same visibility filter as findActionForActor; filtering
// never backfills past limit.
func (a *App) findRecentActions(ctx context.Context, owner string, c agentCredential, limit int) ([]findActionRecentView, error) {
	if a.tasks == nil {
		return nil, errors.New("request_unavailable")
	}
	tasks, err := a.tasks.ListTasksByKind(ctx, owner, "codename", limit)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	restricted := c.App == nil && (len(c.Machines) > 0 || c.MachineMode == machineModeExhausted)
	var actor dossierActor
	if restricted {
		actor = a.dossierActorOf(c)
	}
	out := make([]findActionRecentView, 0, len(tasks))
	for _, task := range tasks {
		if task.Owner != owner || task.DeletedAt != nil || restricted && !actionVisibleToActor(a, actor, task) {
			continue
		}
		out = append(out, findActionRecentView{ID: task.ID, Codename: task.Codename, State: task.codenameState(), EndedAt: task.EndedAt})
	}
	return out, nil
}

func actionVisibleToActor(a *App, actor dossierActor, task AgentTask) bool {
	if actor.Kind != dossierActorCredential || actor.MachineOK == nil {
		return true
	}
	main, found := a.sessions.Get(task.MainSessionID)
	if !task.hasCodename() {
		return found && main.MachineID != "" && actor.MachineOK(main.MachineID)
	}
	return !found || main.MachineID == "" || actor.MachineOK(main.MachineID)
}
