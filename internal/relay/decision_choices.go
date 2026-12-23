// decision_choices.go —— relay 自拟决策卡的选项码表。
//
// 这些卡的选项是 relay 自己写的，判断答复时不能拿中文原文直接比：界面一旦按语言出话，
// 或者网页改成回码，中文比较就断了。所以：
//
//   - 这里只留一张码表：前缀、码、库里存的原文、改版前用过的别名；
//   - 库里照旧存中文原文（agent_decisions.answer / options_json 不变），旧镜像回滚后照样能判断；
//   - 码只出现在接口与界面上：视图带 optionCodes / answerCode，答复可以回码；
//   - 归一只有 normalizeRelayChoice 一个入口，落库前把码换成原文；封闭卡其余答复一律拒绝。
package relay

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
)

// errDecisionChoiceInvalid 是「这张卡只能从给出的选项里选一个」：到了界面按码出话。
const errDecisionChoiceInvalid = ext.ErrDecisionChoiceInvalid

// errDecisionChoice 是归一失败时返回的错误值；调用方用 errors.Is 判断。
var errDecisionChoice = errors.New(errDecisionChoiceInvalid)

// relayChoice 是一项选项：码、库里存的原文（码表的中文原文来自 agenttext 目录，见），
// 以及改版前发出、已答过的旧卡上可能出现的别名。
type relayChoice = ext.DecisionChoice
type relayChoiceSet = ext.DecisionFamily

// choiceStored 取一个码的中文原文；台账只有一处（agenttext 的 choice.<码>），不在这里再抄一遍。
func choiceStored(code string) string { return agenttext.T(agenttext.ZH, "choice."+code, nil) }

// relayChoiceSets 是唯一的码表。顺序就是选项在卡上的顺序。
var relayChoiceSets = []relayChoiceSet{
	{Family: "bot_result", Prefix: "bk_", Choices: []relayChoice{{Code: "acknowledge", Stored: choiceStored("acknowledge")}}},
	{Family: "machine_quota", Prefix: "qf_", Choices: []relayChoice{
		{Code: "machine_quota.manage", Stored: "machine_quota.manage"},
		{Code: "machine_quota.upgrade", Stored: "machine_quota.upgrade"},
		{Code: "machine_quota.dismiss", Stored: "machine_quota.dismiss"},
	}},
	{Family: decisionKindCustomAgent, Prefix: customAgentDecisionPrefix, Choices: []relayChoice{
		{Code: "approve", Stored: agenttext.T(agenttext.ZH, "container.ops.approve", nil)},
		{Code: "reject", Stored: agenttext.T(agenttext.ZH, "container.ops.reject", nil)},
	}},
	{Family: decisionKindPermissionSwitch, Prefix: permissionAskPrefix, Choices: []relayChoice{
		{Code: "permission_switch.approve", Stored: choiceStored("permission_switch.approve")},
		{Code: "permission_switch.decline", Stored: choiceStored("permission_switch.decline")},
	}},
	{Family: "ops_switch", Prefix: "os_", Choices: []relayChoice{{Code: "approve", Stored: agenttext.T(agenttext.ZH, "container.ops.approve", nil), Aliases: []string{"Confirm"}}, {Code: "reject", Stored: agenttext.T(agenttext.ZH, "container.ops.reject", nil), Aliases: []string{"Cancel"}}}},
	{Family: "approval", Prefix: "ap_", Choices: []relayChoice{
		{Code: "approval.approve", Stored: choiceStored("approval.approve")},
		{Code: "approval.decline", Stored: choiceStored("approval.decline")},
	}},
	{Family: decisionKindDossierExpand, Prefix: dossierExpandPrefix, Choices: []relayChoice{
		{Code: "dossier_expand.cleanup", Stored: choiceStored("dossier_expand.cleanup")},
		{Code: "dossier_expand.approve", Stored: choiceStored("dossier_expand.approve")},
	}},
	{Family: "force_end", Prefix: "av_retro_", Choices: []relayChoice{
		{Code: "force_end.keep_open", Stored: choiceStored("force_end.keep_open")},
		{Code: "force_end.force", Stored: choiceStored("force_end.force"), Aliases: []string{"不复盘直接结束"}},
	}},
	{Family: "criterion_drop", Prefix: "av_drop_", Choices: []relayChoice{
		{Code: "criterion_drop.keep", Stored: choiceStored("criterion_drop.keep")},
		{Code: "criterion_drop.drop", Stored: choiceStored("criterion_drop.drop")},
	}},
	{Family: "intake", Prefix: "av_intake_", Choices: []relayChoice{
		{Code: "intake.decline", Stored: choiceStored("intake.decline")},
		{Code: "intake.continue", Stored: choiceStored("intake.continue")},
	}},
	{Family: "intake_reopen", Prefix: "av_reopen_", Choices: []relayChoice{
		{Code: "intake_reopen.reopen", Stored: choiceStored("intake_reopen.reopen")},
		{Code: "intake_reopen.keep", Stored: choiceStored("intake_reopen.keep")},
	}},
	{Family: "criteria_change", Prefix: "cc_", FreeText: true, Choices: []relayChoice{
		{Code: "criteria_change.agree", Stored: choiceStored("criteria_change.agree")},
		{Code: "criteria_change.reject", Stored: choiceStored("criteria_change.reject")},
	}},
}

