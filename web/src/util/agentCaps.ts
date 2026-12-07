// 智能体「这台电脑上能做什么」的读法：只认电脑上报的 caps / tier，不在网页里另存名单。
import { t } from '../i18n'
import type { AgentInfo } from '../wire/view'

type DispatchBlock = '' | 'custom' | 'noTools'

// 派活场景里这一项能不能选：电脑没报 caps（旧电脑）当作能选，原来怎么样还怎么样。
export function dispatchBlock(info: Pick<AgentInfo, 'tier' | 'caps'> | undefined): DispatchBlock {
  if (!info?.caps || info.caps.dispatchable) return ''
  return info.tier === 'custom' ? 'custom' : 'noTools'
}

// 置灰原因（贴附气泡里的话）；能选就是空串。
export function dispatchBlockText(block: DispatchBlock): string {
  if (block === 'custom') return t('agentCustom.blocked.custom')
  if (block === 'noTools') return t('agentCustom.blocked.noTools')
  return ''
}

// 这台电脑上的自定义智能体（只读 AgentInfo，按名称排）。
export function customAgentsOf(agents: readonly AgentInfo[] | undefined): AgentInfo[] {
  return (agents ?? []).filter((a) => a.tier === 'custom' && !!a.custom).sort((a, b) => a.custom!.display.localeCompare(b.custom!.display))
}

// 启动命令 → 一行显示：含空格或引号的词用双引号括起来，与下面的拆词互为逆运算。
export function joinCommand(argv: readonly string[]): string {
  return argv.map((w) => (w === '' || /[\s"']|\\\\|\\$/.test(w) ? `"${w.replace(/(["\\])/g, '\\$1')}"` : w)).join(' ')
}

// 一行命令 → 参数数组（按 shell 的引号规则拆词，但不做任何展开，也不经 shell 执行）。引号没配对返回 null。
export function splitCommand(line: string): string[] | null {
  const out: string[] = []
  let cur = ''
  let has = false
  let quote: '"' | "'" | '' = ''
  for (let i = 0; i < line.length; i++) {
    const c = line[i]
    if (quote) {
      if (c === quote) quote = ''
      else if (c === '\\' && quote === '"' && i + 1 < line.length && /["\\]/.test(line[i + 1])) cur += line[++i]
      else cur += c
    } else if (c === '"' || c === "'") {
      quote = c
      has = true
    } else if (c === '\\' && i + 1 < line.length && /[\s"'\\]/.test(line[i + 1])) {
      // 反斜杠只在后面跟空白、引号或反斜杠时才是转义；其余原样保留，Windows 路径 C:\tools\x 不会被吃掉。
      cur += line[++i]
      has = true
    } else if (/\s/.test(c)) {
      if (has || cur) out.push(cur)
      cur = ''
      has = false
    } else {
      cur += c
    }
  }
  if (quote) return null
  if (has || cur) out.push(cur)
  return out
}
