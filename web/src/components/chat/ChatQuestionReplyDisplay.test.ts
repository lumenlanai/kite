import { beforeEach, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../../i18n'
import ChatNotice from './ChatNotice.vue'
import ChatUserBubble from './ChatUserBubble.vue'
import { CODEX_QUESTION_REPLY_CLOSE, CODEX_QUESTION_REPLY_OPEN } from './codexQuestionReplyText'
import type { ChatEntry } from './chatTypes'

beforeEach(() => {
  setActivePinia(createPinia())
  locale.value = 'zh'
})

// 提问卡点选后云鸢代发的作答：生产里 questionItemId 是字符串（内层引号带转义），Codex 也可能写成数组。
// 排队中的气泡、已发的气泡、「另一个对话发来」卡里都只该看到「题目 → 答案」。
it('作答消息在气泡与「另一个对话发来」卡里显示为题目 → 答案，不露标记', () => {
  const question = '是否允许重启 mac 上的云鸢后台，以继续清理这个卡住的对话？这会短暂中断当前对话。'
  const answer = '允许重启并继续清理'
  const itemId = ['request_user_input_async', 'call_00e0bf58ef034977a756eb7092fe29cd', 0]
  const raws = {
    字符串形态: CODEX_QUESTION_REPLY_OPEN + JSON.stringify([{ answer, question, questionItemId: JSON.stringify(itemId) }]) + CODEX_QUESTION_REPLY_CLOSE,
    数组形态: CODEX_QUESTION_REPLY_OPEN + JSON.stringify([{ answer, question, questionItemId: itemId }]) + CODEX_QUESTION_REPLY_CLOSE,
  }
  const leaks = ['send_user_message_question_reply', 'questionItemId', 'request_user_input_async', 'call_00e0bf58']
  for (const [form, raw] of Object.entries(raws)) {
    const bubbles = (['native_queued', 'delivered'] as const).map((delivery) =>
      mount(ChatUserBubble, {
        props: { entry: { kind: 'user', id: 'u1', seq: 1, turn: 1, text: raw, attachments: [], source: 'kite', sender: { kind: 'user', name: '' }, delivery } as Extract<ChatEntry, { kind: 'user' }> },
        global: { plugins: [createPinia()] },
      }).get('[data-testid="chat-user-text"]'),
    )
    const notice = mount(ChatNotice, {
      props: { text: raw, sender: { kind: 'session', name: '', role: 'session' }, delivery: 'waiting_turn_no_interject' },
      global: { plugins: [createPinia()] },
    }).get('[data-testid="chat-notice-text"]')
    for (const el of [...bubbles, notice]) {
      expect(el.text(), form).toBe(`${question} → ${answer}`)
      for (const leak of leaks) expect(el.text(), `${form} 不应露出 ${leak}`).not.toContain(leak)
    }
  }
})
