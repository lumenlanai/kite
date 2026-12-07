package wire

// 无人值守执行体的报告尾块围栏。
//
// 一次性调用的执行体没有会话，交不了 MCP 工具面上的那份结构化报告——它只有
// 「最后一条消息」这一个出口。云鸢因此与它约定：正文照常写给人看，末尾追加一个
// 用这对围栏包起来的 JSON，relay 从中取出 completion_state / evidence_refs /
// changes / review_decision / follow_ups / decision_requests。
//
// 🔴 常量放在 wire 是因为它是**契约的两端都要认的东西**：
// relay 侧据它切分与解析（apps/kite-relay/orchestrator_unattended_report.go），
// daemon 侧的真机门据它断言「真 CLI 到底照不照做」——那是这条约定唯一的实证。
// 两边各写一份字面量，改一处漏一处，这条链就会在没有任何报错的情况下断掉。
//
// 用一对不会出现在正常正文里的标记，而不是 ```json：报告正文里本来就常有 json
// 代码块（贴配置、贴响应），拿它当锚会把人家的示例读成报告。
const (
	ActionReportEnvelopeOpen  = "<<<KITE-REPORT"
	ActionReportEnvelopeClose = "KITE-REPORT>>>"
)

// ActionReportEnvelopeContract 是任务书里那段「最后要交什么」——
// 给无人值守执行体读的原文。
//
// evidence_refs 供读者回查正文中的结论。
// 字段为空时，读者只能依据报告文字判断。
//
// 放在 wire 而不是 relay 的提示词文件里，是为了让真机门能拿**生产这一份**去问真 CLI：
// 门要验的是「它照不照这段话做」，手写一个简化副本只能证明「我编的这份能跑」。
func ActionReportEnvelopeContract() string {
	return "🧾 **最后一条消息的末尾，追加一个报告尾块**（这是这一步唯一被机器读到的结构化部分，" +
		"正文照常写给人看，尾块会从正文里剥掉、不会出现在界面上）：\n\n" +
		"```\n" +
		ActionReportEnvelopeOpen + "\n" +
		"{\n" +
		"  \"completion_state\": \"done | partial | blocked\",\n" +
		"  \"evidence_refs\": [\"cmd:go test ./... -count=1 → exit 0\", \"log:/path/to/gate.log\", \"pr:https://…\"],\n" +
		"  \"changes\": [{\"repo\": \"owner/name\", \"ref\": \"分支或 commit\", \"summary\": \"改了什么\"}],\n" +
		"  \"review_decision\": \"accept | changes（只有你这一步是评审/验收时才填，否则留空）\",\n" +
		"  \"follow_ups\": [\"没做完、留给下一步的事\"],\n" +
		"  \"decision_requests\": [\"要人拍板才能定的事\"]\n" +
		"}\n" +
		ActionReportEnvelopeClose + "\n" +
		"```\n\n" +
		"· `completion_state` 决定别人怎么看待这份报告：**做到了验收标准才是 `done`**。" +
		"门没全绿、分支没推、PR 没开、只做了一部分——那是 `partial`；被挡住没做成是 `blocked`。" +
		"正文说「未完成」而这里填 `done`，会被按正文纠正成 `partial`。\n" +
		// 🔴 判据是**你这一步的验收标准**，不是整件事做完没有。
		//
		// 2026-09-03 生产实撞：分支节点把该做的全做对了（分支已建已推、基线核验齐全，
		// 正文自己写「全部完成」），尾块却填 partial——它把「后续开发由下一步做」
		// 当成了自己没做完。领队据此又评估了一轮，一步没往前走。
		"  ⚠ 判据只看**你这一步的验收标准**：后面还有别的步骤要做、别人的活还没开始，" +
		"都不影响你这一步是不是 `done`。「不是我的活」不等于「我没做完」。\n" +
		"· `evidence_refs` 写在正文里不算：那份东西没法被机器核对，" +
		"下一个人只能靠读你写的文字来相信你。\n" +
		"· 你这一步如果是**独立审查 / 验收**，`review_decision` 必须填——" +
		"只写在正文里的「不放行」到不了状态机，不会让任何一步重新跑起来。\n\n"
}
