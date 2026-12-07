package relay

import (
	"errors"
	"regexp"
	"strings"
)

// ── 对话里「@ 提到电脑」的占位（D-INPUT 设计）──────────────────────────
//
// 网页（与智能体经 MCP）把每一处提到写成占位 {{kite:machine:<机器编号>|<名字>}}，其余字符一个不改。
// relay 在送达入口（queueSessionDelivery，唯一一处）把每个占位换成占位里存的名字，**不带 @、不带编号**；
// 占位以外的字节逐字不变：用户自己写的 @、邮箱、@types/node、全角 ＠ 都不改写。
// 编号只用来核对这台电脑是不是本账号拥有的；不交给智能体。
//
// 只有网页对话输入框、暂存送出、MCP send_session_message 这几个来源允许带占位（deliveryOpts.ExpandMentions）；
// 极客模式按键、send_session_input、answer_session_menu 的写入、恢复与决策回执的正文一律原样，不经过这里。

// mentionTokenRE 与网页 mentionText.ts 的 WIRE_TOKEN 同形。名字不能为空，也不能含 { } |。
var mentionTokenRE = regexp.MustCompile(`\{\{kite:machine:([A-Za-z0-9_-]+)\|([^{}|]+)\}\}`)

// mentionMachineIDRE：占位与草稿引用里机器编号允许的字符。
var mentionMachineIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// errMentionNotOwned：占位里的机器编号不是本账号拥有的电脑。进 MCP 写入前拒绝，网页回 400。
var errMentionNotOwned = errors.New("invalid_arguments")

// hasMentionToken 正文里有没有一处占位。
func hasMentionToken(text string) bool {
	return strings.Contains(text, "{{kite:machine:") && mentionTokenRE.MatchString(text)
}

// expandMentionTokens 把每个占位换成它存的名字；没有占位时原样返回同一个字符串。
func expandMentionTokens(text string) string {
	if !strings.Contains(text, "{{kite:machine:") {
		return text
	}
	return mentionTokenRE.ReplaceAllString(text, "$2")
}

// mentionTokenMachineIDs 正文里占位指向的机器编号，去重、按出现顺序。
func mentionTokenMachineIDs(text string) []string {
	var ids []string
	seen := map[string]bool{}
	for _, m := range mentionTokenRE.FindAllStringSubmatch(text, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			ids = append(ids, m[1])
		}
	}
	return ids
}

// checkMentionTokens 核对正文里每个占位指向的电脑都是 actor 本人拥有的。
// 查不出归属（库抖动）按拒绝处理：宁可让调用方重试，也不把一个没核过的编号放进去。
func (a *App) checkMentionTokens(actor, text string) error {
	for _, id := range mentionTokenMachineIDs(text) {
		owner, owned, err := lookupMachineOwner(a.authn, id)
		if err != nil || !owned || owner != actor || actor == "" {
			return errMentionNotOwned
		}
		if _, ok := a.registry.Get(id); !ok {
			return errMentionNotOwned
		}
	}
	return nil
}
