// 一版现在到哪一步：只收事实，按 steps.json 的次序取第一条成立的。不记以前走到过哪里，也不知道事实从哪个来源读来。
import { compare } from './journey'
import { ORDER } from './steps'
import type { DeliveryItem, StepKey } from './types'

/** 一轮验收。 */
export interface Round {
  id: string
  build: string
  commit?: string
  /** 开轮时依据的方案后来改了 */
  planChanged: boolean
  at?: string
  total: number
  /** 还差材料的条数 */
  left: number
  /** 定了案才有 */
  verdict?: 'passed' | 'failed' | 'unknown'
  redline: boolean
  /** 没过的条目：不通过的，加上碰了质量红线的 */
  bad: string[]
  items: DeliveryItem[]
}
export interface Candidate { name: string; commit?: string; build?: string }
export interface Facts {
  /** 两个项目都选好了 */
  mapped: boolean
  /** 里程碑里有几条要求；没有里程碑就是 0 */
  requirements: number
  met: number
  /** 能不能自动认出候选版本 */
  tagged: boolean
  candidate?: Candidate
  released?: { commit?: string }
  plan: 'none' | 'waiting' | 'rejected' | 'effective'
  /** 这一版开过的轮次，新的在前 */
  rounds: Round[]
  /** 用户选了「先修好再发」的那一轮 */
  fixFirst?: string
  /** 已经记到里程碑里的条目 */
  recorded: string[]
  environment: boolean
  /** 开发和验收是同一个对话 */
  sameSession: boolean
}

const same = (a?: string, b?: string) => !!a && !!b && a.toLowerCase() === b.toLowerCase()
/** 两个提交都知道、而且不同。 */
const differ = (a?: string, b?: string) => !!a && !!b && !same(a, b)

/** 当前轮：当前候选那个构建的一轮；依据的方案改过就不算。没写构建标识时按提交认。 */
export const currentRound = (f: Pick<Facts, 'candidate' | 'rounds'>) =>
  f.rounds.find((r) => !r.planChanged && !!f.candidate && (f.candidate.build ? same(r.build, f.candidate.build) : same(r.commit, f.candidate.commit) || same(r.build, f.candidate.commit)))
/** 最近一轮：这一版最后开的那一轮。 */
export const lastRound = (f: Pick<Facts, 'rounds'>): Round | undefined => f.rounds[0]
/** 挡发布：没通过，而且碰了质量红线，或用户选了先修好再发。 */
export const blocks = (f: Pick<Facts, 'fixFirst'>, r?: Round) => r?.verdict === 'failed' && (r.redline || f.fixFirst === r.id)
/** 没过的条目里还没有记到里程碑的。 */
export const pending = (f: Pick<Facts, 'recorded'>, r?: Round) => (r?.verdict === 'failed' ? r.bad.filter((id) => !f.recorded.includes(id)) : [])

export function judge(f: Facts): StepKey {
  const now = currentRound(f), last = lastRound(f), out = !!f.released
  const drafting = f.plan === 'none' || f.plan === 'rejected'
  const hit: Record<StepKey, boolean> = {
    setup: !f.mapped,
    mismatch: out ? differ(last?.commit, f.released!.commit) : !!now && differ(now.commit, f.candidate?.commit),
    reflow: out && !!pending(f, last).length,
    blocked: !out && blocks(f, now) && !!pending(f, now).length,
    done: out,
    plan: !f.requirements,
    candidate: !f.candidate && !f.tagged && f.met === f.requirements,
    develop: !f.candidate,
    sameSession: drafting && f.sameSession,
    rejected: f.plan === 'rejected',
    draft: drafting,
    confirm: f.plan === 'waiting',
    supplement: now?.verdict === 'unknown',
    fix: blocks(f, now),
    passed: now?.verdict === 'passed',
    releasable: now?.verdict === 'failed',
    review: !!now && !now.left,
    environment: !f.environment,
    verify: true,
  }
  return ORDER.find((k) => hit[k])!
}

/** 先看哪一版：最新正式版还有事没了结就看它；否则看没做完的里比它新的最小一版；都没有就看最新正式版。 */
export function pickVersion(open: string[], released: string | undefined, unsettled: boolean): string {
  if (released && unsettled) return released
  const next = open.filter((v) => !released || compare(v, released) > 0).sort(compare)[0]
  return next ?? released ?? ''
}
