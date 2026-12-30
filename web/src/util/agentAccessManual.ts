// 手工创建接入凭据：密钥缩略与「在终端里接入」的命令。纯函数，密钥本身从不进命令文本。

/** 只露头尾几位；短串少露，过短全遮。任何情况下都不返回完整明文。 */
export function maskAgentToken(token: string): string {
  if (token.length <= 4) return '…'
  const [head, tail] = token.length <= 12 ? [2, 2] : [8, 4]
  return `${token.slice(0, head)}…${token.slice(-tail)}`
}

// 普通网址原样写；含别的字符时整段单引号引用，shell 不会展开或拆开它。
const shellArg = (value: string) => (/^[\w.:/-]+$/.test(value) ? value : `'${value.replaceAll("'", `'\\''`)}'`)

/** bash 与 zsh 通用：先提示、静默读入密钥、有输入才接入。 */
export function buildAgentConnectCommand(client: 'claude' | 'codex', endpoint: string): string {
  const [label, add] = client === 'claude'
    ? ['Claude Code', `claude mcp add --transport http kite ${shellArg(endpoint)} --header "Authorization: Bearer $KITE_AGENT_TOKEN"`]
    : ['Codex', `codex mcp add kite --url ${shellArg(endpoint)} --bearer-token-env-var KITE_AGENT_TOKEN`]
  return `printf 'Paste Kite key and press Enter (hidden): ' && IFS= read -rs KITE_AGENT_TOKEN && printf '\\n' && if [ -n "$KITE_AGENT_TOKEN" ]; then export KITE_AGENT_TOKEN && printf 'Connecting ${label}...\\n' && ${add}; else printf 'No key entered.\\n'; fi`
}
