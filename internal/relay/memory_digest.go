package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/tokcount"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

// ── 记忆智能体─────────────────────────────────────────────
//
// 🔴 **整理记忆是一次 headless 短任务**，三个「不是」写死在这里：
//
//   不是 PTY 会话 —— 这条链上没有人会回答审批，交互档配无人值守必然卡死（实际设备验证）；
//   不是一场行动     —— 不进行动列表、不产生工单、没有计划节点、不占执行名额；
//   不是领队调用     —— 领队是给「把一件事拆开派出去」用的，整理记忆没有可拆的东西。
//
// 判据仍是那一条：这一轮结束之后，还有没有人会回来看一眼。定期提炼没有（headless）；
// 用户自己开的那个治理会话有（PTY，走既有会话链路，不在本文件）。
//
// 🔴 它跑在**用户自己的机器上**。理由不是隐私偏好，是架构：云鸢所有模型调用都走用户订阅、
// relay 不持模型凭据；提炼跑在 relay 侧等于改产品形态。

// HeadlessKindDigest 让这次调用在「一次性调用」那一页上认得出来，
// 也让停止的作用域与领队 / 执行体分得开。
const HeadlessKindDigest = ext.HeadlessKindDigest

// memoryDigestVersion 是提炼逻辑的版本。**改了提炼规则就把它 +1**：
// 存量归档会自动重新入队（digest_version < 当前版本），不必清表。
//
// 2 =：这一版提炼**第一次读得到归档正文**（此前只喂标题）。
// 上一版按标题提出来的那些结论证据面完全不同，存量该重来一遍。
//
// 3 =：喂进去的**正文本身变干净了**。
// codex 的两类注入（AGENTS.md 全文、审批评估里重复的 transcript）此前既进标题也进正文，
// 而它们占存量 user 消息的九成——按那份正文提出来的称呼与习惯，证据面同样不可信。
// 存量回洗（/admin/archives/rescrub）洗的是对象里的字节，这里 +1 让它们重新入队再提一遍：
// 两件事要一起做，只洗不重提等于洗了个寂寞。
//
// 4 =：喂给提炼的正文**这一次是真的干净了**。
// 把注入拦在了建档那一刻，但存量归档里它们还躺着；这一版改在**读的时候跳过**
// （jsonlToCleanTranscript），于是存量与新档一起干净——不必回洗对象存储里的字节。
// 上一轮按脏正文提出来的称呼与习惯证据面不可信，+1 让它们重来一遍。
const memoryDigestVersion = 4

const (
	// 一次跑多少条归档。上界不是性能考虑，是成本考虑——烧的是用户自己的额度。
	memoryDigestBatchSize = 25
	// 一条归档最多被试几次。失败不写 digested_at（下轮自然重来），
	// 但一条毒药归档会被无限重试——旧回调队列与审计转发都踩过这个坑。
	memoryDigestMaxAttempts = 3
	memoryDigestTimeout     = 4 * time.Minute
	memoryPairingMinSamples = 2
	memoryPortraitMaxRunes  = 200
)

// archiveDigestQueue 是归档的提炼队列。
// ArchiveRepo 没实现它（内存兜底）时提炼如实回「这个部署没有归档库」，而不是假装跑过。
type archiveDigestQueue interface {
	ListPendingDigest(ctx context.Context, accountID string, version, limit int) ([]SessionArchive, error)
	MarkDigested(ctx context.Context, ids []string, version int) error
	MarkDigestFailed(ctx context.Context, id string) error
}

var errMemoryDigestUnavailable = errors.New("memory digest queue unavailable")

var errTeamWorkspaceMissing = errors.New("team_workspace_missing")

func (a *App) teamMemoryDigestTarget(ctx context.Context, owner string) (machineID, agent, model, effort string, err error) {
	machineID, effective, err := a.teamMemoryDigestSelection(ctx, owner)
	return machineID, teamDispatchAgent, effective.Model, effective.Effort, err
}

func (a *App) teamMemoryDigestSelection(ctx context.Context, owner string) (string, dispatchEffective, error) {
	workspace, err := a.teamPolicy().TeamDigestWorkspace(ctx, owner)
	if err != nil {
		return "", dispatchEffective{}, errors.New("request_unavailable")
	}
	if workspace.ID == "" || workspace.State == "released" {
		return "", dispatchEffective{}, errTeamWorkspaceMissing
	}
	effective, err := a.teamPolicy().ResolveTeamDispatch(ctx, owner, dispatchRequest{Tier: tierChore, Scene: "unattended"})
	if err != nil && (err.Error() == errTierNotConfigured || err.Error() == errTierNotFound) {
		effective, err = a.teamPolicy().ResolveTeamDispatch(ctx, owner, dispatchRequest{Scene: "unattended"})
	}
	return workspace.MachineID, effective, err
}

// errMemoryDigestRunning：已经有一轮在跑，这一次不该再起一轮。
var errMemoryDigestRunning = errors.New("memory digest already running")

// errMemoryDigestNoSubjects：指名要提的那几条归档一条都不在了（删了、或不是这个账号的）。
// 与「整批但队列是空的」不是一回事：那种情况是正常跑完一轮、没什么可提；
// 这种情况是用户明确点了某一条，而那一条给不出来——要如实回，不能假装跑过。
var errMemoryDigestNoSubjects = errors.New("no archives to digest")

// memoryDigestStaleAfter 是「正在整理」那把锁的自解时限。
//
// 🔴 锁必须能自己过期：整理跑在用户机器上，relay 进程重启、被杀、断电都可能让它
// 没机会清锁。不设自解的话，一次崩溃就把这个账号的整理**永久锁死**，
// 而界面还一直显示「正在整理」——那比重复整理更难被发现。
// 取「一轮该跑的最长时间 + 1 分钟」：正常那一轮绝不会被误判成陈旧。
const memoryDigestStaleAfter = memoryDigestTimeout + time.Minute

