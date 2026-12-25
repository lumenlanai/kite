package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/leadplan"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

// headless 领队承载。
//
// 🔴 领队此前是**一把长驻 PTY**：身份锚是「有一个在跑的 TUI 会话」，一切推进都靠往那把 PTY
// 注入新输入——用户答复决策要注入、额度恢复要注入。代码里有一行注释把这件事说得很直白：
// 额度恢复后把项目状态改回 running 并不会让它自己动起来，因为真 TUI 是交互式的，
// 没有新输入就没有新回合。会话消失，项目就地结算。
//
// 现在改成**按需一次性调用**：要它评估就起一次、拿到结构化结果就退出。没有常驻会话，
// 也就没有「唤醒」这回事——harness 想什么时候问就什么时候问。
//
// 三条边界：
//   - 无 PTY、无会话生命周期、有超时与字节上限（复用 daemon 侧现成的一次性调用通道）；
//   - **只读档**：领队只读上下文、产出计划，不动任何文件。给它更高的档位没有收益，只有风险；
//   - **不注入 API key、不覆盖 HOME**——计费主体与今天的 PTY 主路一模一样。

var (
	errHeadlessLeadUnavailable = errors.New("headless lead target unavailable")
	// errHeadlessLeadScopeDenied：这台机器 / 这家 agent / 这个工作目录已经不在授权范围内了。
	errHeadlessLeadScopeDenied = errors.New("headless lead target out of scope")
	// errHeadlessLeadMachinePurpose：这台电脑被用户标成了环境机 / 生产机，不用来跑智能体。
	// 和「不在授权范围」是两回事——处置不同（换一台开发机，或到设备页改用途），不能说成没授权。
	errHeadlessLeadMachinePurpose = errors.New("headless lead target is not a dispatchable computer")
	errHeadlessLeadTimeout        = errors.New("headless lead call timed out")
	errHeadlessLeadBadShape       = errors.New("headless lead returned an unusable shape")
	errHeadlessLeadProcessFailed  = errors.New("headless lead process failed")
	// errHeadlessLeadStopped：这一次是被用户按停的，不是它自己跑坏了。
	//
	// 🔴 上层要按 errors.Is 分得出这一支：被打断的一轮**不算失败**，不该吃掉重试预算，
	// 更不该在两次打断之后跳出来问用户「领队是不是用不了」——那是编造。
	// 错误文案与 headlessStoppedMessage 同一句：它会一路走到调用方的进度事件里。
	errHeadlessLeadStopped = errors.New(headlessStoppedMessage)
)

// headlessLeadTimeout 是单次领队调用的**基准**预算，对应「不额外加深思考」那一档。
// var 便于集成测调小；运维可用 KITE_RELAY_LEAD_TIMEOUT_BASE 覆盖（见 config.go）。
//
// 🔴 它不再是所有领队调用的预算。这条注释原本写着「领队只读上下文、产出一份计划，
// 跑到几分钟就说明它已经跑偏了」——那句话在领队只能用默认思考深度时是对的。
// 用户可以单独给领队配思考深度，2026-08-22 生产实撞：领队按 xhigh 拟计划，
// 连着两轮都在第 180 秒被砍，本机 rollout 显示它一直在推理、一条结论都没来得及产出。
// **新能力配旧预算 = 必然超时**，所以预算必须跟着思考深度走，见 leadTimeoutForEffort。
//
// 基准从 180s 提到 360s，**同一条教训第二次**：这一版放开了领队去调研
// （读代码、翻目录、跑只读命令——此前提示词禁止它动手，它只能凭给定信息猜），
// 调研是实打实的耗时，而预算还停在「只读上下文」那个年代的数字上。
//
// 2026-08-23 本地实测（codex-cli 0.145.0，默认思考深度，一场两节点行动）：
//
//	首轮拟计划 第 1 次 180028ms 超时被砍 → 第 2 次 142173ms 成功
//	评估轮     174642ms 成功——**离 180s 上限只剩 5.4 秒**，下一次必炸
//
// 加预算的底气来自同版的过程可见性：界面现在能显示它这一刻在执行什么命令、说了什么
// （RemoteAgentProgress.Action / Text），等待不再是一行不动的字。**能看见它在动，
// 才有资格让它多跑一会儿**；反过来，没有可见性的等待放宽多少都是耍赖。
var headlessLeadTimeout = 360 * time.Second

// leadTimeoutForEffort 按这一次调用的思考深度给预算。
//
// 想得越深，产出第一个字之前的沉默就越长——这不是跑偏，是那一档本来的样子。
// 认不出的档位按 medium 走：宁可多等一会儿，也不要把一次正常的深思砍在半途，
// 因为砍掉的代价是整轮作废重来（超时不重试），比多等的代价大得多。
func leadTimeoutForEffort(effort string) time.Duration {
	base := headlessLeadTimeout
	if base <= 0 {
		base = 180 * time.Second
	}
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "", "none", "off", "minimal", "low":
		return base
	case "high":
		return base * 2
	case "xhigh", "max", "highest", "ultra":
		return base * 10 / 3
	default:
		// medium 与一切认不出的写法。
		return base * 4 / 3
	}
}

const (
	// 形状不对时的重试上界。
	//
	// 🔴 只有四家 CLI 能按给定 schema 约束最终响应；落到其余五家时**必须自己校验与重试**，
	// 不能默认模型会照格式输出。重试耗尽就如实失败，绝不把坏形状当结果吞下去。
	maxHeadlessLeadAttempts = 3
	maxHeadlessLeadPending  = 256
)

// headlessLeadPurpose 说明这一次调用是为了什么。它进调用记录，让「钱花在哪」说得清。
const (
	HeadlessLeadPurposePlan     = "plan"
	HeadlessLeadPurposeEvaluate = "evaluate"
	HeadlessLeadPurposeRoute    = "route"
	// HeadlessLeadPurposeCloseout 是「行动要结束了，只写结论」那一次调用。
	// 它不改计划、不裁决、不派活，只把一句交代要回来。
	HeadlessLeadPurposeCloseout = "closeout"
	// HeadlessLeadPurposeExecute 是无人值守执行体：它不是领队，
	// 但走同一条一次性通道，因此在同一份可见性与调用记录里出现。
	HeadlessLeadPurposeExecute = "execute"
)

// HeadlessCall 是一次**正在跑的**一次性调用的可见快照。
//
// 🔴 headless 此前是一条谁也看不见的执行通道：没有会话、不进机群树、不在行动中心，
// 只有跑完之后留下的一条调用记录。那是事后账单，不是在跑的东西——用户看不见它，
// 也就没法在它跑偏时停下来。**不可见等于不可管理**：一次卡住的一次性调用照样占着目标机
// 的订阅并发与资源认领，而用户连「有这么个东西在跑」都无从得知。
//
// 这个结构把它摆到台面上：谁发起的、在哪台机、哪家 agent、为什么跑、跑了多久、还剩多少预算。
// 字段只放**用户判断「该不该停它」所需**的那些；工作区路径、提示词正文与凭据不在其中。
type HeadlessCall struct {
	BotRunID    string `json:"-"`
	ID          string `json:"id"`
	Owner       string `json:"-"`
	ProjectID   string `json:"projectId,omitempty"`
	WorkOrderID string `json:"workOrderId,omitempty"`
	// ExecutionID 是这一次无人值守执行的标识（`ux_…`），也就是工单此刻的 SessionID。
	//
	// 少了它，执行体的求助就进不了行动收件箱。工单级问话要求
	// 「这条问话来自那一次执行」（RequestDecision 比对 order.SessionID），而此前这里
	// 不带执行标识、askActionAboutWorkerReview 只能传空串，两头永远不相等：
	// 2026-09-04 实际运行验证，四次 request_review 零送达，执行体各等满十分钟超时。
	// 内部路由字段，不给浏览器。
	ExecutionID     string `json:"-"`
	DelegatedTaskID string `json:"delegatedTaskId,omitempty"`
	// AppID 是委托来源产品，用来把进展转回它的事件流。内部路由字段，不给浏览器。
	AppID     string    `json:"-"`
	Kind      string    `json:"kind"`
	Purpose   string    `json:"purpose,omitempty"`
	Title     string    `json:"title,omitempty"`
	MachineID string    `json:"machineId"`
	Agent     string    `json:"agent"`
	Attempt   uint32    `json:"attempt,omitempty"`
	StartedAt time.Time `json:"startedAt"`
	Deadline  time.Time `json:"deadline"`
	// NoteCode 是目标机报上来的进度**语义码**（reading / searching / …）。
	//
	// 🔴 它是**过程可见性**，不是结果：领队最长跑三分钟，这三分钟里用户手上只有一行不动的
	// 「正在安排」，连它在不在动都判断不出来。这个码让那段时间不再是空白。
	//
	// 码是**阶段性**的，它回答「现在处于哪一档」；NoteAction / NoteText 才回答
	// 「这一刻在做什么、说了什么」。只有码撑不住过程可见性——一个码能覆盖十分钟，
	// 那十分钟里界面完全静止（实测 noteAt 曾冻结六分钟）。
	NoteCode string `json:"noteCode,omitempty"`
	// NoteAction 是这一刻在执行的动作原文，NoteText 是 agent 产出的文本片段。
	// 它们是**内容**不是文案：agent 用哪种语言由用户决定（prompt 跟着界面语言走），
	// 与 PTY 主路把裸字节直接镜像到网页是同一性质，不经文案表。
	NoteAction string    `json:"noteAction,omitempty"`
	NoteText   string    `json:"noteText,omitempty"`
	NoteAt     time.Time `json:"noteAt,omitempty"`
	// NoteActionKind 是**动作原文的语义归类**：running / reading / searching /
	// editing，认不出就空。
	//
	// 🔴 为什么要它：NoteAction 的注释说那是「内容不是文案」，与 PTY 裸字节同性质——
	// 可 PTY 是用户主动打开终端去看的，而行动时间线不是。2026-09-02 owner 在生产界面上
	// 看到的是 `/bin/bash -lc "rg -n \"executeTool\\(|failureResult\\(|…"`，
	// 连转义符一起摆着。本仓红线写着「界面上只出现用户能懂的话」，
	// 而同一个文件里 LEAD_PROGRESS_KEYS 旁边的注释早就写了「认不出的码一律不显示」——
	// 码那一档守住了，动作原文这一档整个漏了出去。
	//
	// 归类在服务端做，界面按码查话：relay 只回码不回文案，这条红线不动。
	NoteActionKind string `json:"noteActionKind,omitempty"`
	// Notes 是这次调用**走过的全部步子**，按时间升序。
	//
	// 🔴 上面那三个字段只回答「此刻在做什么」，每来一条就整条盖掉。用户 2026-08-28 的原话：
	// 「同步都不知道领队历史做了什么？状态应该流式向下滚」——那天领队的 plan 轮跑了 544 秒、
	// 另一场 639 秒，这十分钟里界面上始终只有一行原地刷新的当前命令，
	// 上一秒它读了什么、跑了哪条命令，看不到也回不去。
	//
	// 执行体一直有过程可看（`action_worker_turns` 撑着「看过程」），领队没有——
	// 同一场行动里，**派活的那个反而是查不到的**。
	//
	// 这一版先把「跑的过程中能往下滚」补上：留在内存里，跟着这次调用活；
	// 调用结束就随尾迹一起过期。**落库回看还没有做**，见 「本版没做的」。
	Notes []HeadlessLeadNote `json:"notes,omitempty"`
	// PrevReason 是**上一次**同一件事失败的原因码。
	//
	// 🔴 重来一轮时界面上的计时会从头开始，用户看到的是「2m14s 变成 2s」——
	// 那读起来像进度倒退，而不是「上一次废了」。Attempt 说这是第几次，
	// 这个字段说上一次怎么了；两个一起，那次归零才解释得通。
	// 只回码：控制台按码查话，认不出走兜底。首次调用为空。
	PrevReason string `json:"prevReason,omitempty"`
}

