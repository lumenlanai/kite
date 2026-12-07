// 「输入记录」把网页这一端发出的原始终端字节整理成用户读得懂的样子：
// 可见文字原样；回车换行；退格、方向键等编辑键用键名标出；其余控制序列（鼠标、设备应答、不认识的序列）不显示。
// 没有任何可见文字的记录没有可找回的东西，调用方据此不出现记录栏。

import { stripMouseReports } from './termReports'

export type InputKeyId = 'backspace' | 'delete' | 'tab' | 'esc' | 'up' | 'down' | 'left' | 'right' | 'home' | 'end' | 'pageUp' | 'pageDown' | 'insert'

export type InputRecordPart =
  | { kind: 'text'; text: string }
  | { kind: 'key'; id: InputKeyId }
  | { kind: 'combo'; label: string }

const PASTE_MARKS = /\x1b\[20[01]~/g
const CSI = /^\x1b\[[0-9;?<>=]*[\x20-\x2f]*[@-~]/
const SS3 = /^\x1bO[\x20-\x7e]/

const CURSOR_FINALS: Record<string, InputKeyId> = { A: 'up', B: 'down', C: 'right', D: 'left', H: 'home', F: 'end' }
const TILDE_PARAMS: Record<string, InputKeyId> = { '1': 'home', '2': 'insert', '3': 'delete', '4': 'end', '5': 'pageUp', '6': 'pageDown', '7': 'home', '8': 'end' }

function pushText(parts: InputRecordPart[], text: string) {
  const last = parts[parts.length - 1]
  if (last?.kind === 'text') last.text += text
  else parts.push({ kind: 'text', text })
}

export function parseInputRecord(raw: string): InputRecordPart[] {
  const src = stripMouseReports(raw).replace(PASTE_MARKS, '')
  const parts: InputRecordPart[] = []
  for (let i = 0; i < src.length; ) {
    const rest = src.slice(i)
    const ch = src[i]
    if (ch === '\x1b') {
      const csi = CSI.exec(rest)
      if (csi) {
        const seq = csi[0]
        const final = seq[seq.length - 1]
        const key = final === '~' ? TILDE_PARAMS[seq.slice(2, -1).split(';')[0]] : CURSOR_FINALS[final]
        if (key) parts.push({ kind: 'key', id: key })
        i += seq.length
        continue
      }
      const ss3 = SS3.exec(rest)
      if (ss3) {
        const key = CURSOR_FINALS[ss3[0][2]]
        if (key) parts.push({ kind: 'key', id: key })
        i += ss3[0].length
        continue
      }
      const next = src[i + 1]
      if (next !== undefined && next >= ' ' && next !== '\x7f' && next !== '[' && next !== 'O') {
        parts.push({ kind: 'combo', label: `Alt+${next}` })
        i += 2
        continue
      }
      parts.push({ kind: 'key', id: 'esc' })
      i += 1
      continue
    }
    if (ch === '\r' || ch === '\n') {
      pushText(parts, '\n')
      i += ch === '\r' && src[i + 1] === '\n' ? 2 : 1
      continue
    }
    if (ch === '\x7f' || ch === '\b') parts.push({ kind: 'key', id: 'backspace' })
    else if (ch === '\t') parts.push({ kind: 'key', id: 'tab' })
    else if (ch < ' ') {
      if (ch !== '\x00') parts.push({ kind: 'combo', label: `Ctrl+${String.fromCharCode(ch.charCodeAt(0) + 64)}` })
    } else pushText(parts, ch)
    i += 1
  }
  return parts
}

// 有可见文字才有可找回的东西：只有光标键、单独回车、Esc 这类记录不值得占一个位置。
export function hasVisibleInput(parts: InputRecordPart[]): boolean {
  return parts.some((p) => p.kind === 'text' && /\S/.test(p.text))
}
