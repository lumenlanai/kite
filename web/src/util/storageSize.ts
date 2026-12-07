// 存储页的容量写法：十进制（1 GB = 10 亿字节，与配额的算法一致），去掉多余的小数位（「100 GB」而不是「100.0 GB」）。
const trim = (s: string) => (s.includes('.') ? s.replace(/0+$/, '').replace(/\.$/, '') : s)
function fixed(v: number): string {
  return trim(v.toFixed(v >= 100 ? 0 : v >= 10 ? 1 : 2))
}

export function storageSize(bytes: number | undefined): string {
  const n = bytes && bytes > 0 && Number.isFinite(bytes) ? bytes : 0
  if (n >= 1e12) return `${fixed(n / 1e12)} TB`
  if (n >= 1e9) return `${fixed(n / 1e9)} GB`
  if (n >= 1e6) return `${fixed(n / 1e6)} MB`
  if (n >= 1e3) return `${Math.round(n / 1e3)} KB`
  return `${Math.round(n)} B`
}