// memoryDigestActive 判断此刻是不是真的有一轮在跑（陈旧的锁不算）。
func memoryDigestActive(settings MemorySettings, now time.Time) bool {
	return settings.DigestStartedAt != nil &&
		now.UTC().Sub(*settings.DigestStartedAt) < memoryDigestStaleAfter
}

// normalizeMemoryDigestState 把陈旧的「正在整理」抹掉再交给界面：
// 界面只认「有没有值」，判断陈旧这件事不该在两处各写一遍。
func normalizeMemoryDigestState(settings *MemorySettings, now time.Time) {
	if settings.DigestStartedAt != nil && !memoryDigestActive(*settings, now) {
		settings.DigestStartedAt = nil
	}
}

// ── 模型要交回来的形状──────────────────────────────────────────
//
// 🔴 每一项都写死输出形状，不许模型自由发挥。收到不合形状的一律拒收。

type digestProposal struct {
	Aliases       []digestAlias        `json:"aliases"`
	Habits        []digestHabit        `json:"habits"`
	TeamProposals []digestTeamProposal `json:"teamProposals,omitempty"`
}

type digestTeamProposal = ext.DigestTeamProposal

type digestAlias struct {
	Library MemoryLibrary `json:"library,omitempty"`
	// Alias 是**一个词**，不是一句话。
	Alias string `json:"alias"`
	// ProjectHint 是这个词指的项目（显示名或 remote），由 relay 侧解析成 projectId。
	ProjectHint string `json:"projectHint"`
	// EvidenceArchiveID 是它出现在哪条归档里。判据：这个词必须在那条归档的原话里出现过。
	EvidenceArchiveID string `json:"evidenceArchiveId"`
	// EvidenceQuote 是**它在那条归档里看到的原话**。
	//
	// 🔴 此前这条判据查的是**标题**——而用户原话在正文里，不在标题里。判据本身是对的，
	// 查的地方不对：模型只能从标题里捞词、捞到的词还要再回标题里验一次，
	// 「称呼」这一类因此几乎不可能产出。判据不松，只是改成回**正文**里查这句原话。
	EvidenceQuote string `json:"evidenceQuote"`
}

type digestHabit struct {
	Library MemoryLibrary `json:"library,omitempty"`
	Content string        `json:"content"`
	// EvidenceArchiveIDs 是依据。给不出依据就不产出——这条是硬的。
	EvidenceArchiveIDs []string `json:"evidenceArchiveIds"`
}

const memoryDigestSchema = `{
  "type": "object",
  "properties": {
    "aliases": {
      "type": "array", "maxItems": 20,
      "items": {
        "type": "object",
        "properties": {
          "alias": {"type": "string"},
          "library": {"type":"object","properties":{"purpose":{"type":"string"},"title":{"type":"string"},"folder":{"type":"string"},"scene":{"type":"string"},"kind":{"enum":["note","project","workspace"]},"tags":{"type":"array","items":{"type":"string"}}},"required":["folder","scene","kind"],"additionalProperties":false},
          "projectHint": {"type": "string"},
          "evidenceArchiveId": {"type": "string"},
          "evidenceQuote": {"type": "string"}
        },
        "required": ["alias", "projectHint", "evidenceArchiveId", "evidenceQuote"],
        "additionalProperties": false
      }
    },
    "habits": {
      "type": "array", "maxItems": 10,
      "items": {
        "type": "object",
        "properties": {
          "content": {"type": "string"},
          "library": {"type":"object","properties":{"purpose":{"type":"string"},"title":{"type":"string"},"folder":{"type":"string"},"scene":{"type":"string"},"kind":{"enum":["note","project","workspace"]},"tags":{"type":"array","items":{"type":"string"}}},"required":["folder","scene","kind"],"additionalProperties":false},
          "evidenceArchiveIds": {"type": "array", "items": {"type": "string"}, "minItems": 1}
        },
        "required": ["content", "evidenceArchiveIds"],
        "additionalProperties": false
      }
    }
  },
  "required": ["aliases", "habits"],
  "additionalProperties": false
}`

const memoryPortraitSchema = `{
  "type": "object",
  "properties": {"portrait": {"type": "string"}},
  "required": ["portrait"],
  "additionalProperties": false
}`

const memoryDigestTeamField = `"teamProposals": {"type":"array","maxItems":3,"items":{
  "type":"object","properties":{"layer":{"enum":["team","org"]},"kind":{"enum":["note","norm"]},
  "title":{"type":"string"},"purpose":{"type":"string"},"content":{"type":"string"},
  "evidenceArchiveIds":{"type":"array","minItems":1,"items":{"type":"string"}}},
  "required":["layer","kind","content","evidenceArchiveIds"],"additionalProperties":false}},
`

type digestPortrait struct {
	Portrait string `json:"portrait"`
}

// memoryDigestOutcome 是一次提炼的实情，界面上要如实显示（成本要说清）。
type memoryDigestOutcome struct {
	TierFallback *wire.TierFallback `json:"tierFallback,omitempty"`
	Archives     int                `json:"archives"`
	Written      int                `json:"written"`
	Millis       int                `json:"millis"`
	Status       string             `json:"status"`
	// Trigger 是这一轮谁触发的：manual / daily / idle。
	// 自动整理跑在用户自己的机器上、烧他自己的额度，界面上要说得出它是自动来的。
	Trigger string `json:"trigger,omitempty"`
}

// runMemoryDigest 跑一轮提炼。trigger 是这一轮的来源（manual / daily / idle），
// 它只影响「上次整理」那一行怎么说，不影响提炼本身——自动与手动跑的是同一段代码。
func (a *App) runMemoryDigest(
	ctx context.Context, owner, trigger string,
) (memoryDigestOutcome, error) {
	return a.runMemoryDigestFor(ctx, owner, trigger, nil)
}

