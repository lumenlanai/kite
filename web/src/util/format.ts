import { t } from '../i18n'
import { SESSION_PURPOSE_MEMORY_GOVERN } from '../wire/events'

import type { ActionRole, SessionPurpose } from '../wire/events'

// 中段省略长 ID：首 3 + 后 4（abc…1234），机器 / 会话 ID 脱敏。
export function midEllipsis(s: string, head = 3, tail = 4): string {
  if (!s || s.length <= head + tail + 1) return s
  return `${s.slice(0, head)}…${s.slice(-tail)}`
}

// 会话显示标签：有标题显标题，否则回退到中段省略的会话 id。
// 用于栅格格头 / 流量面板等「不展示所属 agent」的场景，故保留完整 "claude · 工作区" 标题。
type SessionLabelSource = {
  title?: string
  id: string
  workspace?: string
  actionRole?: ActionRole
  purpose?: SessionPurpose
  /** 带代号的行动里的会话：标签显示「代号 · 路」（牵线 J4）。 */
  task?: { codename?: string; lane?: string; role?: string }
}

// 行动会话的角色读出（领队 / 执行）。徽章与文字前缀共用这一处，避免两边措辞漂移。
// 非行动会话回空串，调用方据此不渲染徽章。
function sessionRoleLabel(role: ActionRole | undefined): string {
  if (role === 'orchestrator') return t('tree.sessionRoleLeader')
  if (role === 'worker') return t('tree.sessionRoleWorker')
  return ''
}

function withMemoryTag(label: string, purpose: SessionPurpose | undefined): string {
  if (!label || purpose !== SESSION_PURPOSE_MEMORY_GOVERN) return label
  const prefix = `[${t('session.tag.memory')}]`
  return label.startsWith(prefix) ? label : `${prefix} ${label}`
}

function withActionRole(label: string, role: ActionRole | undefined): string {
  const roleLabel = sessionRoleLabel(role)
  if (!label || !roleLabel) return label
  const prefix = `[${roleLabel}]`
  return label.startsWith(prefix) ? label : `${prefix} ${label}`
}

// 用于**没有角色徽章**的紧凑场景（会话 tab / 栅格格头 / 流量面板）：那里前缀是角色的唯一线索，故保留。
// 有徽章的场景（机群树 / 会话切换面板 / 机器详情卡片）一律走 sessionTreeLabel，不再重复标一次角色。
export function sessionLabel(s: SessionLabelSource | null | undefined): string {
  if (!s) return ''
  const title = s.title?.trim()
  const codename = s.task?.codename?.trim()
  if (codename) {
    // 带代号的行动：「牵线 · J 设计」；主持没有分路，写「牵线 · 主持」；没分路的任务对话接上自己的名字。
    const lane = s.task?.lane?.trim()
    const part = lane ? (title ? sessionTreeLabel(s) : lane) : (s.task?.role === 'main' ? t('actionCodename.hostShort') : title ? sessionTreeLabel(s) : midEllipsis(s.id))
    return withMemoryTag(`${codename} · ${part}`, s.purpose)
  }
  return withMemoryTag(withActionRole(title ? title : midEllipsis(s.id), s.actionRole), s.purpose)
}

