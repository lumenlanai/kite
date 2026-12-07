package relay

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lumenlanai/kite/ext"
)

// 记忆写入 / 改写被拒时的码表。三条通道（会话内本地 MCP、远程凭据、网页 REST）共用同一个 memoryError：
// 码、字段与上限只在这里生成，调用方不再看到一句笼统的「invalid memory」。
// relay 只回码和事实，界面按码查文案（apps/kite-web/src/i18n/memoryErrors.ts，两边由 Go 侧测试对账）。
const (
	memCodeContentTooLong   = "memory_content_too_long"
	memCodeFieldInvalid     = "memory_field_invalid"
	memCodeEvidenceRequired = "memory_evidence_required"
	memCodeVersionRequired  = "memory_version_required"
	memCodeConflict         = ext.MemCodeConflict
	memCodeDisabled         = "context_memory_disabled"
	memCodeNotFound         = "not_found"
)

// memory_field_invalid 的 reason。
const (
	memReasonTooLong    = "too_long"
	memReasonTooMany    = "too_many"
	memReasonTooDeep    = "too_deep"
	memReasonBadSegment = "bad_segment"
	memReasonControl    = "control_char"
	memReasonNotAllowed = ext.MemReasonNotAllowed
	memReasonEmpty      = "empty"
	memReasonUnknown    = "unknown"
	memReasonBadType    = "bad_type"
	memReasonBadDate    = "bad_date"
	memReasonRange      = ext.MemReasonRange
	memReasonDuplicate  = "duplicate"
)

type memoryError struct {
	code   string
	field  string
	reason string
	// limit / length：上限与调用方给的当前值（字符数、个数或级数）。
	limit, length int
	allowed       []string
	// current 只在 memory_conflict 带：这条记忆此刻的 libraryVersion。
	current *uint64
}

func (e *memoryError) Error() string {
	if e.field != "" {
		return e.code + ":" + e.field
	}
	return e.code
}

// Is 让既有的 errors.Is(err, errMemoryConflict / errMemoryDisabled / errMemoryNotFound) 照常成立。
func (e *memoryError) Is(target error) bool {
	switch e.code {
	case memCodeConflict:
		return target == errMemoryConflict
	case memCodeDisabled:
		return target == errMemoryDisabled
	case memCodeNotFound:
		return target == errMemoryNotFound
	}
	return false
}

func memoryFieldInvalid(field, reason string) *memoryError {
	return &memoryError{code: memCodeFieldInvalid, field: field, reason: reason}
}

func memoryNotAllowed(field string, allowed ...string) *memoryError {
	e := memoryFieldInvalid(field, memReasonNotAllowed)
	e.allowed = allowed
	return e
}

// memoryTooLong：正文超长有自己的码，其余字段归 memory_field_invalid。
func memoryTooLong(field string, limit, length int) *memoryError {
	if field == "content" {
		return &memoryError{code: memCodeContentTooLong, field: field, limit: limit, length: length}
	}
	e := memoryFieldInvalid(field, memReasonTooLong)
	e.limit, e.length = limit, length
	return e
}

func memoryTooMany(field string, limit, length int) *memoryError {
	e := memoryFieldInvalid(field, memReasonTooMany)
	e.limit, e.length = limit, length
	return e
}

func memoryConflictAt(current uint64) *memoryError {
	return &memoryError{code: memCodeConflict, current: &current}
}

func memoryVersionRequired() *memoryError { return &memoryError{code: memCodeVersionRequired} }

func memoryEvidenceRequired() *memoryError { return &memoryError{code: memCodeEvidenceRequired} }

func normalizeMemoryLibraryPatchError(err error) error {
	var legacy *memoryError
	var detail *ext.MemoryError
	if !errors.As(err, &legacy) && errors.As(err, &detail) {
		return &memoryError{code: detail.Code, field: detail.Field, reason: detail.Reason,
			limit: detail.Limit, length: detail.Length, allowed: detail.Allowed, current: detail.CurrentVersion}
	}
	var patch *ext.MemoryLibraryPatchError
	if errors.As(err, &patch) {
		return memoryFieldInvalid(patch.Field, patch.Reason)
	}
	return err
}

// asMemoryToolError 把记忆层的几个哨兵错误换成带码的 memoryError；认不得的原样返回（基础设施故障不当成调用方的错）。
func asMemoryToolError(err error) error {
	if err == nil {
		return nil
	}
	err = normalizeMemoryLibraryPatchError(err)
	var me *memoryError
	if errors.As(err, &me) {
		return me
	}
	switch {
	case errors.Is(err, errMemoryConflict):
		return &memoryError{code: memCodeConflict}
	case errors.Is(err, errMemoryDisabled):
		return &memoryError{code: memCodeDisabled}
	case errors.Is(err, errMemoryNotFound):
		return &memoryError{code: memCodeNotFound}
	}
	return err
}