// HeadlessLeadNote 是领队走过的一步。
//
// 它与执行体的 ActionWorkerTurn 是同一类东西：**可读的过程**，不是终端字节。
// 区别只在于领队这一份此刻还只活在内存里。
type HeadlessLeadNote struct {
	// Code 是阶段码（reading / searching / …）。界面按码查话，认不出就不显示——
	// 与 NoteCode 同一份契约（headlessProgressCodes）。
	Code string `json:"code,omitempty"`
	// Action 是这一刻在执行的动作原文，Text 是 agent 自己产出的文本片段。
	// 它们是**内容**不是文案：用哪种语言由用户决定，不经文案表。
	Action string `json:"action,omitempty"`
	// ActionKind 是 Action 的语义归类（同 HeadlessCall.NoteActionKind）。
	ActionKind string    `json:"actionKind,omitempty"`
	Text       string    `json:"text,omitempty"`
	At         time.Time `json:"at"`
}

const (
	// maxHeadlessLeadNotes 一次调用最多留几步。
	//
	// 到顶之后**丢最旧的**：用户往下滚是想知道「刚才这几分钟它在干什么」，
	// 最近的那些才是他要找的。执行体那边到顶是补一条「后面还有」的标记
	// （ActionWorkerTurn.Overflow）——那是因为它落了库、要能从头读；
	// 这一份活在内存里、跟着调用走，留最近的更有用。
	maxHeadlessLeadNotes = 240
	// maxHeadlessLeadNoteRunes 单步正文上界。留过程是为了「看得出它在动」，
	// 不是把 agent 的输出原样搬一份——那是报告该干的事。
	maxHeadlessLeadNoteRunes = 600
)

// appendHeadlessLeadNote 追加一步，并守住条数与长度两个上界。
// cloneHeadlessCall 复制一份可以带出锁外的调用快照。
//
// 🔴 Notes 是切片：直接把 entry.call 按值返回，调用方拿到的 slice 头仍指着注册表里那块
// 底层数组——下一次 append 没扩容时会原地改元素，而消费方正在锁外读它。
// 过程留存本身是只读信息，不该因为它引入一处数据竞争。
func cloneHeadlessCall(call HeadlessCall) HeadlessCall {
	if len(call.Notes) > 0 {
		notes := make([]HeadlessLeadNote, len(call.Notes))
		copy(notes, call.Notes)
		call.Notes = notes
	}
	return call
}

func appendHeadlessLeadNote(notes []HeadlessLeadNote, note HeadlessLeadNote) []HeadlessLeadNote {
	note.Action = truncateRunes(note.Action, maxHeadlessLeadNoteRunes)
	note.Text = truncateRunes(note.Text, maxHeadlessLeadNoteRunes)
	if note.Code == "" && note.Action == "" && note.Text == "" {
		// 三样都空的一步说不出任何事，留着只会把有用的挤掉。
		return notes
	}
	notes = append(notes, note)
	if len(notes) > maxHeadlessLeadNotes {
		notes = notes[len(notes)-maxHeadlessLeadNotes:]
	}
	return notes
}

func truncateRunes(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit])
}

// headless 调用的两类身份：领队（读上下文、产出计划）与执行体（无人值守地把一件活干完）。
const (
	HeadlessKindLead   = "lead"
	HeadlessKindWorker = "worker"
	HeadlessKindBot    = "bot"
)

// headlessStoppedMessage 是用户停止时交回的那句话。它会一路走到调用方的进度事件里，
// 所以说的是「发生了什么」，不是内部状态码。
const headlessStoppedMessage = "调用已被用户停止"

// maxHeadlessLeadTraces 是「刚刚结束的调用」尾迹的条数上界。
//
// 有它才回答得出「这一次到底有没有过」：调用一结束就从 pending 里
// 删干净，事后既查不回来（调用记录那张账单没有 reqID），也就分不清「已经返回了」与
// 「压根没这么一次」——而这两者对用户是完全不同的两句话。
const maxHeadlessLeadTraces = 512

// headlessStopOutcome 是一次停止请求的裁决。
//
// 🔴 取值就是**回给界面的那三个词**：它是已发布的契约，改不得。做成一个内部枚举再配一张
// 翻译表，等于同一组三态写两遍——加一支时漏掉另一边，界面就会收到一个它不认识的值，
// 然后按「打断成功」渲染下去。
type headlessStopOutcome string

const (
	// headlessStopNotFound：压根没有这么一次调用，或者它不属于这场行动。
	headlessStopNotFound headlessStopOutcome = "not_found"
	// headlessStopAborted：抢在结果回投之前，这一轮确实作废了。
	headlessStopAborted headlessStopOutcome = "aborted"
	// headlessStopAlreadyReturned：确实有过这么一次，但结果已经回投、副作用已经在落库路上。
	// 这时候再按「打断」处理，会让领队在一个已经变过的状态上重新决策，可能重复派单。
	headlessStopAlreadyReturned headlessStopOutcome = "already_returned"
)

type headlessLeadEntry struct {
	ch   chan wire.RemoteAgentResponse
	call HeadlessCall
	// delegatedAt 是上一次把进展转给**委托调用方**的时刻。
	//
	// 两个消费方的消费方式不同，节流也就不同：web 是拉取式（GET /v1/action/headless
	// 读内存快照，高频无所谓）；外部产品是**推送式**——每条都要落库、编序号、走签名回调，
	// 按目标机的节奏灌过去会把它们的事件流冲垮。这里单独限一道。
	delegatedAt time.Time
	// connGen 是能改文件的自动化请求发往的那条连接，其余调用恒为 0。
	connGen uint64
}

// headlessLeadTrace 是一次已经结束的调用留下的尾迹：只记「它属于谁」与「是不是被停掉的」。
// 工作区路径、提示词、结果一个字都不留——它只回答两个问题。
//
// 🔴 归属要记全（owner + 行动 + 身份），不能只记 owner：裁决「已经返回了」与「没有这么一次」
// 用的是同一份归属条件，尾迹上少一维，一个已经返回的**别的行动**的调用就会被回成
// 「这一轮已经结束了」——那是在向调用者确认一次它本来无权触碰的调用确实存在过。
type headlessLeadTrace struct {
	scope   headlessCallScope
	stopped bool
}

// headlessCallScope 是一次调用的归属三元组：谁的、属于哪场行动、是领队还是执行体。
type headlessCallScope struct {
	owner     string
	projectID string
	kind      string
}

func scopeOfHeadlessCall(call HeadlessCall) headlessCallScope {
	kind := call.Kind
	if kind == "" {
		// 本字段引入前登记的调用全是领队（见 headlessLeadCall.Kind）。
		kind = HeadlessKindLead
	}
	return headlessCallScope{owner: call.Owner, projectID: call.ProjectID, kind: kind}
}

type headlessLeadRouter struct {
	mu      sync.Mutex
	pending map[string]*headlessLeadEntry
	traces  map[string]headlessLeadTrace
	// traceOrder 是尾迹的淘汰顺序：有界，先进先出。
	traceOrder []string
	// onSettle 在一次调用**离开 pending** 时被调一次，把它走过的过程交出去落库
	//
	//
	// 🔴 接在这里而不是逐个收尾路径上补：离开 pending 有三条路——结果回投（deliver）、
	// 自清理（cancel）、被用户停掉（stopScoped）。逐处补意味着下一条新路径又会漏，
	// 而漏掉的那次恰恰是过程最有价值的那次（被停掉的、超时的）。
	// 一类问题在一个地方挡（自省⑥）。
	//
	// 它在锁外调用：落库是 IO，持着 router 的锁做 IO 会把所有进度上报堵住。
	onSettle func(HeadlessCall)
}

// settle 把一次调用交给 onSettle。调用方必须**已经释放锁**。
func (r *headlessLeadRouter) settle(call HeadlessCall) {
	if r.onSettle == nil || len(call.Notes) == 0 {
		return
	}
	r.onSettle(call)
}

func newHeadlessLeadRouter() *headlessLeadRouter {
	return &headlessLeadRouter{
		pending: make(map[string]*headlessLeadEntry),
		traces:  make(map[string]headlessLeadTrace),
	}
}

// traceLocked 记下一次调用已经结束。调用方必须持锁。
func (r *headlessLeadRouter) traceLocked(reqID string, scope headlessCallScope, stopped bool) {
	if _, exists := r.traces[reqID]; !exists {
		r.traceOrder = append(r.traceOrder, reqID)
	}
	r.traces[reqID] = headlessLeadTrace{scope: scope, stopped: stopped}
	for len(r.traceOrder) > maxHeadlessLeadTraces {
		delete(r.traces, r.traceOrder[0])
		r.traceOrder = r.traceOrder[1:]
	}
}

// wasStopped 报告这一次是不是被用户按停的。
//
// 🔴 用尾迹判、不用错误文案判：目标机也能回一句一模一样的话，而「被用户打断」与
// 「跑失败了」在上层是两条完全不同的路（见 leadOutcomeOf）。
func (r *headlessLeadRouter) wasStopped(reqID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.traces[reqID].stopped
}

func (r *headlessLeadRouter) register(reqID string, call HeadlessCall) (chan wire.RemoteAgentResponse, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.pending) >= maxHeadlessLeadPending {
		return nil, false
	}
	if _, exists := r.pending[reqID]; exists {
		return nil, false
	}
	ch := make(chan wire.RemoteAgentResponse, 1)
	call.ID = reqID
	r.pending[reqID] = &headlessLeadEntry{ch: ch, call: call}
	return ch, true
}

func (r *headlessLeadRouter) cancel(reqID string) {
	r.mu.Lock()
	var settled HeadlessCall
	// 只有还在 pending 里才由这里落尾迹：被 stop 抢先删掉时，尾迹已经记成「被停掉的」，
	// 这条正常路径上的自清理不能把它抹成「自己跑完了」。
	if entry, found := r.pending[reqID]; found {
		delete(r.pending, reqID)
		r.traceLocked(reqID, scopeOfHeadlessCall(entry.call), false)
		settled = cloneHeadlessCall(entry.call)
	}
	r.mu.Unlock()
	r.settle(settled)
}

// deliver 把目标机回投的结果交给等待者。返回 false 表示这条回投不属于领队调用，
// 调用方继续走既有的跨机委派分支（零回归）。
func (r *headlessLeadRouter) deliver(response wire.RemoteAgentResponse) bool {
	r.mu.Lock()
	entry, found := r.pending[response.ReqID]
	var settled HeadlessCall

	if found {
		delete(r.pending, response.ReqID)
		// 结果已经回投：从这一刻起「打断」就晚了，尾迹让裁决说得出这一句。
		r.traceLocked(response.ReqID, scopeOfHeadlessCall(entry.call), false)
		settled = cloneHeadlessCall(entry.call)
	}
	r.mu.Unlock()
	if !found {
		return false
	}
	r.settle(settled)
	entry.ch <- response
	return true
}

func (r *headlessLeadRouter) failBotMachine(machine string) {
	r.mu.Lock()
	var calls []string
	for id, entry := range r.pending {
		if entry.call.Kind == HeadlessKindBot && entry.call.MachineID == machine {
			calls = append(calls, id)
		}
	}
	r.mu.Unlock()
	for _, id := range calls {
		r.deliver(wire.RemoteAgentResponse{ReqID: id, TargetMachineID: machine, Status: wire.RemoteStatusError,
			ErrorCode: "bot_daemon_lost"})
	}
}

// bindConn 记下这次请求发往哪条连接。
func (r *headlessLeadRouter) bindConn(reqID string, gen uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry := r.pending[reqID]; entry != nil {
		entry.connGen = gen
	}
}

// failBotConn：连接没了或被顶替，电脑端会停掉它带来的可改运行，而回话送不到——直接判丢。
func (r *headlessLeadRouter) failBotConn(gen uint64) {
	r.mu.Lock()
	var lost []wire.RemoteAgentResponse
	for id, entry := range r.pending {
		if entry.connGen == gen {
			lost = append(lost, wire.RemoteAgentResponse{ReqID: id, TargetMachineID: entry.call.MachineID,
				Status: wire.RemoteStatusError, ErrorCode: "bot_daemon_lost"})
		}
	}
	r.mu.Unlock()
	for _, response := range lost {
		r.deliver(response)
	}
}

