package relay

import (
	"errors"
	"strconv"
)

// action_criteria_rejection.go —— 达成条件写入被拒时，说清是哪一条规矩没过。
//
// 此前条件写入的校验失败一律回 invalid_arguments：名称超长、依据链接不是 https、进度越界、少了版本号……
// 调用方只看见一个笼统的码，只能猜。现在每种原因有自己的码和一句下一步（MCP 错误文本里「码：说明」），
// 网页接口同样回这个码。它仍满足 errors.Is(err, errInvalidArguments)，按种类判断的调用方不受影响。

const (
	rejTitleRequired      = "criterion_title_required"
	rejTitleTooLong       = "criterion_title_too_long"
	rejDetailTooLong      = "criterion_detail_too_long"
	rejNoteTooLong        = "criterion_note_too_long"
	rejStateInvalid       = "criterion_state_invalid"
	rejProgressRange      = "criterion_progress_out_of_range"
	rejProgressConflict   = "criterion_progress_conflict"
	rejEvidenceTooMany    = "criterion_evidence_too_many"
	rejEvidenceURLInvalid = "criterion_evidence_url_invalid"
	rejEvidenceURLLong    = "criterion_evidence_url_too_long"
	rejEvidenceLabelLong  = "criterion_evidence_label_too_long"
	rejVersionRequired    = "criterion_version_required"
	rejIDRequired         = "criterion_id_required"
	rejDuplicateInBatch   = "criterion_duplicate_in_batch"
	rejOpMisused          = "criterion_op_misused"
	rejOpInvalid          = "criterion_op_invalid"
	rejNothingToChange    = "criterion_nothing_to_change"
	rejBatchSize          = "criteria_batch_size_invalid"
	rejReasonRequired     = "proposal_reason_required"
	rejReasonTooLong      = "proposal_reason_too_long"
	rejAnswerRequired     = "proposal_answer_required"
	rejHandoffNeedsState  = "criterion_handoff_needs_state"
	rejEvidenceFileGone   = "criterion_evidence_file_not_found"
)

// criterionRejectionHints 是每个码对应的一句下一步（给智能体看；数字取自同一组常量，改限额时文字跟着变）。
var criterionRejectionHints = map[string]string{
	rejTitleRequired:      "条件名称不能为空：title 写一句话说清要达成什么。",
	rejTitleTooLong:       "条件名称最多 " + strconv.Itoa(criterionTitleMaxRunes) + " 个字：把长的说明放进 detail。",
	rejDetailTooLong:      "条件口径（detail）最多 " + strconv.Itoa(criterionDetailMaxRunes) + " 个字：精简，或把细节写成档案文件再引用。",
	rejNoteTooLong:        "进展说明（note）最多 " + strconv.Itoa(criterionNoteMaxRunes) + " 个字：只写一句进展，细节放进依据链接指向的文件。",
	rejStateInvalid:       "state 只能是 pending（未开始）、active（进行中）、met（已达成）、deferred（顺延）、handoff（已转交）之一。",
	rejProgressRange:      "progress 是 0 到 100 的整数百分比。",
	rejProgressConflict:   "progress 和 clearProgress 不能同时给：要改进度只给 progress，要清掉进度只给 clearProgress。",
	rejEvidenceTooMany:    "依据最多 " + strconv.Itoa(criterionEvidenceMax) + " 条：留最能说明问题的几条，其余合并进档案里的一份报告再引用。",
	rejEvidenceURLInvalid: "依据链接必须是 https 地址（不带用户名口令），或本会话档案文件的固定版本链接（kite-action://…，取自 put_action_doc / list_action_files 的 link）。",
	rejEvidenceFileGone:   "依据指向的档案文件不在本会话里，或没有这个版本：用 list_action_files 取本会话文件的固定版本链接（link 字段），不要手拼。",
	rejEvidenceURLLong:    "依据链接最长 " + strconv.Itoa(criterionEvidenceURLMax) + " 个字符：改用档案文件的固定版本链接。",
	rejEvidenceLabelLong:  "依据说明（label）最多 " + strconv.Itoa(criterionEvidenceLabelMax) + " 个字：写短一些。",
	rejVersionRequired:    "更新或修改条件要带 expectedVersion：取自 get_action_resume_pack 的 criteria 里该条的 version；冲突时重读再写。",
	rejIDRequired:         "每一项都要给 id：取自 get_action_resume_pack 的 criteria。",
	rejDuplicateInBatch:   "同一批里同一条件只能出现一次：把对它的几项改动合并成一项。",
	rejOpMisused:          "这一项混用了两种操作：改名称 / 口径 / 排序走条件申请（propose_action_criteria_change），改状态 / 进度 / 进展 / 依据走 update_action_criteria_status，不要在一项里同时带。",
	rejOpInvalid:          "op 只能是 add、edit、remove（条件申请）或 status（状态更新）。",
	rejNothingToChange:    "这一项没有任何要改的字段：至少给一个（状态、进度、进展、依据，或名称、口径、排序）。",
	rejBatchSize:          "一次至少 1 项、最多 " + strconv.Itoa(actionCriteriaMax) + " 项：超过就分批写。",
	rejReasonRequired:     "申请要写 reason：一句话说清为什么要改，用户会在「等你决定」里看到。",
	rejReasonTooLong:      "reason 最多 " + strconv.Itoa(proposalReasonMax) + " 个字：精简成一两句。",
	rejAnswerRequired:     "答复不能为空。",
	rejHandoffNeedsState:  "带 handoff 时 state 必须同时给 handoff：转交的目标和原因只在转交状态下有意义。",
}

// criterionRejected 返回带具体码与说明的拒绝。
func criterionRejected(code string) error {
	return invalidArgsError{hintedError{code: code, hint: criterionRejectionHints[code]}}
}

// evidenceRejected 把依据链接的校验失败落成具体原因：档案链接写得不对、文件不在本行动里；其余错误原样返回。
func evidenceRejected(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errDocNotFound):
		return criterionRejected(rejEvidenceFileGone)
	case errors.Is(err, errInvalidArguments):
		return criterionRejected(rejEvidenceURLInvalid)
	}
	return err
}
