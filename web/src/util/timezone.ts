import type { Locale } from '../i18n'

// i18n-allow-block: 这张表本身就是双语的（{ zh, en }），它是 i18n 的另一种形态而不是漏翻
const FRIENDLY_ZONES: Record<string, Record<Locale, string>> = {
  'Asia/Shanghai': { zh: '北京', en: 'Beijing' },
  'Asia/Hong_Kong': { zh: '香港', en: 'Hong Kong' },
  'Asia/Tokyo': { zh: '东京', en: 'Tokyo' },
  'Asia/Singapore': { zh: '新加坡', en: 'Singapore' },
  'Asia/Kolkata': { zh: '印度', en: 'India' },
  'Australia/Sydney': { zh: '悉尼', en: 'Sydney' },
  'Europe/London': { zh: '伦敦', en: 'London' },
  'Europe/Paris': { zh: '巴黎', en: 'Paris' },
  'America/New_York': { zh: '纽约', en: 'New York' },
  'America/Chicago': { zh: '芝加哥', en: 'Chicago' },
  'America/Denver': { zh: '丹佛', en: 'Denver' },
  'America/Los_Angeles': { zh: '洛杉矶', en: 'Los Angeles' },
  UTC: { zh: '世界标准时间', en: 'Universal time' },
}

// Some embedded browsers report China's local clock as the counter-intuitive Etc/GMT-8.
// Store the equivalent civil time zone instead; the protocol identifier remains internal.
const CLIENT_ZONE_ALIASES: Record<string, string> = {
  'Etc/GMT-8': 'Asia/Shanghai',
}

export function clientTimeZone(reported?: string): string {
  let zone = reported
  if (zone === undefined) {
    try {
      zone = Intl.DateTimeFormat().resolvedOptions().timeZone
    } catch {
      zone = ''
    }
  }
  const normalized = (zone ?? '').trim() || 'UTC'
  return CLIENT_ZONE_ALIASES[normalized] ?? normalized
}

export function friendlyTimeZoneLabel(zone: string, language: Locale): string {
  const normalized = clientTimeZone(zone)
  const known = FRIENDLY_ZONES[normalized]
  if (known) return known[language]

  const fixed = /^Etc\/GMT([+-])(\d{1,2})$/.exec(normalized)
  if (fixed) {
    const hours = Number(fixed[2])
    const east = fixed[1] === '-'
    if (language === 'zh') return `本地时间（${east ? '东' : '西'}${hours}区）`
    return `Local time (${hours} hours ${east ? 'ahead' : 'behind'})`
  }

  const city = normalized.split('/').at(-1)?.replace(/_/g, ' ').trim()
  return city || (language === 'zh' ? '本地时间' : 'Local time')
}

export function timeZoneUTCOffset(zone: string, at: Date = new Date()): string {
  const normalized = clientTimeZone(zone)
  try {
    const name = new Intl.DateTimeFormat('en-US', {
      timeZone: normalized,
      timeZoneName: 'longOffset',
    })
      .formatToParts(at)
      .find((part) => part.type === 'timeZoneName')?.value
    if (!name || name === 'GMT') return 'UTC+0'
    const match = /^GMT([+-])(\d{2}):(\d{2})$/.exec(name)
    if (!match) return 'UTC'
    const sign = match[1] === '-' ? '−' : '+'
    const hours = String(Number(match[2]))
    const minutes = match[3] === '00' ? '' : `:${match[3]}`
    return `UTC${sign}${hours}${minutes}`
  } catch {
    return 'UTC'
  }
}
