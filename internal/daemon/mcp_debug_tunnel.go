package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// ask_to_show 请用户查看调试页，支持回执和目标路径。
//
// agent 能做的只有「申请」。开不开由用户在控制台点——开一条调试隧道等于把这台机器上的一个端口
// 摆到公网上，那是人的决定，不是 agent 的。
//
// 工具名字刻意不叫 open/create：名字本身就该说清它做不到什么。
//
// 工具的回话是**真回执**：relay 处理完会说清这次申请的下落——到人眼前了、存下来了但人不在线、
// 还是根本没送出去以及为什么。此前工具永远回「已经告诉用户了」，2026-09-08 用户在生产上就撞在这句假话上。
const toolAskToShow = "kite_ask_to_show"

// askToShowWaitCap 是等 relay 回执的上限：relay 自己最多等网页回执 2 秒，再加网络余量。
var askToShowWaitCap = 10 * time.Second

func askToShowTool() mcpTool {
	return mcpTool{
		Name:        toolAskToShow,
		Annotations: sessiontools.Mutating(),
		Description: "请用户看一眼这台机器上某个端口的调试页。" +
			"这只是一个请求——云鸢会在用户的「等你决定」里放一张“想请你看一眼”的卡，由他决定开不开、什么时候开。" +
			"你拿不到那个地址，也不能替他打开。" +
			"结果是结构化的（structuredContent，按 outcome 区分）：created 新建了一条（带 decisionId、expiresAt、delivery=delivered|stored；" +
			"delivered 只表示提醒已出现在他的屏幕上，不代表他看过这一页）；merged_request 内容更新到了已有的那一条；" +
			"duplicate 与已有的那一条完全相同、没有再提醒；merged_page 他正开着这一页、就地更新并续期；" +
			"rejected 没送出去（带 code）；unknown 没等到云鸢的回音、可能送到也可能没送到。" +
			"要用户重点看什么，用 review_focus 写成结构化评审重点（只有 items，逐条 text，每条可带落点路径 path）：" +
			"它会出现在「等你决定」的这张卡里（带路径的可直接点进那一页），用户打开调试页后右下角的面板也会默认展开这一段。" +
			"note 只写一句话说清这一页是什么，逐条要看的东西放 review_focus，不要都挤进 note。" +
			"同一个端口不用反复请求：再调一次只是更新内容，期限仍从第一次起算 24 小时、不顺延；到期、被打开或被撤回之后再调一次会生成新的一条。" +
			"凭 decisionId 用 get_decision 查下落（opened 只表示他点开了这一页），不再需要时用 withdraw_decision 撤回。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"port": map[string]any{
					"type": "integer", "description": "本机正在监听的调试端口，如 5173。",
				},
				"path": map[string]any{
					"type": "string",
					"description": "打开后直接落到的页面路径，以 / 开头，如 /product/hevesy/spec/v0.1.18/main.html。" +
						"不填就是根路径。",
				},
				"title": map[string]any{
					"type":        "string",
					"description": "给这个调试页起个名，如「NMIS 规格预览」；用户的列表里按这个名字认它。",
				},
				"note": map[string]any{
					"type":        "string",
					"description": "一句话说清让他看什么，如「结算页改完了，看一眼优惠券那块」。",
				},
				"review_focus": map[string]any{
					"type":        "object",
					"description": "评审重点：要用户重点看什么。最多 8 条；没有需要评审的重点就不要传，不要传空壳。",
					"properties": map[string]any{
						"items": map[string]any{
							"type":        "array",
							"description": "逐条要看什么。",
							"items": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"text": map[string]any{
										"type":        "string",
										"description": "这一条要看什么，一句话，如「优惠券入口是否被底部栏挡住」。最多 240 字节。",
									},
									"path": map[string]any{
										"type":        "string",
										"description": "可选：这一条对应的页面路径，以 / 开头，如 /checkout?step=2；用户点这一条会直接落到那一页。",
									},
								},
								"required": []string{"text"},
							},
						},
					},
					"required": []string{"items"},
				},
				"shots": map[string]any{"type": "object", "description": agenttext.T(agenttext.ZH, "review.mcp_debug_tunnel.1", nil), "properties": map[string]any{"viewports": map[string]any{"type": "array", "minItems": 1, "maxItems": 2, "uniqueItems": true, "items": map[string]any{"enum": []string{"mobile", "desktop"}}}, "full_page": map[string]any{"type": "boolean"}, "wait_for": map[string]any{"type": "string", "maxLength": 200}}, "required": []string{"viewports"}},
				"keep_running": map[string]any{
					"type": "boolean",
					"description": "这一页在你这一轮结束之后还要留给人看时设为 true：云鸢收尾时不会收掉正在监听这个端口的进程。" +
						"服务要以后台方式启动（如 nohup … &），并把输出重定向到文件。只对无人值守的一次性执行生效。",
				},
			},
			"required": []string{"port"},
		},
		OutputSchema: askToShowOutputSchema(),
	}
}