// runMemoryDigestFor 跑一轮提炼；only 非空时**只提这几条归档**。
//
// 🔴 记忆有两条原料线，在这里分岔，别混：
//
//	归档正文 → 称呼与习惯，要过一次模型；
//	行动工单 → 项目与智能体的搭配，relay 确定性统计、不问模型（digestPairings）。
//
// 指名提某几条归档时**不跑搭配统计**：那条线的原料是验收通过的工单，与用户选中的
// 这条归档没有关系。跟着跑一遍不只是白查一次全量——它还会把不相干的搭配算进
// 「这一轮改了几条」，用户点的是「就提这一条」，看到的却是一个对不上的数。
func (a *App) runMemoryDigestFor(
	ctx context.Context, owner, trigger string, only []string,
) (memoryDigestOutcome, error) {
	started := time.Now()
	trigger = normalizeMemoryTrigger(trigger)
	// 单飞就在这里，不在调用方：整理是一次跑在用户机器上、
	// 烧他自己额度的短任务，重复触发就是重复烧钱。锁落在库上——relay 可能多副本，
	// 进程内的 map 拦不住另一副本。
	now := started.UTC()
	if _, ok, err := a.memories.BeginDigest(
		ctx, owner, now, now.Add(-memoryDigestStaleAfter),
	); err != nil {
		return memoryDigestOutcome{}, err
	} else if !ok {
		return memoryDigestOutcome{}, errMemoryDigestRunning
	}
	defer func() {
		// 🔴 用**不会被取消**的 ctx 清锁：这一轮很可能正是因为超时/取消才走到这里，
		// 拿已经死掉的 ctx 去清，锁就留在库里了，下一轮要等自解时限才跑得起来。
		if err := a.memories.EndDigest(context.WithoutCancel(ctx), owner); err != nil {
			a.log.Warn("relay: 记忆整理的进行中标记没能清掉", zap.Error(err))
		}
	}()
	settings, err := a.memories.GetSettings(ctx, owner)
	if err != nil {
		return memoryDigestOutcome{}, err
	}
	if !settings.ContextEnabled {
		return memoryDigestOutcome{}, errors.New("context memory is turned off")
	}
	var model, effort string
	var tierFallback *wire.TierFallback
	if a.hasTeamPolicy() {
		var effective dispatchEffective
		settings.AgentMachineID, effective, err = a.teamMemoryDigestSelection(ctx, owner)
		settings.Agent = teamDispatchAgent
		model, effort, tierFallback = effective.Model, effective.Effort, effective.TierFallback
		if err != nil {
			return memoryDigestOutcome{}, err
		}
		if !a.memoryAgentMachineOnline(settings.AgentMachineID) {
			return memoryDigestOutcome{}, errors.New("team_workspace_not_running")
		}
	}
	if strings.TrimSpace(settings.AgentMachineID) == "" || strings.TrimSpace(settings.Agent) == "" {
		return memoryDigestOutcome{}, errors.New("memory agent not configured")
	}
	queue, ok := a.archiveRepo.(archiveDigestQueue)
	if !ok {
		return memoryDigestOutcome{}, errMemoryDigestUnavailable
	}
	pending, err := a.digestSubjects(ctx, owner, queue, only)
	if err != nil {
		return memoryDigestOutcome{}, err
	}
	outcome := memoryDigestOutcome{Archives: len(pending), Status: "ok", Trigger: trigger, TierFallback: tierFallback}
	// ② relay 直接统计项目与智能体的搭配，不调用模型。
	// 「哪一类活交给谁做成过」是数出来的，不是读出来的；而且只统计**验收通过的**，
	// 自报完成不算数（仓库既有纪律）。
	// 指名提某几条归档时不跑它——理由见 runMemoryDigestFor 头上那段。
	if len(only) == 0 {
		written, err := a.digestPairings(ctx, owner)
		if err != nil {
			return outcome, err
		}
		outcome.Written += written
	}
	if len(pending) == 0 {
		outcome.Millis = int(time.Since(started).Milliseconds())
		a.recordMemoryDigestRun(ctx, owner, outcome)
		return outcome, nil
	}
	proposal, err := a.callMemoryDigestAgent(ctx, owner, settings, pending, model, effort)
	if err != nil {
		for _, archive := range pending {
			if markErr := queue.MarkDigestFailed(ctx, archive.ID); markErr != nil {
				a.log.Warn("relay: 记忆提炼失败计数写不进去", zap.Error(markErr))
			}
		}
		outcome.Status = "failed"
		outcome.Millis = int(time.Since(started).Milliseconds())
		a.recordMemoryDigestRun(ctx, owner, outcome)
		return outcome, err
	}
	outcome.Written += a.persistDigestProposal(ctx, owner, pending, proposal)
	if a.hasTeamPolicy() {
		a.sessionObserver().PersistTeamDigestDrafts(ctx, owner, pending, proposal.TeamProposals)
	}
	// ④ 画像最后做，且**只由前三类推导**——不直接读会话正文，降低它跑偏的空间。
	if portrait, portraitErr := a.callMemoryPortraitAgent(ctx, owner, settings, model, effort); portraitErr == nil && portrait != "" {
		if _, putErr := a.memories.Put(ctx, MemoryEntry{
			Owner: owner, Category: MemoryPortrait, Content: portrait,
			Evidence: []MemoryEvidence{{Kind: "digest", ID: "derived", At: time.Now().UTC()}},
			Source:   MemorySourceDigest,
		}); putErr == nil {
			outcome.Written++
		}
	}
	ids := make([]string, 0, len(pending))
	for _, archive := range pending {
		ids = append(ids, archive.ID)
	}
	if err := queue.MarkDigested(ctx, ids, memoryDigestVersion); err != nil {
		return outcome, err
	}
	outcome.Millis = int(time.Since(started).Milliseconds())
	a.recordMemoryDigestRun(ctx, owner, outcome)
	return outcome, nil
}