// relayChoiceSetByFamily 按族名取码表（建卡处用它生成选项原文）。
func relayChoiceSetByFamily(family string) (relayChoiceSet, bool) {
	for _, set := range relayChoiceSets {
		if set.Family == family {
			return set, true
		}
	}
	return relayChoiceSet{}, false
}

// relayChoiceLabels 按族名给出建卡要写的选项原文（顺序固定）。
func relayChoiceLabels(family string) []string {
	set, ok := relayChoiceSetByFamily(family)
	if !ok {
		return nil
	}
	out := make([]string, len(set.Choices))
	for i, ch := range set.Choices {
		out[i] = ch.Stored
	}
	return out
}

// relayChoiceLabel 取一个码在库里的原文；码不在表里回空串。
func relayChoiceLabel(code string) string {
	for _, set := range relayChoiceSets {
		for _, ch := range set.Choices {
			if ch.Code == code {
				return ch.Stored
			}
		}
	}
	return ""
}

// relayChoiceCodes 是这一族卡的码，顺序与选项一致。
func relayChoiceCodes(set relayChoiceSet) []string {
	out := make([]string, len(set.Choices))
	for i, ch := range set.Choices {
		out[i] = ch.Code
	}
	return out
}

// choiceAccepts 判一项选项原文是不是这一项：码表原文或改版前的别名。
func choiceAccepts(ch relayChoice, option string) bool {
	return option == ch.Stored || slices.Contains(ch.Aliases, option)
}

// relayChoiceFamily 判这张卡是不是 relay 自拟的封闭卡：编号前缀对上，且卡上的选项与码表逐项相同
// （别名也算，旧卡要能认出来）。不是这几类、或选项对不上，一律不当作封闭卡。
func relayChoiceFamily(d AgentDecision, extensions ...relayChoiceSet) (relayChoiceSet, bool) {
	for _, set := range slices.Concat(relayChoiceSets, extensions) {
		if !strings.HasPrefix(d.ID, set.Prefix) {
			continue
		}
		if len(d.Options) != len(set.Choices) {
			return relayChoiceSet{}, false
		}
		matched := true
		for i, ch := range set.Choices {
			if !choiceAccepts(ch, d.Options[i]) {
				matched = false
				break
			}
		}
		if matched {
			return set, true
		}
		return relayChoiceSet{}, false
	}
	return relayChoiceSet{}, false
}

// choiceCodeOf 把一条存库的答复原文认成码；自由文字 / 认不出返回 false。
func choiceCodeOf(set relayChoiceSet, answer string) (string, bool) {
	answer = strings.TrimSpace(answer)
	for _, ch := range set.Choices {
		if answer == ch.Stored || slices.Contains(ch.Aliases, answer) {
			return ch.Code, true
		}
	}
	return "", false
}

// relayChoiceOf 是已答复的卡对应哪个码；不是这几类、或答复是自由文字时 ok=false。
// 结算处一律用它判断，不再比中文原文。
func relayChoiceOf(d AgentDecision, extensions ...relayChoiceSet) (string, bool) {
	if d.Status != decisionAnswered {
		return "", false
	}
	set, ok := relayChoiceFamily(d, extensions...)
	if !ok {
		return "", false
	}
	return choiceCodeOf(set, d.Answer)
}

