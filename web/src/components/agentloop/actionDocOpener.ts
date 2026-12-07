import type { InjectionKey } from 'vue'
import type { LocationQuery, RouteLocationRaw } from 'vue-router'
import type { ActionFileRef } from '../../api/actionDossier'

/** 行动页提供：切到「文件」页并选中某份档案（对话里的弹框用它带用户去看某个文件）；给了版本就停在那一版。 */
export type ActionDocOpener = (path: string, version?: number) => void
export const actionDocOpenerKey: InjectionKey<ActionDocOpener> = Symbol('actionDocOpener')

/** 报告与条件里的档案文件引用被点开：行动页提供（同一条行动直接切到文件页），没提供时去那条行动。 */
export type ActionFileLinkOpener = (ref: ActionFileRef) => void
export const actionFileLinkKey: InjectionKey<ActionFileLinkOpener> = Symbol('actionFileLink')

/** 去另一条行动看某份文件的某一版：带上路径与版本，那条行动打开后停在文件页的那一版（见 actionFileFromQuery）。
 *  行动中心按分组键选中行动，行动的分组键是 task:<行动编号>（stores/agentWork）。 */
export function actionFileRoute(ref: ActionFileRef): RouteLocationRaw {
  return { path: '/actions', query: { task: `task:${ref.taskId}`, file: ref.path, version: String(ref.version) } }
}

/** 地址上带来的文件引用（只认这条行动自己的分组键、版本是正整数的）；没有就是 null。 */
export function actionFileFromQuery(q: LocationQuery, groupKey: string): { path: string; version: number } | null {
  const { task, file, version } = q
  if (task !== groupKey || typeof file !== 'string' || !file || typeof version !== 'string' || !/^[1-9]\d{0,8}$/.test(version)) return null
  return { path: file, version: Number(version) }
}
