// 原型的历程数据：一组照公开的发布记录排，一组造出来跨三年、一百多个版本。本机有真实里程碑时用真实的。
import type { LocalText } from '../../../src/wire/events'
import type { DeliveryJourney, DeliveryMilestone, DeliveryRequirement, DeliveryVersion } from '../types'
import { compare, when } from '../journey'
import { locale } from '../i18n'
import { ROWS } from './texts'

export type JourneyKey = 'real' | 'long' | 'late' | 'loading' | 'failed' | 'one' | 'none'
const l = (zh: string, en: string): LocalText => ({ zh, en })
const WHAT: [string, string][] = [
  ['多台电脑一起用：在一处看到每台电脑上的对话', 'Several computers at once: every session in one place'],
  ['消息排队：对方忙的时候先排着，空下来自动送到', 'Message queue: delivered as soon as the other side is free'],
  ['手机上也能用：随时看进展、随时回复', 'On your phone: check progress and reply anywhere'],
  ['群组讨论：让几个智能体一起商量，结论直接变成任务', 'Group discussions: several agents talk it over, and the outcome becomes a task'],
  ['自动任务：到点自己开始，跑完告诉你', 'Scheduled tasks: start on time and report back'],
  ['插件：自己挑要用的能力，装上就能用', 'Plugins: pick what you need and use it right away'],
  ['打开对话更快：先看到最近一页，再往上翻', 'Faster opening: the latest page first, older ones as you scroll'],
  ['应用：插件可以带上自己的界面', 'Apps: plugins with their own pages'],
  ['连接账号：安装时一步连好，以后不再打扰', 'Account connections: set up once during install'],
  ['文件预览：表格、文稿和演示直接打开', 'File preview: open sheets, documents and slides directly'],
  ['用量一目了然：每个对话花了多少都看得到', 'Clear usage: see what every session costs'],
  ['深色外观', 'Dark appearance'],
  ['搜索：一句话找回以前聊过的内容', 'Search: find an earlier conversation with a few words'],
  ['通知只说要紧的事', 'Notifications only when they matter'],
  ['任务记录：做过什么、结果怎样，随时回看', 'Task history: what was done and how it went'],
  ['权限说清楚：哪些可以自己做，哪些先问你', 'Clear permissions: what runs on its own and what asks first'],
]
const GOAL = l('让第一次用的人不看说明也能走完一遍，老用户原来的习惯都不变。做完后找几位用户试用一周。', 'New users can finish a full run without instructions, and nothing changes for existing ones. A few people try it for a week afterwards.')
const pad = (n: number) => String(n).padStart(2, '0')

/** 公开的发布记录：主版本，以及它的修复版在 12 月的哪一天。 */
const PUBLIC: Record<number, number[]> = { 44: [7, 8, 8, 8, 9, 9, 9, 9, 9, 10], 45: [10, 10, 10, 10], 46: [10, 10, 11, 11, 11, 11, 11, 12, 13], 47: [11, 11, 11, 12, 12, 13, 13, 13, 13, 14], 48: [13, 13, 14, 15, 16], 49: [16, 17, 17, 17, 17, 18, 18, 18, 18, 18, 19, 21, 21, 21, 21, 21, 22, 23, 23, 23, 24], 50: [18, 18, 19, 21], 51: [21], 52: [24] }
const open: DeliveryMilestone[] = [
  ...Object.entries(PUBLIC).flatMap(([m, days]) => days.map((d, p): DeliveryMilestone => {
    const known = +m > 45 && !p, n = 8 + ((+m * 5) % 13)
    return { id: `k${m}.${p}`, version: `v0.${m}.${p}`, status: 'released', releasedAt: `2026-12-${pad(d)}`, ...(known ? { name: l(...WHAT[+m % WHAT.length]), goal: GOAL, met: n, total: n } : p && +m > 45 ? { name: l('几处使用中发现的问题', 'Problems found in daily use'), met: 3, total: 3 } : {}) }
  })),
  { id: 'k53', version: 'v0.53.0', name: l('产品交付：从规划到发布，一眼看清走到哪一步', 'Product Delivery: see every step from plan to release'), goal: GOAL, status: 'active' },
  ...[54, 55, 56].map((m, i): DeliveryMilestone => ({ id: `k${m}`, version: `v0.${m}.0`, name: l(...WHAT[(m + 4) % WHAT.length]), goal: GOAL, status: 'planned', met: 0, total: i ? 0 : 13 })),
  { id: 'kx', version: 'v0.52.0', name: l(...WHAT[13]), status: 'abandoned', met: 0, total: 7 },
]