// list 返回该 owner 名下所有在跑的一次性调用，按起始时间从新到旧。
//
// owner 隔离在这一层就做掉：可见性面绝不能成为跨租户看别人在跑什么的入口。
// note 收下目标机报来的一句进度。
//
// 调用早已结束时静默丢弃：一条迟到的进度不该把一个已经返回的调用重新点亮。
// 乱序到达的旧进度同样丢弃——界面上那行字只该往前走。
// delegateProgressInterval 是转给委托调用方的最小间隔。见 headlessLeadEntry.delegatedAt。
const delegateProgressInterval = 20 * time.Second

// note 收下一条进展。第三个返回值为 true 时，这条还要**转给委托调用方**。
//
// 同一份数据，两个消费方，一套契约——web 与外部产品看到的是**同一件事**。
// 行动界面看得见实时动作、而外部调用方只能收到 n/N，那不是两种需求，那是同一个内核
// 被喂给了一个消费方、忘了另一个。这种分叉一旦留下，两边的能力就会各自演化，
// 最后同样的活要在两处各修一遍。
func (r *headlessLeadRouter) note(
	reqID, code, action, text string, at time.Time,
) (HeadlessCall, bool, bool) {
	code = strings.TrimSpace(code)
	// 🔴 认不出的码不落地：控制台按码取文案，落一个它翻不出来的码，界面上要么是空白，
	// 要么就是把内部字符串直接摆给用户看。
	//
	// 但认不出码**不等于这条进度没用**：动作与文本是内容、不经文案表，没有码照样显示得了
	// （agent 说话那一条就只有文本没有码）。所以这里只丢码，不丢整条。
	if !knownHeadlessProgressCode(code) {
		code = ""
	}
	// 领队正在写的那个 JSON **不是**「它走过的一步」。
	//
	// 2026-09-03 生产实拍：时间线上出现了整段
	// `{"title":null,"objective":"…","noWorkNeeded":false,…,"nodes":[]}`——
	// 内部字段名一个不落地摆在用户面前。它是领队的产出（还没写完的那一版），
	// 界面上有专门的位置说它（计划卡），这条进度流要的是「它在做什么」。
	if looksLikeStructuredLeadOutput(text) {
		text = ""
	}
	if reqID == "" || (code == "" && action == "" && text == "") {
		return HeadlessCall{}, false, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, exists := r.pending[reqID]
	if !exists {
		return HeadlessCall{}, false, false
	}
	if !entry.call.NoteAt.IsZero() && at.Before(entry.call.NoteAt) {
		return HeadlessCall{}, false, false
	}
	// 阶段是持续的：这一条没带码，说明它在报别的事（比如 agent 说了句话），
	// 上一个阶段仍然成立，不要把它抹掉。而动作与文本是「此刻」，每条如实覆盖——
	// agent 开口说话时命令已经跑完了，界面上那行「正在执行 …」本就该消失。
	if code != "" {
		entry.call.NoteCode = code
	}
	entry.call.NoteAction, entry.call.NoteText, entry.call.NoteAt = action, text, at
	entry.call.NoteActionKind = classifyHeadlessAction(action)
	// 「此刻」照旧覆盖（上面那三个字段），**同时**把这一步追加进流里：
	// 界面上那一行仍是当前动作，而它下面能往回滚，看得到刚才走过的每一步。
	entry.call.Notes = appendHeadlessLeadNote(entry.call.Notes, HeadlessLeadNote{
		Code: entry.call.NoteCode, Action: action,
		ActionKind: entry.call.NoteActionKind, Text: text, At: at,
	})

	// 要不要同时转给委托调用方：它得**属于**一个委托任务，且离上一次转发够远。
	toDelegate := entry.call.DelegatedTaskID != "" && entry.call.AppID != "" &&
		(entry.delegatedAt.IsZero() || at.Sub(entry.delegatedAt) >= delegateProgressInterval)
	if toDelegate {
		entry.delegatedAt = at
	}
	return cloneHeadlessCall(entry.call), true, toDelegate
}

// looksLikeStructuredLeadOutput 判一段中间文本是不是「领队正在写的那个 JSON」。
//
// 只认**真的能解析成 JSON 对象**的（以及裹了一层 ```json 围栏的那种）：
// 判宽了会把正常说话里带大括号的句子一起吞掉，而那些话正是这条进度流的价值所在。
func looksLikeStructuredLeadOutput(text string) bool {
	trimmed := strings.TrimSpace(text)
	if fenced, ok := stripSingleJSONFence(trimmed); ok {
		trimmed = strings.TrimSpace(fenced)
	}
	if !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var probe map[string]json.RawMessage
	return json.Unmarshal([]byte(trimmed), &probe) == nil && len(probe) > 0
}

// headlessProgressCodes 是控制台认得出的全部进度码。
//
// 这份名单是 relay 与控制台之间的契约：daemon 报的码不在其中就丢掉。新增一个码要**同时**
// 补上控制台两种语言的文案，否则界面上会出现一句谁也读不懂的话，或者一片空白。
var headlessProgressCodes = map[string]bool{
	"started": true, "thinking": true, "reading": true, "searching": true,
	"inspecting": true, "browsing": true, "expanding": true,
	"outlining": true, "consulting": true,
}

func knownHeadlessProgressCode(code string) bool {
	return headlessProgressCodes[code]
}

// lookup 按 reqID 取一次在跑的调用。
//
// 无人值守执行体调 request_review 时，MCP 桥在 sessionId 里填的是这个 reqId，
// relay 据它反查「这是哪一场行动、哪一张工单在问」——没有它，那一问就没有归属。
func (r *headlessLeadRouter) lookup(reqID string) (HeadlessCall, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.pending[reqID]
	if !ok {
		return HeadlessCall{}, false
	}
	return cloneHeadlessCall(entry.call), true
}

func (r *headlessLeadRouter) list(owner string) []HeadlessCall {
	r.mu.Lock()
	calls := make([]HeadlessCall, 0, len(r.pending))
	for _, entry := range r.pending {
		if entry.call.Owner != owner {
			continue
		}
		calls = append(calls, cloneHeadlessCall(entry.call))
	}
	r.mu.Unlock()
	sort.Slice(calls, func(i, j int) bool { return calls[i].StartedAt.After(calls[j].StartedAt) })
	return calls
}

// ownsCall 报告 reqID 指的那次调用是不是**这个账号**的、且正跑在**这台机器**上。
//
// 它是一次性调用工具面的身份判据。一次性调用没有会话，
// 会话表里查不到它——但 relay 手上有更硬的事实：这次调用是它自己发出去的，
// 目标机、账号、还在不在跑，全在注册表里。
//
// 两项都要比：只比 owner，另一台机器上的进程拿到这个 reqID 就能冒充；只比机器，
// 同一台机器上别的账号的调用就能越界。reqID 本身是 uuid，且只下发给那一台目标机。
func (r *headlessLeadRouter) ownsCall(owner, reqID, machineID string) bool {
	if r == nil || owner == "" || reqID == "" || machineID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, exists := r.pending[reqID]
	if !exists {
		return false
	}
	return entry.call.Owner == owner && entry.call.MachineID == machineID
}

// activeCall 返回一次仍在跑的调用快照。调用者还必须校验来源机器与账号归属；
// 这个方法本身不把 prompt、工作区或其它调用内部数据投影到工具响应。
func (r *headlessLeadRouter) activeCall(reqID string) (HeadlessCall, bool) {
	if r == nil || reqID == "" {
		return HeadlessCall{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, found := r.pending[reqID]
	if !found {
		return HeadlessCall{}, false
	}
	return cloneHeadlessCall(entry.call), true
}

// hasWorkOrder 报告这个工单的这一次尝试是否还有**在跑**的一次性非交互调用。
//
// 🔴 它是无人值守执行体的判活依据，与 PTY 会话那条判据并列（用在 reconcileActionClaims）。
//
// 无人值守执行体的 SessionID 是 `ux_` 前缀的执行标识，**它不是一个会话**——
// 见 unattendedExecPrefix 的注释：「界面上查不到、也不该被当成会话去恢复或接管」。
// 拿它去 a.sessions.Get 永远查不到，于是照 PTY 那条判据去量它，20 秒一轮的租约巡检
// 必然把一个正在正常干活的执行体判成「会话没了」，作废工单、还回名额，
// 而目标机上的进程还按 30 分钟预算继续跑。
//
// 这里给出那条本该被问的问句：**这次调用还在不在跑**。答案就在 headless 注册表里——
// 领队与执行体走的是同一个 callHeadless，两者都在 register 时落进 pending。
func (r *headlessLeadRouter) hasWorkOrder(owner, workOrderID string, attempt uint32) bool {
	if r == nil || strings.TrimSpace(workOrderID) == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, entry := range r.pending {
		if entry.call.Owner == owner &&
			entry.call.WorkOrderID == workOrderID &&
			entry.call.Attempt == attempt {
			return true
		}
	}
	return false
}

// stopWithOutcome 让这个账号名下一次在跑的调用就地结束：等待者立刻收到「已被停止」。
//
// 返回目标机标识，供调用方向那台机发取消帧收割真实进程——**两件事都要做**：
// 只叫醒等待者会留下一个还在目标机上烧订阅额度的孤儿进程；只发取消帧则等待者要空等到超时。
//
// 🔴 「没停成」有两种，而它们对用户是两句不同的话：一种是这一轮**已经返回**了——这时候
// 作废已经晚了，副作用发生过了，只能如实说「这一轮已经结束了，你的话排在下一轮」；
// 另一种是压根没有这么一次调用。把两者压成一个布尔，界面就只能假装打断成功。
//
// 这里与 deliver 共用同一把锁，因此「抢到了 / 没抢到」本身就是原子的：
// 谁先在锁里 delete 谁就赢，不需要额外设计竞态窗口。
func (r *headlessLeadRouter) stopWithOutcome(owner, reqID string) (string, headlessStopOutcome) {
	return r.stopScoped(reqID, func(scope headlessCallScope) bool {
		return scope.owner == owner
	})
}

// stopOwnerCallsByKind 停掉这个账号名下所有在途的某一类调用，回停掉了哪几次。
//
// 记忆整理用它：那一轮不属于任何一场行动，没有 projectID 可核，
// 而它是**单飞**的——同一账号同时只可能有一轮。按 owner + kind 找即可。
//
// 🔴 kind 必须显式给：漏掉它就成了一把能作废账号内任意在途调用的钥匙
// （作废一个执行体调用会让它所属的工单被判成失败，见 stopProjectLeadCall 的注释）。
func (r *headlessLeadRouter) stopOwnerCallsByKind(owner, kind string) []stoppedHeadlessCall {
	if owner == "" || kind == "" {
		return nil
	}
	r.mu.Lock()
	targets := make([]string, 0, 2)
	for reqID, entry := range r.pending {
		if entry.call.Owner == owner && entry.call.Kind == kind {
			targets = append(targets, reqID)
		}
	}
	r.mu.Unlock()
	stopped := make([]stoppedHeadlessCall, 0, len(targets))
	for _, reqID := range targets {
		machineID, outcome := r.stopScoped(reqID, func(scope headlessCallScope) bool {
			return scope.owner == owner && scope.kind == kind
		})
		if outcome == headlessStopAborted {
			stopped = append(stopped, stoppedHeadlessCall{ID: reqID, MachineID: machineID})
		}
	}
	sort.Slice(stopped, func(i, j int) bool { return stopped[i].ID < stopped[j].ID })
	return stopped
}

// stopProjectLeadCall 停掉**这场行动名下的那一次领队调用**。
//
// 🔴 只核对 owner 是不够的。同一个账号名下同时可能跑着别的行动的领队调用，以及这场行动
// 自己派出去的执行体（Kind=worker，见 runUnattendedWorker）。少了这两条核对，「打断本轮」
// 就成了一把能作废账号内任意在途调用的钥匙：作废一个执行体调用会让它所属的工单被
// settleUnattendedFailure 判成失败——用户只是想插一句话，工单却报废了。
//
// 核对条件与 stopProjectLeadCalls 逐字一致：同一个 owner、同一场行动、Kind=lead。
func (r *headlessLeadRouter) stopProjectLeadCall(
	owner, projectID, reqID string,
) (string, headlessStopOutcome) {
	if owner == "" || projectID == "" {
		return "", headlessStopNotFound
	}
	return r.stopScoped(reqID, func(scope headlessCallScope) bool {
		return scope.owner == owner && scope.projectID == projectID &&
			scope.kind == HeadlessKindLead
	})
}

// stopScoped 是两种停止的共同实现：归属条件由调用方给出，其余（原子性、尾迹、隔离）一致。
func (r *headlessLeadRouter) stopScoped(
	reqID string,
	inScope func(headlessCallScope) bool,
) (string, headlessStopOutcome) {
	r.mu.Lock()
	entry, found := r.pending[reqID]
	if !found || !inScope(scopeOfHeadlessCall(entry.call)) {
		trace, seen := r.traces[reqID]
		r.mu.Unlock()
		if seen && inScope(trace.scope) {
			return "", headlessStopAlreadyReturned
		}
		// 不在归属范围内的、或者压根没有过：两种都说「没有这么一次」。
		// 不确认一个不属于调用者的标识是否存在，是这条面上最基本的隔离。
		return "", headlessStopNotFound
	}
	scope := scopeOfHeadlessCall(entry.call)
	delete(r.pending, reqID)
	r.traceLocked(reqID, scope, true)
	machineID := entry.call.MachineID
	settled := cloneHeadlessCall(entry.call)
	r.mu.Unlock()
	// 🔴 被停掉的那次，过程恰恰是最该留的：用户要知道它停之前做到哪了。
	r.settle(settled)
	entry.ch <- wire.RemoteAgentResponse{
		ReqID: reqID, Status: wire.RemoteStatusError, Error: headlessStoppedMessage,
	}
	return machineID, headlessStopAborted
}

// stoppedHeadlessCall 是一次刚被停掉的调用：还要向目标机发取消帧把真实进程收割掉。
type stoppedHeadlessCall struct {
	ID        string
	MachineID string
}

// stopProjectLeadCalls 停掉一场行动名下所有在途的**领队**调用。
//
// 🔴 只停领队，不碰执行体：终止一场行动的语义是「不再往下派新的活，正在跑的那一步跑完」。
// 执行体手上那一步属于「正在跑的那一步」，领队这一轮评估不是。
func (r *headlessLeadRouter) stopProjectLeadCalls(owner, projectID string) []stoppedHeadlessCall {
	if owner == "" || projectID == "" {
		return nil
	}
	r.mu.Lock()
	targets := make([]string, 0, 2)
	for reqID, entry := range r.pending {
		if entry.call.Owner != owner || entry.call.ProjectID != projectID {
			continue
		}
		if entry.call.Kind != HeadlessKindLead {
			continue
		}
		targets = append(targets, reqID)
	}
	r.mu.Unlock()
	stopped := make([]stoppedHeadlessCall, 0, len(targets))
	for _, reqID := range targets {
		if machineID, outcome := r.stopWithOutcome(owner, reqID); outcome == headlessStopAborted {
			stopped = append(stopped, stoppedHeadlessCall{ID: reqID, MachineID: machineID})
		}
	}
	sort.Slice(stopped, func(i, j int) bool { return stopped[i].ID < stopped[j].ID })
	return stopped
}

const headlessLeadReqPrefix = "lead_"

func isHeadlessLeadReqID(reqID string) bool {
	return strings.HasPrefix(reqID, headlessLeadReqPrefix)
}

type headlessLeadCall struct {
	BotRunID     string
	MaxBudgetUSD float64
	PreloadTools []string
	Owner        string
	ProjectID    string
	MachineID    string
	Agent        string
	Workspace    string
	Purpose      string
	// SourceApp / SourceName 标记第三方委托来源；只进调用审计元数据，不进目标 daemon 的 prompt。
	SourceApp  string
	SourceName string
	// NodeIDs 说明这一次调用花在哪些节点上。
	//
	// 🔴 领队调用上界默认不限（拍板事项 5），所以**可见性就是唯一的护栏**：
	// 必须能看到累计调用了几次、每次花在哪个节点上，而不是只给一个总数。
	NodeIDs []string
	Prompt  string
	// Schema 是要求最终响应遵守的 JSON Schema 原文。四家 CLI 能按它约束形状；
	// 其余五家由这里的自校验与重试兜住。
	Schema string
	// Validate 把原始文本解析成调用方要的结构。返回 error 即形状不对，触发重试。
	Validate func(raw string) error

	// ── 以下是可见性与承载参数：同一条一次性通道现在既跑领队，也跑
	// 无人值守的执行体，两者对用户都必须是看得见、停得掉的。──

	// Model / Effort 是这次调用要用的模型与思考深度（都可空 = 没要求）。
	// relay 不认识各家的取值形态，只原样传到目标机；那家没有已核实的写法时调用照常跑，
	// 由 daemon 在响应里如实回报「这一项没生效」。
	Model  string
	Effort string
	// Kind 区分领队与执行体。空 = 领队（本字段引入前的全部调用都是领队）。
	Kind string
	// Title 是在界面上代表这次调用的那句话。调用方给什么这里就显示什么，
	// 但必须**短**——它是标题位，不是正文位。
	Title string
	// WorkOrderID / DelegatedTaskID / Attempt 让一次执行体调用能被追回它所属的那件活。
	WorkOrderID     string
	DelegatedTaskID string
	Attempt         uint32
	// ExecutionID 是这次无人值守执行的标识（`ux_…`），与工单的 SessionID 同一个值。
	// 执行体求助时靠它把问话挂回「那一次执行」，见 HeadlessCall.ExecutionID。
	ExecutionID string
	// PrevReason 是上一次同一件事失败的原因码，随可见快照上界面。
	PrevReason string
	// Timeout 是本次调用的预算；零值回落领队的 180s。执行一件真活比读上下文久得多，
	// 所以执行体必须能自己声明，而不是被领队的预算裁掉。
	Timeout time.Duration
	// MaxAttempts 只控制输出形状或响应契约不合法时的重试数；零值回落通用上界。route 至多允许
	// 一次修复重试，避免把内部路由解释直接交给用户，同时不把简单分流扩张成开放式多轮对话。
	MaxAttempts int
	// PermissionMode 是一次性调用的放行策略档；零值回落只读。
	//
	// 🔴 它只在**收窄**方向上可用：调用方要更宽的档必须自己论证，且要过目标机的
	// 已核实写法表——没有已核实写法的一家宁可拒绝，也不悄悄用原生默认跑起来。
	PermissionMode string
	// ContextPolicy 控制 CLI 启动时是否装载用户级规则、skill 与插件。route 的首轮只做意图分类，
	// 必须用 minimal；真正执行时再由目标 worker 按任务需要读取仓库规则与相关 skill。
	ContextPolicy string
	// Locale 是这次调用发出的语言：空值由 callHeadlessLead 按 call.Owner
	// 的账号当前语言补上；en 时 prompt 开头加一句语言声明。
	Locale agenttext.Locale
}

type headlessLeadResult struct {
	CostUSD   *float64
	Status    string
	ErrorCode string
	Raw       string
	Attempts  int
	Duration  time.Duration
	// BodyReceived 只回答目标进程有没有交回任何正文；正文内容不进入持久回执。
	BodyReceived bool
	// SchemaDropped 说明这一次是**去掉 schema 之后**才跑成的（见 callHeadlessLead 的降级）。
	// 它进调用审计：一家 CLI 开始需要降级，就是它的 schema 形态该重新核实的信号。
	SchemaDropped bool
	// UnappliedOptions 是目标机回报的「要求了但没生效」的可选项。
	// 它不是错误——调用跑完了，只是这一家没有已核实的写法。调用方据此如实告诉用户。
	UnappliedOptions []string
}

// callHeadlessLead 起一次领队，拿到结构化结果就结束。
func (a *App) callHeadlessLead(
	ctx context.Context,
	call headlessLeadCall,
) (result headlessLeadResult, err error) {
	started := time.Now()
	defer func() {
		if a.audit == nil {
			return
		}
		detail := url.Values{}
		detail.Set("purpose", strings.TrimSpace(call.Purpose))
		kind := strings.TrimSpace(call.Kind)
		if kind == "" {
			kind = HeadlessKindLead
		}
		detail.Set("kind", kind)
		detail.Set("agent", strings.TrimSpace(call.Agent))
		detail.Set("attempts", strconv.Itoa(result.Attempts))
		duration := result.Duration
		if duration <= 0 {
			duration = time.Since(started)
		}
		detail.Set("durationMs", strconv.FormatInt(duration.Milliseconds(), 10))
		if call.ProjectID != "" {
			detail.Set("projectId", call.ProjectID)
		}
		if call.WorkOrderID != "" {
			detail.Set("workOrderId", call.WorkOrderID)
		}
		if call.DelegatedTaskID != "" {
			detail.Set("taskId", call.DelegatedTaskID)
		}
		if call.SourceApp != "" {
			detail.Set("sourceApp", call.SourceApp)
		}
		if call.SourceName != "" {
			detail.Set("sourceName", call.SourceName)
		}
		if result.SchemaDropped {
			// 一家 CLI 开始需要降级，就是它的 schema 形态该重新核实的信号——不留痕就没人会发现。
			detail.Set("schemaDropped", "1")
		}
		outcome := "ok"
		if err != nil {
			outcome = "error"
			detail.Set("errorCode", headlessAuditErrorCode(err))
		}
		a.audit.Log(AuditEntry{
			Kind: AuditHeadlessCall, Actor: call.Owner, MachineID: call.MachineID,
			Target: call.Agent, Result: outcome, Detail: detail.Encode(),
		})
	}()
	// 一次性调用在发出时取账号当前值：调用方没指定就按 owner 的账号语言补上。
	if call.Locale == "" {
		call.Locale = a.accountAgentLocale(call.Owner)
	}
	basePrompt := call.Prompt
	if call.Locale == agenttext.EN {
		basePrompt = agenttext.T(call.Locale, "instr.user_language", nil) + "\n\n" + basePrompt
	}
	if a.hub == nil || call.MachineID == "" || call.Agent == "" {
		return headlessLeadResult{}, errHeadlessLeadUnavailable
	}
	if !a.hub.DaemonOnline(call.MachineID) {
		return headlessLeadResult{}, errHeadlessLeadUnavailable
	}
	started = time.Now()
	var lastErr error
	var lastRaw string
	bodyReceived := false
	// schemaDropped：本次调用已经降级过一次，不再降第二次。
	schemaDropped := false
	maxAttempts := call.MaxAttempts
	if maxAttempts <= 0 || maxAttempts > maxHeadlessLeadAttempts {
		maxAttempts = maxHeadlessLeadAttempts
	}
	// 「这一项没生效」要能活到函数的每一个出口，包括循环之外那个兜底返回。
	var lastUnapplied []string
	var response wire.RemoteAgentResponse
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		prompt := basePrompt
		if attempt > 1 && lastErr != nil {
			// 重试时把上一次哪里不对讲清楚。原样再问一遍多半会得到同样的坏形状。
			prompt = basePrompt + "\n\n上一次的回复没能按要求的结构给出（" + lastErr.Error() +
				"）。请只输出符合要求的那一个 JSON 对象，不要附加任何解释文字。"
		}
		response = wire.RemoteAgentResponse{}
		raw, unapplied, err := a.invokeHeadlessLeadOnce(ctx, call, prompt, &response)
		lastRaw = raw
		if len(unapplied) > 0 {
			lastUnapplied = unapplied
		}
		if strings.TrimSpace(raw) != "" {
			bodyReceived = true
		}
		if err != nil {
			// 🔴 目标 CLI 把这条命令当场拒了（非 0 退出），而这一次调用里**唯一由我们塞进去
			// 的可疑参数**就是 --json-schema / --output-schema：各家的取值形态（原文还是文件）
			// 与 schema 方言并不一致，一次 CLI 升级就能让整条领队链路断掉——2026-08-19 生产
			// 实撞：codex 的严格模式因 required 没列全而 400，行动一步都开不出去。
			//
			// 去掉 schema 再试一次：形状要求在提示词正文里本来就写着（见 renderInitialPlanPrompt），
			// 落地前还有这里的自校验与重试兜着。只降一次，且只对「进程失败」降——
			// 超时、目标离线、越权、用户按停都不是它，降级只会白花一次调用。
			if call.Schema != "" && !schemaDropped && attempt < maxAttempts &&
				headlessAuditErrorCode(err) == "process_failed" {
				schemaDropped = true
				call.Schema = ""
				a.log.Warn("relay: 目标 CLI 拒了带 schema 的领队调用，去掉 schema 重来一次")
				continue
			}
			// 超时、目标离线、进程失败：这些重试也没用，直接如实回。
			//
			// UnappliedOptions 也要带回去。目标机在**起进程那一刻**就知道
			// 「你要的模型/思考深度在这一家没有已核实的写法」，这件事与这次跑成没跑成无关。
			// 此前只有成功那个返回点带它，于是失败时那句「这一项没生效」被整个吞掉——
			// 而排查失败恰恰最需要它（2026-09-02 实际运行验证 ap_036f1af2：审查工单失败，
			// unapplied_options 落成 NULL，库里看到的是「你要了 nemotron-3-ultra-free」，
			// 而它从来没生效过，实际跑的是 opencode 自己的默认模型）。
			return headlessLeadResult{
				Raw: lastRaw, Attempts: attempt, Duration: time.Since(started), SchemaDropped: schemaDropped,
				UnappliedOptions: unapplied, BodyReceived: bodyReceived,
				CostUSD: response.CostUSD, Status: response.Status, ErrorCode: response.ErrorCode,
			}, err
		}
		if call.Validate != nil {
			if validateErr := call.Validate(raw); validateErr != nil {
				lastErr = validateErr
				// 形状不合法时留证。
				//
				// 在这之前，一次形状失败留下的全部线索就是一句 `unknown field "type"`——
				// 领队究竟吐了什么，日志没有、库里没有、审计也没有。2026-08-24 那次连栽三趟、
				// 耗掉 11 分钟，事后只能靠手跑真机去猜它可能是什么形状。
				// 判断能不能修，第一步是看得见；这条日志就是那第一步。
				a.log.Warn("relay: 领队产出形状不合法",
					zap.String("project", call.ProjectID),
					zap.String("purpose", call.Purpose),
					zap.Int("attempt", attempt),
					zap.Error(validateErr),
					zap.String("rawHead", leadRawForDiagnosis(raw)))
				continue
			}
		}
		return headlessLeadResult{
			Raw: raw, Attempts: attempt, Duration: time.Since(started), SchemaDropped: schemaDropped,
			UnappliedOptions: unapplied, BodyReceived: bodyReceived,
			CostUSD: response.CostUSD, Status: response.Status, ErrorCode: response.ErrorCode,
		}, nil
	}
	return headlessLeadResult{
		Raw: lastRaw, Attempts: maxAttempts, Duration: time.Since(started), SchemaDropped: schemaDropped,
		UnappliedOptions: lastUnapplied, BodyReceived: bodyReceived,
	}, fmt.Errorf("%w: %v", errHeadlessLeadBadShape, lastErr)
}

// leadRawForDiagnosis 把领队的原始产出裁成一段可以进日志的诊断样本。
//
// 只取头部：形状错几乎总在开头就看得出来（多包了一层信封、吐的是事件流、带了围栏、
// 整篇是自由文本）。裁短也是为了别把一份几十 KB 的产出灌进日志。
// 走 redact 过一道：领队的产出里可能带用户目标原文与路径。
const leadRawDiagnosisRunes = 400

func leadRawForDiagnosis(raw string) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return agenttext.T(agenttext.ZH, "d1.diagnosis.empty", nil)
	}
	text = redact.String(text)
	runes := []rune(text)
	if len(runes) > leadRawDiagnosisRunes {
		return string(runes[:leadRawDiagnosisRunes]) + agenttext.T(agenttext.ZH, "d1.diagnosis.truncated", agenttext.P{"count": len(runes)})
	}
	return text
}

