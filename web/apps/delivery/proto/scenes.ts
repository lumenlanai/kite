// 切换器里的全部状态，以及在原型里点主按钮后会走到哪一个。
import type { DeliveryDependency, DeliveryAct } from '../types'
import { NAMES, type VersionKey } from './data'

export type InstallPhase = 'preview' | 'installing' | 'stopped' | 'installed'
import type { JourneyKey } from './history'
export interface Scene {
  /** 历程用哪一组数据；给了就从历程页开始 */
  journey?: JourneyKey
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
    zh: '规划', en: 'Plan', scenes: [
      { key: 'empty', zh: '没有产品', en: 'No products', empty: true },
      v('setup', '缺对应', 'Not mapped'),
      v('plan', '没有里程碑', 'No milestone', { writeMilestone: 'planning' }),
      v('planning', '正在写规划', 'Plan being written', { openSession: 'devEmpty' }),
    ],
  },
  {
    zh: '开发', en: 'Build', scenes: [
      v('devCalm', '一切正常', 'On track'),
      v('develop', '有两件事等我', 'Two things need you'),
      v('devStuck', '有对话停住了', 'A session stopped', { openSession: 'devCalm' }),
      v('devMore', '有三件事等我', 'Three things need you'),
      v('devIdle', '没人在做', 'No one working', { startDev: 'develop' }),
      v('devEmpty', '还没关联对话', 'No sessions linked', { startDev: 'develop' }),
      v('devUnmatched', '对话没写明在做哪条', 'Sessions not matched'),
      v('devMet', '要求都达成', 'All requirements met', { openSession: 'draft' }),
      v('many', '很多对话与长文字', 'Many sessions, long text'),
      v('devOffline', '电脑离线', 'Computer offline'),
      v('candidate', '没连代码仓', 'No repository', { connectRepo: 'devMet' }),
      v('fix', '等修复', 'Waiting for fixes', { startFix: 'verify' }),
      v('loading', '载入中', 'Loading'),
    ],
  },
  {
    zh: '验收', en: 'Accept', scenes: [
      v('draft', '要起草', 'To draft', { startAcceptance: 'confirm' }),
      v('noPacks', '候选没有安装包', 'Candidate without downloads', { startAcceptance: 'confirm' }),
      v('sameSession', '同一个对话', 'Same session', { separate: 'confirm' }),
      v('confirm', '等确认', 'To confirm', { openPlan: 'environment' }),
      v('rejected', '方案过期或被拒', 'Plan expired or declined', { openSession: 'confirm' }),
      v('environment', '缺环境', 'No environment'),
      v('verify', '验收中', 'In acceptance', { openSession: 'review' }),
      v('amended', '方案改过', 'Plan amended', { openSession: 'review' }),
      v('review', '等复核', 'To review', { openReview: 'releasable' }),
      v('supplement', '无法判断', 'Undecided', { supplement: 'verify' }),
      v('mismatch', '提交不一致', 'Commit differs', { reaccept: 'verify' }),
      v('blocked', '不能发', 'Can’t release'),
      v('blockedByChoice', '选了先修好再发', 'Chose fix first'),
    ],
  },
  {
    zh: '发布', en: 'Release', scenes: [
      v('passed', '通过', 'Passed', { release: 'done' }),
      v('releasable', '没全过但能发', 'Can release', { release: 'reflow', fixFirst: 'blockedByChoice' }),
      v('reflow', '已发布待修', 'Released, fixes left'),
      v('next', '已切到修复版本', 'On the fix version', { startDev: 'develop' }),
      v('done', '已发布', 'Released'),
      v('doneNoRecord', '已发布，没有验收记录', 'Released, no record'),
    ],
  },
  {
    zh: '历程', en: 'Journey', scenes: [
      { key: 'journey', zh: '真实的来时路', en: 'The real journey', version: 'devCalm', journey: 'real' },
      { key: 'journeyLong', zh: '跨三年，一百多个版本', en: 'Three years, 150+ versions', version: 'devCalm', journey: 'long' },
      { key: 'journeyLate', zh: '日期晚到', en: 'Dates arrive later', version: 'devCalm', journey: 'late' },
      { key: 'journeyLoading', zh: '载入中', en: 'Loading', version: 'devCalm', journey: 'loading' },
      { key: 'journeyFailed', zh: '读不到知更', en: 'Robin unreachable', version: 'devCalm', journey: 'failed', go: { retry: 'journey' } },
      { key: 'journeyOne', zh: '只有一个版本', en: 'Only one version', version: 'devCalm', journey: 'one' },
      { key: 'journeyNone', zh: '一个版本都没有', en: 'No versions', version: 'plan', journey: 'none' },
    ],
  },
  {
    zh: '没有允许', en: 'Not allowed', scenes: [
      v('denied', '两项都没允许', 'Neither allowed'),
      v('deniedFiles', '没允许看文件清单', 'File list not allowed'),
      v('deniedVerify', '验收中，没允许看对话', 'In acceptance, sessions not allowed'),
    ],
  },
  {
    zh: '读不到', en: 'Unreachable', scenes: [
      v('noRobin', '读不到知更', 'Robin', { retry: 'develop' }),
      v('noFlicker', '读不到巡枝', 'Flicker', { retry: 'verify' }),
      v('noGithub', '读不到 GitHub', 'GitHub', { retry: 'develop' }),
      v('noKite', '读不到对话', 'Sessions', { retry: 'develop' }),
      v('stale', '仍显示旧内容', 'Showing earlier content', { retry: 'develop' }),
    ],
  },
]
export const SCENES = GROUPS.flatMap((g) => g.scenes)