// digestSubjects 取这一轮要提的归档：整批走待提炼队列，指名则逐条取。
//
// 🔴 指名那条路**必须过 archiveVisibleTo**——那是 `/v1/archives` 同一条可见性守门。
// 归档 ID 是从界面传进来的，不核一遍就等于开了一个「按 ID 读别人归档」的口子，
// 而这条链的下一步是把正文喂给模型。
//
// 一条取不到不连坐其余（那条可能刚被删掉），但**一条都取不到就要如实报错**：
// 那时候什么都没提，不能记一条「跑完了、读了 0 条」的整理。
func (a *App) digestSubjects(
	ctx context.Context, owner string, queue archiveDigestQueue, only []string,
) ([]SessionArchive, error) {
	if len(only) == 0 {
		return queue.ListPendingDigest(ctx, owner, memoryDigestVersion, memoryDigestBatchSize)
	}
	// 上界与整批同一个：烧的是用户自己的额度，指名也不例外。
	if len(only) > memoryDigestBatchSize {
		only = only[:memoryDigestBatchSize]
	}
	rows := make([]SessionArchive, 0, len(only))
	seen := make(map[string]bool, len(only))
	for _, id := range only {
		if seen[id] {
			continue
		}
		seen[id] = true
		row, err := a.archiveVisibleTo(ctx, owner, id)
		if err != nil {
			if errors.Is(err, errArchiveGone) {
				continue
			}
			return nil, err
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil, errMemoryDigestNoSubjects
	}
	return rows, nil
}

// digestPairings 统计「这个项目下哪类活交给谁做成过」。
// 只数**验收通过**的工单；样本不够阈值不产出——一次成功说明不了搭配。
func (a *App) digestPairings(ctx context.Context, owner string) (int, error) {
	projects, err := a.actionRuntime.ListProjects(ctx, owner, 50)
	if err != nil {
		return 0, err
	}
	type pairKey struct{ codeProject, taskKind, agent, machineID string }
	stats := map[pairKey]struct {
		count  int
		lastAt time.Time
	}{}
	// 「这一步在哪个项目上做的」要从工单反查：工单上钉着目标机与工作区，
	// 而事实层记着「这台机器的这个目录属于哪个项目」。查一次缓存起来——
	// 一个账号的机器是个位数，别为每张工单查一遍库。
	workspacesByMachine := map[string][]CodeProjectWorkspace{}
	projectOf := func(machineID, workspace string) string {
		rows, cached := workspacesByMachine[machineID]
		if !cached {
			fetched, err := a.codeProjects.ListWorkspacesByMachine(ctx, owner, machineID)
			if err != nil {
				workspacesByMachine[machineID] = nil
				return ""
			}
			workspacesByMachine[machineID] = fetched
			rows = fetched
		}
		for _, row := range rows {
			if row.Path == workspace {
				return row.ProjectID
			}
		}
		return ""
	}
	for _, project := range projects {
		orders, err := a.actionRuntime.ListWorkOrders(ctx, owner, project.ID, 200)
		if err != nil {
			return 0, err
		}
		for _, order := range orders {
			if order.State != WorkOrderAccepted {
				continue
			}
			key := pairKey{
				codeProject: projectOf(order.TargetMachine, order.Workspace),
				taskKind:    strings.TrimSpace(order.ResourcePlan.TaskKind),
				agent:       order.TargetAgent,
				machineID:   order.TargetMachine,
			}
			entry := stats[key]
			entry.count++
			if order.CreatedAt.After(entry.lastAt) {
				entry.lastAt = order.CreatedAt
			}
			stats[key] = entry
		}
	}
	written := 0
	for key, entry := range stats {
		if entry.count < memoryPairingMinSamples {
			continue
		}
		content := pairingSentence(key.taskKind, key.agent)
		if _, err := a.memories.Put(ctx, MemoryEntry{
			Owner: owner, Category: MemoryPairing, ProjectID: key.codeProject, Content: content,
			Evidence:    []MemoryEvidence{{Kind: "action", ID: "accepted-work-orders", At: entry.lastAt}},
			Source:      MemorySourceDigest,
			SampleCount: entry.count,
		}); err != nil {
			return written, err
		}
		written++
	}
	return written, nil
}

func pairingSentence(taskKind, agent string) string {
	if strings.TrimSpace(taskKind) == "" {
		return fmt.Sprintf("这类活你通常交给 %s", agent)
	}
	return fmt.Sprintf("「%s」这类活你通常交给 %s", taskKind, agent)
}

// callMemoryDigestAgent 起那一次 headless 短任务。
func (a *App) callMemoryDigestAgent(
	ctx context.Context, owner string, settings MemorySettings, pending []SessionArchive, model, effort string,
) (digestProposal, error) {
	var proposal digestProposal
	// 这一家挂不挂得上工具面，决定这次提炼能不能真的读到正文。
	// 挂不上的照跑，但提示词里不许提工具——**做不到就如实说，不假装生效**。
	withTools := wire.HeadlessToolsSupported(settings.Agent)
	if !withTools {
		a.log.Info("relay: 这一家的一次性调用挂不上工具面，本轮提炼只按目录提",
			zap.String("agent", settings.Agent))
	}
	prompt, schema := renderMemoryDigestPrompt(pending, withTools), memoryDigestSchema
	if a.hasTeamPolicy() {
		schema = strings.Replace(schema, `"habits":`, memoryDigestTeamField+`"habits":`, 1)
		prompt += "\n\n" + agenttext.T(agenttext.ZH, "team_memory.digest.guidance", nil)
		if snap, err := a.teamPolicy().TeamNormsSnapshot(ctx, owner); err == nil {
			var index string
			for _, entry := range snap {
				if entry.Library.Kind != "norm" {
					continue
				}
				line := fmt.Sprintf("\n- [%s %s] %s: %s", entry.Layer, entry.ID, entry.Library.Title, entry.Library.Purpose)
				if tokcount.Estimate(index+line) <= teamNormsTokenBudget {
					index += line
				}
			}
			prompt += index
		}
	}
	call := headlessLeadCall{
		Owner: owner, MachineID: settings.AgentMachineID, Agent: settings.Agent,
		Model: model, Effort: effort,
		// 工作区用记忆智能体那台机器的默认目录：这次调用不读代码，只读交给它的那段文本。
		Purpose: "memory-digest", Kind: HeadlessKindDigest, Title: "整理记忆",
		Prompt: prompt,
		Schema: schema,
		Validate: func(raw string) error {
			return decodeDigestProposal(raw, &proposal)
		},
	}
	callCtx, cancel := context.WithTimeout(ctx, memoryDigestTimeout)
	defer cancel()
	if _, err := a.callHeadlessLead(callCtx, call); err != nil {
		return digestProposal{}, err
	}
	return proposal, nil
}

func (a *App) callMemoryPortraitAgent(
	ctx context.Context, owner string, settings MemorySettings, model, effort string,
) (string, error) {
	entries, err := a.memories.List(ctx, owner, "", false)
	if err != nil {
		return "", err
	}
	basis := make([]MemoryEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Category == MemoryPortrait {
			continue
		}
		basis = append(basis, entry)
	}
	if len(basis) == 0 {
		// 还没读出什么就诚实地不产出：默认空态说的是「还不了解你」，那是真话。
		return "", nil
	}
	var portrait digestPortrait
	callCtx, cancel := context.WithTimeout(ctx, memoryDigestTimeout)
	defer cancel()
	if _, err := a.callHeadlessLead(callCtx, headlessLeadCall{
		Owner: owner, MachineID: settings.AgentMachineID, Agent: settings.Agent,
		Model: model, Effort: effort,
		Purpose: "memory-portrait", Kind: HeadlessKindDigest, Title: "整理记忆",
		Prompt: renderPortraitPrompt(basis),
		Schema: memoryPortraitSchema,
		Validate: func(raw string) error {
			if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &portrait); err != nil {
				return err
			}
			portrait.Portrait = strings.TrimSpace(portrait.Portrait)
			if portrait.Portrait == "" {
				return errors.New("portrait is empty")
			}
			if len([]rune(portrait.Portrait)) > memoryPortraitMaxRunes {
				return fmt.Errorf("portrait exceeds %d runes", memoryPortraitMaxRunes)
			}
			return nil
		},
	}); err != nil {
		return "", err
	}
	return portrait.Portrait, nil
}