type askToShowArgs struct {
	Shots *struct {
		Viewports []string `json:"viewports"`
		FullPage  *bool    `json:"full_page"`
		WaitFor   string   `json:"wait_for"`
	} `json:"shots"`
	Port  int    `json:"port"`
	Path  string `json:"path"`
	Title string `json:"title"`
	Note  string `json:"note"`
	// ReviewFocus 是结构化评审重点；形态由 wire.CleanReviewFocus 约束。
	ReviewFocus *wire.ReviewFocus `json:"review_focus"`
	// KeepRunning 是执行方的显式保留声明。
	KeepRunning bool `json:"keep_running"`
}

// callAskToShow 把申请交给 relay 并等它的回执。
//
// 等是有上限的（askToShowWaitCap）：relay 收到就会回，等不到只能是链路的问题——那也要如实说，
// 而不是猜一个「已经告诉用户了」。
func (s *mcpServer) callAskToShow(ctx context.Context, raw json.RawMessage) toolResult {
	var args askToShowArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return textResult(toolAskToShow+" 参数无效："+err.Error(), true)
		}
	}
	if args.Port <= 0 || args.Port > 65535 {
		return askToShowRejected(askCodePortInvalid, "端口号不对：请给一个本机正在监听的端口，如 5173")
	}
	path, ok := wire.SafeDebugPath(args.Path)
	if !ok {
		return askToShowRejected(wire.DebugAskCodePathInvalid, "路径不对：只接受站内路径，以 / 开头（如 /product/spec/main.html），"+
			"不能带主机名、不能有 // 或 ..，也不能超过 512 字节")
	}
	focus, reason, ok := wire.CleanReviewFocus(args.ReviewFocus)
	if !ok {
		return askToShowRejected(wire.DebugAskCodeFocusInvalid, reason)
	}
	var shotSpec *wire.ReviewShotsSpec
	if args.Shots != nil {
		shotSpec = &wire.ReviewShotsSpec{Viewports: args.Shots.Viewports, FullPage: args.Shots.FullPage, WaitFor: args.Shots.WaitFor}
	}
	shots, reason, ok := wire.CleanReviewShots(shotSpec)
	if !ok {
		return askToShowRejected(wire.DebugAskCodeShotsInvalid, reason)
	}
	if s.del == nil {
		return askToShowRejected(askCodeRelayUnreachable, "这台机器现在连不上云鸢，没能替你转告")
	}
	waitCtx, cancel := context.WithTimeout(ctx, askToShowWaitCap)
	defer cancel()
	res, err := s.del.AskToShowDebugPage(waitCtx, mcpSessionIDFrom(ctx), wire.DebugTunnelRequest{
		Port:        args.Port,
		Path:        path,
		Title:       wire.CleanDebugText(args.Title, wire.DebugTunnelRequestMaxTitle),
		Note:        wire.CleanDebugText(args.Note, wire.DebugTunnelRequestMaxNote),
		ReviewFocus: focus, Shots: shots,
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return askToShowUnknown(askToShowTransportText(err))
		}
		return askToShowRejected(askCodeRelayUnreachable, askToShowTransportText(err))
	}
	// 保留声明只在申请真的送出去之后才记：没送出去就没有人会来看这一页，留着它只是多占一个进程。
	// 它的下落要在生成结构化结果**之前**并进人话——结构化结果里的 meaning 与同值 JSON 文本块都是从最终人话复制的，
	// 之后再改第一个文本块，只读 structuredContent 的客户端（Claude Code 对成功结果就是这样）会漏掉「保留没有生效」。
	keep := askToShowFocusText(focus, res) + askToShowShotsText(shots, res)
	if args.KeepRunning && res.Status != wire.DebugAskRejected && res.Outcome != wire.DebugAskOutcomeRejected {
		keep += askToShowKeepText(args.Port, s.del.KeepServingPort(mcpSessionIDFrom(ctx), args.Port))
	}
	result := askToShowResultText(args.Port, path, res, keep)
	return result
}

