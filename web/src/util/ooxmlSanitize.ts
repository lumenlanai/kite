// Office 新格式（docx / xlsx / pptx）交给渲染库之前与之后的两道清理。
//
// 之前：
//   1. 读 zip 中央目录，解压后总量或条目数超上限就当打不开处理——不把解压炸弹交给库。
//   2. 剥掉包里所有 TargetMode="External" 的关系（超链接除外）。外部图片、OLE、模板、视频这类关系
//      会让「打开文件」就向外发请求（追踪像素、内网探测）；剥掉之后渲染库手里没有任何外部地址。
// 之后：
//   3. 清理渲染出来的 DOM：去掉 script / iframe / object / embed / link、所有 on* 属性，
//      超链接只留 http(s) / mailto / 文内锚点；媒体地址只留 data: / blob:。
//   4. 点超链接交给全站唯一的站外链接确认（linkGate），不直接跳走。
import JSZip from 'jszip'
import { ZIP_MAX_ENTRIES, ZIP_MAX_TOTAL_BYTES } from './previewLimits'
import { parseWebUrl } from '../lib/externalLinks'
import { useLinkGateStore } from '../stores/linkGate'

/** 包打不开（损坏、加密、超上限、不是 zip）：调用方一律落「没能打开」的文件卡。 */
class OoxmlRejected extends Error {}

const EOCD_SIG = 0x06054b50
const CEN_SIG = 0x02014b50

/** 只读中央目录，回条目数与解压后总字节；不解压任何内容。ZIP64 一律视为超限。 */
function centralDirectoryTotals(bytes: Uint8Array): { entries: number; total: number } {
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength)
  const minEocd = 22
  if (bytes.length < minEocd) throw new OoxmlRejected('not a zip')
  // EOCD 在文件尾，后面最多跟 65535 字节注释。
  let eocd = -1
  for (let i = bytes.length - minEocd; i >= Math.max(0, bytes.length - minEocd - 0xffff); i--) {
    if (view.getUint32(i, true) === EOCD_SIG) { eocd = i; break }
  }
  if (eocd < 0) throw new OoxmlRejected('no end of central directory')
  const entries = view.getUint16(eocd + 10, true)
  const cdSize = view.getUint32(eocd + 12, true)
  const cdOffset = view.getUint32(eocd + 16, true)
  if (entries === 0xffff || cdOffset === 0xffffffff || cdSize === 0xffffffff) throw new OoxmlRejected('zip64')
  if (entries > ZIP_MAX_ENTRIES) throw new OoxmlRejected('too many entries')
  if (cdOffset + cdSize > bytes.length) throw new OoxmlRejected('truncated')
  let p = cdOffset
  let total = 0
  for (let n = 0; n < entries; n++) {
    if (p + 46 > bytes.length || view.getUint32(p, true) !== CEN_SIG) throw new OoxmlRejected('bad central directory')
    const size = view.getUint32(p + 24, true)
    if (size === 0xffffffff) throw new OoxmlRejected('zip64')
    total += size
    if (total > ZIP_MAX_TOTAL_BYTES) throw new OoxmlRejected('too large when unpacked')
    p += 46 + view.getUint16(p + 28, true) + view.getUint16(p + 30, true) + view.getUint16(p + 32, true)
  }
  return { entries, total }
}

const HYPERLINK_TYPE = /\/hyperlink$/

/**
 * 打开前的清理：checkZipLimits 为真时先过中央目录上限（docx / xlsx；pptx 由库自带的上限把关），
 * 再剥外部关系。没有任何改动时原样返回同一份字节，不重新打包。
 */