func decodeDigestProposal(raw string, dst *digestProposal) error {
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), dst); err != nil {
		return err
	}
	for i := range dst.Aliases {
		dst.Aliases[i].Alias = strings.TrimSpace(dst.Aliases[i].Alias)
		if dst.Aliases[i].Alias == "" {
			return errors.New("alias is empty")
		}
		// 称呼是**一个词**，不是一句话。
		//
		// 🔴 这一层只拦形状明显不对的（带空白、长得不像一个词）。中文短句没有空格
		// （「就叫它云鸢吧」），形状上看不出来——真正拦住它的是下一关：
		// **这个词必须原样出现在用户原话里**（见 persistDigestProposal）。
		// 两关各管一段，别指望一关兜住全部。
		if strings.ContainsAny(dst.Aliases[i].Alias, " \t\n") ||
			len([]rune(dst.Aliases[i].Alias)) > 16 {
			return errors.New("alias must be a single short word")
		}
		// 原话是硬判据的落点：没有它，下一关就无从查起。
		dst.Aliases[i].EvidenceQuote = strings.TrimSpace(dst.Aliases[i].EvidenceQuote)
		if dst.Aliases[i].EvidenceQuote == "" {
			return errors.New("alias without evidence quote")
		}
	}
	for i := range dst.Habits {
		dst.Habits[i].Content = strings.TrimSpace(dst.Habits[i].Content)
		if dst.Habits[i].Content == "" {
			return errors.New("habit is empty")
		}
		if len(dst.Habits[i].EvidenceArchiveIDs) == 0 {
			return errors.New("habit without evidence")
		}
	}
	return nil
}