/** 跨三年：开头几版只有发布记录，中间有两版没有日期。 */
function long(): DeliveryMilestone[] {
  const out: DeliveryMilestone[] = []
  let time = Date.UTC(2023, 10, 14)
  for (let m = 6; m <= 52; m++) {
    const date = (t: number) => new Date(t).toISOString().slice(0, 10), what = l(...WHAT[(m * 7) % WHAT.length]), n = 5 + ((m * 11) % 26), handed = m % 9 === 4 ? 2 : 0
    const gap = [11, 34, 19, 52, 8, 23, 27, 6, 41, 15][(m * 3) % 10], fixes = [1, 4, 0, 2, 7, 1, 3, 0, 12, 2][(m * 7) % 10]
    out.push({ id: `l${m}`, version: `v0.${m}.0`, status: 'released', ...(m > 9 ? { name: what, goal: GOAL, met: n - handed, total: n, handedOff: handed } : {}), releasedAt: m === 21 || m === 37 ? undefined : date(time) })
    for (let p = 1; p <= fixes; p++) out.push({ id: `l${m}.${p}`, version: `v0.${m}.${p}`, status: 'released', releasedAt: date(time + (p * gap * 864e5) / (fixes + 1)), ...(m > 9 ? { name: l(`第 ${p} 次修复：重新连接后内容不丢`, `Fix ${p}: nothing is lost after reconnecting`), met: 2, total: 2 } : {}) })
    if (m % 14 === 5) out.push({ id: `x${m}`, version: `v0.${m}.0`, name: l(...WHAT[(m * 5) % WHAT.length]), status: 'abandoned', met: 0, total: 6 })
    time += gap * 864e5
  }
  return [...out, { id: 'l53', version: 'v0.53.0', name: open.find((x) => x.id === 'k53')!.name, goal: GOAL, status: 'active' }, ...open.filter((x) => x.status === 'planned')]
}
const local = Object.values(import.meta.glob<DeliveryMilestone[]>('./history.local.json', { eager: true, import: 'default' }))[0]
const real = local ?? open
const LONG = long()

/** arrived：晚到的日期和更早的版本已经补上 */
export function journeyOf(key: JourneyKey, arrived: boolean): DeliveryJourney {
  if (key === 'loading') return { items: [], loading: true }
  if (key === 'failed') return { items: [], failed: true }
  if (key === 'none') return { items: [] }
  if (key === 'one') return { items: open.filter((m) => m.id === 'k53') }
  if (key === 'long') return { items: LONG }
  return { items: key === 'late' && !arrived ? real.filter((m) => m.name).map((m) => ({ ...m, releasedAt: undefined })) : real }
}

/** 打开历程上的某一版时，用它的里程碑拼出这一版的内容。 */
export function versionOf(m: DeliveryMilestone): DeliveryVersion {
  const done = m.status === 'released', total = m.total ?? 0, given = m.handedOff ?? 0
  const at = !m.releasedAt ? undefined : l(...(['zh', 'en'] as const).map((k) => { const was = locale.value; locale.value = k; const text = when(m.releasedAt!, 'day'); locale.value = was; return text }) as [string, string])
  const requirements = Array.from({ length: total }, (_, i): DeliveryRequirement => {
    const [zh, en] = ROWS[i % ROWS.length]
    return { id: `r${i}`, text: l(zh.replace(/^!/, ''), en), met: i < (m.met ?? 0), handoff: i >= total - given ? l('后面的版本', 'A later version') : undefined }
  })
  return {
    version: m.version, step: done ? 'done' : total ? 'develop' : 'plan', requirements, sessions: [], todos: [], pulls: [], packages: [], files: [], fixes: [], history: [],
    items: done ? requirements.filter((r) => !r.handoff && r.met).map((r, i) => ({ id: `i${i}`, title: l(ROWS[i % ROWS.length][2], ROWS[i % ROWS.length][3]), redline: false, status: 'passed', materials: 1, requirement: r.id })) : [],
    noRecord: done && !total ? true : undefined, superseded: done || undefined, releasedAt: done ? (at ?? l('已发布', 'Released')) : undefined, candidate: done ? 'rc1' : undefined,
  }
}
export const inOrder = (items: DeliveryMilestone[]) => [...items].filter((m) => m.status !== 'abandoned').sort((a, b) => compare(b.version, a.version))
