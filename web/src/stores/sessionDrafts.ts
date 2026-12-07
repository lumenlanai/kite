import { defineStore } from 'pinia'
import { reactive } from 'vue'
import { listDrafts } from '../api/convApi'
import { listStoredAttachmentSessions } from '../util/attachmentIdb'
import { listLocalDraftSessions } from '../util/draftIdb'
import type { SessionDraftChanged } from '../wire/events'

// 哪些对话里留着没发出的话（会话卡片与对话行上「草稿」小标的数据）。三个来源取并集：
//   · 服务端草稿（启动时取一次列表，之后靠 session.draft 帧；文字草稿跨设备、跨标签页同步）；
//   · 本机暂存里还没同步上去的文字（draftIdb）；
//   · 输入框里没发出的附件（附件只存在本浏览器的 IndexedDB，别的设备看不到）。
// 本机打字、清空、加减附件时直接改这一份，不等帧。
export const useSessionDraftsStore = defineStore('sessionDrafts', () => {
  const server = reactive(new Set<string>())
  const typed = reactive(new Set<string>())
  const local = reactive(new Set<string>())
  const files = reactive(new Set<string>())
  let loaded = false

  function has(sessionId: string): boolean {
    return server.has(sessionId) || typed.has(sessionId) || local.has(sessionId) || files.has(sessionId)
  }

  /** 启动时调用一次：服务端列表 + 本机暂存。任何一路读不出来都只是少一路，不报错。 */
  async function load(): Promise<void> {
    if (loaded) return
    loaded = true
    const [remote, drafts, atts] = await Promise.all([listDrafts().catch(() => null), listLocalDraftSessions(), listStoredAttachmentSessions()])
    if (remote) for (const id of remote) server.add(id)
    for (const id of drafts) local.add(id)
    for (const id of atts) files.add(id)
  }

  /** session.draft 帧：别处（另一台设备、另一个标签页）改了这个对话的草稿。 */
  function applyFrame(f: SessionDraftChanged): void {
    if (f.hasDraft) server.add(f.sessionId)
    else server.delete(f.sessionId)
  }

  /** 本机输入框里的文字变了（非空白算有草稿）。清空时同步撤掉，不等服务端的帧。 */
  function setTyped(sessionId: string, nonBlank: boolean): void {
    if (nonBlank) {
      typed.add(sessionId)
      return
    }
    typed.delete(sessionId)
    server.delete(sessionId)
    local.delete(sessionId)
  }

  /** 本机输入框里有没有没发出的附件。 */
  function setFiles(sessionId: string, any: boolean): void {
    if (any) files.add(sessionId)
    else files.delete(sessionId)
  }

  function resetForTest(): void {
    server.clear()
    typed.clear()
    local.clear()
    files.clear()
    loaded = false
  }

  return { has, load, applyFrame, setTyped, setFiles, resetForTest }
})
