// 参考图在本机的预处理（设计 「本机预处理」）：读图、校验、缩放、转格式。
// 打不开、太大、太小就地说清、不发请求；长边超过 2048 缩到 2048，一律转 JPG，有透明的转 PNG。
// 本机校验只用来少发请求，服务端照样再校验一遍。
export type RefReadError = 'notImage' | 'tooBig' | 'tooSmall' | 'unreadable'
export class RefReadFail extends Error {
  constructor(readonly code: RefReadError) {
    super(code)
  }
}
export interface PreparedRef {
  blob: Blob
  mime: 'image/jpeg' | 'image/png'
  width: number
  height: number
  /** 缩略图用的本机地址（blob:），用完要 revoke。 */
  thumb: string
}

const REF_MAX_FILE = 30 << 20
/** 图像引用接口支持的上限为 10 MiB。 */
const REF_MAX_UPLOAD = 10 << 20
const MIN_SIDE = 256
const MAX_SIDE = 2048

function hasAlpha(bmp: ImageBitmap): boolean {
  const c = document.createElement('canvas')
  c.width = c.height = 64
  const ctx = c.getContext('2d')
  if (!ctx) return false
  ctx.drawImage(bmp, 0, 0, 64, 64)
  const px = ctx.getImageData(0, 0, 64, 64).data
  for (let i = 3; i < px.length; i += 4) if (px[i] < 250) return true
  return false
}

export async function prepareRefImage(file: File): Promise<PreparedRef> {
  if (!file.type.startsWith('image/')) throw new RefReadFail('notImage')
  if (file.size > REF_MAX_FILE) throw new RefReadFail('tooBig')
  let bmp: ImageBitmap
  try {
    bmp = await createImageBitmap(file)
  } catch {
    throw new RefReadFail('unreadable')
  }
  if (Math.min(bmp.width, bmp.height) < MIN_SIDE) throw new RefReadFail('tooSmall')
  const k = Math.min(1, MAX_SIDE / Math.max(bmp.width, bmp.height))
  const width = Math.round(bmp.width * k)
  const height = Math.round(bmp.height * k)
  const c = document.createElement('canvas')
  c.width = width
  c.height = height
  c.getContext('2d')?.drawImage(bmp, 0, 0, width, height)
  const mime = file.type !== 'image/jpeg' && hasAlpha(bmp) ? 'image/png' : 'image/jpeg'
  const blob = await new Promise<Blob | null>((ok) => c.toBlob(ok, mime, 0.86))
  if (!blob) throw new RefReadFail('unreadable')
  if (blob.size > REF_MAX_UPLOAD) throw new RefReadFail('tooBig')
  return { blob, mime, width, height, thumb: URL.createObjectURL(blob) }
}
