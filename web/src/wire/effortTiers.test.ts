import { describe, expect, it } from 'vitest'
import { effortTierKey, effortTierRank } from './effortTiers'
import { effortLevelName, sortEffortChoices } from '../util/modelLabel'
import { setLocale } from '../i18n'

describe('档位单一来源', () => {
  it('off 与 none 是同一档（DeepSeek 写 off，Claude / Codex 写 none）', () => {
    expect(effortTierRank('off')).toBe(effortTierRank('none'))
    expect(effortTierKey('OFF')).toBe('none')
    expect(effortTierKey(' None ')).toBe('none')
  })

  it('次序从低到高：none < minimal < low < medium < high < xhigh < max', () => {
    const order = ['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'].map(effortTierRank)
    expect(order).toEqual([0, 1, 2, 3, 4, 5, 6])
  })

  it('表外取值不参与比较：rank = -1、没有规范档名，界面显示原名', () => {
    expect(effortTierRank('turbo')).toBe(-1)
    expect(effortTierRank('')).toBe(-1)
    expect(effortTierRank(undefined)).toBe(-1)
    expect(effortTierKey('turbo')).toBeNull()
    setLocale('zh')
    expect(effortLevelName('turbo')).toBe('turbo')
  })

  it('滑块排序：认得的按高低，认不出的保持原先后接在后面，不增不减', () => {
    expect(sortEffortChoices(['high', 'off', 'turbo', 'low'])).toEqual(['off', 'low', 'high', 'turbo'])
    expect(sortEffortChoices(['max', 'medium'])).toEqual(['medium', 'max'])
  })

  it('档位名走文案表：xhigh 不以原值出现在界面上', () => {
    setLocale('zh')
    expect(effortLevelName('xhigh')).not.toBe('xhigh')
    expect(effortLevelName('off')).toBe(effortLevelName('none'))
    setLocale('en')
    expect(effortLevelName('xhigh')).not.toBe('xhigh')
    setLocale('zh')
  })
})
