// Explicit dev-only notification-center fixtures; dynamically imported behind DEV && config.mock.
import { locale } from '../i18n'
import type { NotificationItem, NotifyCategory, UnreadCount } from './notify'

function upgradeWaiting(): NotificationItem {
  // i18n-allow-block: dev-only sample; production text is composed by the relay.
  const zh = locale.value === 'zh'
  return {
    id: 'preview-upgrade-waiting',
    notifType: 'machine.upgrade_waiting',
    category: 'system',
    title: zh ? '有一台电脑在等更新' : 'A computer is waiting to update',
    body: zh
      ? '「PC-B」上的云鸢有新版本 v0.15.1，要等它没有对话在跑时才会自动更新，已经等了 2 天。可以在设备页打开这台电脑，点「现在更新」：支持接续的对话会在更新后接回。'
      : 'Kite on "PC-B" has a new version v0.15.1. It updates automatically once no conversation is running there, and has been waiting for 2 days. Open this computer in Fleet and choose "Update now": conversations that support continuation are resumed after the update.',
    // i18n-allow-block-end
    payload: { machineId: 'PC-B', target: 'v0.15.1', runningSessions: 2 },
    readAt: null,
    createdAt: new Date(Date.now() - 5 * 60_000).toISOString(),
  }
}

const readTimes = new Map<string, string>()

function sessionResult(): NotificationItem {
  // i18n-allow-block: dev-only bilingual sample for the real notification preview.
  const zh = locale.value === 'zh'
  return {
    id: 'preview-session-result',
    notifType: 'turn.done',
    category: 'session',
    title: zh ? '资料整理完成' : 'Your material is ready',
    body: zh ? '整理的资料已经保存。' : 'Your organized material has been saved.',
    // i18n-allow-block-end
    readAt: null,
    createdAt: new Date(Date.now() - 2 * 60_000).toISOString(),
  }
}

// ?mockNotify=long：「对话」页签里再多 30 条，看长列表下分类页签与操作行不被压扁（视觉门 round-02 fx5）。
function longList(): NotificationItem[] {
  if (typeof location === 'undefined' || new URLSearchParams(location.search).get('mockNotify') !== 'long') return []
  // i18n-allow-block: dev-only bilingual sample for the long-list layout check.
  const zh = locale.value === 'zh'
  return Array.from({ length: 30 }, (_, i) => ({
    id: `preview-long-${i}`,
    notifType: 'turn.done',
    category: 'session' as NotifyCategory,
    title: zh ? `第 ${i + 1} 个对话答完了` : `Conversation ${i + 1} finished`,
    body: zh ? '回到对话里看看结果。' : 'Open the conversation to see the result.',
    // i18n-allow-block-end
    readAt: null,
    createdAt: new Date(Date.now() - (i + 3) * 60_000).toISOString(),
  }))
}

function fixtures(): NotificationItem[] {
  return [sessionResult(), upgradeWaiting(), ...longList()]
}

export async function mockNotifications(category?: NotifyCategory): Promise<{ notifications: NotificationItem[]; nextCursor: string }> {
  const items = fixtures()
    .filter((n) => !category || n.category === category)
    .map(n => ({ ...n, readAt: readTimes.get(n.id) ?? null }))
  return { notifications: items, nextCursor: '' }
}

export async function mockUnread(): Promise<UnreadCount> {
  const unread = fixtures().filter(n => !readTimes.has(n.id))
  const byCategory: UnreadCount['byCategory'] = {}
  for (const n of unread) byCategory[n.category] = (byCategory[n.category] ?? 0) + 1
  return { total: unread.length, byCategory, urgent: false }
}

export async function mockMarkRead(id: string): Promise<void> {
  if (fixtures().some(n => n.id === id) && !readTimes.has(id)) readTimes.set(id, new Date().toISOString())
}

export async function mockMarkAllRead(category?: NotifyCategory): Promise<number> {
  const selected = fixtures().filter(n => (!category || n.category === category) && !readTimes.has(n.id))
  const now = new Date().toISOString()
  for (const n of selected) readTimes.set(n.id, now)
  return selected.length
}
