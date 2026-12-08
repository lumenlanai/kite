// 零依赖最小 i18n（不引 vue-i18n）：一个全局响应式 locale + 扁平 key 字典 + t() 插值。
// 设计要点：
//   · locale 是模块级 ref，所有用 t() 的组件天然随它重渲染（t() 在 setup/render 里读 locale.value）。
//   · key 扁平（用 '.' 命名空间分组），缺失返回 key 本身，便于发现漏翻。
//   · 插值用 {name} 占位，params 传 { name: ... }；数字 / 字符串都可。
//   · 运行时配置无关、纯前端态（localStorage 持久化），不依赖 WS / 后端。

import { computed, ref } from 'vue'
import { messages, type Locale, type MessageKey } from './messages'
import { registeredAppName, type AppNameForm } from './ecoApps'
import { setTableText, type TableTextKey } from './tableText'
import { buildProfile } from '../api/profile'


const STORAGE_KEY = 'kite.lang'

// 浏览器语言识别：此前 initialLocale 只读 localStorage、缺省硬回落 'zh'——
// 英文用户首次打开看到的是中文界面。按 navigator.languages 优先序取第一个能对上的语言。
// 只认前缀：'zh-CN' / 'zh-Hans' / 'zh' 都算 zh，'en-US' / 'en-GB' 都算 en；都对不上回落 zh（本产品母语）。
function detectBrowserLocale(): Locale {
  try {
    const langs = navigator.languages?.length ? navigator.languages : [navigator.language]
    for (const raw of langs) {
      const l = (raw || '').toLowerCase()
      if (l === 'zh' || l.startsWith('zh-')) return 'zh'
      if (l === 'en' || l.startsWith('en-')) return 'en'
    }
  } catch {
    // navigator 不可用（SSR / 老环境）→ 回落默认。
  }
  // 识别不出：用部署参数给的回落语言（运行时注入优先），没给就中文。
  const injected = typeof window !== 'undefined' ? window.__KITE_RUNTIME__?.fallbackLocale : undefined
  return injected ?? buildProfile().fallbackLocale ?? 'zh'
}

// 优先级铁律：**手动选择 > 浏览器识别**。localStorage 有值即为用户手动切过（setLocale 是唯一写入方），
// 必须无条件尊重、绝不被浏览器语言覆盖——否则「手动切中文 → 刷新又被 en-US 冲回英文」，
// 用户会觉得切换按钮是坏的。自动识别**只在首访（localStorage 无值）时**生效。
function initialLocale(): Locale {
  try {
    const saved = localStorage.getItem(STORAGE_KEY)
    if (saved === 'zh' || saved === 'en') return saved
  } catch {
    // localStorage 不可用（隐私模式等）→ 落到浏览器识别。
  }
  return detectBrowserLocale()
}

export const locale = ref<Locale>(initialLocale())

// 可切换语言清单（pill 下拉用）。nativeLabel 用各自语言里的本名。
export const localeOptions: { value: Locale; nativeLabel: string }[] = [
  { value: 'zh', nativeLabel: '中文' },
  { value: 'en', nativeLabel: 'EN' },
]

export type TParams = Record<string, string | number>

/**
 * 装上版本插件时并入它的词条（插件的 messages），之后 t() 两种语言都查得到。
 * 普通键并入总表（同名覆盖核心）；table.<表>.<路径> 键交给 setTableText 写进对应的独立词表，路径不存在当场抛错。
 */
export function registerMessages(dict: Record<Locale, Record<string, string>>): void {
  for (const loc of Object.keys(dict) as Locale[]) {
    for (const [key, value] of Object.entries(dict[loc])) {
      if (key.startsWith('table.')) setTableText(key as TableTextKey, loc, value)
      else messages[loc][key] = value
    }
  }
}

// 取一条文案：先查当前 locale，缺失回落 zh，再缺失返回 key（暴露漏翻）。
function resolve(key: string): string {
  const dict = messages[locale.value] as Record<string, string>
  if (key in dict) return dict[key]
  const zh = messages.zh as Record<string, string>
  if (key in zh) return zh[key]
  return key
}

// 文案里说到某个已登记的应用时写 {app.<码或角色>}（如 {app.acceptance}），名字由已登记应用的数据按当前语言给，
// 通用文案表里因此不出现任何应用名；没登记的原样留着，由 i18n.test 守住不会漏出来。
// 英文有三种写法：{app.…} 取句中写法（the + 登记名），{appStart.…} 取句首写法，{appName.…} 取登记名（标签、按钮名、定语位置）；中文三种相同。
const APP_PLACEHOLDERS: Record<string, AppNameForm> = { 'app.': 'inline', 'appStart.': 'start', 'appName.': 'name' }

export function interpolate(tpl: string, params?: TParams): string {
  return tpl.replace(/\{([\w.-]+)\}/g, (whole, name: string) => {
    for (const [prefix, form] of Object.entries(APP_PLACEHOLDERS)) {
      if (name.startsWith(prefix)) return registeredAppName(name.slice(prefix.length), locale.value, form) || whole
    }
    return params && name in params ? String(params[name]) : whole
  })
}

// 翻译函数可直接读取键，也可传入插值，例如 t('dev.updateTo', { v: version })。
// 注意：必须在响应式上下文（computed / 模板渲染）里调用才会随 locale 切换刷新。
export function t(key: MessageKey, params?: TParams): string {
  void locale.value // 显式建立响应式依赖（即便 resolve 内部也读，这里加一道保险）
  return interpolate(resolve(key), params)
}

// 带数量的文案：n 恰为 1 时取「<key>.one」（英文单数，如 1 session）；其余取 <key> 本身。
// 中文没有单复数，两条写成一样即可。params 里不必再带 n。
export function tn(key: string, n: number, params?: TParams): string {
  return t((n === 1 ? `${key}.one` : key) as MessageKey, { ...params, n })
}

// 切语言：写 localStorage + 切 locale + 同步 <html lang>，所有 t() 立即重渲染。
export function setLocale(l: Locale): void {
  locale.value = l
  try {
    localStorage.setItem(STORAGE_KEY, l)
  } catch {
    // 持久化失败不影响本次会话内的切换。
  }
  syncHtmlLang()
}

// 同步 <html lang>；main.ts 启动时调一次，setLocale 时再调。
export function syncHtmlLang(): void {
  if (typeof document !== 'undefined') {
    document.documentElement.lang = locale.value
  }
}

// 当前语言在下拉里显示的本名（computed，随 locale 刷新）。
export const currentLocaleLabel = computed(
  () => localeOptions.find((o) => o.value === locale.value)?.nativeLabel ?? locale.value,
)

export type { Locale, MessageKey } from './messages'