export async function prepareOoxml(bytes: Uint8Array, opts: { checkZipLimits: boolean }): Promise<Uint8Array> {
  if (opts.checkZipLimits) centralDirectoryTotals(bytes)
  let zip: JSZip
  try {
    zip = await JSZip.loadAsync(bytes)
  } catch (e) {
    throw new OoxmlRejected(e instanceof Error ? e.message : String(e))
  }
  let changed = false
  const rels = Object.values(zip.files).filter((f) => !f.dir && f.name.endsWith('.rels'))
  for (const f of rels) {
    const xml = await f.async('string')
    if (!/TargetMode\s*=\s*["']External["']/i.test(xml)) continue
    const doc = new DOMParser().parseFromString(xml, 'application/xml')
    if (doc.getElementsByTagName('parsererror').length) throw new OoxmlRejected('bad relationships')
    let removed = false
    for (const rel of Array.from(doc.getElementsByTagName('Relationship'))) {
      if ((rel.getAttribute('TargetMode') ?? '').toLowerCase() !== 'external') continue
      if (HYPERLINK_TYPE.test(rel.getAttribute('Type') ?? '')) continue
      rel.parentNode?.removeChild(rel)
      removed = true
    }
    if (!removed) continue
    zip.file(f.name, new XMLSerializer().serializeToString(doc))
    changed = true
  }
  return changed ? zip.generateAsync({ type: 'uint8array' }) : bytes
}

const DROP_TAGS = 'script,iframe,object,embed,link,frame,frameset,base,meta,form'
const MEDIA_SRC = 'img,video,audio,source,track,image'
const SAFE_MEDIA = /^(data|blob):/i
const SAFE_HREF = /^(https?:|mailto:|#)/i

/** 渲染完成后清理容器里的 DOM（可重复调用；pptx 每翻到新的一页再调一次）。 */
export function sanitizeRendered(root: HTMLElement): void {
  for (const el of Array.from(root.querySelectorAll(DROP_TAGS))) el.remove()
  for (const el of Array.from(root.querySelectorAll('*'))) {
    for (const attr of Array.from(el.attributes)) {
      const name = attr.name.toLowerCase()
      if (name.startsWith('on')) el.removeAttribute(attr.name)
      else if (name === 'style' && /url\(\s*['"]?\s*(?!data:|blob:)[a-z][a-z0-9+.-]*:/i.test(attr.value)) el.removeAttribute(attr.name)
      else if ((name === 'href' || name === 'xlink:href') && el.tagName.toLowerCase() !== 'a' && !SAFE_MEDIA.test(attr.value.trim()) && !attr.value.trim().startsWith('#')) el.removeAttribute(attr.name)
    }
    if (el.tagName.toLowerCase() === 'a') {
      const href = (el.getAttribute('href') ?? '').trim()
      if (href && !SAFE_HREF.test(href)) el.removeAttribute('href')
    }
  }
  for (const el of Array.from(root.querySelectorAll(MEDIA_SRC))) {
    for (const name of ['src', 'poster', 'srcset']) {
      const v = el.getAttribute(name)
      if (v !== null && !SAFE_MEDIA.test(v.trim())) el.removeAttribute(name)
    }
  }
}

/**
 * 点文档里的超链接：网址交给站外链接确认；文内锚点与 mailto 照常；其它一律不跳。返回解绑函数。
 * 捕获阶段监听：比渲染库自己绑在链接上的处理先拿到。
 */
export function interceptLinks(root: HTMLElement): () => void {
  const onClick = (e: MouseEvent) => {
    const a = (e.target as Element | null)?.closest?.('a')
    if (!a || !root.contains(a)) return
    const href = (a.getAttribute('href') ?? '').trim()
    if (href.startsWith('#') || /^mailto:/i.test(href)) return
    e.preventDefault()
    e.stopPropagation()
    if (parseWebUrl(href)) useLinkGateStore().open(href, a)
  }
  const onAux = (e: MouseEvent) => { if (e.button === 1) onClick(e) }
  root.addEventListener('click', onClick, true)
  root.addEventListener('auxclick', onAux, true)
  return () => {
    root.removeEventListener('click', onClick, true)
    root.removeEventListener('auxclick', onAux, true)
  }
}
