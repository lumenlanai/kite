// 仅 dev：?mockFleet=history —— 一个有很多已结束会话的重度账号（视觉门 / 支给用户看用）。
// 机群快照里只带最近 20 条已结束会话，另有 75 条较早的由侧栏滚到底按页取；?mockFleet=history-fail 让第一次取下一页失败、
// 点「重试」后成功，用来看失败态。
import { config } from './config'
import type { useFleetStore } from '../stores/fleet'
import type { Session } from '../wire/view'
import type { SessionPage } from './sessionList'

const RECENT = 20
const OLDER = 75
// i18n-allow-block: 只在 dev 的 mock 分支使用的演示会话标题，生产构建会摇掉
const TITLES = ['修复登录页在窄屏下的按钮遮挡', '整理发布说明', '排查流量面板的分页问题', '给归档页加搜索', '重构会话列表的取数', '核对中英文案']
// i18n-allow-block-end

function makeEnded(i: number): Session {
  const at = new Date(Date.UTC(2026, 9, 18, 12) - i * 3 * 3600 * 1000).toISOString()
  return {
    id: `mock_hist_${String(i).padStart(3, '0')}`,
    machineId: 'PC-A',
    agent: 'claude',
    vendor: 'claude-code',
    workspace: '~/work/myrepo',
    title: `${TITLES[i % TITLES.length]} ${i + 1}`,
    running: false,
    tui: true,
    startedAt: at,
    updatedAt: at,
    endedAt: at,
  }
}

export function seedHistory(fleet: ReturnType<typeof useFleetStore>) {
  const keep = fleet.sessions
  const demoEnded = keep.filter((s) => s.endedAt).length
  const recent = Array.from({ length: RECENT }, (_, i) => makeEnded(i))
  fleet.applySnapshot({
    machines: fleet.machines,
    sessions: [...keep, ...recent],
    online: fleet.online,
    running: fleet.running,
    pending: 0,
    endedTotal: demoEnded + RECENT + OLDER,
    endedNext: `mock:${RECENT}`,
  })
}

let failedOnce = false
export async function mockHistoryPage(after: string, limit: number): Promise<SessionPage> {
  await new Promise((r) => setTimeout(r, 450))
  if (config.mockFleet === 'history-fail' && !failedOnce) {
    failedOnce = true
    throw new Error('mock')
  }
  const from = after.startsWith('mock:') ? Number(after.slice(5)) || RECENT : RECENT
  const to = Math.min(from + limit, RECENT + OLDER)
  const items = Array.from({ length: to - from }, (_, i) => makeEnded(from + i))
  return { items, next: to < RECENT + OLDER ? `mock:${to}` : '', total: RECENT + OLDER }
}
