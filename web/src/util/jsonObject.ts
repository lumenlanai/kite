/**
 * 把一段文本按 JSON 对象解析：是对象就给对象，其余（不是 JSON、是数组 / 数字 / 字符串、被截断的残片）一律给 null。
 *
 * 服务端的错误体与结构化字段是 JSON；界面不靠「首字符是不是 {」去猜，直接解析，解析不出就按普通文本处理。
 */
export function parseJsonObject(text: string): Record<string, unknown> | null {
  try {
    const value: unknown = JSON.parse(text)
    return value !== null && typeof value === 'object' && !Array.isArray(value) ? (value as Record<string, unknown>) : null
  } catch {
    return null
  }
}
