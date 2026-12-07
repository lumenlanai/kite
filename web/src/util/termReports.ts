// 终端自己产生的上报：不是用户敲的键，不能走「确认送达 / 保留原文 / 弹提示」那条用户输入的路。
// 设备应答与鼠标上报的判定放在同一处、同一种写法，调用侧只问「是不是终端上报」。

// 设备应答：由解析输出而来（DSR 光标位置、DA、状态、焦点进出）。
const DEVICE_REPLY = /^\x1b\[(?:[?=>]?[0-9;]*[Rcn]|[IO])$/

// 鼠标上报，TUI 开了鼠标跟踪后指针每动一下 xterm 都会产生一条。三种编码：
//   SGR   ESC [ < b;x;y M|m
//   X10   ESC [ M 加三个字节（按键、列、行各 +32，故都不小于 0x20）
//   urxvt ESC [ b;x;y M
// 只认「整段都是一条或多条鼠标报告」；夹带其它字符的仍是用户输入。
const MOUSE_ONE = '\\x1b\\[<\\d+;\\d+;\\d+[Mm]|\\x1b\\[M[\\x20-\\uffff]{3}|\\x1b\\[\\d+;\\d+;\\d+M'
const MOUSE_REPORT = new RegExp(`^(?:${MOUSE_ONE})+$`)
const MOUSE_REPORT_ANY = new RegExp(MOUSE_ONE, 'g')

export function isDeviceReply(data: string): boolean {
  return DEVICE_REPLY.test(data)
}

export function isMouseReport(data: string): boolean {
  return MOUSE_REPORT.test(data)
}

// 把数据里的鼠标报告整条剔掉（输入记录用：不让它们的字节混进别的转义序列）。
export function stripMouseReports(data: string): string {
  return data.replace(MOUSE_REPORT_ANY, '')
}

export type MouseReportKind = 'move' | 'press' | 'release' | 'wheel'

// 一条鼠标报告的种类。按键码 b 的位：低 2 位是按键（3 = 松开），32 = 带着移动，64 = 滚轮。
// SGR 的松开看结尾字母（小写 m），其余编码（X10 / urxvt）的按键码都加了 32 的偏移。
const MOUSE_PARTS = /\x1b\[<(\d+);\d+;\d+([Mm])|\x1b\[M([\x20-￿])[\x20-￿]{2}|\x1b\[(\d+);\d+;\d+M/g

function kindOf(code: number, sgrRelease: boolean): MouseReportKind {
  if (code & 64) return 'wheel'
  if (code & 32) return 'move'
  if (sgrRelease || (code & 3) === 3) return 'release'
  return 'press'
}

// data 整段都是鼠标报告时给出它的种类：全是移动才算 'move'（可以合并），混着按下 / 松开 / 滚轮的按
// 「最不能丢」的那一种归类，宁可不合并也不吞掉按下与松开。不是鼠标报告返回 null。
export function mouseReportKind(data: string): MouseReportKind | null {
  if (!isMouseReport(data)) return null
  const kinds = new Set<MouseReportKind>()
  for (const m of data.matchAll(MOUSE_PARTS)) {
    if (m[1] !== undefined) kinds.add(kindOf(Number(m[1]), m[2] === 'm'))
    else if (m[3] !== undefined) kinds.add(kindOf(m[3].charCodeAt(0) - 32, false))
    else kinds.add(kindOf(Number(m[4]) - 32, false))
  }
  for (const k of ['press', 'release', 'wheel'] as const) if (kinds.has(k)) return k
  return 'move'
}

// 输入没送到那类会话错误的码：新版本不再产生（失败只回发起的那一页，不写进会话历史），
// 旧版本留下的行与旧机器仍会发来，界面一律不显示。
export function isInputNoticeCode(code: string | undefined): boolean {
  return code === 'input_unavailable' || code === 'input_queue_full'
}
