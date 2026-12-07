// 文件名 → 富预览分类（纯前端展示用途——FileIcon 据此挑图标）。
// 与 daemon 侧 apps/kite-daemon/files.go 的 filePreviewKind 后缀口径保持一致；实际是否可富预览
// 以 daemon file.read 响应的 kind 字段为准（见 wire/events.ts FilePreviewKind），本函数只用于
// 文件树/抽屉列表还没读内容时的图标猜测，不作为安全或功能判定依据。
import type { FilePreviewKind } from '../wire/events'

const EXT_KIND: Record<string, FilePreviewKind> = {
  png: 'image',
  jpg: 'image',
  jpeg: 'image',
  gif: 'image',
  webp: 'image',
  svg: 'image',
  bmp: 'image',
  ico: 'image',
  pdf: 'pdf',
  html: 'html',
  htm: 'html',
  // Office 新格式：daemon 只在请求带 officeKinds 时才回这三种 kind；老格式（doc/xls/ppt）只给下载。
  docx: 'docx',
  xlsx: 'xlsx',
  pptx: 'pptx',
  // 媒体（在线播放）：与 internal/wire/media_preview.go 的表逐行对齐——那边是 relay/daemon 的单一来源，
  // 这边只用于列表图标猜测与「要不要给这次请求更长的等待窗口」，两边多一行少一行都不影响正确性，
  // 但对齐了才不会出现「图标显示可播、点开却说不支持」。
  mp4: 'video',
  m4v: 'video',
  mov: 'video',
  webm: 'video',
  ogv: 'video',
  mp3: 'audio',
  m4a: 'audio',
  aac: 'audio',
  wav: 'audio',
  flac: 'audio',
  ogg: 'audio',
  oga: 'audio',
  opus: 'audio',
}

/** 按文件名后缀猜富预览分类；未知/无后缀回空串。 */
export function filePreviewKindOf(name: string): FilePreviewKind | '' {
  const m = /\.([a-z0-9]+)$/i.exec(name ?? '')
  if (!m) return ''
  return EXT_KIND[m[1].toLowerCase()] ?? ''
}
