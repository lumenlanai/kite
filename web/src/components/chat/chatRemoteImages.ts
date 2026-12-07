// 从会话所在那台电脑取图片给对话页预览：与文件预览同一条读取路径，取回来做成本页的对象地址。
// 本对话记录引用过的图片由那台电脑核对；同一路径只取一次，取不到就不画缩略图、也不报错。
import { reactive } from 'vue'
import { decodeFileBytes, fetchPreviewBlob, readFileContent } from '../../api/files'
import type { ChatImageSource } from './chatImages'

export interface RemoteImageContext {
  sessionId?: string
  machineId: string
  root: string
}

export function createRemoteImages(context: () => RemoteImageContext | null): ChatImageSource {
  const urls = reactive<Record<string, string>>({})
  const asked = new Set<string>()
  let gone = false

  async function fetchOne(ctx: RemoteImageContext, path: string) {
    const base = `${ctx.root.replace(/\/+$/, '')}/`
    const inside = path.startsWith(base)
    if (!inside && !ctx.sessionId) return
    try {
      const resp = await readFileContent(ctx.machineId, ctx.root, inside ? path.slice(base.length) : path, inside ? {} : { sessionId: ctx.sessionId })
      if (resp.status !== 'ok') return
      const blob = resp.contentB64 ? new Blob([decodeFileBytes(resp.contentB64) as BlobPart], { type: resp.mimeType }) : await fetchPreviewBlob(resp)
      if (gone) return
      urls[path] = URL.createObjectURL(blob)
    } catch (err) {
      console.warn('[chat-image] fetch', path, err)
    }
  }

  return {
    urlOf: (path) => urls[path],
    want(paths) {
      const ctx = context()
      if (!ctx) return
      for (const p of paths) {
        if (asked.has(p)) continue
        asked.add(p)
        void fetchOne(ctx, p)
      }
    },
    dispose() {
      gone = true
      for (const u of Object.values(urls)) URL.revokeObjectURL(u)
    },
  }
}
