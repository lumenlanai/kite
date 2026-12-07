// 提问卡答复（ConvReply）在卡上的读法：纯函数，不碰界面文案。

import type { ConvQuestion, ConvReply } from '../../wire/events'

/** 用户自己撤回的那一次：送达记录里是「没发出去」，对用户来说是「还没答」。 */
export function isWithdrawnReason(reason: string | undefined): boolean {
  return reason === 'canceled' || reason === 'cancelled'
}

/** 这张卡上一次的答复能不能再发一次：没送到、没能确认（含自己撤回的）才行，其余情形还有答复在途或已被收下。 */
export function resendable(reply: Pick<ConvReply, 'state'> | undefined): boolean {
  return reply?.state === 'failed' || reply?.state === 'not_confirmed'
}

/**
 * 卡上回显的答案。relay 给的 reply.answer 是「题面原文 + 换行 + 所选项文字」，几道题之间空一行；
 * 回显只要选项那部分，按题面把前缀剥掉。对不上（老形态或别处代答）就把整段折成一行，不丢内容。
 */
export function replyAnswerShown(reply: Pick<ConvReply, 'answer'> | undefined, questions: readonly Pick<ConvQuestion, 'text'>[], sep: string): string {
  const raw = (reply?.answer ?? '').trim()
  if (!raw) return ''
  const folded = () => raw.replace(/\s*\n+\s*/g, ' ')
  if (!questions.length || questions.some((q) => !q.text)) return folded()
  const picked: string[] = []
  let rest = raw
  for (let i = 0; i < questions.length; i++) {
    const head = `${questions[i]!.text}\n`
    if (!rest.startsWith(head)) return folded()
    rest = rest.slice(head.length)
    const next = questions[i + 1]
    if (!next) {
      picked.push(rest.trim())
      break
    }
    const cut = rest.indexOf(`\n\n${next.text}\n`)
    if (cut < 0) return folded()
    picked.push(rest.slice(0, cut).trim())
    rest = rest.slice(cut + 2)
  }
  return picked.filter(Boolean).join(sep)
}
