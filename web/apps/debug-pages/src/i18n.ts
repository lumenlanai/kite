import { ref } from 'vue'

const zh = {
  title: '调试页',
  waiting: '等你看',
  open: '已打开',
  ended: '已结束',
  new: '打开页面',
  back: '返回',
  'do.open': '打开',
  'do.renew': '延长',
  'do.copy': '复制链接',
  'do.close': '关闭',
  'do.dismiss': '不用看了',
  left: '还剩 {n} 分钟',
  'end.opened': '看过了',
  'end.ignored': '没看',
  'end.expired': '过期了',
  'end.withdrawn': '已撤回',
  'end.closed': '已关闭',
  renewed: '已延长到 {time}',
  dismissed: '已忽略',
  focus: '请你看',
  port: '端口 {port}',
  untitled: '端口 {port} 上的页面',
  computer: '一台电脑',
  now: '刚刚',
  minutes: '{n} 分钟前',
  hours: '{n} 小时前',
  empty: '没有调试页',
  denied: '允许“调试页”管理你的调试页后才能使用',
  allow: '去允许',
  failed: '没读到，再试一次',
  retry: '重试',
  gone: '这一页已经不在了',
  'err.offline': '这台电脑不在线',
  'err.upgrade': '这台电脑上的云鸢要先更新',
  'err.unconfigured': '还没有开通调试页',
  'err.limit': '打开的页面已到上限，先关掉一个',
  'err.closed': '这一页已经关了',
  'err.timeout': '这台电脑没有回应',
  'err.opening': '这一页正在打开，稍后再试',
  'err.generic': '没有成功，请再试一次',
} as const

export type MessageKey = keyof typeof zh

const en: Record<MessageKey, string> = {
  title: 'Debug pages',
  waiting: 'Waiting for you',
  open: 'Open',
  ended: 'Ended',
  new: 'Open a page',
  back: 'Back',
  'do.open': 'Open',
  'do.renew': 'Extend',
  'do.copy': 'Copy link',
  'do.close': 'Close',
  'do.dismiss': 'Dismiss',
  left: '{n} min left',
  'end.opened': 'Viewed',
  'end.ignored': 'Dismissed',
  'end.expired': 'Expired',
  'end.withdrawn': 'Withdrawn',
  'end.closed': 'Closed',
  renewed: 'Extended until {time}',
  dismissed: 'Dismissed',
  focus: 'Please check',
  port: 'Port {port}',
  untitled: 'Page on port {port}',
  computer: 'A computer',
  now: 'Just now',
  minutes: '{n} min ago',
  hours: '{n} h ago',
  empty: 'No debug pages',
  denied: 'Allow “Debug pages” to manage your debug pages to use it',
  allow: 'Allow',
  failed: 'Couldn’t load. Try again.',
  retry: 'Retry',
  gone: 'This page is no longer here',
  'err.offline': 'This computer is offline',
  'err.upgrade': 'Update Kite on this computer first',
  'err.unconfigured': 'Debug pages aren’t set up',
  'err.limit': 'You’ve reached the limit. Close a page first',
  'err.closed': 'This page is already closed',
  'err.timeout': 'This computer didn’t respond',
  'err.opening': 'This page is opening. Try again shortly.',
  'err.generic': 'That didn’t work. Try again.',
}

const locale = ref<'zh' | 'en'>('zh')
export function setLocale(raw: string | undefined): void {
  locale.value = raw?.toLowerCase().startsWith('en') ? 'en' : 'zh'
}
export function t(key: MessageKey, params: Record<string, string | number> = {}): string {
  return (locale.value === 'en' ? en : zh)[key].replace(/\{(\w+)\}/g, (whole, name: string) => String(params[name] ?? whole))
}

const tag = () => (locale.value === 'en' ? 'en-GB' : 'zh-CN')
export const clock = (iso: string, timeZone?: string) => new Date(iso).toLocaleTimeString(tag(), { hour: '2-digit', minute: '2-digit', hour12: false, timeZone })
/** 一天以内说过了多久，更早的写日期。 */
export function ago(iso: string | undefined, now: number, timeZone?: string): string {
  const minutes = Math.floor((now - Date.parse(iso ?? '')) / 60_000)
  if (Number.isNaN(minutes)) return ''
  if (minutes < 1) return t('now')
  if (minutes < 60) return t('minutes', { n: minutes })
  if (minutes < 1440) return t('hours', { n: Math.floor(minutes / 60) })
  return new Date(iso!).toLocaleDateString(tag(), { month: 'short', day: 'numeric', timeZone })
}
