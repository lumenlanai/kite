// 文件小卡预览与变更卡共用同一下载路径，目标是会话所在电脑。
// 与文件页同一个下载接口、同一道内嵌浏览器守门；每个文件各自记着「正在下载 / 已下载 / 没下载下来」。
import { reactive } from 'vue'
import { downloadFileFromWorkspace } from '../../api/files'
import { useBrowserGuard } from '../../composables/useBrowserGuard'
import type { ChatMessageKey } from '../../i18n/chat'
import type { FileLocation } from './chatTypes'

export type DownloadPhase = '' | 'busy' | 'done' | 'failed'
const keyOf = (p: FileLocation) => `${p.machineId}\n${p.root}\n${p.relPath}`

export function useFileDownload() {
  const { guard } = useBrowserGuard()
  const phases = reactive<Record<string, DownloadPhase>>({})
  const phaseOf = (p: FileLocation): DownloadPhase => phases[keyOf(p)] ?? ''
  /** onFailed：没下载下来时回调（文件卡据此再问一次那台电脑，确实没了才转「已删除」）。 */
  function download(p: FileLocation, onFailed?: () => void) {
    const k = keyOf(p)
    if (phases[k] === 'busy') return
    guard('download', async () => {
      phases[k] = 'busy'
      try {
        await downloadFileFromWorkspace(p.machineId, p.root, p.relPath)
        phases[k] = 'done'
      } catch (err) {
        console.warn('[chat-file] download', p.relPath, err)
        phases[k] = 'failed'
        onFailed?.()
      }
    })
  }
  return { phaseOf, download }
}

export function downloadWord(phase: DownloadPhase): ChatMessageKey {
  return phase === 'busy' ? 'downloading' : phase === 'done' ? 'downloaded' : phase === 'failed' ? 'downloadFailed' : 'download'
}