// persistDigestProposal 把模型交回来的东西**逐条核过再落库**。
// 称呼必须来自用户原话。没有可提取的称呼时留空。
func (a *App) persistDigestProposal(
	ctx context.Context, owner string, pending []SessionArchive, proposal digestProposal,
) int {
	byID := make(map[string]SessionArchive, len(pending))
	for _, archive := range pending {
		byID[archive.ID] = archive
	}
	written := 0
	// 一轮里同一条归档常被多个称呼引用，正文拉一次就够：它要走对象存储，比什么都贵。
	bodies := map[string][]byte{}
	bodyOf := func(archive SessionArchive) []byte {
		if cached, ok := bodies[archive.ID]; ok {
			return cached
		}
		data, _, _, err := a.archiveBody(ctx, archive, archiveBodyClean)
		if err != nil {
			// 取不到就当没有依据（这一条不落），并如实记一笔——不假装查过。
			a.log.Warn("relay: 提炼时这条归档的正文没读到",
				zap.String("archive", archive.ID), zap.Error(err))
			data = nil
		}
		bodies[archive.ID] = data
		return data
	}
	for _, alias := range proposal.Aliases {
		archive, found := byID[alias.EvidenceArchiveID]
		if !found {
			continue // 依据不在这一批里：这条依据是编的，丢掉。
		}
		// 🔴 硬判据：这个词必须在**用户原话**里出现过。
		// 查的地方从标题挪到正文——原话本来就在正文里。
		// 两步都要过：它交回的那句原话确实在正文里，且那个词确实在那句原话里。
		body := bodyOf(archive)
		if len(body) == 0 {
			continue
		}
		if !strings.Contains(string(body), alias.EvidenceQuote) {
			continue // 这句「原话」正文里没有：编的。
		}
		if !strings.Contains(strings.ToLower(alias.EvidenceQuote), strings.ToLower(alias.Alias)) {
			continue // 那个词不在它自己交回的那句原话里。
		}
		projectID := a.resolveProjectHint(ctx, owner, alias.ProjectHint)
		if projectID == "" {
			continue // 认不出它指哪个项目，就不记——记错比不记更难发现。
		}
		if _, err := a.memories.Put(ctx, MemoryEntry{
			Owner: owner, Category: MemoryAlias, ProjectID: projectID, Content: alias.Alias, Library: digestLibrary(alias.Library, MemoryAlias),
			Evidence: []MemoryEvidence{{
				Kind: "session", ID: archive.SessionID, Label: archive.Title, At: archive.ArchivedAt,
			}},
			Source: MemorySourceDigest, SampleCount: 1,
		}); err == nil {
			written++
		}
	}
	for _, habit := range proposal.Habits {
		evidence := make([]MemoryEvidence, 0, len(habit.EvidenceArchiveIDs))
		for _, id := range habit.EvidenceArchiveIDs {
			if archive, found := byID[id]; found {
				evidence = append(evidence, MemoryEvidence{
					Kind: "session", ID: archive.SessionID, Label: archive.Title, At: archive.ArchivedAt,
				})
			}
		}
		if len(evidence) == 0 {
			continue // 给不出依据就不产出。
		}
		if _, err := a.memories.Put(ctx, MemoryEntry{
			Owner: owner, Category: MemoryHabit, Content: habit.Content, Library: digestLibrary(habit.Library, MemoryHabit),
			Evidence: evidence, Source: MemorySourceDigest, SampleCount: len(evidence),
		}); err == nil {
			written++
		}
	}
	return written
}

func (a *App) resolveProjectHint(ctx context.Context, owner, hint string) string {
	hint = strings.TrimSpace(hint)
	if hint == "" {
		return ""
	}
	projects, err := a.codeProjects.LookupByNameOrRemote(ctx, owner, hint)
	if err != nil || len(projects) != 1 {
		// 认出两个以上同样算认不出：记到错的项目上比不记更难发现。
		return ""
	}
	return projects[0].ID
}

func (a *App) recordMemoryDigestRun(ctx context.Context, owner string, outcome memoryDigestOutcome) {
	if outcome.TierFallback != nil {
		detail, _ := json.Marshal(map[string]any{"tierFallback": outcome.TierFallback})
		a.audit.Log(AuditEntry{Kind: "memory.digest", Actor: owner, Result: outcome.Status, Detail: string(detail)})
	}
	settings, err := a.memories.GetSettings(ctx, owner)
	if err != nil {
		return
	}
	now := time.Now().UTC()
	settings.LastRunAt = &now
	settings.LastRunStatus = outcome.Status
	settings.LastRunArchives = outcome.Archives
	settings.LastRunMillis = outcome.Millis
	settings.LastRunTrigger = normalizeMemoryTrigger(outcome.Trigger)
	// 这一轮真的落库了几条：提炼与治理各数各的，
	// 但界面上说的是同一句话——「改了记忆的几条」。
	settings.LastRunChanges = outcome.Written
	if _, err := a.memories.PutSettings(ctx, owner, settings); err != nil {
		a.log.Warn("relay: 记忆提炼的实情没写进设置", zap.Error(err))
	}
}

