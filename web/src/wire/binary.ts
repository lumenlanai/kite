// 二进制 PTY 子流：与 Go internal/wire/binary.go 逐字节对齐的紧凑帧编解码。
//
// 帧格式（大端）：
//   output（daemon→relay→web）：[1B type=0x01][2B sidLen][sid utf8][8B seq][data...]
//   input （web→relay→daemon）：[1B type=0x02][2B sidLen][sid utf8][data...]
//
// web 收 BinaryMessage（output）解出字节直喂 xterm（去 base64）；发 input 时编码二进制帧（relay 据协商择路）。

export const BIN_TERM_OUTPUT = 0x01
export const BIN_TERM_INPUT = 0x02

const HEADER_MIN = 1 + 2 // 1B type + 2B sidLen

const textEncoder = new TextEncoder()

/** 编码一条二进制 input 帧（web→relay→daemon）。data 是 xterm onData 的终端字节串（UTF-8 编码）。 */
export function encodeTermInputBinary(sessionId: string, data: string): Uint8Array {
  const sid = textEncoder.encode(sessionId)
  const payload = textEncoder.encode(data)
  const buf = new Uint8Array(HEADER_MIN + sid.length + payload.length)
  const dv = new DataView(buf.buffer)
  buf[0] = BIN_TERM_INPUT
  dv.setUint16(1, sid.length, false) // 大端
  buf.set(sid, 3)
  buf.set(payload, 3 + sid.length)
  return buf
}

/** 解码一条二进制 output 帧（daemon→relay→web）。损坏帧返回 null（调用方丢弃，不污染终端）。 */
export function decodeTermOutputBinary(
  buf: Uint8Array,
): { sessionId: string; seq: number; data: Uint8Array } | null {
  if (buf.length < HEADER_MIN || buf[0] !== BIN_TERM_OUTPUT) return null
  const dv = new DataView(buf.buffer, buf.byteOffset, buf.byteLength)
  const sidLen = dv.getUint16(1, false)
  if (buf.length < HEADER_MIN + sidLen + 8) return null
  let off = HEADER_MIN
  const sid = new TextDecoder().decode(buf.subarray(off, off + sidLen))
  off += sidLen
  // seq 是 int64；JS number 安全整数到 2^53，PTY 帧序号远不及，用低 53 位读取即可。
  const seqHi = dv.getUint32(off, false)
  const seqLo = dv.getUint32(off + 4, false)
  const seq = seqHi * 0x100000000 + seqLo
  off += 8
  return { sessionId: sid, seq, data: buf.subarray(off) }
}
