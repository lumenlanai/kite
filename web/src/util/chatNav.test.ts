import { describe, expect, it } from 'vitest'
import golden from '../components/chat/testdata/nav-golden.json'
import { buildLocalIndex, navHead, navWeight, navWeightOfEntry, navWeightStats, spreadLabels, tickPositions, userOnly } from './chatNav'
import type { ConvIndex, ConvItem } from '../wire/events'

// 对话页刻度导航的纯函数测试。
const text = (seq: number, n: number): ConvItem => ({ id: `t${seq}`, seq, kind: 'text', text: 'x'.repeat(n) })
const user = (seq: number, over: Partial<ConvItem> = {}): ConvItem => ({ id: `u${seq}`, seq, kind: 'user', text: `第 ${seq} 句`, source: 'terminal', ...over })

describe('F-N1 刻度位置按导航长度等比例', () => {
  it('两句之间的对话长度加倍，刻度间距也加倍（不是均匀分布）', () => {
    // 三句话：第一、二句之间夹 400 单位，第二、三句之间夹 800 单位。
    const items = [user(1), text(2, 360), user(3), text(4, 760), user(5), text(6, 40)]
    const idx = buildLocalIndex(items)
    const offs = idx.entries.map((e) => e.off)
    const gapA = offs[1]! - offs[0]!
    const gapB = offs[2]! - offs[1]!
    // 用户发言自身 80+5 单位（「第 1 句」5 个码点）、正文 40+n。
    expect(gapA).toBe(85 + 400)
    expect(gapB).toBe(85 + 800)
    const ys = tickPositions(offs, idx.total, 10_000)
    const dA = ys[1]! - ys[0]!
    const dB = ys[2]! - ys[1]!
    expect(dB / dA).toBeCloseTo(gapB / gapA, 2)
    expect(dB).toBeGreaterThan(dA * 1.5)
  })
  it('y = 8 + round(off / total × (track − 2))；total=0 时都在 8', () => {
    expect(tickPositions([0, 50, 100], 100, 202)).toEqual([8, 108, 208])
    expect(tickPositions([0, 0], 0, 300)).toEqual([8, 8])
  })
})

describe('F-N2 标签错开', () => {
  const gaps = (out: number[]) => out.slice(1).map((y, i) => y - out[i]!)
  it('重叠的输入：两两间距 ≥ h，且都在 [lo, hi] 内', () => {
    const out = spreadLabels([0, 2, 4, 6, 290, 295], 30, 0, 300)
    for (const g of gaps(out)) expect(g).toBeGreaterThanOrEqual(30 - 1e-9)
    for (const y of out) {
      expect(y).toBeGreaterThanOrEqual(0)
      expect(y).toBeLessThanOrEqual(300)
    }
  })
  it('挤在一起的一组以它们的平均位置为中心向两侧让开（离各自刻度最近）', () => {
    const out = spreadLabels([100, 101, 102, 103], 30, 0, 1000)
    // 平均 101.5，四条居中排开：56.5、86.5、116.5、146.5。
    expect(out).toEqual([56.5, 86.5, 116.5, 146.5])
  })
  it('不重叠的不动；靠边的被夹回 [lo, hi]', () => {
    expect(spreadLabels([10, 100, 200], 30, 0, 1000)).toEqual([10, 100, 200])
    expect(spreadLabels([995, 996], 30, 0, 1000)).toEqual([970, 1000])
    expect(spreadLabels([0, 1], 30, 20, 1000)).toEqual([20, 50])
  })
  it('以指针那一条为准：它正对自己的刻度，其余向上下让开、间距 ≥ h；不挤的仍对着自己的刻度', () => {
    const ys = [100, 104, 108, 112, 116, 400]
    const out = spreadLabels(ys, 30, 0, 1000, 2)
    expect(out[2]).toBe(108)
    expect(out).toEqual([48, 78, 108, 138, 168, 400])
    for (const g of gaps(out)) expect(g).toBeGreaterThanOrEqual(30 - 1e-9)
  })
  it('以指针那一条为准、靠边时夹开：给其余各条留出位置，仍在 [lo, hi] 内', () => {
    expect(spreadLabels([5, 8, 11], 30, 20, 1000, 0)).toEqual([20, 50, 80])
    expect(spreadLabels([5, 8, 11], 30, 20, 1000, 2)).toEqual([20, 50, 80])
    expect(spreadLabels([990, 995, 999], 30, 0, 1000, 1)).toEqual([940, 970, 1000])
    const out = spreadLabels([0, 300, 302, 304, 600], 30, 0, 1000, 2)
    expect(out).toEqual([0, 272, 302, 332, 600])
  })
  it('anchor 越界时按成组居中处理', () => {
    expect(spreadLabels([100, 101, 102, 103], 30, 0, 1000, 9)).toEqual([56.5, 86.5, 116.5, 146.5])
  })
  it('放不下（(n − 1) × h > hi − lo）：单调、间距恰好是 h', () => {
    const out = spreadLabels(Array.from({ length: 30 }, (_, i) => i), 20, 0, 300)
    for (const g of gaps(out)) expect(g).toBe(20)
  })
})

