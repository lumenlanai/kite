import { ref } from 'vue'

const zh = {
  title: '云电脑', new: '新建', more: '更多操作', showMore: '显示更多', close: '关闭', cancel: '取消', save: '保存', retry: '再试一次',
  'col.name': '名称', 'col.agent': '智能体', 'col.state': '状态', 'col.saved': '保存于',
  'do.start': '开机', 'do.stop': '关机', 'do.restart': '重启', 'do.rename': '改名', 'do.export': '导出', 'do.restore': '恢复', 'do.remove': '删除', 'do.refresh': '刷新',
  'state.on': '已开机', 'state.starting': '正在开机', 'state.saving': '正在保存', 'state.off': '已关机', 'state.archived': '已归档',
  channel: '模型来源', 'channel.platform': '平台提供', 'channel.byok': '你自己的密钥', disk: '磁盘用量', idle: '自动关机时间', archive: '归档时间',
  today: '今天 {time}', yesterday: '昨天 {time}', tomorrow: '明天 {time}',
  empty: '还没有云电脑', noService: '没有可用的云电脑服务', toDevices: '去设备页', denied: '还没有允许查看云电脑', allow: '去允许',
  failed: '没读到，再试一次', deferred: '已放进“等你决定”',
  'err.generic': '没有完成，请稍后再试', 'err.phone': '先绑定手机号才能新建', 'err.busy': '另一台正开着，同时只能开一台', 'err.taken': '已经有一台叫这个名字了',
  'err.notStopped': '等它关机后再试', 'err.quota': '存储空间不够，请先腾出空间再恢复', 'err.missing': '找不到这台云电脑了', 'err.noSave': '还没有可以导出的文件',
  'err.expired': '确认已经过期，请重新操作', 'err.unknown': '没能确认有没有完成，请先看看现在的状态', 'err.card': '先处理完正在确认的那一步', 'err.rate': '操作太频繁，请稍后再试',
}
export type MessageKey = keyof typeof zh
const en: Record<MessageKey, string> = {
  title: 'Cloud computers', new: 'New', more: 'More actions', showMore: 'Show more', close: 'Close', cancel: 'Cancel', save: 'Save', retry: 'Try again',
  'col.name': 'Name', 'col.agent': 'Agent', 'col.state': 'Status', 'col.saved': 'Saved',
  'do.start': 'Start', 'do.stop': 'Shut down', 'do.restart': 'Restart', 'do.rename': 'Rename', 'do.export': 'Export', 'do.restore': 'Restore', 'do.remove': 'Delete', 'do.refresh': 'Refresh',
  'state.on': 'On', 'state.starting': 'Starting', 'state.saving': 'Saving', 'state.off': 'Off', 'state.archived': 'Archived',
  channel: 'Model source', 'channel.platform': 'Provided by the platform', 'channel.byok': 'Your own key', disk: 'Disk used', idle: 'Shuts down automatically', archive: 'Archive date',
  today: 'Today {time}', yesterday: 'Yesterday {time}', tomorrow: 'Tomorrow {time}',
  empty: 'No cloud computers yet', noService: 'No cloud computer service is available', toDevices: 'Go to devices', denied: 'This app isn’t allowed to see your cloud computers yet', allow: 'Allow',
  failed: 'Couldn’t load. Try again', deferred: 'Moved to “Waiting for you”',
  'err.generic': 'That didn’t go through. Try again later.', 'err.phone': 'Link a phone number before creating one', 'err.busy': 'Another one is on. Only one can be on at a time.', 'err.taken': 'You already have one with this name',
  'err.notStopped': 'Try again after it shuts down', 'err.quota': 'Not enough storage. Free up space before restoring.', 'err.missing': 'This cloud computer is no longer available', 'err.noSave': 'There are no files to export yet',
  'err.expired': 'The confirmation expired. Please start again.', 'err.unknown': 'Couldn’t confirm whether this finished. Check the current state first.', 'err.card': 'Finish the step you’re confirming first', 'err.rate': 'Too many steps in a short time. Try again shortly.',
}

const locale = ref<'zh' | 'en'>('zh')
export function setLocale(raw: string | undefined): void {
  locale.value = raw?.toLowerCase().startsWith('en') ? 'en' : 'zh'
}
export function t(key: MessageKey, params: Record<string, string> = {}): string {
  return (locale.value === 'en' ? en : zh)[key].replace(/\{(\w+)\}/g, (whole, name: string) => params[name] ?? whole)
}

const DAY = 86_400_000
/** 昨天、今天、明天带钟点，其余只写日期；不是今年的加上年份。 */
export function when(ms: number): string {
  const at = new Date(ms)
  const now = new Date()
  const start = (d: Date) => new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime()
  const days = Math.round((start(at) - start(now)) / DAY)
  if (Math.abs(days) <= 1) return t(days < 0 ? 'yesterday' : days > 0 ? 'tomorrow' : 'today', { time: `${String(at.getHours()).padStart(2, '0')}:${String(at.getMinutes()).padStart(2, '0')}` })
  return at.toLocaleDateString(locale.value === 'en' ? 'en-US' : 'zh-CN', { month: locale.value === 'en' ? 'short' : 'long', day: 'numeric', ...(at.getFullYear() === now.getFullYear() ? {} : { year: 'numeric' }) })
}
