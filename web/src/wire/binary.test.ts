import { describe, expect, it } from 'vitest'
import {
  BIN_TERM_INPUT,
  BIN_TERM_OUTPUT,
  decodeTermOutputBinary,
  encodeTermInputBinary,
} from './binary'

// 与 Go internal/wire/binary.go 逐字节对齐——本测试既验 TS 自洽，也验帧格式（[1B type][2B sidLen][sid][...]）
// 与 Go 端一致（手算期望头字节）。

describe('二进制 PTY 子流编解码', () => {
  it('input 帧头格式与 Go 一致（type/sidLen 大端）', () => {
    const enc = encodeTermInputBinary('s1', 'ab')
    // [0x02][0x00 0x02 ('s1' 长 2)]['s','1']['a','b']
    expect(enc[0]).toBe(BIN_TERM_INPUT)
    expect(enc[1]).toBe(0x00) // sidLen 高字节
    expect(enc[2]).toBe(0x02) // sidLen 低字节 = 2
    expect(String.fromCharCode(enc[3], enc[4])).toBe('s1')
    expect(String.fromCharCode(enc[5], enc[6])).toBe('ab')
  })

  it('output 帧解码逐字节一致（含 ANSI / CJK / 0 字节）', () => {
    const sid = 'session-abc'
    const seq = 4242
    const payload = new TextEncoder().encode('\x1b[2J你好 🌍')
    // 手工拼一个 output 帧（模拟 Go daemon 发的二进制帧）。
    const sidBytes = new TextEncoder().encode(sid)
    const buf = new Uint8Array(3 + sidBytes.length + 8 + payload.length)
    const dv = new DataView(buf.buffer)
    buf[0] = BIN_TERM_OUTPUT
    dv.setUint16(1, sidBytes.length, false)
    buf.set(sidBytes, 3)
    dv.setUint32(3 + sidBytes.length, 0, false) // seq 高 32 位 = 0
    dv.setUint32(3 + sidBytes.length + 4, seq, false) // seq 低 32 位
    buf.set(payload, 3 + sidBytes.length + 8)

    const out = decodeTermOutputBinary(buf)
    expect(out).not.toBeNull()
    expect(out!.sessionId).toBe(sid)
    expect(out!.seq).toBe(seq)
    expect(Array.from(out!.data)).toEqual(Array.from(payload))
  })

  it('损坏帧安全返回 null（不抛、不越界）', () => {
    expect(decodeTermOutputBinary(new Uint8Array([]))).toBeNull()
    expect(decodeTermOutputBinary(new Uint8Array([0x01]))).toBeNull() // 缺 sidLen
    expect(decodeTermOutputBinary(new Uint8Array([0x01, 0x00, 0x05]))).toBeNull() // 声明 sid 长 5 无 sid
    // 类型不对（input 帧当 output 解）→ null。
    expect(decodeTermOutputBinary(encodeTermInputBinary('s', 'x'))).toBeNull()
  })

  it('input 帧 round-trip 经 Go 同款格式（手工解头还原）', () => {
    const sid = '会话-中文'
    const data = '\x1b[Aecho 你好\r'
    const enc = encodeTermInputBinary(sid, data)
    const dv = new DataView(enc.buffer)
    expect(enc[0]).toBe(BIN_TERM_INPUT)
    const sidLen = dv.getUint16(1, false)
    const gotSid = new TextDecoder().decode(enc.subarray(3, 3 + sidLen))
    const gotData = new TextDecoder().decode(enc.subarray(3 + sidLen))
    expect(gotSid).toBe(sid)
    expect(gotData).toBe(data)
  })
})