// askToShowFocusText 说清评审重点的下落：只在这次带了评审重点、且申请没被拒时出话。
// relay 回的条数对得上才算带上了；旧版云鸢不认这个字段，回 0——这时要明说，别让智能体以为用户卡上有重点。
func askToShowFocusText(focus *wire.ReviewFocus, res wire.DebugTunnelRequestResult) string {
	if focus == nil || res.Status == wire.DebugAskRejected || res.Outcome == wire.DebugAskOutcomeRejected {
		return ""
	}
	if res.ReviewFocusItems != len(focus.Items) {
		return " 评审重点没有带上：这一端的云鸢服务还不认评审重点，用户卡上只有 note 那一句；要点请写进 note，或等云鸢更新后再请求一次。"
	}
	return fmt.Sprintf(" 评审重点 %d 条已随这次请求带上，用户的卡上和他打开调试页后的面板里都会看到。", len(focus.Items))
}

// askToShowKeepText 说清保留声明的下落。三种都要说：只说「记下了」而实际没记下，
// 执行方就会放心收尾，而用户点开那一页只剩「连不上」。
func askToShowKeepText(port int, outcome keepServingOutcome) string {
	switch outcome {
	case keepServingKept:
		return fmt.Sprintf(" 已记下：这一轮结束、云鸢收尾时，不会收掉正在监听端口 %d 的进程。"+
			"它不会被重启，调试链接到期也只关链接、不关服务。", port)
	case keepServingNotOneShot:
		return " 保留没有生效：这不是无人值守的一次性执行，会话关掉时它起的进程照常一起收掉。"
	default:
		return " 保留没有生效：这台机器上云鸢收尾时保证不了留住它，请用独立于这一轮的方式启动服务。"
	}
}

// askToShowTransportText 把「没等到 relay 回话」说成人话。unknown 的措辞只承诺业务键能保证的范围：
// 上一条还没被处理也没过期时再调一次会并到它上面；已被打开、撤回或过期了再调是新的一条；正被打开时可能让你几秒后再试。
func askToShowTransportText(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "云鸢没有及时回音，这次请求可能送到也可能没送到。" +
			"上一条请求还没被处理、也没过期时，再调一次会合并到它上面、不会多出一条；" +
			"如果它已经被打开、撤回或过期了，再调一次会是新的一条；正被打开时可能会让你几秒后再试。"
	}
	return "这台机器现在连不上云鸢，没能替你转告"
}

// askToShowResultText 按 relay 的回执出话：三种下落各说各的，编号一并给出便于用户和审计追踪。
func askToShowResultText(port int, path string, res wire.DebugTunnelRequestResult, suffix string) toolResult {
	where := fmt.Sprintf("端口 %d", port)
	if path != "" {
		where += " 的 " + path
	}
	structured := askToShowStructuredFor(res)
	if res.Outcome != "" {
		text, isErr := askToShowV2Text(where, res)
		return withStructured(textResult(text+suffix, isErr), structured)
	}
	// 旧 relay（结果帧里没有 outcome）：文本照旧，结构化结果只给 {outcome, legacy:true}。
	legacy := askToShowLegacyText(where, res)
	if suffix != "" && len(legacy.Content) > 0 {
		legacy.Content[0].Text += suffix
	}
	return withStructured(legacy, structured)
}

// askToShowLegacyText 是旧 relay 结果的人话（第二步数据合并之前的措辞）。
func askToShowLegacyText(where string, res wire.DebugTunnelRequestResult) toolResult {
	switch res.Status {
	case wire.DebugAskDelivered:
		msg := fmt.Sprintf("已经送到用户眼前：他打开的云鸢网页弹出了「%s 想请你看一眼」的提示（通知编号 %s）。",
			where, res.NotificationID)
		if res.Duplicate {
			msg = fmt.Sprintf("这条请求之前已经发过、用户还没处理（通知编号 %s），刚才又在他打开的网页上提醒了一次。", res.NotificationID)
		}
		return textResult(msg+" 开不开由他决定——你拿不到那个地址。", false)
	case wire.DebugAskStored:
		var msg string
		switch {
		case res.Duplicate:
			msg = fmt.Sprintf("这条请求之前已经发过、用户还没处理（通知编号 %s），没有重复添加。", res.NotificationID)
		case res.WebClients == 0:
			msg = fmt.Sprintf("已经存进用户的通知中心（通知编号 %s），但他现在没有打开云鸢网页；他下次打开就会看到「%s 想请你看一眼」。",
				res.NotificationID, where)
		default:
			msg = fmt.Sprintf("已经存进通知中心并推给了他打开的网页（通知编号 %s），但没等到网页回执——他可能刚好不在那个页面上。",
				res.NotificationID)
		}
		return textResult(msg+" 他随时能在云鸢的「调试」页找到这条请求。开不开由他决定——你拿不到那个地址。", false)
	case wire.DebugAskRejected:
		return textResult("没送出去："+askToShowRejectText(res.Code), true)
	case wire.DebugAskMerged:
		return textResult(askToShowMergedText(where, res), false)
	}
	return textResult("云鸢回了一个认不出的结果，不确定有没有送到；请把这件事告诉用户。", true)
}