// relayChoiceIs 是结算处最常用的判断：这张卡答的是不是这个码。
func relayChoiceIs(d AgentDecision, code string) bool {
	got, ok := relayChoiceOf(d)
	return ok && got == code
}

// normalizeChoiceInSet 把网页送来的答复归一成库里存的原文：
// 码 → storedLabel；storedLabel / 别名 → 原样；封闭卡其余一律 errDecisionChoice；允许自由文字的卡原样放行。
func normalizeChoiceInSet(set relayChoiceSet, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	for _, ch := range set.Choices {
		if raw == ch.Code || raw == ch.Stored || slices.Contains(ch.Aliases, raw) {
			return ch.Stored, nil
		}
	}
	if set.FreeText {
		return raw, nil
	}
	return "", errDecisionChoice
}

// normalizeRelayChoice 是答复落库前的唯一归一处（finishDecision / 改条件申请答复）。
// 只有认出是这五类卡时才归一；其余（智能体自己发的卡）原样返回，行为不变。
func normalizeRelayChoice(d AgentDecision, raw string, extensions ...relayChoiceSet) (stored string, err error) {
	if strings.HasPrefix(d.ID, "sv_") {
		var payload ext.ServerAccessPayload
		if json.Unmarshal([]byte(d.Context), &payload) != nil {
			return "", errDecisionChoice
		}
		if payload.Action == ext.ServerAccessActionTrustHostKey && sshServerID(payload.ServerID) {
			return normalizeChoiceInSet(relayChoiceSet{Choices: []relayChoice{
				{Code: "trust", Stored: agenttext.T(agenttext.ZH, "server.access.trust_host_key", nil), Aliases: []string{agenttext.T(agenttext.EN, "server.access.trust_host_key", nil)}},
				{Code: "reject", Stored: agenttext.T(agenttext.ZH, "server.access.reject", nil), Aliases: []string{agenttext.T(agenttext.EN, "server.access.reject", nil)}},
			}}, raw)
		}
		choices := []relayChoice{
			{Code: "allowOnce", Stored: agenttext.T(agenttext.ZH, "server.access.allow_once", nil), Aliases: []string{agenttext.T(agenttext.EN, "server.access.allow_once", nil)}},
			{Code: "reject", Stored: agenttext.T(agenttext.ZH, "server.access.reject", nil), Aliases: []string{agenttext.T(agenttext.EN, "server.access.reject", nil)}},
		}
		if payload.Action == "" || payload.Action == "command" {
			choices = append(choices, relayChoice{Code: "allow30", Stored: agenttext.T(agenttext.ZH, "server.access.allow30", nil), Aliases: []string{agenttext.T(agenttext.EN, "server.access.allow30", nil)}})
		}
		return normalizeChoiceInSet(relayChoiceSet{Choices: choices}, raw)
	}
	set, ok := relayChoiceFamily(d, extensions...)
	if !ok {
		return raw, nil // 不是这五类卡：一个字都不动，行为与改动前相同
	}
	return normalizeChoiceInSet(set, raw)
}

// normalizeProposalChoice 是「修改达成条件」这条答复的归一：它允许自由文字，永远不会拒绝。
func normalizeProposalChoice(raw string) string {
	set, ok := relayChoiceSetByFamily("criteria_change")
	if !ok {
		return strings.TrimSpace(raw)
	}
	stored, err := normalizeChoiceInSet(set, raw)
	if err != nil {
		return strings.TrimSpace(raw)
	}
	return stored
}

// fillChoiceView 给视图补上码：optionCodes 与 options 同长同序，answerCode 只在已答复且认得出时带。
func fillChoiceView(v *decisionView, set relayChoiceSet, status, answer string, options []string) {
	if len(options) != len(set.Choices) {
		return
	}
	v.OptionCodes = relayChoiceCodes(set)
	if status == decisionAnswered {
		if code, ok := choiceCodeOf(set, answer); ok {
			v.AnswerCode = code
		}
	}
}