// 机群树里的会话叶子标签：叶子已嵌在 agent 节点之下，relay 默认标题形如 "claude · myproject"，
// 在 claude 节点下再带一遍 "claude ·" 既冗余又把短窄的侧栏挤到换行（自测 2026-06-20-4 实见）。
// 故去掉标题里冗余的 "<agent|shell> · " 前缀；仅匹配带 " · " 分隔的厂商前缀，用户自定义标题
// （如「claude is great」无 " · "）不会被误削。无标题时回退工作区名、再回退短 id——
// 别把无意义的 s_xxxx 直接当名字（修用户反馈「无意义 uuid 当 CLI 名」）。
//
// **不带角色前缀**（用户反馈）：用这个标签的三处（机群树 / 会话切换面板 / 机器详情卡片）
// 行内都紧跟一枚角色徽章，再拼一遍 `[领队]` 就是同一件事在一行里说两次，还把窄侧栏挤到换行。
const AGENT_TITLE_PREFIX = /^(claude|codex|opencode|copilot|qoder|trae|kimi|codebuddy|deepseek|shell)\s·\s/
/** 去掉标题里冗余的「<智能体> · 」前缀（智能体在别处单独显示时用）；去完为空就原样返回。 */
export function stripAgentTitlePrefix(title: string): string {
  const stripped = title.replace(AGENT_TITLE_PREFIX, '').trim()
  return stripped || title
}
export function sessionTreeLabel(
  s: SessionLabelSource | null | undefined,
): string {
  if (!s) return ''
  const title = s.title?.trim()
  if (title) return stripAgentTitlePrefix(title)
  const ws = (s.workspace ?? '').replace(/[/\\]+$/, '')
  const base = ws.split(/[/\\]/).pop() ?? ''
  return base || midEllipsis(s.id)
}

// 会话详情面板「模型」读出（WS-F ④）：据会话真实 vendor 显示，
// 不再恒显 claude（codex/opencode 会话以前被写死成 claude-opus-4-8 是误导）。
// 注意：relay 当前不回传精确模型名，故按 vendor 给厂商级标签——诚实「按 vendor」
// 优于「假精确」。已知 vendor 给代表模型族；未知 vendor 原样回显；缺席回落 '—'。
//
// 去 slug 括注：`Claude (claude-code)` 收成 `Claude`——slug `claude-code`
// 与 vendor 显示名同义（纯 slug 重复），对用户零增量信息，反把「机器·智能体·模型」行拱成
// `claude · Claude (claude-code)` 三现。**只去 slug≈vendor 名的括注**（claude-code）；
// 保留**有信息**的厂商括注（OpenAI / GitHub / ByteDance——标注模型出处，非重复 slug）。
const VENDOR_MODEL: Record<string, string> = {
  'claude-code': 'Claude',
  claude: 'Claude',
  codex: 'Codex (OpenAI)',
  opencode: 'OpenCode',
  //
  copilot: 'Copilot (GitHub)',
  qoder: 'Qoder',
  // Trae（ByteDance）——自带 provider key（非订阅），标注 vendor 名不冒充订阅计费。
  trae: 'Trae (ByteDance)',
  // 精确模型由 Kimi 用户配置决定；这里只显示 agent 厂商，不冒充固定 K3。
  kimi: 'Kimi Code',
  codebuddy: 'CodeBuddy Code',
  // DeepSeek Harness（bin `dsh`）：模型由 DeepSeek 自己的凭据决定，这里只标厂商名。
  'deepseek-harness': 'DeepSeek Harness',
}
export function vendorModelLabel(vendor: string | null | undefined): string {
  if (!vendor) return '—'
  return VENDOR_MODEL[vendor] ?? vendor
}

// 会话标识行去冗余：详情面板「机器 · 智能体 · 模型」行，当 agent 实例名
// 与 vendor 同义时（用户常把 claude agent 就命名为 `claude`），三段里的「智能体」段纯属重复
// （`claude · Claude` 两现同一 vendor）——塌成「模型」一段（`Claude`），只保留有区分价值的
// 自定义 agent 名（如 `claude-1`）。返回 machineLabel **之后**的标识串（不含机器名，机器名在模板拼）。
//
// 规则：
//   - 无 vendor（shell / 未知会话）→ 回 agent 实例名原样（如 `shell`）；agent 也空则回落模型标签 `—`。
//   - agent 规范化后 ≈ vendor 或 ≈ 模型主名（去厂商括注）→ 冗余，回单段模型标签（`Claude`）。
//   - agent 是自定义名（≠ vendor）→ 回两段 `<agent> · <模型>`（保留区分价值，如 `claude-1 · Claude`）。
// 规范化：小写 + 去非字母数字（连字符/空格/点），宁保留两段勿误塌（自定义名不该被吞）。
export function sessionIdentityLabel(
  agent: string | null | undefined,
  vendor: string | null | undefined,
): string {
  const a = (agent ?? '').trim()
  const model = vendorModelLabel(vendor)
  if (!vendor) return a || model // shell / 无 vendor：agent 原样（无模型段可去重）
  const norm = (s: string) => s.toLowerCase().replace(/[^a-z0-9]/g, '')
  const na = norm(a)
  if (!na) return model
  const modelPrimary = model.replace(/\s*\(.*\)\s*$/, '').trim() // 去厂商括注取模型主名
  if (na === norm(vendor) || na === norm(modelPrimary)) return model // agent≈vendor → 塌成单段
  return `${a} · ${model}` // 自定义 agent 名：保留两段
}

