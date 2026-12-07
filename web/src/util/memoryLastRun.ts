import { t } from '../i18n'
import { formatDateTime } from './datetime'
import type { MemorySettings } from '../api/memory'

/**
 * 「上次整理」那一行怎么说。
 *
 * 🔴 记忆设置页与记忆页都要显示它，所以口径收敛在这一处——两边各写一遍的结果
 * 一定是两边慢慢说得不一样。
 *
 * 三种来源要分得开：
 *   · 手动那一轮不加后缀——用户自己点的，不必再告诉他一遍；
 *   · 自动那一轮要说得出来源：它跑在用户自己的机器上、烧他自己的额度；
 *   · **你自己跟它聊完的那一场**是另一件事：没有「读了多少条归档」这个概念，
 *     说得出的是「你改了几条」。用同一句话说这两件，等于没说。
 */
function memoryLastRunTriggerText(settings: MemorySettings | null | undefined): string {
  const trigger = settings?.lastRunTrigger
  // 认不出的值不显示：界面上不冒任何解释不了的东西。
  if (trigger !== 'daily' && trigger !== 'idle' && trigger !== 'govern') return ''
  return t(`settings.memory.lastRunTrigger.${trigger}`)
}

export function memoryLastRunText(settings: MemorySettings | null | undefined): string {
  if (!settings?.lastRunAt) return t('settings.memory.lastRunNever')
  // 时区取这台设备的，区域格式取界面语言的。
  const when = formatDateTime(settings.lastRunAt)
  if (settings.lastRunStatus && settings.lastRunStatus !== 'ok') {
    return t('settings.memory.lastRunFailed').replace('{when}', when)
  }
  // 你自己整理的那一场：它没有批次，只有「改了几条」。
  if (settings.lastRunTrigger === 'govern') {
    return t('settings.memory.lastRunGovern')
      .replace('{when}', when)
      .replace('{n}', String(settings.lastRunChanges ?? 0))
  }
  let detail = t('settings.memory.lastRunDetail')
    .replace('{when}', when)
    .replace('{n}', String(settings.lastRunArchives ?? 0))
    .replace('{seconds}', String(Math.round((settings.lastRunMillis ?? 0) / 1000)))
  if (settings.lastRunChanges) {
    // 用 · 连接而不是中文逗号：这一行两种语言共用，逗号会在英文界面上显得别扭。
    detail += ` · ${t('settings.memory.lastRunChanges').replace('{n}', String(settings.lastRunChanges))}`
  }
  const trigger = memoryLastRunTriggerText(settings)
  return trigger ? `${detail} · ${trigger}` : detail
}
