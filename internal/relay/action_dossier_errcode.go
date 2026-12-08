package relay

import (
	"errors"
	"regexp"

	"go.uber.org/zap"
)

// action_dossier_errcode.go —— 档案 / 续接服务层的「错误 → 稳定码」收口（牵线 J4 · 评审 M2）。
//
// 服务层有不少路径把存储层的错误原样往上抛（锁等待超时、`sql: no rows in result set`、校验失败的长句）。
// 这些原文不能回给调用方：响应体本身就会泄露内部信息。出口只认「码」的形态——小写字母开头、
// 只含小写字母 / 数字 / 下划线、≤ 64 个字符；不是这个形态的一律收成 request_unavailable，并把原文写进日志。
//
// 网页接口（action_codename_api.go）走这里；J3 的 MCP 出口（dossierMCPError）末尾那一步也是同一个判断，
// 合并后可以改为调用 dossierErrorCode，让两个入口共用一处。

var stableCodeShape = regexp.MustCompile(`^[a-z][a-z0-9_]{1,63}$`)

// 服务层已知的错误：包了一层再抛出来时，按种类还原成它的码。
var knownDossierErrors = []error{
	errCodenameInvalid, errCodenameTaken, errDraftLimit, errDossierConflict, errActionNotFound, errActionState, errActionNotCodenm,
	errBriefTooLong, errSecretLikeInDoc, errDocTooLarge, errDossierFull, errDocFinalized, errNeedsConfirm, errDocNotFound,
	errDocPathInvalid, errActionNotWritable, errInvalidArguments, errMachineDenied, errAgentUnavailable, errTitleInvalid,
	// 行动概览（W1 / W2）。
	errCriterionNotFound, errTodoNotFound, errTodoStateInvalid, errIdempotencyClash, errCriteriaStale, errCriteriaLimit, errReplyLimit,
	errNotActionHost, errNotForHost, errCriteriaNeedsApproval,
	// 草稿的先后依赖。
	errDependencyLimit, errDependencyCycle, errDependencyNotFound, errDependencyTargetNotFound, errDependencyTargetInvalid, errDependencyUnmet, errDependencyChanged,
	errActionBindingInvalid, errBindingProjectNotFound, errResumeCursorStale,
}

// dossierErrorCode 把服务层错误落成稳定码；不是码形态的记一条日志，对外只说 request_unavailable。
func (a *App) dossierErrorCode(err error) string {
	if err == nil {
		return ""
	}
	var he hintedError
	if errors.As(err, &he) && stableCodeShape.MatchString(he.code) {
		return he.code
	}
	for _, known := range knownDossierErrors {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	if m := err.Error(); stableCodeShape.MatchString(m) {
		return m
	}
	if a != nil && a.log != nil {
		a.log.Warn("relay: 行动档案接口内部错误", zap.Error(err))
	}
	return "request_unavailable"
}