func headlessAuditErrorCode(err error) string {
	if denial, ok := err.(remoteShellDenial); ok {
		return denial.Error()
	}
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errHeadlessLeadStopped),
		strings.Contains(err.Error(), headlessStoppedMessage):
		return "stopped"
	case err.Error() == errSwitchModelNotListed:
		return errSwitchModelNotListed
	case errors.Is(err, errHeadlessLeadTimeout):
		return "timeout"
	case errors.Is(err, errHeadlessLeadUnavailable):
		return "target_unavailable"
	case errors.Is(err, errHeadlessLeadScopeDenied):
		return "scope_denied"
	case errors.Is(err, errHeadlessLeadMachinePurpose):
		return machinePurposeStartDenied
	case errors.Is(err, errHeadlessLeadBadShape):
		return "invalid_result_shape"
	case errors.Is(err, errHeadlessLeadProcessFailed):
		return "process_failed"
	case strings.Contains(strings.ToLower(err.Error()), "exit"):
		return "process_failed"
	default:
		return "execution_failed"
	}
}

// 返回值第二项是目标机回报的「要求了但没生效」的可选项。
func (a *App) invokeHeadlessLeadOnce(
	ctx context.Context,
	call headlessLeadCall,
	prompt string,
	received *wire.RemoteAgentResponse,
) (string, []string, error) {
	if code := a.checkAgentLaunch(call.Owner, call.MachineID, call.Agent, true, true); code != "" {
		return "", nil, errors.New(code)
	}
	// 🔴 领队调用**也要过准入**：机器归属、该机的 agent scope、工作区 jail 一样都不能少。
	//
	// 这条路不经 daemon 转发，是 relay 自己直发的——最容易忘。忘掉的后果是一条绕过全部
	// scope 检查的执行通道：用户后来把某台机上的这家 agent 收回了、把工作区收窄了，
	// 在跑的行动照样按老配置调用它，而且不带工作区策略下去，目标机也就无从设限。
	// 起会话那条路一直是这么把关的，这条不能是例外。
	_, policy, allowed, scopeErr := a.remoteTargetWithinEffectiveScope(
		call.Owner, call.MachineID, call.Agent, call.Workspace, "", true, false,
	)
	if scopeErr != nil {
		if _, ok := scopeErr.(remoteShellDenial); ok {
			return "", nil, scopeErr
		}
		return "", nil, errHeadlessLeadUnavailable
	}
	if !allowed {
		return "", nil, errHeadlessLeadScopeDenied
	}
	if !a.daemonCanEnforceWorkspacePolicy(call.MachineID, policy) {
		// 这台 daemon 还兜不住工作区限制：宁可不调，也不把一条不设限的调用发下去。
		return "", nil, errHeadlessLeadScopeDenied
	}
	// 🔴 设备用途闸（· S2-14）：这是 relay 自己直发无头调用的唯一出口——领队、执行体、外部应用的
	// route 分类器、记忆整理都从这里出去。环境机 / 生产机不用来跑智能体，在入口处统一拦，
	// 不靠每个调用方各自记得查（漏一个就是一条绕过用途的执行通道）。
	if code, _ := a.denyMachinePurpose(call.Owner, call.MachineID); code != "" {
		if code == machinePurposeUnavailable {
			return "", nil, errHeadlessLeadUnavailable // 暂时确认不了用途：按目标暂不可用处理，稍后会重试
		}
		return "", nil, errHeadlessLeadMachinePurpose
	}

	timeout := call.Timeout
	if timeout <= 0 {
		// 没有显式预算时按这次调用的思考深度给：领队可以被单独配成
		// xhigh，而 xhigh 拟一份计划本来就比默认档久得多。
		timeout = leadTimeoutForEffort(call.Effort)
	}
	permissionMode := strings.TrimSpace(call.PermissionMode)
	if permissionMode == "" {
		permissionMode = headlessLeadPermissionMode
	}
	kind := call.Kind
	if kind == "" {
		kind = HeadlessKindLead
	}
	startedAt := time.Now()

	reqID := headlessLeadReqPrefix + uuid.NewString()
	ch, ok := a.headlessLeadReqs.register(reqID, HeadlessCall{
		Owner: call.Owner, ProjectID: call.ProjectID, WorkOrderID: call.WorkOrderID,
		BotRunID: call.BotRunID,
		Kind:     kind, Purpose: call.Purpose,
		Title: call.Title, MachineID: call.MachineID, Agent: call.Agent,
		Attempt: call.Attempt, PrevReason: call.PrevReason,
		ExecutionID: call.ExecutionID,
		StartedAt:   startedAt, Deadline: startedAt.Add(timeout),
	})
	if !ok {
		return "", nil, errHeadlessLeadUnavailable
	}
	defer a.headlessLeadReqs.cancel(reqID)

	// 生态连接的工具面与凭据：**只给领队**。
	//
	// 领队的工单第一句常常是「先读取 project tracker MCP 项目 …、文档应用当前原文」，而此前整条无人值守
	// 链路一个 app MCP 都没有——那些工具只注入给 PTY 会话。2026-08-25 行动 ap_df7fdbc1 里
	// 它因此读不到真源，开工记录只能如实写「未读取，documentId@version 未记录」。
	//
	// 不给执行体：调研属于规划，领队读完把事实写进工单就够了。每个执行体各自再读一遍，
	// 既多烧一次调用，也把 owner 的凭据面摊得更宽。
	//
	// 取不到不算失败——照常跑，只是这次没有那套工具（与 PTY 那条同一取舍：
	// 第三方连接坏了不该赔上这次调用）。
	var appMCP *wire.AppMCPAccess
	appEnv := map[string]string{}
	if kind == HeadlessKindLead {
		access, env := a.sessionAppProvider().AppMCPForSession(ctx, call.Owner, "headless")
		appMCP, appEnv = access, env
		if appMCP != nil && appMCP.Hub != nil {
			appMCP.Preload = append([]string(nil), call.PreloadTools...)
		}
	}
	frame, err := wire.NewFrame(wire.TypeRemoteAgentRequest, wire.RemoteAgentRequest{
		ReqID: reqID, TargetMachineID: call.MachineID, OriginActor: call.Owner,
		Agent: call.Agent, Workdir: call.Workspace, Prompt: prompt,
		MaxRuntimeSeconds: int64(timeout / time.Second),
		OutputSchema:      call.Schema,
		MaxBudgetUSD:      call.MaxBudgetUSD,
		Model:             strings.TrimSpace(call.Model),
		Effort:            strings.TrimSpace(call.Effort),
		// 工作区策略随请求下去，目标机据此设限——不带的话它无从判断。
		WorkspacePolicy: policy,
		// 🔴 默认领队档：能读能查，不代表能改；执行体要别的档必须自己声明。
		PermissionMode: wire.PermissionMode(permissionMode),
		ContextPolicy:  call.ContextPolicy,
		// 领队的查询工具面：机群、目录、项目位置，要用时自己问。
		//
		// 只给领队，不给执行体：执行体拿到的是一件定死了目标与工作区的活，
		// 它不需要挑机器；给它查询面只会诱导它去想「换一台跑」——那是编排的活。
		ToolProfile: leadToolProfile(kind, call.ContextPolicy),
		// 生态连接：工具面与凭据分两条走——桥定义进 argv/配置，token 只进每进程密钥通道。
		AppMCP: appMCP,
		AppEnv: appEnv,
		// 用户贴在这场行动上的图：领队要读懂他说的是哪儿不对，
		// 执行体要照着改——两条链都该看得到图。
		Images: a.headlessCallImages(ctx, call.Owner, call.ProjectID),
	})
	if err != nil {
		return "", nil, err
	}
	attemptCtx, cancelAttempt := context.WithTimeout(ctx, timeout+15*time.Second)
	defer cancelAttempt()
	a.headlessLeadReqs.runtimeRetryDeadline(reqID, time.Now().Add(timeout))
	if kind == HeadlessKindBot {
		if _, changed, err := a.bots.casRun(ctx, call.Owner, call.BotRunID, "running", "running", func(r *botRunRow) {
			r.ReqID = reqID
		}); err != nil || !changed {
			return "", nil, errHeadlessLeadUnavailable
		}
		wanted, err := a.botRunWanted(ctx, call.Owner, call.BotRunID)
		if err != nil {
			return "", nil, err
		}
		if !wanted {
			return "", nil, errHeadlessLeadStopped
		}
	}
	gen, err := a.sendHeadlessFrame(call.Owner, call.MachineID, frame)
	if err != nil {
		return "", nil, err
	}
	if kind == HeadlessKindBot && permissionMode == string(wire.PermissionModeAutomationWrite) {
		a.headlessLeadReqs.bindConn(reqID, gen)
		// 发出与记下之间连接就没了：善后那一遍没看到这条，这里补上。
		if a.hub.DaemonGen(call.MachineID) != gen {
			a.headlessLeadReqs.failBotConn(gen)
		}
	}
	var response wire.RemoteAgentResponse
	var waitErr error
	select {
	case response = <-ch:
	case <-attemptCtx.Done():
		waitErr = errHeadlessLeadTimeout
	}

	if waitErr != nil {
		return "", nil, waitErr
	}
	*received = response
	{
		if response.Status != wire.RemoteStatusOK {
			// 失败也要把「这一项没生效」带出去。
			//
			// 目标机在**起进程那一刻**就知道「你要的模型/思考深度在这一家没有已核实的写法」，
			// 它与这次跑成没跑成无关，而且失败排查恰恰最需要它。此前这几条失败分支一律
			// 返回 nil，于是那句话在最靠近源头的地方就被丢了——上面两层再怎么改都接不到。
			// 2026-09-02 实际运行验证 ap_036f1af2：失败工单的 unapplied_options 落成 NULL，
			// 库里看到「你要了 nemotron-3-ultra-free」，而 stderr 头部是 glm-5.3。
			unapplied := response.UnappliedOptions
			// 被用户按停的那一支要能被 errors.Is 认出来：它不是失败，不吃重试预算。
			if a.headlessLeadReqs.wasStopped(reqID) {
				return "", unapplied, errHeadlessLeadStopped
			}
			message := strings.TrimSpace(response.Error)
			if message == "" {
				message = agenttext.T(agenttext.ZH, "d1.legacy.host_call_failed", nil)
			}
			result, failure := headlessLeadFailure(response, message)
			return result, unapplied, failure
		}
		// 目标机回报的「这一项没生效」原样带回：它不是错误，调用跑完了——但用户得知道
		// 他在机器上写的那句「要求调用模型 X」这一次没能落到实处。
		return strings.TrimSpace(response.Result), response.UnappliedOptions, nil
	}
}

