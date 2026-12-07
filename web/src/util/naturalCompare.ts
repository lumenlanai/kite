// 自然排序比较器。数字段按数值排序，例如 2 < 10、1 < 13、a2 < a10，
// 大小写不敏感。此前全仓无 numeric 感知排序——分支选择器吃 git refname 字典序、文件列表吃 daemon
// 字节序，「13 夹在 1 后面」即由此来。所有对用户可见的名称类列表排序一律走这里，别再散落裸
// localeCompare / '<'。
// 模块级单例 Collator（构造有成本，复用）；locale 取运行环境默认，对 ASCII/中文/混合串都稳定。
const collator = new Intl.Collator(undefined, { numeric: true, sensitivity: 'base' })

export function naturalCompare(a: string, b: string): number {
  const c = collator.compare(a, b)
  if (c !== 0) return c
  // sensitivity:'base' 下大小写/变音视为等价——补一层原串比较钉死确定性（排序稳定可复现）。
  return a < b ? -1 : a > b ? 1 : 0
}
