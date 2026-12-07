// Codex 异步提问的作答消息（云鸢代发，或 Codex 原生写进记录）显示成「题目 → 答案」：
// 排队卡、对话气泡与「另一个对话发来」卡里都不露出标记与内部字段。与 Go 一侧 `internal/convproj/question_reply.go`
// 的 questionReplyText 同一口径：一题一行，题目为空只出答案；认得是作答标记、里面却读不出题目与答案时，去掉首尾标记按纯文本显示。

/** 对应 Go 常量 convproj.CodexQuestionReplyOpen（逐字一致）。 */
export const CODEX_QUESTION_REPLY_OPEN = '<send_user_message_question_reply>'
/** 对应 Go 常量 convproj.CodexQuestionReplyClose（逐字一致）。 */
export const CODEX_QUESTION_REPLY_CLOSE = '</send_user_message_question_reply>'

/** 一条作答里的题目与答案；questionItemId 只需认得是字符串或数组两种写法之一，显示不用它。 */
function readReplies(body: string): { question: string; answer: string }[] | null {
  let parsed: unknown
  try {
    parsed = JSON.parse(body)
  } catch {
    return null
  }
  if (!Array.isArray(parsed) || parsed.length === 0) return null
  const out: { question: string; answer: string }[] = []
  for (const row of parsed) {
    if (typeof row !== 'object' || row === null) return null
    const { answer, question, questionItemId } = row as Record<string, unknown>
    if ((answer !== undefined && typeof answer !== 'string') || (question !== undefined && typeof question !== 'string')) return null
    if (questionItemId !== undefined && questionItemId !== null && typeof questionItemId !== 'string' && !Array.isArray(questionItemId)) return null
    out.push({ question: (question as string | undefined) ?? '', answer: (answer as string | undefined) ?? '' })
  }
  return out
}

/** 不是作答标记形态的文字原样返回。 */
export function codexQuestionReplyText(text: string): string {
  const t = text.trim()
  if (!t.startsWith(CODEX_QUESTION_REPLY_OPEN) || !t.endsWith(CODEX_QUESTION_REPLY_CLOSE)) return text
  const body = t.slice(CODEX_QUESTION_REPLY_OPEN.length, t.length - CODEX_QUESTION_REPLY_CLOSE.length)
  const replies = readReplies(body)
  if (!replies) return body.trim()
  return replies
    .map((r) => {
      const q = r.question.trim()
      const a = r.answer.trim()
      return q === '' ? a : `${q} → ${a}`
    })
    .join('\n')
}
