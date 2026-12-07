// 记忆保存被拒时的文案码表（单一来源）。
// relay 只回码和事实（码、字段、上限、当前长度），界面按码查这里；没见过的码返回 null，由调用方用自己的通用说法兜底，
// 任何位置都不漏出码名或内部字段名。码集合与 relay 的 memoryErrorCodes / memoryFieldReasons 由 Go 侧 TestMemoryErrorCodesMatchWeb 对账。
import type { MessageKey } from './messages'
import type { TParams } from './index'

const MEMORY_ERROR_CODES = [
  'memory_content_too_long',
  'memory_field_invalid',
  'memory_evidence_required',
  'memory_version_required',
  'memory_conflict',
  'context_memory_disabled',
  'not_found',
] as const

/** memory_field_invalid 的原因。 */
const MEMORY_FIELD_REASONS = [
  'too_long',
  'too_many',
  'too_deep',
  'bad_segment',
  'control_char',
  'not_allowed',
  'empty',
  'unknown',
  'bad_type',
  'bad_date',
  'out_of_range',
  'duplicate',
] as const

/** 界面上有专门文案的原因；其余（参数类型、序号越界、重复序号、未知参数）只有智能体调用才会碰到，界面一律说「内容不对」。 */
const MEMORY_REASONS_WITH_COPY = [
  'too_long', 'too_many', 'too_deep', 'bad_segment', 'control_char', 'not_allowed', 'empty', 'bad_date',
] as const satisfies readonly (typeof MEMORY_FIELD_REASONS)[number][]

/** 会指到的字段（relay 的 field）。没列出的字段用「这一项」。 */
const MEMORY_ERROR_FIELDS = [
  'content',
  'category',
  'state',
  'removeEvidence',
  'library.title',
  'library.purpose',
  'library.folder',
  'library.scene',
  'library.tags',
  'library.kind',
  'library.expiresAt',
  'library.reviewAfter',
  'folder',
  'name',
  'purpose',
  'scenes',
  'keywords',
] as const

export interface MemoryErrorInfo {
  code: string
  field?: string
  reason?: string
  limit?: number
  length?: number
}

/**
 * 从请求失败里取出 relay 回的码和事实。
 * 请求层把失败体原样放进 Error.message（JSON 文本），mock 里则直接抛码名；其余（网络断开、HTTP 状态）读不出码，返回 null。
 */
function parseMemoryError(cause: unknown): MemoryErrorInfo | null {
  const text = cause instanceof Error ? cause.message : String(cause ?? '')
  try {
    const body = JSON.parse(text) as Record<string, unknown>
    if (body && typeof body === 'object' && typeof body.error === 'string') {
      return {
        code: body.error,
        ...(typeof body.field === 'string' ? { field: body.field } : {}),
        ...(typeof body.reason === 'string' ? { reason: body.reason } : {}),
        ...(typeof body.limit === 'number' ? { limit: body.limit } : {}),
        ...(typeof body.length === 'number' ? { length: body.length } : {}),
      }
    }
  } catch {
    /* 不是 JSON：看是不是单独一个码 */
  }
  return /^[a-z][a-z_]*$/.test(text) ? { code: text } : null
}

/** 这条记忆刚被别处改过（含目录区域的并发修改）。 */
export function isMemoryConflict(cause: unknown): boolean {
  const code = parseMemoryError(cause)?.code
  return code === 'memory_conflict' || code === 'revision_conflict'
}

const hasOwn = (list: readonly string[], value: string | undefined): value is string => value !== undefined && list.includes(value)

/** 把一次失败换成用户能懂的一句话；认不出时返回 null，调用方用自己的通用说法。 */
export function memoryErrorMessage(t: (key: MessageKey, params?: TParams) => string, cause: unknown): string | null {
  const info = parseMemoryError(cause)
  if (!info || !hasOwn(MEMORY_ERROR_CODES, info.code)) return null
  const params: TParams = { limit: info.limit ?? 0, length: info.length ?? 0 }
  if (info.code === 'memory_field_invalid') {
    const fieldKey = hasOwn(MEMORY_ERROR_FIELDS, info.field)
      ? (`memory.error.field.${info.field}` as MessageKey)
      : ('memory.error.field.unknown' as MessageKey)
    params.field = t(fieldKey)
    const reasonKey = hasOwn(MEMORY_REASONS_WITH_COPY, info.reason)
      ? (`memory.error.reason.${info.reason}` as MessageKey)
      : ('memory.error.reason.generic' as MessageKey)
    return t(reasonKey, params)
  }
  return t(`memory.error.${info.code}` as MessageKey, params)
}