// token 数紧凑显示：>=1M 给 1.2M、>=1k 给 19.8k、否则原数。
// 盯盘用，与 TUI live status 的 ↓19.8k 同风格；非负整数输入，负数 / NaN 回 '0'。
export function compactTokens(n: number | undefined): string {
  if (!n || n < 0 || Number.isNaN(n)) return '0'
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`
  if (n >= 1_000) return `${(n / 1_000).toFixed(1)}k`
  return String(Math.round(n))
}

// humanBytes 字节人类可读（流量计价展示，1024 进制）：B / KB / MB / GB / TB。
export function humanBytes(n: number | undefined): string {
  const v = !n || n < 0 || Number.isNaN(n) ? 0 : n
  if (v < 1024) return `${Math.round(v)} B`
  const units = ['KB', 'MB', 'GB', 'TB']
  let x = v / 1024
  let i = 0
  while (x >= 1024 && i < units.length - 1) {
    x /= 1024
    i++
  }
  return `${x >= 100 ? Math.round(x) : x.toFixed(1)} ${units[i]}`
}

// 成本显示（美元）：claude total_cost_usd 一般是 0.xxxx 量级，
// 给 4 位小数（$0.1251）足够；0 / 缺省回 '$0'。
export function formatCost(usd: number | undefined): string {
  if (!usd || usd <= 0 || Number.isNaN(usd)) return '$0'
  if (usd < 0.0001) return '<$0.0001'
  return `$${usd.toFixed(4)}`
}

// 上下文占用百分比：used/window → 0–100 整数百分比；窗口缺省回 0。
export function contextPercent(used: number | undefined, window: number | undefined): number {
  if (!used || !window || window <= 0) return 0
  return Math.min(100, Math.round((used / window) * 100))
}

// 已用时格式化：把毫秒时长格式化成 TUI live status 风格
//   - <60s：45s
//   - <1h：7m41s（分 + 秒，秒补零对齐）
//   - >=1h：1h07m（时 + 分，分补零）
// 纯数字 token、不走 i18n（h/m/s 单位跨语言一致）；负 / NaN 回 0s。
export function formatElapsed(ms: number | undefined): string {
  if (!ms || ms < 0 || Number.isNaN(ms)) return '0s'
  let sec = Math.floor(ms / 1000)
  const h = Math.floor(sec / 3600)
  sec -= h * 3600
  const m = Math.floor(sec / 60)
  sec -= m * 60
  if (h > 0) return `${h}h${String(m).padStart(2, '0')}m`
  if (m > 0) return `${m}m${String(sec).padStart(2, '0')}s`
  return `${sec}s`
}

// 距某时刻的相对时长，形如 2d13h / 2h14m / 12m30s / 45s（盯盘在线时长 / 离线时长）。
// 规则:**始终只显最高的两个单位**(天+时 / 时+分 / 分+秒),低位补零对齐;不足 1 分钟只剩秒一个单位。
// 满 1 天显 天+时(真机反馈 61h 没进位 → 现 2d13h),不再只显天——长时段也保留小时这第二位。
// 走 i18n（time.* key），随 locale 切换刷新；d/h/m/s 单位在中英下一致，模板里留 hook 便于将来分化。
export function humanSince(iso: string | undefined): string {
  if (!iso) return ''
  const d = new Date(iso)
  const ms = d.getTime()
  if (Number.isNaN(ms)) return ''
  // 守门（修离线时长整型溢出）：relay 早期未省略零值时间会下发
  // `0001-01-01T00:00:00Z`（公元 1 年，getTime() 为大负数），Date.now()-公元1年 ≈ 2000 余年 →
  // 天文数字离线时长。年份 < 2000 / getTime() <= 0 一律视为「未知」返回空串（既兼容旧 relay）。
  if (ms <= 0 || d.getUTCFullYear() < 2000) return ''
  let sec = Math.max(0, Math.floor((Date.now() - ms) / 1000))
  // 始终只显最高两个单位:逐级拆 天/时/分/秒,按最高非零位选「该位 + 下一位」,低位补零对齐。
  const day = Math.floor(sec / 86400)
  sec -= day * 86400
  const h = Math.floor(sec / 3600)
  sec -= h * 3600
  const m = Math.floor(sec / 60)
  sec -= m * 60
  if (day > 0) return t('time.dh', { d: day, h: String(h).padStart(2, '0') })
  if (h > 0) return t('time.hm', { h, m: String(m).padStart(2, '0') })
  if (m > 0) return t('time.ms', { m, s: String(sec).padStart(2, '0') })
  return t('time.s', { s: sec })
}

// 设备页的时长写法（本地化、不带秒）：中文「3 天 2 小时」「2 小时 14 分」「47 分钟」，英文「3d 2h」「2h 14m」「47m」；
// 低位为 0 就不写（整 2 小时写「2 小时」）。读不出时间返回空串（含 relay 早期下发的零值时间）。
function spanText(sec: number): string {
  const day = Math.floor(sec / 86400)
  const h = Math.floor((sec % 86400) / 3600)
  const m = Math.floor((sec % 3600) / 60)
  if (day > 0) return h > 0 ? t('span.dh', { d: day, h }) : t('span.d', { d: day })
  if (h > 0) return m > 0 ? t('span.hm', { h, m }) : t('span.h', { h })
  return t('span.m', { m })
}
function spanSince(iso: string | undefined): number | null {
  if (!iso) return null
  const ms = new Date(iso).getTime()
  if (Number.isNaN(ms) || ms <= 0 || new Date(ms).getUTCFullYear() < 2000) return null
  return Math.max(0, Math.floor((Date.now() - ms) / 1000))
}
/** 在线时长：不满 1 分钟写「刚刚上线」。 */
export function humanOnlineFor(iso: string | undefined): string {
  const sec = spanSince(iso)
  if (sec === null) return ''
  return sec < 60 ? t('span.justOnline') : spanText(sec)
}
/** 上次在线：同一写法加「前」，不满 1 分钟写「刚刚」。 */
export function humanLastSeen(iso: string | undefined): string {
  const sec = spanSince(iso)
  if (sec === null) return ''
  return sec < 60 ? t('ago.now') : t('span.ago', { span: spanText(sec) })
}

// 「多久以前」的口语写法：刚刚 / N 分钟前 / N 小时前 / N 天前。读不出时间返回空串。
export function humanAgo(iso: string | undefined): string {
  if (!iso) return ''
  const ms = new Date(iso).getTime()
  if (Number.isNaN(ms) || ms <= 0 || new Date(ms).getUTCFullYear() < 2000) return ''
  const sec = Math.max(0, Math.floor((Date.now() - ms) / 1000))
  if (sec < 60) return t('ago.now')
  const min = Math.floor(sec / 60)
  if (min < 60) return t('ago.min', { n: min })
  const hour = Math.floor(min / 60)
  if (hour < 24) return t('ago.hour', { n: hour })
  return t('ago.day', { n: Math.floor(hour / 24) })
}
