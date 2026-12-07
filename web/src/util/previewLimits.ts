// 在线预览的上限：单一来源，别处不再写数字。
//
// 网页要把整份文件读进标签页内存再解析，解析后的对象约是文件体积的 10–30 倍；手机标签页 1–1.5 GB
// 就会被系统杀掉。所以字节上限按类型分档，行列上限防「一个 20 MiB 的 CSV 有 50 万行」把页面撑爆。
// 上限在两处生效：请求里带 maxBytes（新版电脑端超限直接不上传）；响应里的 size 超限时网页不再去取字节。
import type { FilePreviewKind } from '../wire/events'

const MiB = 1024 * 1024

/** 文本、图片、PDF、HTML 的读取上限（与 Go 侧 wire.MaxAttachmentBytes 一致）。 */
const TEXT_MAX_BYTES = 50 * MiB
/** 音视频走预签名地址边下边播，上限与 Go 侧 media_preview.go 一致。 */
const MEDIA_MAX_BYTES = 512 * MiB
/** docx / xlsx / CSV·TSV：整份解析进内存，20 MiB 覆盖绝大多数文字类文件。 */
const OFFICE_DOC_MAX_BYTES = 20 * MiB
/** pptx 体积主要是图片，按页懒解，放到 50 MiB。 */
const PPTX_MAX_BYTES = 50 * MiB

/** 表格视图（CSV / xlsx 每个工作表）最多显示的行列。 */
export const SHEET_MAX_ROWS = 5000
export const SHEET_MAX_COLS = 100

/** 超过这个大小的代码 / 文本不做语法高亮，只转义显示（hljs 整段同步高亮会卡住主线程）。 */
export const HIGHLIGHT_MAX_BYTES = 1 * MiB
/** 超过这个大小的 Markdown 只显示源码。 */
export const MARKDOWN_RENDER_MAX_BYTES = 2 * MiB
/** 压缩成一行的 JSON 在这个大小以内才格式化显示。 */
export const JSON_FORMAT_MAX_BYTES = 5 * MiB
/** 加载中第二行提示「文件较大」的门槛。 */
export const LARGE_FILE_HINT_BYTES = 5 * MiB

/** 解压炸弹防护（docx / xlsx）：解压后总量与条目数上限，超了按打不开处理，不交给渲染库。 */
export const ZIP_MAX_TOTAL_BYTES = 200 * MiB
export const ZIP_MAX_ENTRIES = 5000

/** 预览视图：daemon 回的 kind 之外，CSV / TSV 由扩展名认出走表格视图。 */
export type PreviewView = FilePreviewKind | 'csv' | 'text'

/** 某种视图的字节上限。 */
export function maxBytesOf(view: PreviewView): number {
  switch (view) {
    case 'video':
    case 'audio':
      return MEDIA_MAX_BYTES
    case 'docx':
    case 'xlsx':
    case 'csv':
      return OFFICE_DOC_MAX_BYTES
    case 'pptx':
      return PPTX_MAX_BYTES
    default:
      return TEXT_MAX_BYTES
  }
}