// headlessLeadFailure 把目标机回报的失败归进调用方认的几类。
// 超时的响应可能带着目标进程被收割前最后说的话（daemon 原样带回），它随错误一起交出去：
// 执行体那条链会把它收成报告，领队那条链只进审计。
func headlessLeadFailure(response wire.RemoteAgentResponse, message string) (string, error) {
	code := response.ErrorCode
	if response.NoFinalMessage {
		code = wire.RemoteAgentErrorResultMissing
	}
	switch code {
	case wire.RemoteAgentErrorTimeout:
		return strings.TrimSpace(response.Result), fmt.Errorf("%w: %s", errHeadlessLeadTimeout, message)
	case wire.RemoteAgentErrorResultMissing:
		return "", fmt.Errorf("%w: %s", errHeadlessLeadBadShape, message)
	case wire.RemoteAgentErrorStartFailed, wire.RemoteAgentErrorProcessFailed,
		wire.RemoteAgentErrorVersionUnsupported, wire.RemoteAgentErrorLoginRequired,
		wire.RemoteAgentErrorQuotaExhausted, wire.RemoteAgentErrorUnreachable:
		return "", fmt.Errorf("%w: %s", errHeadlessLeadProcessFailed, message)
	}
	return "", errors.New(message)
}

// headlessCallImages 把这场行动的图换成这一次调用能用的引用。
//
// 🔴 图存在持久层，而 daemon 那条**已经存在且已鉴权**的取图通道认的是暂存引用
// （per-machine token → owner，与上传者 owner 比对）。所以这里把字节重新放一份进暂存、
// 只把引用发下去：控制面帧上限 4 MB，一张截图就能把它撑爆。
//
// 取不到图不让这次调用失败——它只是这一次没看到图，比整件活做不成好得多。
func (a *App) headlessCallImages(
	ctx context.Context,
	owner, projectID string,
) []wire.RemoteAgentImage {
	if a.actionImages == nil || strings.TrimSpace(projectID) == "" {
		return nil
	}
	listed, err := a.actionImages.ListActionImages(ctx, owner, projectID)
	if err != nil || len(listed) == 0 {
		return nil
	}
	out := make([]wire.RemoteAgentImage, 0, len(listed))
	for _, item := range listed {
		image, err := a.actionImages.GetActionImage(ctx, owner, item.ID)
		if err != nil || len(image.Bytes) == 0 {
			continue
		}
		url, err := a.stageAttachmentOSS(ctx, owner, image.Mime, image.Bytes)
		if err != nil {
			continue
		}
		out = append(out, wire.RemoteAgentImage{GetURL: url, Name: image.Name, Mime: image.Mime})
	}
	return out
}

