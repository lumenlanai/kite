package relay

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/mcptools/argcheck"
)

// session_tool_hints.go —— 会话工具错误码后面跟一句「下一步该怎么做」。
//
// 2026-10-04 协调会话给另一个原生终端会话传话：send_session_message 回 native_input_requires_user，
// 智能体只看到一个码，不知道该换哪个工具，跨会话交接就此断了一次（实际该用 send_session_input）。
// 码不变（调用方与测试都按码判断），只在交给智能体的 MCP 文本里把码后面的提示补上。
//
// 没有做「输入框为空时替它改用 input」：relay 判不准原生终端此刻输入框里有没有用户敲了一半的草稿
// （读屏只能猜，各家界面也不一样），猜错就会把草稿连同这条消息一起提交出去——这正是消息通道拒绝原生终端的原因。

// hintedError 带一句给智能体看的下一步。Error() 仍只回码。
type hintedError struct {
	code string
	hint string
}

func (e hintedError) Error() string { return e.code }

var (
	hintSendShell    = agenttext.T(agenttext.ZH, "runtime.session_tool.native_shell", nil)
	hintReplyUseMenu = agenttext.T(agenttext.ZH, "runtime.session_tool.reply_with_menu", nil)
)

// mcpErrorText 是交给智能体的错误文本：码，后面跟提示（有的话）。
func mcpErrorText(err error) string {
	if err == nil {
		return ""
	}
	var stored journalToolError
	if errors.As(err, &stored) {
		return stored.text
	}
	var field botFieldError
	if errors.As(err, &field) {
		key := "bot.field." + field.field
		if want := agenttext.T(agenttext.ZH, key, nil); want != key {
			return err.Error() + "：" + field.field + " " + want
		}
		return err.Error() + "：" + field.field
	}
	var missingDoc actionDocMissing
	if errors.As(err, &missingDoc) {
		if len(missingDoc.Suggestions) != 0 {
			return err.Error() + "：" + agenttext.T(agenttext.ZH, "dossier.doc.suggestions", agenttext.P{"paths": strings.Join(missingDoc.Suggestions, ", ")})
		}
		return err.Error() + "：" + agenttext.T(agenttext.ZH, "dossier.doc.list_files", nil)
	}
	var ahead dossierRevisionAhead
	if errors.As(err, &ahead) {
		return err.Error() + "：" + agenttext.T(agenttext.ZH, "dossier.revision.ahead", agenttext.P{"revision": ahead.Revision})
	}
	var objects *dossierConflictError
	if errors.As(err, &objects) {
		return "conflict：" + objects.hint()
	}
	var args *argcheck.ArgError
	var part resumePartError
	if errors.As(err, &part) {
		name := agenttext.T(agenttext.ZH, "resume.part."+part.Part, nil)
		return part.Error() + "：" + agenttext.T(agenttext.ZH, "resume.part.unavailable", agenttext.P{"part": name})
	}
	var coverage *laneCoverageError
	if errors.As(err, &coverage) {
		return coverage.Error() + "：" + coverage.hint()
	}
	var laneInput laneInputError
	if errors.As(err, &laneInput) {
		return laneInput.argumentError().Message()
	}
	if errors.As(err, &args) {
		return args.Message()
	}
	var missing criterionRefMissingError
	if errors.As(err, &missing) {
		return missing.Error() + "：" + missing.hint()
	}
	var h hintedError
	if errors.As(err, &h) && h.hint != "" {
		return h.code + "：" + h.hint
	}
	var provided *ext.HintedError
	if errors.As(err, &provided) && provided.Hint != "" {
		return provided.Code + "：" + provided.Hint
	}
	var rule *ruleError
	if errors.As(err, &rule) {
		if hint := rule.hint(); hint != "" {
			return rule.code + "：" + hint
		}
		return rule.code
	}
	var memErr *memoryError
	if errors.As(normalizeMemoryLibraryPatchError(err), &memErr) {
		if hint := memErr.hint(); hint != "" {
			return memErr.code + "：" + hint
		}
		return memErr.code
	}
	var gate *endGateError
	if errors.As(err, &gate) {
		parts := make([]string, 0, len(gate.Gate.Blockers))
		for _, b := range gate.Gate.Blockers {
			if h := b.hintText(agenttext.ZH); h != "" {
				parts = append(parts, h)
			}
		}
		if len(parts) > 0 {
			return gate.Error() + "：" + strings.Join(parts, " ")
		}
	}
	var conflict *endConflictError
	if errors.As(err, &conflict) {
		return conflict.Error() + "：预览之后条件、治理范围或复盘变过。重新调用 kite_end_action 预览，按新的结果再确认。"
	}
	if err.Error() == "withdraw_unconfirmed" {
		return err.Error() + "：" + agenttext.T(agenttext.ZH, "runtime.session_tool.withdraw_unconfirmed", nil)
	}
	return err.Error()
}

// A snapshot preserves user-facing guidance while stripping no-effect proofs.
type journalToolError struct {
	code, text string
	detail     json.RawMessage
}

func (e journalToolError) Error() string { return e.code }
