/** 一把新的幂等键（与路径无关的短键，≤ 40 字节；服务端上限 80 字节）。 */
export function newKey(): string {
  try {
    return crypto.randomUUID()
  } catch {
    return `k${Date.now().toString(36)}${Math.random().toString(36).slice(2, 10)}`
  }
}