// renderMemoryDigestPrompt 给的是一份**目录**，不是原料。
//
// 此前这里把标题当原料喂下去，正文一个字都没进过提炼——「读了 25 条归档」读的是 25 行标题。
// 现在正文自己去工具面取：读哪几条、读多深、读到哪儿算完，都归它自己规划，
// 云鸢只保证列得出、找得着、读得到（「给工具，不给流程」）。
func renderMemoryDigestPrompt(pending []SessionArchive, withTools bool) string {
	var b strings.Builder
	b.WriteString("你在帮一个人整理他自己的工作记忆。这是一件完整的活，不只是往里加东西。\n\n")
	if withTools {
		// **自动整理也该干完整件事**。此前这段提示词只讲「提炼」，
		// 于是每天/空闲自动跑的那一轮永远只会往里加东西，从不检视已经记下的——
		// 记错的、过期的、重复的越攒越多，而用户根本不知道要另开一个会话去收拾。
		// 工具面 就补齐了，缺的一直是「告诉它手上有这些工具」。
		b.WriteString("**先看现在都记着什么，再决定要动什么。** 你手上有这些工具：\n")
		b.WriteString("· kite_get_memory_overview 看三层记忆现在各有什么；\n")
		b.WriteString("· kite_search_memory：先用 indexOnly=true、depth=1 读图书馆导览和用途线索，再按 readWith 的 ids 或 folder/scene 选择读取，includeGlobal=true 才加载 general 场景；\n")
		b.WriteString("· 每条新记忆提交 library 的 purpose/title/folder/scene/kind/tags；目录、场景、tags 关键词都由用户自定义；tags 描述用途与使用时机，例如 口播/视频制作/审稿。目录像 工作/项目/主题，场景按使用时机划分。只按证据归类，不确定留 inbox/unclassified。已有条目用 kite_update_memory 的 library 和 expectedLibraryVersion 归类，保留原 id、原文与依据，不删后重建。时效内容写 expiresAt/reviewAfter，拿不准保留并待复核。\n")
		b.WriteString("· kite_update_memory 改一条（记错了、过时了就改对，别删了重开）；\n")
		b.WriteString("· kite_forget_memory 删掉不该再留的（重复的、明显过期的）；\n")
		b.WriteString("· kite_read_archive 按编号读归档正文（一次一段，续读传上一次回的 nextOffset）；\n")
		b.WriteString("· kite_search_archives 在正文里找词（回命中位置，再交给 read 精确取）。\n")
		b.WriteString("读哪几条、读多深、改哪些、什么时候算做完，你自己定。\n\n")
		b.WriteString("这一轮要做完的三件事：\n")
		b.WriteString("① 把下面这批新归档读一遍，提炼出新的称呼与习惯；\n")
		b.WriteString("② 检查已经记下的：记错的改对、过期的删掉、重复的合并；\n")
		b.WriteString("③ 拿不准的**宁可不动**——错删比漏删难补，用户看不见你删了什么。\n\n")
	} else {
		// 这一家挂不上工具面：不许提一个它调不到的东西——那会让它去找、找不到、
		// 再把找不到当成失败写进输出。如实说清这次只能按目录提。
		b.WriteString("这次只有下面这份目录，读不到正文，也动不了已经记下的条目。\n")
		b.WriteString("只做一件事：按目录提炼。提不出来就交回空数组，不要靠猜。\n\n")
	}
	b.WriteString("下面是他最近这些会话归档的**目录**——只有标题与去处，正文不在这里。\n\n")
	b.WriteString("**新提炼的**只交回两类，其余一概不要放进输出：\n")
	b.WriteString("① 称呼：他管某个项目叫什么。必须是**一个词**，且必须原样出现在某条归档的正文里。")
	b.WriteString("交回时一并给出你在哪条归档（evidenceArchiveId）的哪一句原话（evidenceQuote）里看到的——")
	b.WriteString("云鸢会回那条归档的正文里逐字核对，对不上就不落。提炼不出来就交回空数组，不要造词。\n")
	b.WriteString("② 习惯与偏好：一句话，并给出它依据的那几条记录的 id。给不出依据就不要产出。\n\n")
	if withTools {
		// 分工要说死，否则同一条会既走工具写一遍、又走 schema 交一遍。
		b.WriteString("🔴 分工别混：**新提炼的走下面的 JSON 交回**（云鸢要逐字核对原话），")
		b.WriteString("**已经记下的用工具直接改**，不要把改动也塞进 JSON。\n\n")
	}
	for _, archive := range pending {
		fmt.Fprintf(&b, "- id=%s 标题=%q 机器=%s 目录=%s 工具=%s 时间=%s\n",
			archive.ID, archive.Title, archive.MachineName, archive.Workspace,
			archive.Vendor, archive.ArchivedAt.Format("2006-01-02"))
	}
	b.WriteString("\n最后只输出 JSON，形状见 schema。")
	return b.String()
}

func renderPortraitPrompt(basis []MemoryEntry) string {
	var b strings.Builder
	b.WriteString("下面是已经从这个人的工作记录里读出来的几条结论。\n")
	b.WriteString("请据此写一段**不超过 200 字**的第二人称短文，讲清他干活的方式。\n")
	b.WriteString("🔴 只能用下面这些条目推导，不要引入别的信息，也不要下判断性的评价。\n\n")
	sorted := append([]MemoryEntry(nil), basis...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Category < sorted[j].Category })
	for _, entry := range sorted {
		fmt.Fprintf(&b, "- [%s] %s\n", entry.Category, entry.Content)
	}
	b.WriteString("\n只输出 JSON：{\"portrait\": \"…\"}")
	return b.String()
}

// postMemoryDigestStop 是「这一轮先停下」。
//
// 🔴 起得来就要停得掉，而且要在**用户看得见的那个地方**停。此前这一轮技术上停得掉
// （通用的一次性调用停止端点只核账号），但前提是用户知道去另一页找到它、还认得出
// 哪一条是整理——记忆页上只有一行不动的「正在整理（已用 2m 9s）」，点不动。
// 一轮最长四分钟，这四分钟里既起不了新的一轮，也没有一个看得懂的地方能停它。
func (a *App) postMemoryDigestStop(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if a.headlessLeadReqs == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	stopped := a.headlessLeadReqs.stopOwnerCallsByKind(actor, HeadlessKindDigest)
	for _, call := range stopped {
		// 叫醒等待者只解决 relay 这一侧：不发取消帧，目标机上那个进程会一直烧到自己的超时。
		a.reapStoppedHeadlessCall(actor, call.ID, call.MachineID)
	}
	// 「正在整理」那把锁由 runMemoryDigest 的 defer 清（调用被叫醒即返回）。这里再兜一次：
	// 极少数情况下这一轮已经跑完、锁却因为进程被杀而留在库里，用户点「停」时顺手清掉它，
	// 免得他还要等自解时限。**清锁本身是幂等的。**
	ctx, cancel := context.WithTimeout(c.Request.Context(), memoryAPITimeout)
	defer cancel()
	if err := a.memories.EndDigest(ctx, actor); err != nil {
		a.log.Warn("relay: 「正在整理」的标记没能清掉", zap.Error(err))
	}
	c.JSON(http.StatusOK, gin.H{"stopped": len(stopped)})
}

// memoryDigestRequest 是「就提这几条」。
// 空 body / 空数组 = 整批走待提炼队列，与此前完全一致。
type memoryDigestRequest struct {
	ArchiveIDs []string `json:"archiveIds"`
}