// fieldLabel 是提示里指给调用方的参数名：就是 field 本身（library.folder、content……），调用方写的怎么叫这里怎么叫。
func (e *memoryError) fieldLabel() string { return e.field }

// hint 是交给智能体的一句话：哪里不对、上限是多少、怎么改。
func (e *memoryError) hint() string {
	switch e.code {
	case memCodeContentTooLong:
		return fmt.Sprintf("正文最多 %d 字符，你给的是 %d 字符。该拆成两条，或删掉过程性的内容后再提交。", e.limit, e.length)
	case memCodeEvidenceRequired:
		return "新记忆必须带依据（哪次对话或会话）；没有依据的判断不要写。"
	case memCodeVersionRequired:
		return "removeEvidence 按序号删依据，必须同时带 expectedLibraryVersion：先用 search_memory 读到这条记忆的 libraryVersion 和 evidence 清单，再带着它来。"
	case memCodeConflict:
		if e.current != nil {
			return fmt.Sprintf("这条记忆在你读过之后被改过（现在是第 %d 版）。重新读一次，确认仍要改再提交。", *e.current)
		}
		return "这条记忆在你读过之后被改过。重新读一次，确认仍要改再提交。"
	case memCodeDisabled:
		return "用户没有打开上下文记忆这一层，写不进去。"
	case memCodeNotFound:
		return "没有找到这条记忆，或它不属于这个账号。"
	case memCodeFieldInvalid:
		f := e.fieldLabel()
		switch e.reason {
		case memReasonTooLong:
			return fmt.Sprintf("%s 最多 %d 字符，你给的是 %d 字符。", f, e.limit, e.length)
		case memReasonTooMany:
			return fmt.Sprintf("%s 最多 %d 个，你给了 %d 个。", f, e.limit, e.length)
		case memReasonTooDeep:
			return fmt.Sprintf("%s 最多 %d 级，你给了 %d 级。", f, e.limit, e.length)
		case memReasonBadSegment:
			return fmt.Sprintf("%s 的每一级都不能为空，也不能是 . 或 ..，不能含反斜杠。", f)
		case memReasonControl:
			return fmt.Sprintf("%s 里不能有换行、制表符之类的控制字符。", f)
		case memReasonNotAllowed:
			if len(e.allowed) > 0 {
				return fmt.Sprintf("%s 只能是：%s。", f, strings.Join(e.allowed, " / "))
			}
			return fmt.Sprintf("%s 的取值不对。", f)
		case memReasonEmpty:
			return fmt.Sprintf("%s 不能为空。", f)
		case memReasonUnknown:
			return fmt.Sprintf("%s 不是这个工具的参数。", f)
		case memReasonBadType:
			return fmt.Sprintf("%s 的类型不对。", f)
		case memReasonBadDate:
			return fmt.Sprintf("%s 要写成 RFC 3339 时间，例如 2026-12-31T23:59:59Z。", f)
		case memReasonRange:
			return fmt.Sprintf("%s 里的序号超出了这条记忆现有依据的范围（共 %d 条，序号从 0 开始）。", f, e.limit)
		case memReasonDuplicate:
			return fmt.Sprintf("%s 里有重复的序号。", f)
		}
		return fmt.Sprintf("%s 不合要求。", f)
	}
	return ""
}

// detail 是结构化事实：REST 的 JSON 体与远程 MCP 的 structuredContent 用同一份。
func (e *memoryError) detail() map[string]any {
	out := map[string]any{"error": e.code}
	if e.field != "" {
		out["field"] = e.field
	}
	if e.reason != "" {
		out["reason"] = e.reason
	}
	if e.limit != 0 {
		out["limit"] = e.limit
	}
	if e.length != 0 {
		out["length"] = e.length
	}
	if len(e.allowed) > 0 {
		out["allowed"] = e.allowed
	}
	if e.current != nil {
		out["currentVersion"] = *e.current
	}
	return out
}

// memoryDecodeError 把 JSON 解码失败换成指到字段的错误。prefix 是调用方写的外层名（例如 library）。
func memoryDecodeError(err error) error {
	var me *memoryError
	if errors.As(err, &me) {
		return me
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		field := typeErr.Field
		if field == "" {
			field = "arguments"
		}
		return memoryFieldInvalid(field, memReasonBadType)
	}
	return memoryFieldInvalid("arguments", memReasonBadType)
}
