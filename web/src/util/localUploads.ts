import type { DeliveryAttachment } from '../api/session'
import type { DeliveryRecord } from './deliveryModel'

// 新建对话时随首条消息带上的截图：服务端把它们传到那台电脑后，以整行 `@<绝对路径>` 追加进首条送达的正文，
// 送达记录里的附件为空。对话记录到达之前，本地气泡只有正文和这一行路径；这里把它们画成图片卡。
// 三条正则逐字对应 Go internal/convproj/text.go 的 uploadWholeLine / uploadStagedName / uploadImageExt（Go 是来源，改一处要改两处）。
const UPLOAD_LINE = /^(?:@|附件[:：]\s*)?(\/(?:.*\/)?\.kite-uploads\/[^/]+)$/
const UPLOAD_STAGED_NAME = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}-(.+)$/
const UPLOAD_IMAGE_EXT = /\.(?:png|jpe?g|gif|webp)$/i

const baseName = (p: string) => p.slice(p.lastIndexOf('/') + 1)

/**
 * 本地气泡用的送达记录视图：不改记录本身（重试、撤回读到的仍是原记录）。
 * 1. 记录自带附件：原样返回；
 * 2. 正文里有传到电脑后的路径行：去掉这些行，换成附件卡（本页留着原图时用同一个对象地址）；
 * 3. 截图还没传到电脑：用本页留着的原图画附件卡；
 * 4. 其余原样返回。
 */
export function localUploadView(record: DeliveryRecord, held: File[] | undefined, previewFor: (key: string, file: File) => string): DeliveryRecord {
  if (record.attachments?.length) return record
  const lines = record.text.split('\n')
  const staged: { path: string; name: string }[] = []
  const kept: string[] = []
  for (const line of lines) {
    const m = UPLOAD_LINE.exec(line.trim())
    const n = m ? UPLOAD_STAGED_NAME.exec(baseName(m[1]!)) : null
    if (m && n) staged.push({ path: m[1]!, name: n[1]! })
    else kept.push(line)
  }
  if (staged.length) {
    while (kept.length && kept[kept.length - 1]!.trim() === '') kept.pop()
    const files = held && held.length === staged.length ? held : undefined
    const attachments = staged.map(({ path, name }, i): DeliveryAttachment => {
      const kind = UPLOAD_IMAGE_EXT.test(name) ? 'image' : 'file'
      const file = files?.[i]
      if (file && kind === 'image') previewFor(path, file)
      return { kind, path, name, ...(file?.type ? { mime: file.type } : {}), ...(file ? { size: file.size } : {}) }
    })
    return { ...record, text: kept.join('\n'), attachments }
  }
  if (held?.length) {
    const attachments = held.map((file, i): DeliveryAttachment => {
      const path = `held:${record.deliveryId}:${i}`
      const kind = file.type.startsWith('image/') ? 'image' : 'file'
      if (kind === 'image') previewFor(path, file)
      return { kind, path, name: file.name, ...(file.type ? { mime: file.type } : {}), size: file.size }
    })
    return { ...record, attachments }
  }
  return record
}
