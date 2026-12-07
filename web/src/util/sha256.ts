// SHA-256 完整性证据：web 投递上传字节前算 hex digest 塞进上传请求 / 终端附件帧，
// daemon 到达即校（digest 不符则拒落盘 / 拒注入；空 digest = 旧 web 降级，daemon 跳过校验，向后兼容）。
// 复用浏览器原生 crypto.subtle（无第三方依赖）；hex 小写。

async function sha256Hex(buf: ArrayBuffer): Promise<string> {
  const digest = await crypto.subtle.digest('SHA-256', buf)
  const bytes = new Uint8Array(digest)
  let hex = ''
  for (let i = 0; i < bytes.length; i++) {
    hex += bytes[i].toString(16).padStart(2, '0')
  }
  return hex
}

// sha256HexOfFile 算一个 File / Blob 原始字节的 digest。失败（如 crypto 不可用）返回空串——
// 调用方按「空 digest = 跳过校验」降级，绝不阻断上传（红线 G1：宁可不校验也不静默丢字节）。
export async function sha256HexOfFile(file: Blob): Promise<string> {
  try {
    return await sha256Hex(await file.arrayBuffer())
  } catch {
    return ''
  }
}
