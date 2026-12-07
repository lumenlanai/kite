import type { ActionProjectDetail } from '../../api/actionCenter'

/** 服务端「这个行动动了」的推送，只带摘要，正文以读接口为准。 */
export interface ProgressSignal {
  projectId: string
  revision: number
  state: string
  done: number
  total: number
}

/** 这一场行动最近一次读详情读到的摘要，用来判断一条推送是不是已经过时。 */
export interface LoadedMark {
  projectId: string
  revision: number
  state: string
  done: number
  total: number
  /** 读完的时刻（毫秒时间戳）。 */
  at: number
}

/**
 * 推送合并窗口：刚读完不久、而推送说的修订号并不比读到的新、状态与进度也一样，这条推送没有新东西，不再重拉一遍
 * （一场行动连着推好几条时，此前每条都拉一次详情 + 待决 + 资源，再加计划修订）。
 *
 * 只在窗口内这样判断，不是永久去重：项目修订号只在项目本身变化时跳，工单状态等不一定跳，
 * 窗口外的推送一律照读，免得界面停在旧状态上。
 */
const PROGRESS_COALESCE_MS = 5_000

export function loadedMarkOf(detail: ActionProjectDetail, at: number): LoadedMark {
  return {
    projectId: detail.project.id,
    revision: detail.project.revision,
    state: detail.project.state,
    done: detail.planProgress?.done ?? 0,
    total: detail.planProgress?.total ?? 0,
    at,
  }
}

export function shouldReloadOnProgress(signal: ProgressSignal, mark: LoadedMark | null, now: number): boolean {
  if (!mark || mark.projectId !== signal.projectId) return true
  // 老服务端不带修订号：没法比，照读。
  if (signal.revision <= 0) return true
  if (now - mark.at > PROGRESS_COALESCE_MS) return true
  if (signal.revision > mark.revision) return true
  return signal.state !== mark.state || signal.done !== mark.done || signal.total !== mark.total
}
