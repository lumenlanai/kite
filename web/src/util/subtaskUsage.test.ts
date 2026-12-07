import { describe, expect, it } from 'vitest'
import { formatUsage, formatUsageAmount } from './subtaskUsage'

describe('子任务用量写法', () => {
  it('中文：满一万按「万」写，满一百万取整，界面不出现 token', () => {
    expect(formatUsage(263_000, 'zh')).toBe('26.3 万词元')
    expect(formatUsage(8600, 'zh')).toBe('8600词元')
    expect(formatUsage(131_000, 'zh')).toBe('13.1 万词元')
    expect(formatUsage(130_000, 'zh')).toBe('13 万词元')
    expect(formatUsage(1_204_000, 'zh')).toBe('120 万词元')
    expect(formatUsage(263_000, 'zh')).not.toMatch(/token/i)
  })

  it('英文保持 k / M：Usage 263k、Usage 1.2M', () => {
    expect(formatUsage(263_400, 'en')).toBe('Usage 263k')
    expect(formatUsage(1_200_000, 'en')).toBe('Usage 1.2M')
    expect(formatUsage(26_300, 'en')).toBe('Usage 26.3k')
    expect(formatUsage(842, 'en')).toBe('Usage 842')
    expect(formatUsage(263_400, 'en')).not.toMatch(/token/i)
  })

  it('数量部分单独可取（卡上拼句子用）', () => {
    expect(formatUsageAmount(9999, 'zh')).toBe('9999')
    expect(formatUsageAmount(10_000, 'zh')).toBe('1 万')
  })
})
