// 会话临时文件预览。
//
// 面板列着这次会话传过的文件，双击要能看见它本身。字节仍然不过 relay：这里只向 relay 要一个
// **短时效的只读地址**（它按 owner + 会话 + 中转位前缀三道闸校验后现铸），拿到之后由浏览器直连取。
//
// 诚实边界（红线 G1）：会话归档清理之后对象就没了，relay 重启也会丢索引——那时这里拿到的是
// 「已经不在了」，界面照实说，不显示一张永远转圈的图。

import { config } from './config'
import { t } from '../i18n'
import { humanizeError } from './errors'
import { accessToken } from '@lumenlanai/kite-web/auth'
import type { FileReadResponse, FilePreviewKind } from '../wire/events'

// 离线原型 / E2E / 视觉门用的占位图：一张自带的小 SVG，不联网、不依赖对象存储。
const MOCK_PREVIEW =
  'data:image/svg+xml;utf8,' +
  encodeURIComponent(
    '<svg xmlns="http://www.w3.org/2000/svg" width="480" height="300" viewBox="0 0 480 300">' +
      '<rect width="480" height="300" fill="#1b2431"/>' +
      '<circle cx="240" cy="150" r="70" fill="none" stroke="#6aa9ff" stroke-width="6"/>' +
      '<path d="M200 170l30-34 26 28 18-18 26 24" fill="none" stroke="#6aa9ff" stroke-width="6"/>' +
      '</svg>',
  )

/** relay 回的预览信息：地址 + 「这是个什么文件」（类型判定表在 Go 侧共享，见 internal/wire）。 */
interface SessionFilePreviewMeta {
  url: string
  kind?: FilePreviewKind | ''
  mimeType?: string
  lang?: string
}

async function sessionFilePreviewMeta(
  sessionId: string,
  ref: string,
  name: string,
): Promise<SessionFilePreviewMeta> {
  const token = await accessToken()
  // office=1：网页认得 docx / xlsx / pptx，relay 才回这三种 kind。
  const query = `ref=${encodeURIComponent(ref)}&name=${encodeURIComponent(name)}&office=1`
  const response = await fetch(
    `${config.apiBase}/sessions/${encodeURIComponent(sessionId)}/files/preview?${query}`,
    { headers: { Authorization: `Bearer ${token}` } },
  )
  if (!response.ok) {
    const text = await response.text().catch(() => '')
    throw new Error(humanizeError(text, t('err.sessionFile.open', { status: response.status })))
  }
  const data = (await response.json()) as SessionFilePreviewMeta
  if (!data.url) throw new Error(t('err.sessionFile.openPlain'))
  return data
}

// 离线原型 / 视觉门的文本样例（不联网、不依赖对象存储）。
// i18n-allow-block: 这是被预览的**文件内容**，不是界面文案。
const MOCK_TEXT_B64 = btoa(
  unescape(encodeURIComponent(
    'import sys\n\n\ndef main() -> int:\n    """把这次会话传过的文件读一遍。"""\n' +
    '    for name in sys.argv[1:]:\n        with open(name, encoding="utf-8") as fh:\n' +
    '            print(name, len(fh.read()))\n    return 0\n\n\n' +
    'if __name__ == "__main__":\n    raise SystemExit(main())\n',
  )),
)

/**
 * 把会话临时文件读成一份 `FileReadResponse`。
 *
 * 🔴 这个函数存在的唯一理由：**让临时文件走机器文件那一份预览器**。
 * 此前这一侧另起了一个 143 行的简版（只认图片，其余一律「这种文件暂时不能在这里打开」），
 * 而旁边那份 834 行的预览器早就会渲染 markdown、代码高亮、pdf、媒体与沙箱 html
 * ——一份纯文本的 .py 在这一侧打不开、在那一侧好好的（用户 2026-08-24 实机反馈）。
 *
 * 差别只在**字节从哪来**：机器文件走 daemon 的 file.read，临时文件在对象存储上、
 * relay 只铸一个短时效地址。所以这里把后者也拼成同一个响应形状，
 * 富预览类型直接交出地址（走既有 presigned 旁路，一个字节都不经过我们），
 * 所有类型由同一个预览器读取和呈现。
 */
export async function readSessionFileContent(
  sessionId: string,
  ref: string,
  name: string,
  size: number,
): Promise<FileReadResponse> {
  const base: FileReadResponse = { reqId: '', status: 'ok', name, size }
  // 给不出中转位（会话清理过 / relay 重启丢索引）时如实说打不开——**不留一片空白**。
  // 更换预览器也需要维持这项约定。
  if (!ref) return { ...base, status: 'error', error: t('session.files.preview.gone') }
  if (config.mock) {
    // 🔴 离线原型 / 视觉门要验得到**两类**：图片，以及此前打不开的那一类（文本 / 代码）。
    // mock 一律回图片的话，「.py 现在打得开了」这件事在视觉门里根本看不见。
    const ext = name.toLowerCase().slice(name.lastIndexOf('.'))
    if (['.png', '.jpg', '.jpeg', '.gif', '.webp', '.svg', '.bmp', '.ico'].includes(ext)) {
      return { ...base, kind: 'image', mimeType: 'image/svg+xml', mode: 'presigned', getUrl: MOCK_PREVIEW }
    }
    return {
      ...base,
      contentB64: MOCK_TEXT_B64,
      lang: ext === '.py' ? 'python' : ext === '.md' ? 'markdown' : '',
    }
  }
  const meta = await sessionFilePreviewMeta(sessionId, ref, name)
  if (meta.kind) {
    // 富预览（图片 / pdf / html / 音视频）：把地址原样交给预览器。
    // 媒体尤其要的是地址不是字节——取回字节再播就没法拖进度条了。
    return {
      ...base,
      kind: meta.kind as FilePreviewKind,
      mimeType: meta.mimeType,
      mode: 'presigned',
      getUrl: meta.url,
    }
  }
  return { ...base, mode: 'presigned', getUrl: meta.url, lang: meta.lang || '' }
}

/**
 * 下载会话临时文件（预览打不开时文件卡上的「下载」）：向 relay 要同一个短时效地址，取回后按原文件名存。
 * 临时文件不在任何一台电脑的工作目录里，没有 file.get 那条路；字节同样不经过 relay。
 */
export async function downloadSessionFile(sessionId: string, ref: string, name: string): Promise<void> {
  if (!ref || config.mock) return
  const meta = await sessionFilePreviewMeta(sessionId, ref, name)
  const got = await fetch(meta.url)
  if (!got.ok) throw new Error(t('err.file.downloadOSS', { status: got.status }))
  const url = URL.createObjectURL(await got.blob())
  try {
    const a = document.createElement('a')
    a.href = url
    a.download = name
    a.rel = 'noopener'
    document.body.appendChild(a)
    a.click()
    a.remove()
  } finally {
    setTimeout(() => URL.revokeObjectURL(url), 30_000)
  }
}
