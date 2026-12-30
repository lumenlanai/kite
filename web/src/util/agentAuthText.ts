import { t } from '../i18n'
import { messages, type MessageKey } from '../i18n/messages'
/** Unknown protocol values never become visible UI text. */
export function agentText(suffix: string): string {
 const key = `agentAuth.${suffix}`
 return key in messages.zh ? t(key as MessageKey) : t('agentAuth.error')
}
// 手工创建接入凭据：密钥缩略与「在终端里接入」的命令。纯函数，密钥本身从不进命令文本。

/** 只露头尾几位；短串少露，过短全遮。任何情况下都不返回完整明文。 */
export function maskAgentToken(token: string): string {
  if (token.length <= 4) return '…'
  const [head, tail] = token.length <= 12 ? [2, 2] : [8, 4]
  return `${token.slice(0, head)}…${token.slice(-tail)}`
}

// 普通网址原样写；含别的字符时整段单引号引用，shell 不会展开或拆开它。
const shellArg = (value: string) => (/^[\w.:/-]+$/.test(value) ? value : `'${value.replace(/'/g, `'\\''`)}'`)

/** 能给出现成命令的客户端：显示名与它登记 MCP 服务的写法。 */
export const CONNECT_CLIENTS = [
  { label: 'Claude Code', add: (url: string) => `claude mcp add --transport http kite ${url} --header "Authorization: Bearer $KITE_AGENT_TOKEN"` },
  { label: 'Codex', add: (url: string) => `codex mcp add kite --url ${url} --bearer-token-env-var KITE_AGENT_TOKEN` },
]

/** bash 与 zsh 通用：先提示、静默读入密钥、有输入才接入。 */
export function buildAgentConnectCommand(client: (typeof CONNECT_CLIENTS)[number], endpoint: string): string {
  return `printf 'Paste Kite key and press Enter (hidden): ' && IFS= read -rs KITE_AGENT_TOKEN && printf '\\n' && if [ -n "$KITE_AGENT_TOKEN" ]; then export KITE_AGENT_TOKEN && printf 'Connecting ${client.label}...\\n' && ${client.add(shellArg(endpoint))}; else printf 'No key entered.\\n'; fi`
}
