/**
 * 对话里直接运行命令的判定（与 Go wire.ShellCommandText 同一规则）：
 * 去掉首尾空白后以 ! 开头、其后去空白非空、不含换行 → 命令原文；空命令与多行都不是命令。
 */
export function shellCommandText(text: string): string | null {
  if (/[\r\n]/.test(text)) return null
  const t = text.trim()
  if (!t.startsWith('!')) return null
  const rest = t.slice(1).trim()
  return rest === '' ? null : rest
}

/** 输入框在命令模式：正文（去掉开头空白后）以 ! 开头。命令写没写完整另算（shellCommandText）。 */
export function startsShellMode(text: string): boolean {
  return text.trimStart().startsWith('!')
}

// 开头空白与命令名后的分隔符：与 Go wire.ParseSlashCommand 同一套（unicode.IsSpace 的集合，不用 JS 的 \s：它多一个 U+FEFF、少一个 U+0085）。
const LEAD_SPACE = /^[\t\v\f \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]+/
const SLASH_SEP = /^[ \t\u3000\u00a0]+/
const SLASH_NAME = /^\/([A-Za-z][A-Za-z0-9_-]*)(?=[ \t\u3000\u00a0]|$)/

/**
 * 斜杠形正文的切词，只此一处（Go wire.ParseSlashCommand 的镜像，两端共用 wire/testdata/slash_command_cases.json）：
 * 含换行 → 不是；去掉开头空白；首字符必须是 /；命令名匹配 [A-Za-z][A-Za-z0-9_-]*（区分大小写），其后是空格 / 制表符 / 全角空格 / 不换行空格或结尾；
 * args = 命令名之后去掉紧跟的那一段分隔符，其余原样（不 trim 尾部）。
 * `/home/you/a.txt 看看`（首词含第二个 /）、`/`、`/ mcp` 都不是。
 */
export function parseSlashCommand(text: string): { name: string; args: string } | null {
  if (/[\r\n]/.test(text)) return null
  const t = text.replace(LEAD_SPACE, '')
  const m = SLASH_NAME.exec(t)
  if (!m) return null
  const rest = t.slice(m[0].length)
  return { name: m[1]!, args: rest.replace(SLASH_SEP, '') }
}

/** 斜杠形正文的命令名（去掉 /）；不是斜杠形返回 null。切词规则见 parseSlashCommand。 */
export function slashCommandHead(text: string): string | null {
  return parseSlashCommand(text)?.name ?? null
}

/** 命令类正文：`!命令` 或斜杠形正文。命令类气泡在任何状态都不给「再发一次」（再发一次会再执行一遍）。 */
export function isCommandText(text: string): boolean {
  return shellCommandText(text) !== null || slashCommandHead(text) !== null
}
