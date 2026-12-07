// 部署形态：云端版、内网团队版与个人版共用同一份前端，由部署侧写进 window.__KITE_RUNTIME__.edition 区分。
// 没写版本时取 DEFAULT_EDITION：它在构建时写入，核心缺省是个人版，装了公网版时由公网的构建片段改成云端版
// （见 vite.config.ts 与 scripts/editions/cloud/vite.fragment.mjs）。
export type Edition = 'cloud' | 'team' | 'solo'

const DEFAULT_EDITION: Edition = __KITE_DEFAULT_EDITION__
const EDITIONS: readonly Edition[] = ['cloud', 'team', 'solo']

export function defaultEdition(): Edition {
  return DEFAULT_EDITION
}

export function currentEdition(): Edition {
  if (typeof window === 'undefined') return DEFAULT_EDITION
  const e = window.__KITE_RUNTIME__?.edition
  return e && EDITIONS.includes(e) ? e : DEFAULT_EDITION
}

export function isTeamEdition(): boolean {
  return currentEdition() === 'team'
}