// headlessLeadPermissionMode 是领队一次性调用的放行策略档。
//
// 🔴 从 "readOnly" 改成 "lead"，是因为「只读」在各家不是同一件事，而领队要的两样能力
// 恰好被劈开了：claude 的 `--permission-mode plan` 跑得了只读命令，却**一律拒绝 MCP 工具**
// （真机核实见 daemon 的 headlessPermissionLead 注释）——领队因此既看不了现场，
// 也用不了查询工具，只能凭提示词里那几行字拟计划。
//
// 领队档比只读**宽**（claude 上落到 auto）。这一点必须写在明处：真正兜住「领队不许自己派活」
// 的从来不是文件权限，而是**不给它任何派发工具**——relay 是唯一派发者（架构基线），
// 工具面白名单在 daemon 与 relay 各有一道。
//
// 没有已核实领队档写法的一家，daemon 侧回落只读；那时它就是一次普通的只读调用。
const headlessLeadPermissionMode = "lead"

// leadToolProfile 决定这次调用挂哪一套工具面。
//
// 两档：
//
//   - 领队（HeadlessKindLead）→ 只读查询那一套，渐进式披露用。
//
//   - 记忆整理（HeadlessKindDigest）→ 记忆三层那一套。
//     🔴 它必须挂：提炼的提示词写着「正文自己去 read_archive 取」，
//     没有工具面就等于让模型去找一个不存在的东西。
//
//   - 无人值守执行体（HeadlessKindWorker）→ 执行体那一套。
//     🔴 它以前是空的，注释写着「不挂，理由见调用处」——而那个理由（不给执行体派活能力）
//     成立，结论却过头了：不给它派活，不等于连**问一句**都不给。
//     2026-08-25 行动 ap_df7fdbc1 里执行体撞墙后没有任何提问通道，只能把「我做不到」
//     写进报告，那一轮就这么废了。派活那几件仍然一件都不给（daemon 侧还有一道白名单闸）。
//
// 一条否决：
//   - ContextPolicy=minimal —— 那一档的语义就是「只看显式 prompt，什么都不加载」，
//     route 分类器用它做一次轻量判断。给它工具等于把轻量分类变成开放式调研。
func leadToolProfile(kind, contextPolicy string) string {
	if contextPolicy == "minimal" {
		return ""
	}
	switch kind {
	case HeadlessKindLead:
		return wire.ToolProfileLead
	case HeadlessKindDigest:
		return wire.ToolProfileMemory
	case HeadlessKindWorker:
		return wire.ToolProfileWorker
	case HeadlessKindBot:
		return wire.ToolProfileBot
	}
	return ""
}

// ── 领队产出的两种形状 ──────────────────────────────────────────────────────

// leadPlanProposal 是领队产出的计划。字段名与 JSON Schema 一一对应。
type leadPlanProposal struct {
	// Title 是领队给这场行动起的名字（只在第一版安排里问）。
	//
	// 🔴 在此之前标题是**用户正文的前几十个字**，于是列表里挂着「kite当前点击记忆设置里的
	// "现在整理一次"，没有任何的反应，我就点了很多次。这不对，存在进行中…」。
	// 领队本来就要读完整段正文才拟得出计划，顺手起个名字是零额外成本的一步。
	// 领队没给或给坏了都不影响这份计划落库——那时保留原来的名字。
	Title     string             `json:"title,omitempty"`
	Objective string             `json:"objective"`
	Summary   string             `json:"summary,omitempty"`
	Nodes     []leadPlanNodeSpec `json:"nodes"`
	// NoWorkNeeded / Answer —— 「这件事不用派活」的**显式**声明。
	//
	// 🔴 零个节点此前只需 summary 非空就放行（判据 C3 的原意：领队看完认为不用派活、答案就在那段话里）。
	// 但「领队真的答完了」与「领队退化成一句开场白」在数据上长得一模一样——2026-08-24 实验场实拍：
	// 领队连着三次形状失败后，第四次交回 nodes=[] + summary=「正在读取适用规程并核实…」，
	// 于是这场行动被判 completed 并推送「跑完了」，而它一件事都没做。
	//
	// 分不出来就不能靠猜。改成要它**自己说**：不派活时必须把 NoWorkNeeded 置为 true，
	// 并把交给用户的完整答复写进 Answer。少任何一样，零节点就是形状不合法、照常重试——
	// relay 只认显式信号，不去揣摩一段话是结论还是过程。
	NoWorkNeeded bool `json:"noWorkNeeded,omitempty"`
	// NoWorkReason 说明零节点的**来由**：not_needed 还是 cannot_plan。
	//
	// 🔴 光有 NoWorkNeeded 这个布尔不够。2026-09-02 生产实况（ap_46b75047）：领队规划完
	// 就收场，摘要里写得明明白白「本轮没有合法的 recommendedTargets，不能生成会在派发前
	// 通过校验的节点」——它按契约置了 noWorkNeeded=true（否则形状不合法），于是这场
	// 「一件事都没做成」的行动落终态 completed，用户在列表里看到「已完成」。
	//
	// 那次没有酿成误导，是因为 answer 那段话诚实。但状态本身在说谎，而终态是用户扫列表时
	// 唯一会看的东西——不能指望他每场都点进去读结论。分流的依据必须由领队**自己说出来**，
	// 不能从摘要的语气里猜（那正是 用 NoWorkNeeded 取代「summary 非空」的理由）。
	NoWorkReason string `json:"noWorkReason,omitempty"`
	// Answer 是**交给用户的结论**（起用于 noWorkNeeded， 起也用于收尾）。
	//
	// 🔴 上一版这个字段的契约写着「只有 noWorkNeeded=true 时才填……其余情况留 null」，
	// 于是只要行动真的派了活，领队就没有任何位置写下结论。2026-08-28 生产实拍：
	// 一场 43 分钟、三步全部通过的行动，它真正的结论是一句「这缺陷 17 天前已被修掉，
	// 所以什么都没做」——界面上没有一处说它，用户要读完三份报告（一份 18439 字）自己拼。
	//
	// 现在它有两种成立的时机：不用派活（就此结束），以及活干完了（这一版全部到终态、
	// 不再新增）。两者的共同点是「这场行动到此为止」，所以它是同一件东西：终局结论。
	Answer string `json:"answer,omitempty"`
	// FieldNotes 是这一轮确认过的**现场事实**，交给下一轮的自己。
	//
	// 🔴 领队是一次性调用，每轮都是全新的进程。2026-08-28 实测：轻量场只有 2 个节点，
	// 领队却占了整场 27 分钟的 48.3%，而那些时间的大头是每轮重新认识一遍现场。
	// 这个字段让它把「已经查清楚的」带给下一轮的自己。
	FieldNotes string `json:"fieldNotes,omitempty"`
	// Verdicts 是对**刚交回报告、还没验收**的那些节点的裁决。
	//
	// 🔴 工具面退役后，验收必须在这里做。它不能自动通过——「执行方说做完了就等于做完了」
	// 正是 .x 反复踩过的坑；也不能没人管，那样节点会永远停在等验收上。
	// 领队评估与验收因此合并成同一次调用：它本来就要读那份报告才能评估进展。
	Verdicts []leadNodeVerdict `json:"verdicts,omitempty"`
}

type leadNodeVerdict struct {
	NodeID   string `json:"nodeId"`
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}