// askToShowMergedText 说清合并到了哪一条。都不会再打扰用户，这一点要让 agent 知道，
// 免得它以为没送到、又反复发。
func askToShowMergedText(where string, res wire.DebugTunnelRequestResult) string {
	switch res.MergedInto {
	case wire.DebugAskMergedTunnel:
		msg := fmt.Sprintf("用户最近两分钟内还在看这个端口的调试页，没有新开：名称和页面已更新成这一次的（%s）", where)
		switch {
		case res.Renewed && res.ExpiresAt != nil:
			msg += fmt.Sprintf("，有效期已顺延到 %s（UTC）", res.ExpiresAt.UTC().Format("2006-01-02 15:04"))
		case !res.Renewed:
			msg += "，但这次没能顺延有效期（用户的流量额度用完了），到期时刻没变"
		}
		return msg + "。没有再打扰用户——他刷新一下正在看的那一页就能看到新内容。"
	case wire.DebugAskMergedAsk:
		return fmt.Sprintf("这个端口已经有一条用户还没处理的请求（通知编号 %s），没有重复添加："+
			"已把它的名称、页面和说明更新成这一次的（%s），也没有再提醒他一次。"+
			"他随时能在云鸢的「调试」页找到这条请求。开不开由他决定——你拿不到那个地址。", res.NotificationID, where)
	}
	return "这个端口已经有一条了，这次请求合并到了那一条上，没有再打扰用户。"
}

// askToShowRejectText 把 relay 的拒绝码翻成人话。认不出的码也要说一句能读的，不把码本身丢给用户。
func askToShowRejectText(code string) string {
	switch strings.TrimSpace(code) {
	case wire.DebugAskCodeSessionMismatch:
		return "这条会话在云鸢那边不属于这台机器，云鸢不替它转告。"
	case wire.DebugAskCodeNoOwner:
		return "云鸢不知道该告诉谁——这台机器没有登记 owner。"
	case wire.DebugAskCodeShotsInvalid:
		return agenttext.T(agenttext.ZH, "review.shots_invalid", nil)
	case wire.DebugAskCodeFocusInvalid:
		return "评审重点不合规：最多 8 条，每条路径只接受站内路径（以 / 开头，不能带主机名、// 或 ..）。"
	case wire.DebugAskCodePathInvalid:
		return "路径不对：只接受站内路径，以 / 开头，不能带主机名、// 或 ..。"
	case wire.DebugAskCodeStoreFailed:
		return "云鸢没能把这条请求存下来，稍后再试一次。"
	case wire.DebugAskCodeRetryLater:
		return "上一条请求正在被用户打开，几秒后再试一次。"
	case askCodeRelayUnreachable:
		return "这台机器现在连不上云鸢，没能替你转告。"
	case "port_privileged":
		return "这个端口是系统服务常用的端口（小于 1024），云鸢不把它开成调试页。"
	case "port_blocked":
		return "这个端口被云鸢禁止开成调试页。"
	case "port_invalid":
		return "端口号不对：请给一个本机正在监听的端口，如 5173。"
	}
	return "云鸢拒绝了这次请求。"
}

func askToShowShotsText(spec *wire.ReviewShotsSpec, res wire.DebugTunnelRequestResult) string {
	if spec == nil || res.Outcome == wire.DebugAskRoutedToHost || res.Status == wire.DebugAskRejected {
		return ""
	}
	if res.Shots == nil {
		return agenttext.T(agenttext.ZH, "review.mcp_debug_tunnel.2", nil)
	}
	switch res.Shots.State {
	case "awaiting_open":
		return agenttext.T(agenttext.ZH, "review.mcp_debug_tunnel.3", nil)
	case "pending_update":
		return agenttext.T(agenttext.ZH, "review.mcp_debug_tunnel.4", nil)
	default:
		if res.Shots.Code == "delegate_task" {
			return agenttext.T(agenttext.ZH, "review.mcp_debug_tunnel.5", nil)
		}
		return agenttext.T(agenttext.ZH, "review.mcp_debug_tunnel.6", nil)
	}
}
