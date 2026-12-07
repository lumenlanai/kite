// 对话里文件卡的第二行文字：FileCard 与视频卡 ChatVideoCard 共用一套规则，不各抄一份。
import { t } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import { formatSize } from '../../util/attachmentKind'
import type { FileCardState } from './useFileProbe'
import type { VideoView } from './chatVideos'

export interface SublineInput {
  /** 卡的状态：文件状态，或 link / live。 */
  shown: FileCardState | 'link' | 'live'
  format: string
  path?: string
  purpose?: string
  /** 页码 / 工作表这类定位文字；有就直接作副行。 */
  locatorText?: string
  dirLabel?: string
  size?: number
}

export function fileSubline(i: SublineInput): string {
  switch (i.shown) {
    case 'missing':
      return t('file.deleted')
    case 'outside':
      return t('file.outside')
    case 'offline':
      return t('file.offline')
    case 'live':
      return t('file.liveOnly')
    case 'link': {
      try {
        return i.path ? new URL(i.path).hostname : ''
      } catch {
        return ''
      }
    }
  }
  if (i.locatorText) return i.locatorText
  const dir = i.shown === 'ok' && i.dirLabel ? i.dirLabel : ''
  const lead =
    i.purpose === 'output' ? t('file.created')
    : i.purpose === 'source' ? t('file.referenced')
    : i.purpose === 'visualization' ? t('file.visualization')
    : t(`file.format.${i.format || 'file'}` as MessageKey)
  const tail = !i.purpose && i.size !== undefined ? formatSize(i.size) : dir
  return tail ? `${lead} · ${tail}` : lead
}

/** 视频卡的副行（副行规则）：文件状态优先，其次放不了 / 太大，其余与文件卡同一套。 */
export function videoSubline(i: Omit<SublineInput, 'format' | 'shown'> & { state: FileCardState; frame: VideoView['frame'] }): string {
  if (i.state === 'missing' || i.state === 'outside' || i.state === 'offline') return fileSubline({ ...i, shown: i.state, format: 'video' })
  const video = t('file.format.video')
  if (i.frame === 'unsupported') return `${video} · ${t('file.videoUnsupported')}`
  if (i.frame === 'too_large') return [video, formatSize(i.size), t('file.videoDownloadToWatch')].filter(Boolean).join(' · ')
  return fileSubline({ ...i, shown: i.state, format: 'video' })
}