type leadPlanNodeSpec struct {
	ID string `json:"id"`
	// Title 是这一步的名字。界面上的步骤列表、执行会话名都取它——不是 Objective 的开头几十个字。
	Title              string   `json:"title"`
	Objective          string   `json:"objective"`
	AcceptanceCriteria []string `json:"acceptanceCriteria,omitempty"`
	ConcurrencySafe    bool     `json:"concurrencySafe,omitempty"`
	// Model / Effort（口径见）：**只在这一步确实要用别的模型时才填**。
	//
	// 🔴 默认留空，走用户在束策略里选好的那个值——那才是准确值。 原本让领队从
	// 「要求调用模型：opus 4.8 max」这类自然语言里转译，2026-08-20 本机实测证明这条路不通：
	// copilot 只认 `claude-opus-4.8`，转译出来的 `opus-4.8` / `claude-opus-4-8` 一个都不认识。
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	// Attended 已从 schema 撤下（「行动哪来的终端？」）。
	//
	// 它此前唯一的作用是让这一步起一个**真 PTY 会话**——而行动是用户点完就走的，
	// 领队不知道人在不在，标出来的结果就是一个没有人会去看的终端。字段留着只为解码
	// 存量计划；领队不再被问这一项，派发也不再看它（orchestrator_harness.go 那处）。
	Attended bool `json:"attended,omitempty"`
	// Redo 是领队要求**重做一个已经做完的步骤**。
	//
	// 🔴 没有它，「打回」这条指令在契约里无处安放。2026-08-28 实际运行验证
	// （行动 ap_4bfc3dd7）：领队收尾轮明写「本版打回 n4/n5/n7/n8 串行补齐」，
	// n7 独立审查给的是 changes + 3 项 blocker，n8 自报「未收口」——
	// 而八个节点全部按 done 继承下来，行动当场判 completed。
	// 三个 agent 都如实说了不合格，唯独状态是绿的。
	//
	// 为什么改名不算：`carryActionPlanNodeState` 按 id 认人、按 objective 兜底，
	// 认出来就继承 done——那是为了防「领队改个名字把做完的活重跑一遍」，
	// 而收尾轮的意义恰恰是**看完做完的结果再判定它合不合格**。两者只能靠一个显式字段分开。
	Redo bool `json:"redo,omitempty"`
	// WritesFiles / IndependentReview —— 「这一步该不该派出去」的两条自陈。
	//
	// 🔴 用户 2026-08-29：「小任务让领队一次会话直接做完算了，列出计划既浪费时间质量还差，
	// 杀鸡用牛刀。」方向成立，但**判据不能按任务大小切**：
	//
	//   - 「小」是模糊的，而领队对自己的估计一向偏乐观——同一场里它还判断过「已打回三个
	//     实现节点」，然后一步都没重做（A1）。把「要不要走完整流程」交给这种判断会滑坡。
	//   - 改代码的小任务领队做不了：`stopdetail-regression` 看着最小（5.6 分钟），
	//     但它的 A/B 注入要改枚举再改回来——那是**写**。要让领队做就得给它写权限，
	//     而领队是唯一一个每轮都在跑、且直接读用户全部仓库的角色，这个档不能松。
	//
	// 所以判据是**这一步写不写文件**，正好压在领队既有的能力边界上（lead 档能读代码、
	// 翻目录、跑只读命令，不动文件）——不用改权限模型，只改「什么该排成节点」。
	//
	// 硬证据：那一场的 `attachment-evaluate` 跑了 416 秒、claude opus[1m]·xhigh，
	// 而**领队自己写给它的约束**是「本节点不修改 tracked 文件、不建 PR」。
	// 领队明知那是纯只读的活，仍为它派了一个最贵档位的执行体——而领队在 plan 那 508 秒里
	// 本来就在读同一个仓库。纯只读的活派执行体，是为「重新认识现场」付两遍钱。
	//
	// IndependentReview 是唯一的例外口：审查只读，但**独立性本身就是它的目的**，
	// 不能因为「省一次调用」把审查并回领队自己——那等于让写计划的人给自己打分。
	WritesFiles       *bool `json:"writesFiles,omitempty"`
	IndependentReview bool  `json:"independentReview,omitempty"`
	// ActionScopes 是领队对这一步「会动到什么」的声明。
	//
	// 领队照实写即可：写漏了会在派发前被拒（说清缺哪一项），写多了只会让这一步更早停到人。
	// 两种都比「派出去跑完一小时才发现做不成」便宜。
	ActionScopes []string `json:"actionScopes,omitempty"`
	// TaskKind 是这一步属于哪一类活（可空）。
	//
	// 🔴 只能从**提示词里那份词表**（用户自己在束策略里写过的「擅长 / 避免」）里选。自己编一个
	// 近义词出来与用户的词对不上，等于没标；选不出就留空，留空不参与匹配、也不是错误。
	TaskKind string `json:"taskKind,omitempty"`
	// CodeProjectID 是这一步在**哪个仓库/工作目录**里干活（可空 = 行动默认那个）。
	//
	// objective 只是任务正文，不能改变实际工作目录。填写这个字段可让 relay 根据目标电脑
	// 解析该项目的本地路径，避免把另一台电脑的绝对路径当作工作目录。
	CodeProjectID string `json:"codeProjectId,omitempty"`
	// Skip 是领队把这一步**标记为不做了**。
	//
	// 🔴 没有它，「跳过」这条指令在契约里同样无处安放（与 Redo 是同一类缺口）。
	// 2026-09-03 生产实撞：用户明说「那一步不要再排了，标为跳过」，领队照办的方式是
	// 把节点改名成「完整门禁跳过」、objective 写「记为 SKIP 且不再重派」，
	// 却仍留着 destructive 动作面——于是云鸢第二次向用户发关键变更问询：
	// 「『完整门禁跳过』这一步需要你本人点头：它要做的是撤不回来的改动」。
	// 一个什么都不做的跳过标记，要用户为「撤不回来的改动」签字。
	Skip               bool               `json:"skip,omitempty"`
	RecommendedTargets []ActionPlanTarget `json:"recommendedTargets,omitempty"`
	FallbackTargets    []ActionPlanTarget `json:"fallbackTargets,omitempty"`
	DependsOn          []string           `json:"dependsOn,omitempty"`
}

const (
	leadVerdictAccept  = "accept"
	leadVerdictChanges = "changes"
)

// decodeLeadJSON 从领队回复里取出那一个 JSON 对象。
//
// 允许一层 ```json 围栏——这是各家 CLI 最常见的一种包装；除此之外不做任何"猜测式"清洗：
// 猜错的代价是把一份坏计划当成好计划执行下去。
func decodeLeadJSON(raw string, dst any) error {
	text := strings.TrimSpace(raw)
	if text == "" {
		return errors.New("回复为空")
	}
	if fenced, ok := stripSingleJSONFence(text); ok {
		text = fenced
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return fmt.Errorf("不是要求的 JSON 结构：%w", err)
	}
	return nil
}

// stripSingleJSONFence 剥掉恰好一层 ```json 围栏。多层、或围栏外还有别的内容时原样返回。
func stripSingleJSONFence(text string) (string, bool) {
	if !strings.HasPrefix(text, "```") {
		return text, false
	}
	rest := strings.TrimPrefix(text, "```")
	if newline := strings.IndexByte(rest, '\n'); newline >= 0 {
		language := strings.TrimSpace(rest[:newline])
		if language != "" && !strings.EqualFold(language, "json") {
			return text, false
		}
		rest = rest[newline+1:]
	}
	end := strings.LastIndex(rest, "```")
	if end < 0 {
		return text, false
	}
	inner := strings.TrimSpace(rest[:end])
	if strings.TrimSpace(rest[end+3:]) != "" || strings.Contains(inner, "```") {
		return text, false
	}
	return inner, true
}

// validateInitialLeadPlan 校验**第一版**安排。
//
// 只有第一版允许零个节点：领队看完之后认为这件事不用派活、
// 答案就在它那段话里——那是一份成立的安排，不是一份坏计划。
//
// 但它必须是**领队自己声明**的：noWorkNeeded=true 且 answer 非空。
// 只看「summary 非空」放行过一次退化——领队交回 nodes=[] + summary=「正在读取适用规程并核实…」，
// 一句进行时的开场白，而这场行动就此被判「完成」并推送给用户。谁都没做错什么，
// 只是我们让一段话替它做了本该它自己做的声明。
//
// 中途评估**不放开**这一条：那时已经有节点在跑或已完成，一份空计划会把它们从计划里抹掉，
// 于是这场行动会被当成「跑完了」结算，而实际的活既没做完也没人再管。
func validateInitialLeadPlan(
	raw string,
	out *leadPlanProposal,
	leadMachineID string,
	projectID string,
) error {
	var proposal leadPlanProposal
	if err := validateLeadPlanShape(raw, &proposal, true, projectID); err != nil {
		return err
	}
	// 只读的活不该派执行体——判据是节点自陈的 writesFiles，
	// 不是任务大小（理由见 leadPlanNodeSpec.WritesFiles）。
	if err := validateLeadPlanNodeDelegation(proposal, leadMachineID, nil); err != nil {
		return err
	}
	if out != nil {
		*out = proposal
	}
	return nil
}

func validateLeadPlanShape(
	raw string,
	out *leadPlanProposal,
	allowNoNodes bool,
	projectID string,
) error {
	var proposal leadPlanProposal
	if err := decodeLeadJSON(raw, &proposal); err != nil {
		return err
	}
	proposal.Objective = strings.TrimSpace(proposal.Objective)
	if proposal.Objective == "" {
		return errors.New("缺少目标")
	}
	// 🔴 领队是个模型，它写长是常态，不是错误。这里把自由文本裁到存得下的长度，
	// 而不是把整份计划判为无效——形状对、内容有用，只是话说得多了些。
	//
	// 不裁的后果不是「报个错」而是**静默永久停摆**：计划存不进去，行动一个节点都没有，
	// 而这次调用已经被记成成功，于是再也不会重问。用户看到的是一场永远在跑却什么都不做的行动。
	proposal.Objective = truncateLeadText(proposal.Objective, maxActionPlanObjectiveRunes)
	proposal.Summary = truncateLeadText(strings.TrimSpace(proposal.Summary), maxActionPlanSummaryRunes)
	// 名字过标题位那把统一的尺子：取首行、剥控制字符、按显示上限截。
	// 🔴 名字拟坏了**不算这份计划无效**——那只是没名字，行动照旧能跑；
	// 判无效会让一份好计划被整份丢掉，代价完全不成比例。
	proposal.Title = actionDisplayTitle(proposal.Title)
	for i := range proposal.Nodes {
		proposal.Nodes[i].Objective = truncateLeadText(
			strings.TrimSpace(proposal.Nodes[i].Objective), maxActionPlanObjectiveRunes,
		)
		// 名字与正文同一条处理：裁到存得下的长度，而不是把整份计划判为无效。
		// 名字没写时留空——落库那一步会从正文首行兜一个出来（actionPlanNodeFallbackTitle）。
		proposal.Nodes[i].Title = truncateLeadText(
			strings.TrimSpace(proposal.Nodes[i].Title), maxActionPlanNodeTitleRunes,
		)
	}
	proposal.Answer = truncateLeadText(strings.TrimSpace(proposal.Answer), maxActionPlanSummaryRunes)
	if len(proposal.Nodes) == 0 {
		if !allowNoNodes {
			return errors.New("计划里一个节点都没有")
		}
		// 🔴 零节点必须是**它自己声明**的结果，不能靠我们从一段话里猜（见 leadPlanProposal.NoWorkNeeded）。
		// 2026-08-24 实验场：退化成开场白的那次，summary 非空、形状合法，于是行动被判「完成」。
		if !proposal.NoWorkNeeded {
			return errors.New("一个节点都没有：不派活就要显式把 noWorkNeeded 置为 true，并把完整答复写进 answer")
		}
		if proposal.Answer == "" {
			return errors.New("noWorkNeeded=true 时必须在 answer 里给出交给用户的完整答复")
		}
		// 零节点的**来由**同样要它自己说，理由与上面那条同源：
		// 「不用派活」和「派不出去」给用户的交代完全不同，一个是办成了、一个是一件事
		// 都没做成，而两者此前走同一条结算路、落同一个 completed。
		proposal.NoWorkReason = strings.TrimSpace(proposal.NoWorkReason)
		switch proposal.NoWorkReason {
		case ActionPlanNoWorkNotNeeded, ActionPlanNoWorkCannotPlan:
		default:
			return errors.New(
				"noWorkNeeded=true 时必须在 noWorkReason 里说清是哪一种：" +
					"not_needed（这件事不用派活，答案就在 answer 里）或 " +
					"cannot_plan（你规划不出可派发的节点，一件事都没做成）")
		}
		// answer **不再复制进 summary**。
		//
		// 让它走 summary 那条既有的路，是因为当时没有别的地方能放它。
		// 现在它有了自己的位置（`action_projects.final_answer` + 时间线上那条署名领队的
		// 「这件事的结论」，按 Markdown 渲染）。两处都留就是**同一段话显示两遍**：
		// 一遍在计划卡片里带着字面的 `**` 与 `[#297](…)`，一遍在结论里渲染好。
		//
		// summary 保持领队自己写的那句（可能为空）：它说的是「这一版安排是什么」，
		// 与「交给用户的结论」本就是两件事。
	} else if proposal.NoWorkNeeded {
		// 既说不用派活又给了节点：两个信号打架，按「有活要派」处理并把声明清掉，不让它影响收尾判定。
		proposal.NoWorkNeeded = false
		proposal.NoWorkReason = ""
	} else {
		// 有节点的正常计划：来由字段一律清空，别让一个悬着的值影响结算分流。
		proposal.NoWorkReason = ""
	}
	nodes := planNodesFromProposal(proposal)
	if _, ok := normalizeActionPlanNodes("validate", "validate", nodes); !ok {
		return errors.New("节点标识、依赖或目标不合法（依赖必须指向计划内的节点且不成环）")
	}
	if err := validateLeadPlanNodeShapes(proposal, projectID); err != nil {
		return err
	}
	for _, verdict := range proposal.Verdicts {
		if strings.TrimSpace(verdict.NodeID) == "" {
			return errors.New("裁决必须说清是哪一个节点")
		}
		if verdict.Decision != leadVerdictAccept && verdict.Decision != leadVerdictChanges {
			return errors.New("裁决只能是 accept 或 changes")
		}
	}
	if out != nil {
		*out = proposal
	}
	return nil
}

