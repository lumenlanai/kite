import { describe, expect, it } from 'vitest'
import { historyEn, historyZh } from './history'

const FORBIDDEN = [/record_pending|record_failed|record_missing|not_main|native_missing|workspace_missing|check_timeout/, /\bepoch\b/i, /\bsinceRev\b/, /legacy_text/, /\bIndexedDB\b/, /暂未实现|后续版本|实验性|已接线/]

describe('历史回看文案', () => {
  it('中英文键集合一致', () => {
    expect(Object.keys(historyEn).sort()).toEqual(Object.keys(historyZh).sort())
  })
  it('不露原因码与内部机制，也没有研发进度话术', () => {
    for (const [lang, table] of [['zh', historyZh], ['en', historyEn]] as const) {
      for (const [k, v] of Object.entries(table)) {
        for (const re of FORBIDDEN) expect(re.test(String(v)), `${lang}.${k}: ${v}`).toBe(false)
      }
    }
  })
  it('英文界面不混中文', () => {
    for (const [k, v] of Object.entries(historyEn)) expect(/[一-鿿]/.test(String(v)), `en.${k}`).toBe(false)
  })
  it('三种「读不到」情形（还在整理 / 读不出来 / 已删除）各有自己的一句话', () => {
    const keys = Object.keys(historyZh).filter((k) => /pending|failed|gone|missing/.test(k))
    expect(keys.length).toBeGreaterThanOrEqual(3)
    expect(new Set(keys.map((k) => historyZh[k as keyof typeof historyZh])).size).toBe(keys.length)
  })
})