interface Golden {
  items: ConvItem[]
  weights: number[]
  heads: { head: string; cut: boolean }[]
  index: ConvIndex
}

describe('F-N3 与 Go 同一份金样本逐条相等', () => {
  const g = golden as unknown as Golden
  it('样本里同时有「终端里打的、没有发送者」与「别的会话发来的」两种用户条目', () => {
    expect(g.items.some((x) => x.kind === 'user' && !x.sender && x.source === 'terminal')).toBe(true)
    expect(g.items.some((x) => x.kind === 'user' && x.sender?.kind === 'session')).toBe(true)
  })
  it('navWeight 逐条相等', () => {
    expect(g.items.map(navWeight)).toEqual(g.weights)
  })
  it('navHead 逐条相等', () => {
    expect(g.items.map((x) => navHead(x.text))).toEqual(g.heads)
  })
  it('buildLocalIndex 与 BuildNavIndex 相等', () => {
    const idx = buildLocalIndex(g.items)
    expect({ entries: idx.entries, total: idx.total }).toEqual({ entries: g.index.entries, total: g.index.total })
  })
})

describe('首行规则', () => {
  it('第一条去首尾空白后非空的行；控制字符去掉、保留换行；120 个码点截断', () => {
    expect(navHead('\n  \r\n\t 第一行 \n第二行')).toEqual({ head: '第一行', cut: false })
    expect(navHead('a\u0001b')).toEqual({ head: 'ab', cut: false })
    const long = '字'.repeat(130)
    expect(navHead(long)).toEqual({ head: '字'.repeat(120), cut: true })
    // 按码点截，不切开代理对。
    const emoji = '😀'.repeat(121)
    expect(navHead(emoji)).toEqual({ head: '😀'.repeat(120), cut: true })
    expect(navHead('')).toEqual({ head: '', cut: false })
  })
  it('只有附件：head 为空，att 是第一个附件名', () => {
    const idx = buildLocalIndex([user(1, { text: '', attachments: [{ kind: 'image', path: '/a/b.png', name: 'b.png' }, { kind: 'file', path: '/a/c.txt', name: 'c.txt' }] })])
    expect(idx.entries[0]).toMatchObject({ head: '', att: 'b.png', atts: 2 })
  })
})

describe('F-N4 只收用户本人的发言', () => {
  it('sender.kind=user 收；没有发送者且来自终端收；别的会话 / 云鸢送的、没有发送者且不是终端来源都不收', () => {
    const items = [
      user(1, { sender: { kind: 'user', name: '' }, source: 'kite' }),
      user(2),
      user(3, { sender: { kind: 'session', name: '主持' } }),
      user(4, { sender: { kind: 'system', name: '' } }),
      user(5, { source: 'kite' }),
      text(6, 10),
    ]
    expect(userOnly(items).map((x) => x.id)).toEqual(['u1', 'u2'])
    expect(buildLocalIndex(items).entries.map((e) => e.id)).toEqual(['u1', 'u2'])
  })
})

describe('导航长度按条缓存', () => {
  // 页面上一行的形态（ChatEntry）：渲染窗每次重算都要给全部缓存行估高。
  const entry = (id: string, t: string) => ({ kind: 'text' as const, id, seq: 1, turn: 1, text: t })
  it('同一条重复计算命中缓存，不重数码点；结果与直接计算相同', () => {
    const e = entry('cache-a', '字'.repeat(5000))
    const before = navWeightStats.computed
    const w1 = navWeightOfEntry(e)
    for (let i = 0; i < 50; i++) expect(navWeightOfEntry({ ...e })).toBe(w1)
    expect(navWeightStats.computed - before).toBe(1)
    expect(w1).toBe(navWeight({ kind: 'text', text: e.text }))
  })
  it('条目更新后缓存失效：文字变长、等长改写、附件数变化都重算', () => {
    const e = entry('cache-b', 'abc')
    const before = navWeightStats.computed
    expect(navWeightOfEntry(e)).toBe(43)
    expect(navWeightOfEntry({ ...e, text: 'abcdef' })).toBe(46) // 流式追加
    expect(navWeightOfEntry({ ...e, text: '字字字字字字' })).toBe(46) // 等长改写：同样重算
    expect(navWeightStats.computed - before).toBe(3)
    const u = { kind: 'user' as const, id: 'cache-c', seq: 2, turn: 1, text: 'hi', attachments: [] as never[], source: 'kite' as const, sender: { kind: 'user' as const, name: '' } }
    expect(navWeightOfEntry(u)).toBe(82)
    expect(navWeightOfEntry({ ...u, attachments: [{ name: 'a.png' }] as never[] })).toBe(202)
    expect(navWeightStats.computed - before).toBe(5)
  })
})