// validateLeadPlanNodeShapes 拦下几种**一眼就知道会出事**的节点形状。
//
// 三条都来自 2026-09-03 的生产审计，每一条都真的把一场行动卡住过：
//
//	① 节点 id 撞行动 id——领队把整场行动的 id 当成了一个步骤的 id，历史与状态从此对不上；
//	② 什么都不写的步骤却声明了要人拍板的动作面——云鸢照规矩停下来问用户，
//	   而那一步的 objective 自己写着「已经完成，不得再次运行」；
//	③ 标了跳过却还留着动作面——一个什么都不做的跳过标记，要用户为「撤不回来的改动」签字。
//
// 🔴 这些都是**形状**层面能判的：不需要读懂 objective 写了什么，也不该去猜。
func validateLeadPlanNodeShapes(proposal leadPlanProposal, projectID string) error {
	projectID = strings.TrimSpace(projectID)
	for _, spec := range proposal.Nodes {
		id := strings.TrimSpace(spec.ID)
		if projectID != "" && strings.EqualFold(id, projectID) {
			return fmt.Errorf(
				"节点 %s 的 id 与这场行动本身的 id 相同。步骤要有自己的 id——"+
					"用行动 id 当步骤 id 会让这一步与整场行动混成一个东西，"+
					"它的状态、历史和进度全都对不上。换一个能说明这一步在做什么的短 id",
				id,
			)
		}
		critical := wire.CriticalActionScopes(spec.ActionScopes)
		if spec.Skip {
			if len(critical) > 0 {
				return fmt.Errorf(
					"节点 %s 标了 skip（这一步不做了），却还留着要你我都停下来的动作面（%s）。"+
						"跳过的步骤什么都不动，actionScopes 要留空——"+
						"否则云鸢会为一件什么都不做的事去问用户要授权",
					id, strings.Join(critical, "、"),
				)
			}
			if spec.Redo {
				return fmt.Errorf("节点 %s 同时标了 skip 和 redo：不做了和推倒重做只能选一个", id)
			}
			continue
		}
		// 什么都不写的步骤不可能在发布、连生产、动凭据或做不可逆的改动。
		// writesFiles 没给（nil）时不判——那是「没说」，不是「说了不写」。
		if len(critical) > 0 && spec.WritesFiles != nil && !*spec.WritesFiles {
			return fmt.Errorf(
				"节点 %s 说它不改动任何文件（writesFiles=false），却声明了要用户本人点头的"+
					"动作面（%s）。这两件事不可能同时成立：发布、生产投放、取用凭据、"+
					"不可逆的改动没有一件是「什么都不写」做得到的。"+
					"这一步真要做那些事就把 writesFiles 置为 true；"+
					"如果它其实什么都不做（只是留个记录、或已经做完了），"+
					"就把 actionScopes 清空——需要的话用 skip 把它标成不做了",
				id, strings.Join(critical, "、"),
			)
		}
	}
	return nil
}

const (
	// 与 action_plan.go 的落库上界严格一致：一处放宽另一处就会在存的时候才炸。
	maxActionPlanObjectiveRunes = 8192
	maxActionPlanSummaryRunes   = 4096
)

func truncateLeadText(text string, max int) string {
	if utf8.RuneCountInString(text) <= max {
		return text
	}
	return strings.TrimSpace(string([]rune(text)[:max]))
}

// leadInitialPlanSchema 是**第一版**安排的 Schema：与 leadPlanSchema 只差一个 minItems。
//
// 第一版允许零个节点（"不用派活，答案就在这"）；中途评估不允许。
// 用替换而不是抄一份：两份字面量一旦分头演进，模型收到的约束就会和自校验对不上。
var leadInitialPlanSchema = withLeadPlanTitle(relaxPlanSchemaMinItems(leadPlanSchema))

// withLeadPlanTitle 往第一版安排的 Schema 里加「给这场行动起个名字」。
//
// 只加在第一版：名字是这场行动开头定下的东西，中途评估时改名只会让人找不到自己那条行动。
//
// 🔴 title 必须同时进 required：严格模式的目标 CLI 会因为 required 没列全而当场 400
// （2026-08-19 生产实撞）。允许 null 是留给「领队没想好」的诚实出路，
// 而不是让它省略这个键。替换必须真的发生，否则同样启动期就炸——理由见 relaxPlanSchemaMinItems。
func withLeadPlanTitle(schema string) string {
	withRequired := strings.Replace(schema, leadPlanRequiredNoTitle, leadPlanRequiredWithTitle, 1)
	if withRequired == schema {
		panic("leadPlanSchema 顶层 required 找不到：第一版安排会因 required 不全被严格模式拒绝")
	}
	withProps := strings.Replace(
		withRequired, leadPlanObjectiveProperty,
		leadPlanTitleProperty+leadPlanObjectiveProperty, 1,
	)
	if withProps == withRequired {
		panic("leadPlanSchema 顶层 objective 属性找不到：第一版安排的名字字段没能加进去")
	}
	return withProps
}

// 两份 schema 之间**允许存在的全部差异**都写在这里，守卫测试按它逐字还原。
// 任何第四处差异都会被那条测试抓住——两份分头演进，模型收到的约束就会与自校验对不上。
const (
	leadPlanRequiredNoTitle   = `"required": ["objective", "summary", "noWorkNeeded", "noWorkReason", "answer", "fieldNotes", "verdicts", "nodes"],`
	leadPlanRequiredWithTitle = `"required": ["title", "objective", "summary", "noWorkNeeded", "noWorkReason", "answer", "fieldNotes", "verdicts", "nodes"],`
	leadPlanObjectiveProperty = `    "objective": {"type": "string"},`
	leadPlanTitleProperty     = `    "title": {
      "type": ["string", "null"],
      "description": "给这场行动起的名字：一句 16 字以内、能让人一眼认出这件事的短话（例：「修记忆整理没反应」「补行动贴图」）。它是名字不是摘要——不要写背景、条件、路径，也不要照抄用户原话。想不出就给 null。"
    },
`
)

// relaxPlanSchemaMinItems 把计划 Schema 的 minItems 放宽到 0，并守住「替换必须真的发生」。
//
// 🔴 没有这道守卫，改一次 leadPlanSchema 的排版（把 `"minItems": 1,` 挪行、加空格、换成
// 另一种写法）就会让替换悄悄落空：第一版的 Schema 从此与自校验对不上——自校验放行零个节点，
// 而模型收到的约束仍要求至少一个，于是它会为了凑数派一件本不必派的活，谁也不会发现。
// 启动期就炸掉，好过在生产上多派几百件活。
func relaxPlanSchemaMinItems(schema string) string {
	relaxed := strings.Replace(schema, `"minItems": 1,`, `"minItems": 0,`, 1)
	if relaxed == schema {
		panic("leadPlanSchema 里找不到可放宽的 minItems：第一版安排的 Schema 会与自校验对不上")
	}
	return relaxed
}

// leadPlanSchema 是发给 CLI 的 JSON Schema。四家能按它约束形状；其余五家靠上面的自校验。
//
// 🔴 **每一个对象的 required 必须列全它的 properties，可选字段用 `["x", "null"]` 表达**
// 这不是风格，是 codex `--output-schema` 那条路的硬性入口条件：它把 schema
// 交给 OpenAI 结构化输出的严格模式，少列一个键就整条调用 400 退回——
//
//	invalid_json_schema: In context=('properties','verdicts','items'), 'required' is
//	required to be supplied and to be an array including every key in properties.
//
// 生产上它的样子是：领队每次起来跑 7 秒被打回，两次之后行动跳出来问「第一版安排没能定下来」，
// 用户点「再试一次」再撞同一堵墙——一场行动一步都开不出去，而每一层日志都只说「进程失败」。
// 2026-08-19 实测确认，证据见 plans/01。
//
// 反过来 Anthropic 侧不要求列全，所以严格形态**两家通吃**：只留这一份，不按 vendor 变形。
// minItems 严格模式是接受的（同日实测），relaxPlanSchemaMinItems 那道守卫照旧成立。
const leadPlanSchema = leadplan.Schema

// classifyHeadlessAction 把「这一刻在执行的动作原文」归成一个界面能查话的码。
//
// 🔴 归类只看动作**是什么类别**，绝不把原文带出去：命令行里可能有仓库路径、分支名、
// 正则、甚至凭据形状的字符串，那些都不该出现在行动时间线上。认不出就返回空，
// 界面据此不显示这一档——宁可这一刻没有动作，也不要摆一段读不懂的字符串。
func classifyHeadlessAction(action string) string {
	text := strings.ToLower(strings.TrimSpace(action))
	if text == "" {
		return ""
	}
	switch {
	case strings.Contains(text, "apply_patch") || strings.Contains(text, "write_file") ||
		strings.HasPrefix(text, "edit ") || strings.Contains(text, "str_replace"):
		return headlessActionEditing
	case strings.Contains(text, "rg ") || strings.Contains(text, "grep") ||
		strings.Contains(text, "glob") || strings.Contains(text, "find "):
		return headlessActionSearching
	case strings.HasPrefix(text, "read") || strings.Contains(text, "cat ") ||
		strings.Contains(text, "sed -n") || strings.Contains(text, "head -") ||
		strings.Contains(text, "tail -"):
		return headlessActionReading
	case strings.Contains(text, "bash") || strings.Contains(text, "shell") ||
		strings.Contains(text, "exec") || strings.Contains(text, "run"):
		return headlessActionRunning
	}
	return ""
}

// 动作归类的稳定码。新增一个要同时补 zh/en 两份文案，少一种就会有一侧界面读不懂。
const (
	headlessActionRunning   = "running"
	headlessActionReading   = "reading_files"
	headlessActionSearching = "searching_code"
	headlessActionEditing   = "editing_files"
)

func (r *headlessLeadRouter) noteProgress(id, kind, phase string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry, ok := r.pending[id]; ok && entry.call.Kind == kind && !at.Before(entry.call.NoteAt) {
		entry.call.NoteCode = phase
		entry.call.NoteAt = at
		entry.call.NoteAction = ""
		entry.call.NoteText = ""
	}
}
