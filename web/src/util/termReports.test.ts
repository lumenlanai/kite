// @vitest-environment jsdom
import { describe, expect, it } from 'vitest'
import { Terminal } from '@xterm/xterm'
import { isDeviceReply, isMouseReport } from './termReports'

describe('网页终端与 7501 探询', () => {
  it('7501 不产出终端应答', async () => {
    const term = new Terminal({ allowProposedApi: true })
    const sent: string[] = []
    term.onData((d) => sent.push(d))
    const write = (s: string) => new Promise<void>((done) => term.write(s, done))

    // 程序发来的探询与状态通告（Claude 的探询、Codex 的状态报告各一条，两种结尾写法）。
    await write('\x1b]7501;?\x07')
    await write('\x1b]7501;state=idle:app=claude\x1b\\')
    await write('\x1b]7501;state=working:app=codex\x07')
    expect(sent).toEqual([])

    // 同一个终端对设备属性查询照常应答：上面没有应答，不是因为这个终端根本没接上。
    await write('\x1b[c')
    expect(sent).toHaveLength(1)
    expect(isDeviceReply(sent[0])).toBe(true)

    // 7501 本身不会被当作设备应答或鼠标上报（否则会走「终端自己产生的上报」那条路被吞掉）。
    expect(isDeviceReply('\x1b]7501;?\x07')).toBe(false)
    expect(isMouseReport('\x1b]7501;?\x07')).toBe(false)
    term.dispose()
  })
})
