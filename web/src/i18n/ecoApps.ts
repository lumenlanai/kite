// 已登记的应用：应用名的唯一来源。
// 「由 X 发起」标签与文案里说到某个应用的句子（「去 X」「X 暂时连不上」）都从这里取名字，
// 通用文案表里不写任何应用名——云鸢支持的应用会增会减，文案只写 {app.<码>} 或 {app.<角色>}，渲染时由 t() 换成当前语言的名字。
// 应用码与 relay 给的 launchClient 一致；角色是「这件事由哪个应用承担」，换应用只改这一处。
// 英文名分三种写法：登记名用在标签、按钮名和「Your X connection」这类定语位置（不带冠词），
// 句中是 the + 登记名，句首是 The + 登记名；中文三种相同。版本插件可以用 table.apps.<码> 改写这些名字。
export interface RegisteredApp {
  zh: string
  en: string
  enInline: string
  enStart: string
}

export type AppCode = 'lanlan-desktop' | 'robin' | 'beemail' | 'deerlight' | 'flicker'

export const REGISTERED_APPS: Record<AppCode, RegisteredApp> = {
  'lanlan-desktop': { zh: '桌面应用', en: 'Desktop app', enInline: 'the Desktop app', enStart: 'The Desktop app' },
  robin: { zh: '项目管理应用', en: 'Planner app', enInline: 'the Planner app', enStart: 'The Planner app' },
  beemail: { zh: '邮件应用', en: 'Mail app', enInline: 'the Mail app', enStart: 'The Mail app' },
  deerlight: { zh: '文档应用', en: 'Docs app', enInline: 'the Docs app', enStart: 'The Docs app' },
  flicker: { zh: '验收应用', en: 'Acceptance app', enInline: 'the Acceptance app', enStart: 'The Acceptance app' },
}

/** 文案里按角色说话：验收这件事由哪个已登记的应用承担。 */
export const APP_ROLES: Record<string, AppCode> = { acceptance: 'flicker' }

/** 英文名的三种写法：登记名 / 句中 / 句首。 */
export type AppNameForm = 'name' | 'inline' | 'start'

/** 应用码或角色 → 当前语言该写法的名字；没登记的返回空串。form 缺省为 'name'；中文三种写法相同。 */
export function registeredAppName(codeOrRole: string, lang: 'zh' | 'en', form: AppNameForm = 'name'): string {
  const code = (codeOrRole in REGISTERED_APPS ? codeOrRole : APP_ROLES[codeOrRole]) as AppCode | undefined
  if (!code) return ''
  const app = REGISTERED_APPS[code]
  if (lang === 'zh') return app.zh
  return form === 'inline' ? app.enInline : form === 'start' ? app.enStart : app.en
}
