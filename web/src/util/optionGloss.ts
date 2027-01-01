import { convMessages, type ConvMessageKey } from '../i18n/conv'

// 终端原生的审批选项是英文原文（Yes / No …）。中文界面下在原文后面补一句中文释义，方便看懂；
// 按钮点下去选的仍是终端里那一项（按序号），释义不改变选项的含义，认不出的选项保持原文不动。
// 「always allow / block」后面能放的东西不止网站（还有目录、文件），认得准才说是什么。
// 网站只认 http(s) 网址和域名（可带端口）；末段是常见文件扩展名的当文件名，不算域名。
const FILE_EXT = '(?:bat|c|cfg|conf|cpp|css|csv|env|exe|go|h|html|ini|java|jpg|js|json|jsx|kt|lock|log|md|mod|php|pl|png|ps1|py|rb|rs|sh|so|sql|sum|svg|swift|toml|ts|tsx|txt|vue|xml|yaml|yml|zip|pdf)'
const SITE = String.raw`(?:https?://\S+|(?![^\s:]*\.${FILE_EXT}(?::|$))(?:[a-z0-9-]+\.)+[a-z]{2,}(?::\d+)?)`

const GLOSS: Array<[RegExp, ConvMessageKey]> = [
  [/^yes, and don['’]t ask again for this command in this session$/i, 'glossYesCommandSession'],
  [/^yes, and don['’]t ask again for these files$/i, 'glossYesFiles'],
  [/^yes, and don['’]t ask again for commands that start with `/i, 'glossYesCommandPrefix'],
  [/^yes, and always allow access to (?:~|\.{1,2}\/|\/|[a-z]:[\\/]).* from this project$/i, 'glossYesDir'],
  [new RegExp(`^yes, and always allow ${SITE}$`, 'i'), 'glossYesHost'],
  [new RegExp(`^no, and always block ${SITE}$`, 'i'), 'glossNoHost'],
  [/^yes, proceed$/i, 'glossYes'],
  [/^no, continue without running it$/i, 'glossNoRun'],
  [/^no, continue without applying$/i, 'glossNoApply'],
  [/^cancel$/i, 'glossCancel'],
  [/^yes,?\s+(and|&)\s+(don['’]?t|do not)\s+ask\s+again/i, 'glossYesAlways'],
  [/^yes,?\s+(and\s+)?(allow|auto[- ]?accept)\b.*\b(edits?|changes)\b/i, 'glossYesEdits'],
  [/^yes,?\s+and\s+switch\s+to\s+auto[- ]?mode\b/i, 'glossYesAuto'],
  // 只有整句就是 Yes / No 才补通用释义；「Yes, and …」这类带条件的认不全，宁可保持原文，也不把它说成单纯的同意。
  [/^yes\.?$/i, 'glossYes'],
  [/^no,?\s+and\s+tell\b/i, 'glossNoTell'],
  [/^no\.?$/i, 'glossNo'],
]

/** 中文界面下给英文原生选项补释义；其它情况原样返回。 */
export function glossOption(label: string, lang: 'zh' | 'en'): string {
  if (label === 'Allow for this conversation') return convMessages[lang].allowForConversation
  if (lang !== 'zh') return label
  const text = label.trim()
  // 已经含中文的选项（提问卡里的自定义选项）不再加。
  if (/[\u3400-\u9fff]/.test(text)) return label
  for (const [re, key] of GLOSS) if (re.test(text)) return `${text}（${convMessages.zh[key]}）`
  return label
}