// postMemoryDigest 是「现在就整理一次」。
// 手动触发前界面会显示要处理多少条——不许悄悄跑。
func (a *App) postMemoryDigest(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	// 归档页上「就提这一条」传 archiveIds；记忆页上整批那个按钮不带 body。
	// 空 body 是常态，不当错——只有形状不对才拦。
	var req memoryDigestRequest
	if c.Request != nil && c.Request.ContentLength > 0 {
		if bindErr := c.ShouldBindJSON(&req); bindErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "bad_request"})
			return
		}
	}
	only := make([]string, 0, len(req.ArchiveIDs))
	for _, id := range req.ArchiveIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			only = append(only, trimmed)
		}
	}
	// 起不起得来，当场就说。
	//
	// 此前这里不看任何条件，一律回「已开始」，然后在后台把 "context memory is turned off"
	// 这类错误记进日志了事。用户看到的是**什么都没发生**——他会接着点，而每一次
	// 都在库里再走一遭。点了没反应，就是从这里开始的。
	readCtx, readCancel := context.WithTimeout(c.Request.Context(), memoryAPITimeout)
	defer readCancel()
	settings, err := a.memories.GetSettings(readCtx, actor)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
		return
	}
	if !settings.ContextEnabled {
		c.JSON(http.StatusConflict, gin.H{"error": "context_disabled"})
		return
	}
	teamMachine := ""
	if a.hasTeamPolicy() {
		teamMachine, _, _, _, err = a.teamMemoryDigestTarget(readCtx, actor)
		if err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
	} else if strings.TrimSpace(settings.AgentMachineID) == "" || strings.TrimSpace(settings.Agent) == "" {
		c.JSON(http.StatusConflict, gin.H{"error": "agent_not_configured"})
		return
	}
	now := time.Now().UTC()
	if memoryDigestActive(settings, now) {
		// 已经有一轮在跑：如实说，并把它的开始时刻给界面——那一行「正在整理（已用 X）」
		// 就是从这里来的。不再起第二轮。
		c.JSON(http.StatusAccepted, gin.H{
			"status": "running", "startedAt": settings.DigestStartedAt,
		})
		return
	}
	// 指名的那几条**当场核一遍**。
	//
	// 这一轮真正开跑是在下面那个 goroutine 里，到那时这次 HTTP 早已回了 202。
	// 用户点的是某一条具体的归档，它要是已经不在了（删了、或压根不是他的），
	// 界面会先说「正在整理」、再什么都不发生——那就是「静默丢」。
	// 核一次 Get 换一句当场说得出的实话，值。
	if len(only) > 0 {
		queue, ok := a.archiveRepo.(archiveDigestQueue)
		if !ok {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
			return
		}
		if _, subjErr := a.digestSubjects(readCtx, actor, queue, only); subjErr != nil {
			if errors.Is(subjErr, errMemoryDigestNoSubjects) {
				c.JSON(http.StatusNotFound, gin.H{"error": "archives_gone"})
				return
			}
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "memory_unavailable"})
			return
		}
	}
	status, waitingFor := "started", ""
	if a.hasTeamPolicy() && !a.memoryAgentMachineOnline(teamMachine) {
		workspace, lookupErr := a.teamPolicy().TeamDigestWorkspace(readCtx, actor)
		if lookupErr != nil {
			a.teamPolicy().TeamWorkspaceError(c, lookupErr)
			return
		}
		if workspace.ID == "" || workspace.State == "released" {
			c.JSON(http.StatusConflict, gin.H{"error": errTeamWorkspaceMissing.Error()})
			return
		}
		if _, startErr := a.Operations().startForSession(readCtx, actor, workspace.ID); startErr != nil {
			a.teamPolicy().TeamWorkspaceError(c, startErr)
			return
		}
		status, waitingFor = "starting", workspace.ID
	}
	go func() {
		if waitingFor != "" && !a.waitForTeamMemoryWorkspace(actor, waitingFor, now) {
			return
		}
		ctx, cancel := context.WithTimeout(a.backgroundParent(), memoryDigestTimeout+time.Minute)
		defer cancel()
		if _, err := a.runMemoryDigestFor(ctx, actor, MemoryCadenceManual, only); err != nil {
			a.log.Info("relay: 这一轮记忆整理没跑成", zap.Error(err))
		}
	}()
	// 立刻返回：这一次调用可能要跑几分钟。界面据此把状态切成「正在整理」，
	// 跑完之后按「上次跑了多久、处理了多少条」回读。
	// archives 回的是**这一次指名了几条**（0 = 整批走队列），让界面说得出它在提什么。
	c.JSON(http.StatusAccepted, gin.H{
		"status": status, "startedAt": now, "archives": len(only),
	})
}

func (a *App) waitForTeamMemoryWorkspace(owner, workspaceID string, startedAt time.Time) bool {
	ctx := a.backgroundParent()
	err := schedule.Retry(ctx, "team.memory.workspace.wait", schedule.RetryPolicy{
		Budget: containerStartDeadline, InitialInterval: time.Second,
	}, func(attempt context.Context) (bool, error) {
		workspace, err := a.Operations().store.get(attempt, owner, workspaceID)
		if err != nil {
			return false, err
		}
		if workspace.State == "released" || workspace.State == "start_failed" {
			return false, errors.New("team_workspace_not_running")
		}
		if !a.memoryAgentMachineOnline(workspace.MachineID.String) {
			return true, errors.New("team_workspace_starting")
		}
		return false, nil
	})
	if err == nil {
		return true
	}
	recordCtx, recordCancel := context.WithTimeout(context.WithoutCancel(ctx), memoryAPITimeout)
	defer recordCancel()
	a.recordMemoryDigestRun(recordCtx, owner, memoryDigestOutcome{
		Status: "failed", Trigger: MemoryCadenceManual, Millis: int(time.Since(startedAt).Milliseconds()),
	})
	return false
}

// digestLibrary 让模型给出的归类只作建议：归类写不合法（目录含 ..、超长等）时落回待归类，
// 不因为「放哪」写错就把一条有依据的记忆整条丢掉。
func digestLibrary(lib MemoryLibrary, category MemoryCategory) MemoryLibrary {
	if _, err := normalizeMemoryLibrary(lib, category); err != nil {
		return MemoryLibrary{}
	}
	return lib
}
