// 文本字节 → 字符串（「文本编码兜底」）：文件页、对话附件、CSV 表格都走这一个。
//
// 先按 BOM 认；没有 BOM 就严格按 UTF-8 解，解不通（Excel 导出的中文 CSV、Windows 下的日志常见 GBK）
// 改用 gb18030——它是 GBK 的超集，ASCII 部分与 UTF-8 一致。都不行才退回宽松的 UTF-8（坏字节换成 �）。

function tryDecode(label: string, bytes: Uint8Array, fatal: boolean): string | null {
  try {
    return new TextDecoder(label, { fatal }).decode(bytes)
  } catch {
    return null
  }
}

export function decodeText(bytes: Uint8Array): string {
  if (bytes[0] === 0xef && bytes[1] === 0xbb && bytes[2] === 0xbf) return new TextDecoder('utf-8').decode(bytes.subarray(3))
  if (bytes[0] === 0xff && bytes[1] === 0xfe) return tryDecode('utf-16le', bytes.subarray(2), false) ?? ''
  if (bytes[0] === 0xfe && bytes[1] === 0xff) return tryDecode('utf-16be', bytes.subarray(2), false) ?? ''
  return tryDecode('utf-8', bytes, true) ?? tryDecode('gb18030', bytes, true) ?? new TextDecoder('utf-8').decode(bytes)
}
