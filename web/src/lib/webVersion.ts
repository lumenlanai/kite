// 通过 __APP_VERSION__ 读取构建版本。比较时只取主、次、修订三段，忽略候选构建后缀。
export type CoreVersion = [number, number, number]

/** 取版本串开头的 主.次.修订；解析不出（unknown / 空）返回 null。 */
function parseCoreVersion(raw: string | null | undefined): CoreVersion | null {
  const m = /^\s*v?(\d+)\.(\d+)\.(\d+)/.exec(raw ?? '')
  return m ? [Number(m[1]), Number(m[2]), Number(m[3])] : null
}

/** a < b 返回负数，相等 0，a > b 正数。 */
function compareCoreVersion(a: CoreVersion, b: CoreVersion): number {
  for (let i = 0; i < 3; i++) {
    if (a[i] !== b[i]) return a[i] - b[i]
  }
  return 0
}

export type WebUpdateStatus = 'latest' | 'updatable' | 'required'

/**
 * 三态判定：低于最低兼容 → required；低于当前 → updatable；其余（含任何一边解析不出）→ latest。
 * 解析不出一律当最新，宁可不提示，也不在本地开发 / 无 tag 构建里乱弹。
 */
export function webUpdateStatus(
  build: string | null | undefined,
  current: string | null | undefined,
  minCompatible?: string | null,
): WebUpdateStatus {
  const b = parseCoreVersion(build)
  const c = parseCoreVersion(current)
  if (!b || !c) return 'latest'
  const min = parseCoreVersion(minCompatible)
  if (min && compareCoreVersion(b, min) < 0) return 'required'
  return compareCoreVersion(b, c) < 0 ? 'updatable' : 'latest'
}