export const memoryErrorZh = {
  'memory.error.memory_content_too_long': '正文太长：最多 {limit} 个字，现在 {length} 个字。可以精简一下，或拆成两条记忆。',
  'memory.error.memory_evidence_required': '这条记忆还没有依据，请补上依据后再保存。',
  'memory.error.memory_version_required': '这条记忆需要先重新载入，再继续操作。',
  'memory.error.memory_conflict': '这条记忆刚被改过，请刷新后再修改。',
  'memory.error.context_memory_disabled': '记忆读取已关闭，开启后才能保存。',
  'memory.error.not_found': '这条记忆已经不在了，列表已更新。',
  'memory.error.reason.too_long': '{field}太长：最多 {limit} 个字，现在 {length} 个字。',
  'memory.error.reason.too_many': '{field}太多：最多 {limit} 个，现在 {length} 个。',
  'memory.error.reason.too_deep': '{field}层级太深：最多 {limit} 级，现在 {length} 级。',
  'memory.error.reason.bad_segment': '{field}的每一级都要有名字，不能是空的，不能是「.」「..」，也不能含「\\」。',
  'memory.error.reason.control_char': '{field}里不能有换行或制表符。',
  'memory.error.reason.not_allowed': '{field}的取值不对，请重新选择。',
  'memory.error.reason.empty': '{field}不能为空。',
  'memory.error.reason.bad_date': '{field}的日期格式不对，请重新选择。',
  'memory.error.reason.generic': '{field}的内容不对，请检查后再保存。',
  'memory.error.field.content': '正文',
  'memory.error.field.category': '分类',
  'memory.error.field.state': '状态',
  'memory.error.field.removeEvidence': '要删除的依据',
  'memory.error.field.library.title': '标题',
  'memory.error.field.library.purpose': '用途',
  'memory.error.field.library.folder': '目录',
  'memory.error.field.library.scene': '场景',
  'memory.error.field.library.tags': '标签',
  'memory.error.field.library.kind': '类型',
  'memory.error.field.library.expiresAt': '到期时间',
  'memory.error.field.library.reviewAfter': '复核时间',
  'memory.error.field.folder': '目录',
  'memory.error.field.name': '名称',
  'memory.error.field.purpose': '用途',
  'memory.error.field.scenes': '场景',
  'memory.error.field.keywords': '关键词',
  'memory.error.field.unknown': '这一项',
} as const

export const memoryErrorEn: Record<keyof typeof memoryErrorZh, string> = {
  'memory.error.memory_content_too_long': 'The text is too long: up to {limit} characters, currently {length}. Trim it, or split it into two memories.',
  'memory.error.memory_evidence_required': 'This memory has no supporting evidence yet. Add some before saving.',
  'memory.error.memory_version_required': 'Reload this memory before continuing.',
  'memory.error.memory_conflict': 'This memory was just changed. Refresh before editing again.',
  'memory.error.context_memory_disabled': 'Memory is turned off. Turn it on to save.',
  'memory.error.not_found': 'This memory no longer exists. The list has been updated.',
  'memory.error.reason.too_long': '{field}: too long — up to {limit} characters, currently {length}.',
  'memory.error.reason.too_many': '{field}: too many — up to {limit}, currently {length}.',
  'memory.error.reason.too_deep': '{field}: nested too deep — up to {limit} levels, currently {length}.',
  'memory.error.reason.bad_segment': '{field}: every level needs a name — no empty levels, no "." or "..", and no "\\".',
  'memory.error.reason.control_char': '{field}: line breaks and tabs are not allowed.',
  'memory.error.reason.not_allowed': '{field}: that value is not allowed. Choose again.',
  'memory.error.reason.empty': '{field}: cannot be empty.',
  'memory.error.reason.bad_date': '{field}: that is not a valid date. Choose it again.',
  'memory.error.reason.generic': '{field}: not valid. Check it and try again.',
  'memory.error.field.content': 'Text',
  'memory.error.field.category': 'Category',
  'memory.error.field.state': 'Status',
  'memory.error.field.removeEvidence': 'Evidence to remove',
  'memory.error.field.library.title': 'Title',
  'memory.error.field.library.purpose': 'Purpose',
  'memory.error.field.library.folder': 'Folder',
  'memory.error.field.library.scene': 'Context',
  'memory.error.field.library.tags': 'Tags',
  'memory.error.field.library.kind': 'Type',
  'memory.error.field.library.expiresAt': 'Expiry time',
  'memory.error.field.library.reviewAfter': 'Review time',
  'memory.error.field.folder': 'Folder',
  'memory.error.field.name': 'Name',
  'memory.error.field.purpose': 'Purpose',
  'memory.error.field.scenes': 'Contexts',
  'memory.error.field.keywords': 'Keywords',
  'memory.error.field.unknown': 'This item',
}
