import { afterEach, describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import ChatTurnFailure from './ChatTurnFailure.vue'
import { dsrFailureView, isDsrCode } from '../../util/dsrFailure'
import { DSR_ERROR_CODES } from '../../wire/dsrRegistry'
import { setLocale } from '../../i18n'
import type { TurnFailure } from '../../wire/events'

afterEach(() => setLocale('zh'))

const NEW_CODE = 'model_not_available_for_account'
const withModel = (model: string): TurnFailure => ({ code: 400, message: 'raw', model })

describe('一轮没有完成的失败卡：账号用不了所选模型', () => {
  it('中文：写出模型名，保留「重新发送」，不露码', () => {
    setLocale('zh')
    const w = mount(ChatTurnFailure, { props: { code: NEW_CODE, failure: withModel('claude-opus-5-5') } })
    expect(w.get('[data-testid="chat-turn-failure-reason"]').text()).toBe('这个账号用不了 claude-opus-5-5，换一个模型，或检查账号的订阅')
    expect(w.get('[data-testid="chat-turn-failure-next"]').text()).toContain('重新发送')
    expect(w.text()).not.toContain(NEW_CODE)
    expect(w.find('[data-testid="chat-turn-failure-details"]').exists()).toBe(false)
  })

  it('英文：同一句的英文，不混中文', () => {
    setLocale('en')
    const w = mount(ChatTurnFailure, { props: { code: NEW_CODE, failure: withModel('gpt-x') } })
    expect(w.get('[data-testid="chat-turn-failure-reason"]').text()).toBe("This account can't use gpt-x. Pick another model or check the account's subscription")
    expect(w.get('[data-testid="chat-turn-failure-next"]').text()).toContain('Send again')
    expect(/[一-鿿]/.test(w.text())).toBe(false)
  })

  it('原生那一行原文放进可展开的「详情」，只取前 200 字；没有原文就没有详情', () => {
    setLocale('zh')
    const detail = "The 'gpt-6.1-sol' model is not supported when using Codex with a ChatGPT account. ".repeat(6)
    const w = mount(ChatTurnFailure, { props: { code: NEW_CODE, failure: { ...withModel('gpt-6.1-sol'), detail } } })
    expect(w.get('[data-testid="chat-turn-failure-details"] pre').text()).toBe(detail.trim().slice(0, 200).trim())
    expect(dsrFailureView(NEW_CODE, 'zh', withModel('m')).details).toBe('')
  })

  it('没有 model 时说「这个模型」而不是留空或露占位符', () => {
    setLocale('zh')
    const bare = dsrFailureView(NEW_CODE, 'zh', null).reason
    expect(bare).toContain('这个模型')
    expect(bare).not.toContain('{model}')
  })

  it('这个码被当作云鸢失败码认下（刷新页面后按轮的收尾原因同样画出这张卡）', () => {
    expect(isDsrCode(NEW_CODE)).toBe(true)
  })
})

describe('认不出的报错：现有兜底文案 + 可展开的详情', () => {
  const UNKNOWN = ['totally_new_code', '', 'ERR_1234']
  it('按码集合断言：每个认不出的码都落到「原因不明」，详情带原始报错前 200 字', () => {
    setLocale('zh')
    const raw = '很长的原始报错 '.repeat(60)
    for (const code of UNKNOWN) {
      const w = mount(ChatTurnFailure, { props: { code, failure: { code: 500, message: raw } } })
      expect(w.get('[data-testid="chat-turn-failure-reason"]').text()).toBe('这一轮没有完成，原因不明')
      expect(w.text()).not.toContain(code || '\u0000')
      const details = w.get('[data-testid="chat-turn-failure-details"]')
      expect(details.get('summary').text()).toBe('详情')
      expect(details.get('pre').text()).toBe(raw.trim().slice(0, 200).trim())
    }
  })

  it('英文入口叫 Details', () => {
    setLocale('en')
    const w = mount(ChatTurnFailure, { props: { code: 'totally_new_code', failure: { code: 500, message: 'boom' } } })
    expect(w.get('summary').text()).toBe('Details')
  })

  it('没有原始报错就不画详情；有具体原因的已知码也不画（原因已经说清）', () => {
    const none = mount(ChatTurnFailure, { props: { code: 'totally_new_code', failure: null } })
    expect(none.find('[data-testid="chat-turn-failure-details"]').exists()).toBe(false)
    const known = DSR_ERROR_CODES.filter((c) => c !== 'agent_error')
    for (const code of known) {
      const w = mount(ChatTurnFailure, { props: { code, failure: { code: 500, message: 'secret raw text' } } })
      expect(w.find('[data-testid="chat-turn-failure-details"]').exists(), code).toBe(false)
      expect(w.text()).not.toContain('secret raw text')
    }
  })
})
