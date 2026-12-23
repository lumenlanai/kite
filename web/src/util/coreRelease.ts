// 这份网页基于哪个开源核心版本：版本号与发布页地址只从这里取。
// 核心版本在构建时注入（vite.config.ts 的 __KITE_CORE_VERSION__）；没有注入的构建不显示核心版本。
const RELEASES = 'https://github.com/lumenlanai/kite/releases/tag/'

/** 取 v主.次.修订，去掉候选构建后缀；解析不出返回空串。 */
function release(raw: string): string {
  const m = /^\s*v?(\d+\.\d+\.\d+)/.exec(raw)
  return m ? `v${m[1]}` : ''
}

/** 核心版本与它的发布页；和产品版本相同（开源版自己）时返回 null，只需显示一行。 */
export function coreRelease(): { version: string; url: string } | null {
  const version = typeof __KITE_CORE_VERSION__ === 'string' ? release(__KITE_CORE_VERSION__) : ''
  if (!version || version === release(__APP_VERSION__)) return null
  return { version, url: RELEASES + version }
}
