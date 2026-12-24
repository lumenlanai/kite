// 切换器里的全部状态，以及在原型里点主按钮后会走到哪一个。
import type { DeliveryDependency, DeliveryAct } from '../types'
import { NAMES, type VersionKey } from './data'

export type InstallPhase = 'preview' | 'installing' | 'stopped' | 'installed'
export interface Scene {
  key: string
  zh: string
  en: string
  version?: VersionKey
  empty?: boolean
  deps?: DeliveryDependency[]
  http?: boolean
  install?: InstallPhase
  /** 点了哪个按钮，过一会儿到哪个状态 */
  go?: Partial<Record<DeliveryAct, string>>
}
const deps = (robin: Partial<DeliveryDependency>, flicker: Partial<DeliveryDependency>, github: Partial<DeliveryDependency>): DeliveryDependency[] => [
  { id: 'robin', name: NAMES.robin, optional: false, state: 'ready', ...robin },
  { id: 'flicker', name: NAMES.flicker, optional: false, state: 'ready', ...flicker },
  { id: 'github', name: NAMES.github, optional: true, state: 'ready', ...github },
]
const v = (key: VersionKey, zh: string, en: string, go?: Scene['go']): Scene => ({ key, zh, en, version: key, go })

export const GROUPS: { zh: string; en: string; scenes: Scene[] }[] = [
  {
    zh: '安装与依赖', en: 'Install and dependencies', scenes: [
      { key: 'install', zh: '安装预览', en: 'Install preview', install: 'preview' },
      { key: 'installing', zh: '安装中', en: 'Installing', install: 'installing' },
      { key: 'installStopped', zh: '装到一半停下', en: 'Install stopped', install: 'stopped' },
      { key: 'deps', zh: '缺依赖', en: 'Dependencies missing', deps: deps({ state: 'not_connected' }, { state: 'disabled' }, { state: 'missing' }) },
      { key: 'depsMore', zh: '缺依赖：更新与离线', en: 'Dependencies: update, offline', deps: deps({ state: 'outdated' }, { state: 'tools_missing', missing: [{ zh: '开始验收', en: 'start acceptance' }, { zh: '查看结论', en: 'view results' }] }, { state: 'machine_offline', machine: 'studio-mac' }) },
      { key: 'depsSource', zh: '缺依赖：来源不对', en: 'Dependencies: wrong source', deps: deps({ state: 'untrusted' }, { state: 'not_in_catalog' }, {}) },
      { key: 'http', zh: '地址不支持', en: 'Address not supported', http: true, deps: deps({ state: 'not_connected' }, { state: 'not_connected' }, {}) },
    ],
  },
  {
    zh: '规划与开发', en: 'Plan and develop', scenes: [
      { key: 'empty', zh: '没有产品', en: 'No products', empty: true },
      v('setup', '缺对应', 'Not mapped'),
      v('plan', '没有里程碑', 'No milestone', { writeMilestone: 'startDev' }),
      v('startDev', '可以开发', 'Ready to develop', { startDev: 'developing' }),
      v('developing', '开发中', 'In development', { openSession: 'draft' }),
      v('candidate', '没连代码仓', 'No repository'),
    ],
  },
  {
    zh: '验收', en: 'Accept', scenes: [
      v('draft', '要起草', 'To draft', { startAcceptance: 'confirm' }),
      v('confirm', '等确认', 'To confirm', { openPlan: 'environment' }),
      v('rejected', '方案过期或被拒', 'Plan expired or rejected', { openSession: 'confirm' }),
      v('environment', '缺环境', 'No environment'),
      v('verify', '验收中', 'In acceptance', { openSession: 'review' }),
      v('review', '等复核', 'To review', { openReview: 'releasable' }),
      v('reviewDev', '开发对话交的材料', 'Development material', { openReview: 'releasable' }),
      v('supplement', '无法判断', 'Undecided', { supplement: 'verify' }),
      v('mismatch', '提交不一致', 'Commit differs', { reaccept: 'verify' }),
      v('blocked', '不能发', 'Can’t release'),
      v('fix', '等修复', 'Waiting for fixes', { startFix: 'verify' }),
    ],
  },
  {
    zh: '发布', en: 'Release', scenes: [
      v('passed', '通过', 'Passed', { release: 'done' }),
      v('releasable', '没全过但能发', 'Can release', { release: 'reflow', fixFirst: 'blockedByChoice' }),
      { key: 'blockedByChoice', zh: '选了先修好再发', en: 'Chose fix first', version: 'blockedByChoice' },
      v('reflow', '已发布待修', 'Released, fixes left'),
      v('next', '已切到修复版本', 'On the fix version', { startDev: 'developing' }),
      v('done', '已发布', 'Released'),
      v('doneNoRecord', '已发布，没有验收记录', 'Released, no record'),
      v('unreachable', '读不到', 'Unreachable', { retry: 'review' }),
    ],
  },
]
export const SCENES = GROUPS.flatMap((g) => g.scenes)
