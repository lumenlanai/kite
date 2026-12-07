import { describe, expect, it } from 'vitest'
import { chatAskMessages } from './chatAsk'

// 产品文案门：提问卡文案只说用户能感知的事实，不露内部码、接口名或研发进度话术。
const FORBIDDEN = [/forwarded/i, /answerBy/, /closeReason/, /\bwebhook\b/i, /session\.blocked/, /\bMCP\b/, /\bPTY\b/, /暂未实现/, /后续版本/, /实验性/, /\bbeta\b/i]

describe('提问卡文案', () => {
  it('中英文键集合一致', () => {
    expect(Object.keys(chatAskMessages.en).sort()).toEqual(Object.keys(chatAskMessages.zh).sort())
  })
  it('不露内部字段与研发话术', () => {
    for (const lang of ['zh', 'en'] as const) {
      for (const [k, v] of Object.entries(chatAskMessages[lang])) {
        for (const re of FORBIDDEN) expect(re.test(v), `${lang}.${k}: ${v}`).toBe(false)
      }
    }
  })
  it('英文不混中文；中文不混未翻译的英文句子', () => {
    for (const [k, v] of Object.entries(chatAskMessages.en)) expect(/[一-鿿]/.test(v), `en.${k}`).toBe(false)
    for (const [k, v] of Object.entries(chatAskMessages.zh)) expect(/[A-Za-z]{4,} [A-Za-z]{3,} [A-Za-z]{3,}/.test(v.replace(/\{[a-z]+\}/g, '')), `zh.${k}`).toBe(false)
  })
})
