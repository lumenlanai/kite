// 每轮结束的分隔线上的结束时间（XKW6 追加 2）：当天 / 跨天 / 跨年三种写法、中英文、按时区换算、缺结束时间不显示。
import { describe, expect, it } from 'vitest'
import { turnEndTime } from './chatTurnTime'

// 2026-11-05 01:05:00 UTC：洛杉矶是 11 月 4 日 17:05（已过夏令时，UTC−8），上海是 11 月 5 日 09:05。
const AT = Date.UTC(2026, 10, 5, 1, 5, 0)
const HOUR = 3600_000
const LA = 'America/Los_Angeles'
const SH = 'Asia/Shanghai'

describe('turnEndTime', () => {
  it('当天只写时:分（24 小时制），同一时刻在两个时区写出来不一样', () => {
    expect(turnEndTime(AT, AT + HOUR, 'zh', LA)?.label).toBe('17:05')
    expect(turnEndTime(AT, AT + HOUR, 'zh', SH)?.label).toBe('09:05')
    expect(turnEndTime(AT, AT + HOUR, 'en', LA)?.label).toBe('17:05')
  })
  it('不是当天但在今年：月日 + 时:分', () => {
    expect(turnEndTime(AT, AT + 2 * 24 * HOUR, 'zh', LA)?.label).toBe('11月4日 17:05')
    expect(turnEndTime(AT, AT + 2 * 24 * HOUR, 'en', LA)?.label).toBe('Nov 4, 17:05')
    expect(turnEndTime(AT, AT + 2 * 24 * HOUR, 'zh', SH)?.label).toBe('11月5日 09:05')
  })
  it('「当天」按同一个时区判断：洛杉矶 11 月 4 日深夜结束、上海那时已是 11 月 5 日', () => {
    // 洛杉矶 11 月 4 日 23:00 看：同一天；上海同一时刻是 11 月 5 日 15:00，也同一天。
    const now = AT + 6 * HOUR
    expect(turnEndTime(AT, now, 'zh', LA)?.label).toBe('17:05')
    expect(turnEndTime(AT, now, 'zh', SH)?.label).toBe('09:05')
    // 洛杉矶 11 月 5 日 01:00 看：已经跨天。
    expect(turnEndTime(AT, AT + 8 * HOUR, 'zh', LA)?.label).toBe('11月4日 17:05')
  })
  it('跨年再加年份', () => {
    const next = Date.UTC(2027, 1, 1, 12)
    expect(turnEndTime(AT, next, 'zh', LA)?.label).toBe('2026年11月4日 17:05')
    expect(turnEndTime(AT, next, 'en', LA)?.label).toBe('Nov 4, 2026, 17:05')
  })
  it('悬停提示：完整日期时间到秒，带时区名', () => {
    const t = turnEndTime(AT + 42_000, AT + HOUR, 'en', LA)!.title
    expect(t).toContain('17:05:42')
    expect(t).toContain('2026')
    expect(t).toMatch(/Pacific/)
    const z = turnEndTime(AT + 42_000, AT + HOUR, 'zh', SH)!.title
    expect(z).toContain('09:05:42')
    expect(z).toContain('2026年11月5日')
  })
  it('没有结束时间或时间不可信：不显示', () => {
    expect(turnEndTime(undefined, AT, 'zh', LA)).toBeNull()
    expect(turnEndTime(0, AT, 'zh', LA)).toBeNull()
    expect(turnEndTime(Number.NaN, AT, 'en', LA)).toBeNull()
    expect(turnEndTime(1_700_000_000, AT, 'en', LA)).toBeNull() // 秒当成了毫秒：1970 年
  })
})

describe('turnEndTime 的开销', () => {
  it('同一组写法只建一次日期格式器：一屏几十条分隔线反复重画时不再每次新建', () => {
    const Real = Intl.DateTimeFormat
    let built = 0
    const Counting = function (this: unknown, ...args: ConstructorParameters<typeof Intl.DateTimeFormat>) {
      built++
      return new Real(...args)
    } as unknown as typeof Intl.DateTimeFormat
    const slot = Intl as { DateTimeFormat: typeof Intl.DateTimeFormat }
    slot.DateTimeFormat = Counting
    try {
      // 先把这几种写法各走一遍（当天 / 跨天 / 跨年，中英文），再重复 200 次同样的调用。
      const warm = () => {
        for (const lang of ['zh', 'en'] as const) {
          turnEndTime(AT, AT + HOUR, lang, LA)
          turnEndTime(AT, AT + 2 * 24 * HOUR, lang, LA)
          turnEndTime(AT, Date.UTC(2027, 1, 1, 12), lang, LA)
        }
      }
      warm()
      const first = built
      for (let i = 0; i < 200; i++) warm()
      expect(built).toBe(first)
    } finally {
      slot.DateTimeFormat = Real
    }
  })
})
