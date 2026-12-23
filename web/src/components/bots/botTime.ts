// 机器人页所有时间的唯一格式来源：同一种语言全篇一个写法。
// 中文 12/10 08:30，英文 Dec 10 08:30（英文用月份缩写，避免 10/12 与 12/10 两种读法）；今天只写时刻，明天写「明天 / Tomorrow」。
// 时间按账号时区显示：账号时区由 GET /v1/bots/options 的 timezone 给出（botTimeZone），还没取到时用浏览器时区。
import { ref } from 'vue'
import { locale, t, type Locale } from '../../i18n'
import { automationsEn, automationsZh } from '../../i18n/automations'
import { clientTimeZone, friendlyTimeZoneLabel, timeZoneUTCOffset } from '../../util/timezone'

/** 账号时区（IANA 名）；空 = 还没取到，按浏览器时区。 */
export const botTimeZone = ref('')
const zoneNow = () => botTimeZone.value || clientTimeZone()
const tag = (lang: Locale) => (lang === 'zh' ? 'zh-CN' : 'en-US')

function botDay(iso: string, lang: Locale, timeZone = zoneNow()): string {
  const d = new Date(iso)
  if (lang === 'zh') {
    const p = new Intl.DateTimeFormat('zh-CN', { timeZone, month: '2-digit', day: '2-digit' }).formatToParts(d)
    return `${p.find((x) => x.type === 'month')?.value}/${p.find((x) => x.type === 'day')?.value}`
  }
  return new Intl.DateTimeFormat('en-US', { timeZone, month: 'short', day: 'numeric' }).format(d)
}

function botClock(iso: string, lang: Locale, timeZone = zoneNow()): string {
  return new Intl.DateTimeFormat(tag(lang), { timeZone, hour: '2-digit', minute: '2-digit', hourCycle: 'h23' }).format(new Date(iso))
}

/** 完整时刻：12/10 08:30 / Dec 10 08:30；timeZone 不给时按账号时区。 */
export function botAt(iso: string, lang: Locale, timeZone = zoneNow()): string {
  return `${botDay(iso, lang, timeZone)} ${botClock(iso, lang, timeZone)}`
}

/** 列表里的相对写法：今天只写时刻，明天写「明天」，其余同 botAt */
export function botWhen(iso: string, lang: Locale, now = new Date()): string {
  const day = botDay(iso, lang)
  if (day === botDay(now.toISOString(), lang)) return botClock(iso, lang)
  if (day === botDay(new Date(now.getTime() + 86400_000).toISOString(), lang)) return `${(lang === 'zh' ? automationsZh : automationsEn)['automations.when.tomorrow']} ${botClock(iso, lang)}`
  return botAt(iso, lang)
}

/** 账号时区显示名：城市名按界面语言 + UTC 偏移，取自 util/timezone 的同一张双语表 */
export function botZone(lang: Locale, zone = zoneNow()): { city: string; offset: string } {
  return { city: friendlyTimeZoneLabel(zone, lang), offset: timeZoneUTCOffset(zone) }
}

/** 时区写成一句：洛杉矶（UTC−8） / Los Angeles (UTC−8)。 */
export const zoneText = (zone?: string): string => t('timezone.zone', botZone(locale.value, zone))
