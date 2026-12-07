// 通知背后的编号怎么画、点了去哪：纯函数，ChatNotice 只管摆。
// 通知正文只写结论；编号（对话、会话、待决项、交审、插单、达成条件）随条目的 refs 来，画成可点的小标签。
// 界面任何位置（文字、title、aria）都不出现编号本身；名字取不到时只说这一类东西叫什么。
import { interpolate } from '../../i18n'
import type { ChatMessageKey } from '../../i18n/chat'
import { notifyTargetPath } from '../../lib/notifyTarget'
import type { NoticeRef, NoticeRefKind } from '../../wire/events'

// 中英两份字典的字面量类型互不相容，画标签只需要这 12 条词的字符串值。
type Words = Pick<Record<ChatMessageKey, string>,
  | 'noticeRefSession' | 'noticeRefAction' | 'noticeRefDecision' | 'noticeRefSubmission' | 'noticeRefIntake' | 'noticeRefCriterion'
  | 'noticeRefSessionBare' | 'noticeRefActionBare' | 'noticeRefDecisionBare' | 'noticeRefSubmissionBare' | 'noticeRefIntakeBare' | 'noticeRefCriterionBare'>

/** 一条通知最多直接露几个小标签，其余收成「另 N 个」。 */
export const MAX_SHOWN_REFS = 4

/** 画小标签的种类（游标类只给智能体看，不画；不认识的取值也不画）。 */
const DRAWN: ReadonlySet<string> = new Set<NoticeRefKind>(['session', 'action', 'decision', 'submission', 'intake', 'criterion'])

/** 长得像编号的名字（服务端已经挡过一道；旧条目、别家 relay 送来的也在这里再挡一次）。 */
const ID_LIKE = /\b(?:cc|in|s|tk|sb|c|dc|ap|aq|ak|sr|wp|rq|xd|ds|at|az|ux|mn|vw)_[0-9a-z]{4,}/i

const ICON: Record<string, string> = {
  session: '/icons/chat/terminal.svg',
  action: '/icons/chat/list-check.svg',
  decision: '/icons/chat/notice.svg',
  submission: '/icons/chat/send.svg',
  intake: '/icons/chat/list-check.svg',
  criterion: '/icons/chat/list-check.svg',
}

export interface DrawnRef {
  key: string
  kind: string
  /** 小标签上的字：「对话「登录页改版」」；没有名字时只有类别。 */
  text: string
  icon: string
  /** 站内路由；去不了（缺所属会话）就是空串，按钮置灰。 */
  path: string
}

/** 点小标签去哪。session / decision 复用通知中心那张表，其余落到所属会话（/actions?task=）。 */
function noticeRefPath(ref: NoticeRef): string {
  const enc = encodeURIComponent
  switch (ref.kind) {
    case 'session':
      return ref.id ? notifyTargetPath({ kind: 'session', sessionId: ref.id }) : ''
    case 'decision':
      return ref.id ? notifyTargetPath({ kind: 'decision', decisionId: ref.id }) : ''
    case 'action':
      return ref.id ? `/actions?task=${enc(ref.id)}` : ''
    case 'submission':
    case 'intake':
    case 'criterion':
      return ref.parent ? `/actions?task=${enc(ref.parent)}` : ''
  }
  return ''
}

function textOf(words: Words, ref: NoticeRef): string {
  const name = ref.label && !ID_LIKE.test(ref.label) ? ref.label.trim() : ''
  const named = {
    session: words.noticeRefSession, action: words.noticeRefAction, decision: words.noticeRefDecision,
    submission: words.noticeRefSubmission, intake: words.noticeRefIntake, criterion: words.noticeRefCriterion,
  } as Record<string, string>
  const bare = {
    session: words.noticeRefSessionBare, action: words.noticeRefActionBare, decision: words.noticeRefDecisionBare,
    submission: words.noticeRefSubmissionBare, intake: words.noticeRefIntakeBare, criterion: words.noticeRefCriterionBare,
  } as Record<string, string>
  return name ? interpolate(named[ref.kind] ?? '', { name }) : (bare[ref.kind] ?? '')
}

/** 要画的小标签：去掉游标类和不认识的种类，同一个东西只画一次，保持先后顺序。 */
export function drawnRefs(words: Words, refs: NoticeRef[] | undefined): DrawnRef[] {
  const out: DrawnRef[] = []
  const seen = new Set<string>()
  for (const ref of refs ?? []) {
    if (!DRAWN.has(ref.kind) || !ref.id) continue
    const key = `${ref.kind}:${ref.id}`
    if (seen.has(key)) continue
    seen.add(key)
    out.push({ key, kind: ref.kind, text: textOf(words, ref), icon: ICON[ref.kind] ?? ICON.action!, path: noticeRefPath(ref) })
  }
  return out
}
