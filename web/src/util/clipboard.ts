// 剪贴板图片提取工具：修微信 / QQ 截图粘贴不上传且终端静默无提示的 BUG。
//
// 根因：微信 / QQ 截图复制写入剪贴板的常是**非标准 image/* file item**——私有格式 / `text/html` 带
// `<img>` / 纯 CF_DIB，标准 `it.kind==='file' && it.type.startsWith('image/')` 抓不到 → 图片分支跳过、
// 落空文本分支 → 静默无反应（违 G1 诚实提示红线）。这里提供两条兜底解析路径 + 纯函数便于单测。

/** 从 text/html 片段里抽第一个 `<img src="data:image/...">` 的 data URL（微信富文本粘贴常见形态）。 */
function extractImageDataUrl(html: string): string | null {
  if (!html) return null
  const m = html.match(/<img[^>]+src\s*=\s*["']?(data:image\/[a-zA-Z0-9.+-]+;base64,[^"'\s>]+)/i)
  return m ? m[1] : null
}

/** 把 data:image URL 解成 File；解析失败返回 null（不抛、不静默丢——调用方据 null 落诚实提示）。 */
function dataUrlToFile(dataUrl: string, name: string): File | null {
  try {
    const comma = dataUrl.indexOf(',')
    if (comma < 0) return null
    const head = dataUrl.slice(0, comma)
    const b64 = dataUrl.slice(comma + 1)
    const mime = head.match(/data:([^;]+)/)?.[1] || 'image/png'
    const bin = atob(b64)
    const arr = new Uint8Array(bin.length)
    for (let i = 0; i < bin.length; i++) arr[i] = bin.charCodeAt(i)
    const ext = mime.split('/')[1] || 'png'
    return new File([arr], name.includes('.') ? name : `${name}.${ext}`, { type: mime })
  } catch {
    return null
  }
}

/** 判断一次粘贴是否「含非文本内容」（据此决定是否走图片兜底而非静默放过）。 */
export function hasNonTextClipboard(types: readonly string[]): boolean {
  return types.some((t) => t !== 'text/plain' && t !== 'text')
}

/**
 * isEditableTarget 判断事件目标是否落在**用户正在打字的编辑控件**里（input / textarea / contenteditable）。
 *
 * 修「文件编辑弹框里 Ctrl+V 贴不进文本」（真机反馈⑥）：FileDrawer 在面板根节点挂了 `@paste`（面板内粘贴
 * 文件 → 上传），而预览/编辑弹框、重命名 / 新建目录的输入框都是该根节点的 DOM 后代 → 粘贴事件冒泡上去被
 * 面板处理。从浏览器/编辑器复制的纯文本剪贴板里几乎总同时带 `text/html`，`hasNonTextClipboard` 因此为真、
 * 面板 `preventDefault()` 吞掉本次粘贴 → 文本进不了 textarea，还误报「剪贴板里没有文件」。
 *
 * 口径：编辑控件内的粘贴/拖放/Esc 一律归控件自己，容器级快捷键让路（与浏览器、编辑器的通行习惯一致）。
 * 只读 input（如展示用的路径框）不算编辑态——那里没有可打断的输入。
 */
export function isEditableTarget(target: EventTarget | null): boolean {
  const el = target as HTMLElement | null
  if (!el || typeof el !== 'object' || !('tagName' in el)) return false
  const tag = String(el.tagName || '').toUpperCase()
  if (tag === 'TEXTAREA') return !(el as HTMLTextAreaElement).readOnly
  if (tag === 'INPUT') {
    const input = el as HTMLInputElement
    // 勾选框 / 按钮类 input 不是打字面，不拦容器快捷键。
    const nonText = ['checkbox', 'radio', 'button', 'submit', 'reset', 'file', 'range', 'color', 'image']
    return !input.readOnly && !nonText.includes(String(input.type || 'text').toLowerCase())
  }
  return el.isContentEditable === true
}

/**
 * 从一次粘贴的 DataTransfer 里同步抽出文件项（标准 image/* 或任意 file item）。
 * 同步路径取不到时返回空数组——调用方据此再走 readClipboardFileFallback 异步兜底。
 * 抽成共享 util：TerminalView 与 FileDrawer 复用同一取图逻辑，不重复实现。
 */
export function extractPasteFiles(dt: DataTransfer): File[] {
  const out: File[] = []
  for (const it of Array.from(dt.items)) {
    if (it.kind === 'file') {
      const f = it.getAsFile()
      if (f) out.push(f)
    }
  }
  return out
}

/**
 * 异步兜底从剪贴板取一张图片 File（复用思路）：
 *   a) 先解析传入 text/html 里的 `<img src="data:image/...">`（微信/QQ 富文本粘贴常见）；
 *   b) 再试 navigator.clipboard.read() 异步读 ClipboardItem 的 image blob；
 *   c) 都取不到 → 返回 null（调用方据此诚实提示，绝不静默——红线 G1）。
 */
export async function readClipboardImageFile(html: string): Promise<File | null> {
  const dataUrl = extractImageDataUrl(html)
  if (dataUrl) {
    const f = dataUrlToFile(dataUrl, 'pasted-image')
    if (f) return f
  }
  try {
    const nav = navigator as Navigator & { clipboard?: { read?: () => Promise<ClipboardItem[]> } }
    if (nav.clipboard?.read) {
      const items = await nav.clipboard.read()
      for (const it of items) {
        const type = it.types.find((t) => t.startsWith('image/'))
        if (type) {
          const blob = await it.getType(type)
          return new File([blob], `pasted-image.${type.split('/')[1] || 'png'}`, { type })
        }
      }
    }
  } catch {
    // 权限被拒 / 不支持 → 落 c) 返回 null
  }
  return null
}

/**
 * copyText 把文本写入剪贴板，**诚实返回是否成功**（——防「clipboard 假成功」：
 * 既有 OnboardModal 无脑置 copied=true 是反面教材）。
 *   1. 优先 navigator.clipboard.writeText（安全上下文 https/localhost 才有权限）；
 *   2. 不可用/被拒 → 回落隐藏 textarea + document.execCommand('copy')（老浏览器 / 非安全上下文兜底）；
 *   3. 均失败 → 返回 false（调用方据此给失败反馈，绝不无脑「已复制」）。
 */
export async function copyText(text: string): Promise<boolean> {
  if (!text) return false
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text)
      return true
    }
  } catch {
    // 权限被拒 / 写入失败 → 落 execCommand 兜底
  }
  return copyTextExecCommand(text)
}

/** execCommand('copy') 兜底：隐藏 textarea 选中复制。成功/失败如实返回（不假成功）。 */
function copyTextExecCommand(text: string): boolean {
  if (typeof document === 'undefined' || !document.body) return false
  const ta = document.createElement('textarea')
  ta.value = text
  ta.setAttribute('readonly', '')
  ta.style.position = 'fixed'
  ta.style.top = '-9999px'
  ta.style.opacity = '0'
  ta.style.pointerEvents = 'none'
  // 原生模态弹框开着时，弹框以外是惰性的、选不中：挂到 body 上会「显示已复制、其实没复制到」，要放进最上面那个弹框。
  let host: Element = document.body
  try {
    host = Array.from(document.querySelectorAll('dialog:modal')).pop() ?? host
  } catch {
    // 不认识 :modal 的环境没有模态弹框可言
  }
  host.appendChild(ta)
  let ok = false
  try {
    ta.select()
    ok = typeof document.execCommand === 'function' && document.execCommand('copy')
  } catch {
    ok = false
  } finally {
    ta.remove()
  }
  return ok
}
