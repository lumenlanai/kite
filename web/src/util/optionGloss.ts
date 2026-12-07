import { convMessages, type ConvMessageKey } from '../i18n/conv'

// 终端原生的审批选项是英文原文（Yes / No …）。中文界面下在原文后面补一句中文释义，方便看懂；
// 按钮点下去选的仍是终端里那一项（按序号），释义不改变选项的含义，认不出的选项保持原文不动。
const GLOSS: Array<[RegExp, ConvMessageKey]> = [
  [/^yes, and don['’]t ask again for this command in this session$/i, 'glossYesCommandSession'],
  [/^yes, and don['’]t ask again for these files$/i, 'glossYesFiles'],
  [/^yes, and don['’]t ask again for commands that start with `/i, 'glossYesCommandPrefix'],
  [/^yes, and always allow /i, 'glossYesHost'],
  [/^no, and always block /i, 'glossNoHost'],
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
