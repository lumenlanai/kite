// 使用方式偏好的 mock（只在 dev 的 mock 分支被调用）。状态落在本机 localStorage，刷新后还在，
// 这样「新账号登录 → 弹框 → 选一种 → 刷新不再出现」能在 mock 里原样走一遍。
//   · 没有存过：默认已选极客模式（不打扰其它 mock 场景）；?mockUiMode=new 扮演还没选过的新账号，=easy / =geek 直接指定。
//   · 默认模式 focus：?mockFocus=creator|developer 只在还没存过时当种子；没给时跟随使用方式：新账号（?mockUiMode=new）为 null，其余按 developer。
//   · ?mockUiMode 只在还没存过时当种子，刷新时 URL 里还带着它也不会把选择冲掉。
//   · 语言：默认 locale=null（账号还没选过语言），网页第一次读到时把当前识别出的语言写回一次；
//     ?mockLocale=zh|en 扮演账号里已经存了语言（网页以账号值为准）。同样只在还没存过时当种子。
import type { Focus, UiLocale, UiMode, UiPrefsChange, UiPrefsView } from './uiPrefs'

const KEY = 'kite.mock.uiPrefs'

let memory: UiPrefsView | null = null

function seed(): UiPrefsView {
  const params = typeof location !== 'undefined' ? new URLSearchParams(location.search) : null
  const q = params?.get('mockUiMode') ?? null
  const l = params?.get('mockLocale')
  const locale: UiLocale | null = l === 'zh' || l === 'en' ? l : null
  const f = params?.get('mockFocus')
  const seeded: Focus | null = f === 'creator' || f === 'developer' ? f : null
  if (q === 'new') return { uiMode: null, locale, focus: seeded, revision: 0, setBy: '' }
  if (q === 'easy' || q === 'geek') return { uiMode: q, locale, focus: seeded, revision: 1, setBy: 'user' }
  return { uiMode: 'geek', locale, focus: seeded, revision: 1, setBy: 'user' }
}

function read(): UiPrefsView {
  try {
    const raw = localStorage.getItem(KEY)
    if (raw) {
      const v = JSON.parse(raw) as UiPrefsView
      // 早先存下的那份没有 locale：按「还没选过语言」读。
      if (v && typeof v.revision === 'number') return { ...v, locale: v.locale ?? null, focus: v.focus ?? null }
    }
  } catch {
    // 存取失败就退回内存里的一份。
  }
  memory ??= seed()
  return memory
}

function write(v: UiPrefsView): void {
  memory = v
  try {
    localStorage.setItem(KEY, JSON.stringify(v))
  } catch {
    // 同上：写不进去不影响这一次的使用。
  }
}

export const mockUiPrefs = {
  async request(method: 'GET' | 'PUT', body?: UiPrefsChange): Promise<UiPrefsView> {
    const cur = read()
    if (method === 'PUT' && body) {
      if (body.expectedRevision !== cur.revision) {
        const { UiPrefsApiError } = await import('./uiPrefs')
        throw new UiPrefsApiError('ui_prefs_conflict', 409, { ...cur })
      }
      if (body.uiMode === undefined && body.locale === undefined && body.focus === undefined && body.createRunOn === undefined && body.createOwnAsk === undefined && body.appNav === undefined) {
        const { UiPrefsApiError } = await import('./uiPrefs')
        throw new UiPrefsApiError('invalid_arguments', 400)
      }
      if (body.locale !== undefined && body.locale !== 'zh' && body.locale !== 'en') {
        const { UiPrefsApiError } = await import('./uiPrefs')
        throw new UiPrefsApiError('ui_prefs_locale_invalid', 400)
      }
      const nextMode: UiMode | null = body.uiMode ?? cur.uiMode
      const nextLocale: UiLocale | null = body.locale ?? cur.locale ?? null
      const nextFocus: Focus | null = body.focus ?? cur.focus ?? null
      const nextRunOn = body.createRunOn ?? cur.createRunOn ?? null
      const nextAsk = body.createOwnAsk ?? cur.createOwnAsk ?? null
      const nextNav = body.appNav ?? cur.appNav ?? null
      // 与服务端一致：值与现值相同时不加版本。
      if (nextMode !== cur.uiMode || nextLocale !== (cur.locale ?? null) || nextFocus !== (cur.focus ?? null) || nextRunOn !== (cur.createRunOn ?? null) || nextAsk !== (cur.createOwnAsk ?? null) || JSON.stringify(nextNav) !== JSON.stringify(cur.appNav ?? null)) {
        write({ uiMode: nextMode, locale: nextLocale, focus: nextFocus, createRunOn: nextRunOn, createOwnAsk: nextAsk, appNav: nextNav, revision: cur.revision + 1, setBy: 'user', updatedAt: new Date().toISOString() })
      }
    }
    // 首次读也落一份，之后刷新沿用这一份，不再随 URL 参数变。
    if (method === 'GET') write(cur)
    return { ...read() }
  },
}
