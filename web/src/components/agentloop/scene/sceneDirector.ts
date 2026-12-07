// 场景里的「动作」：把 sceneChanges 算出的变化排成一段段带起止时间的动作（推门进来、下班、金便签、交付、盖章……），
// 再按此刻的时间把整幅画面要画的东西算出来（FrameModel）。全部是纯函数，不碰画布与 DOM，所以单测与画布共用。
// 动作只在「看到了变化」时播（首次打开、离开太久、变化太多、减少动态效果时由调用方直接落位，不进这里）。
// 走动只有进门与下班两种；溢出区换座直接落位，不走。
import type { OfficeScene, SceneChange } from './sceneModel'
import { fnv1a, idleStateOf, personaOf, type Persona, type SceneStatus } from './scenePersona'
import {
  doorRect, doorway, facingsOf, goalTextRect, goldNoteSlot, hostDesk, hostSprite, layoutFor, paperSlot, pointAlong, routeLength, routes, routeTo,
  seatRects, walkBody, WALK_GRID, walkMs, type Facing, type Layout, type Point, type Rect, type Walker,
} from './sceneLayout'
import { frameAt, idlePose, poseOf, type DrawActor, type DrawFly, type FrameModel, type Pose } from './sceneCanvas'
import { markRow, rowOf, type CharId, type Theme } from './sceneSprites'
import { officialAgentIconOf } from '../../../util/agentDisplay'

export type PlayKind = 'enter' | 'leave' | 'plane' | 'note' | 'noteBack' | 'deliver' | 'stamp' | 'crit' | 'think' | 'merge' | 'react' | 'ripple' | 'bell' | 'shake' | 'pop'

export interface Play {
  id: number
  kind: PlayKind
  key?: string
  start: number
  dur: number
  seat?: number
  plane?: boolean
  index?: number
  part?: string
  slot?: number
  point?: Point
  /** 进门 / 下班：脚底路线（下班是进门路线的逆序）与每段朝向。 */
  route?: Point[]
  facings?: Facing[]
  /** 离开的人此刻已不在快照里：造型与原座位带着走。 */
  ghost?: { char: CharId; variant: number; tempo: number; sprite: Point; sortY: number }
}

const DOOR_MS = 300
/** 门前地面转身停一步；离开时进门洞后再裁的两帧。 */
const HOLD_MS = routes.doorHoldMs
const CLIP_FRAME_MS = 125
const CLIP_MS = routes.doorClipFrames * CLIP_FRAME_MS
const STAGGER_MS = routes.enterStaggerMs
const MAX_WALKERS = routes.maxWalkers
const PLANE_MS = 600
const FLY_MS = 500
const BELL_MS = 450
const SHAKE_MS = 600
const THINK_MS = 1600
const STAMP_MS = 800
const POP_MS = 400
export const REACT_MS = 280
export const REACT_HOLD_MS = 1800

let seq = 0
const play = (p: Omit<Play, 'id'>): Play => ({ id: ++seq, ...p })
export const playEnd = (p: Play): number => p.start + p.dur
export const activePlays = (plays: readonly Play[], now: number): Play[] => plays.filter((p) => now < playEnd(p))
const walks = (p: Play) => p.kind === 'enter' || p.kind === 'leave'

const charOf = (look: number): { char: CharId; variant: number } => {
  const x = personaOf('', look)
  return { char: x.species, variant: x.variant }
}

/** 进门 / 下班动作写进 data-plays 的样子：`种类:成员@朝向序列`。 */
export const playLabel = (p: Play): string => `${p.kind}${p.key ? `:${p.key}` : ''}${p.facings ? `@${p.facings.join(',')}` : ''}`

/**
 * 把一批变化排成动作。`prev` 是变化前的快照（离开的人从它取造型与座位）；`active` 是还在播的动作（排队用）。
 * 进门、下班每人错开 600 毫秒，同时在走的不超过 4 人，其余排队：要进的人轮到前不出现，要走的人轮到前留在座位上。
 */
export function playsFor(changes: readonly SceneChange[], prev: OfficeScene, next: OfficeScene, now: number, active: readonly Play[] = []): Play[] {
  const out: Play[] = []
  const seatOf = (s: OfficeScene, key: string) => s.seats.indexOf(key)
  const busy = active.filter(walks).map((p) => [p.start, playEnd(p)] as [number, number])
  let order = 0
  const slot = (dur: number): number => {
    let t = now + order++ * STAGGER_MS
    for (;;) {
      const on = busy.filter(([a, b]) => a <= t && t < b)
      if (on.length < MAX_WALKERS) break
      t = Math.min(...on.map(([, b]) => b))
    }
    busy.push([t, t + dur])
    return t
  }
  const nextLayout = layoutFor(next.deskCount)
  const prevLayout = layoutFor(prev.deskCount)
  for (const c of changes) {
    switch (c.kind) {
      case 'enter': {
        const seat = seatOf(next, c.key)
        if (seat < 0) break
        const route = routeTo(nextLayout, seat)
        const dur = (c.plane ? PLANE_MS : 0) + DOOR_MS + walkMs(route) + HOLD_MS
        out.push(play({ kind: 'enter', key: c.key, seat, start: slot(dur), dur, plane: c.plane, route, facings: facingsOf(route) }))
        break
      }
      case 'leave': {
        const seat = seatOf(prev, c.key)
        if (seat < 0) break
        const look = prev.looks.get(c.key) ?? 0
        const route = routeTo(prevLayout, seat).slice().reverse()
        const r = seatRects(prevLayout, seat)
        const dur = walkMs(route) + HOLD_MS + CLIP_MS
        out.push(play({
          kind: 'leave', key: c.key, seat, start: slot(dur), dur, route, facings: facingsOf(route),
          ghost: { ...charOf(look), tempo: personaOf(c.key, look).tempo, sprite: { x: r.sprite.x, y: r.sprite.y }, sortY: r.feet.y },
        }))
        break
      }
      case 'pose':
        if (c.to === 'failed' || c.to === 'stopped') out.push(play({ kind: 'shake', key: c.key, start: now, dur: SHAKE_MS }))
        break
      case 'dispatch':
        out.push(play({ kind: 'plane', start: now, dur: PLANE_MS }))
        break
      case 'note':
        for (let k = 0; k < c.delta; k++) out.push(play({ kind: 'note', slot: next.desk.notes - c.delta + k, start: now + k * 120, dur: FLY_MS }))
        out.push(play({ kind: 'bell', start: now, dur: BELL_MS }))
        break
      case 'answered':
        out.push(play({ kind: 'noteBack', start: now, dur: FLY_MS }))
        break
      case 'deliver': {
        const d = next.deliveries.find((x) => x.id === c.id)
        const m = d ? next.members.find((x) => x.laneKey === d.laneKey) : undefined
        const n = Math.max(0, next.deliveries.length - 1)
        out.push(play({ kind: 'deliver', key: m?.key, slot: n, start: now, dur: FLY_MS }))
        break
      }
      case 'stamp':
        out.push(play({ kind: 'stamp', part: c.state === 'host_passed' ? 'paper.passed' : c.state === 'host_returned' ? 'paper.returned' : 'paper.bookmark', start: now, dur: STAMP_MS }))
        break
      case 'merge':
        out.push(play({ kind: 'merge', part: 'paper.merged', start: now, dur: STAMP_MS }))
        break
      case 'crit':
        out.push(play({ kind: 'crit', index: c.index, start: now, dur: POP_MS }))
        break
      case 'think':
        out.push(play({ kind: 'think', start: now, dur: THINK_MS }))
        break
      // 溢出区换座（seat）与桌数变化（desks）不播动作：直接落位。
    }
  }
  return out
}

/** 点击反应：成员 / 主持是 happy，上移 3 逻辑像素再落下；目标板 / 已下班是涟漪；你的工位是铃；交付区是堆顶弹一下。 */
export const reactPlay = (key: string, now: number, reduced: boolean): Play => play({ kind: 'react', key, start: now, dur: reduced ? REACT_HOLD_MS : REACT_MS + 20 })
export const ripplePlay = (point: Point, now: number): Play => play({ kind: 'ripple', point, start: now, dur: 340 })
export const bellPlay = (now: number): Play => play({ kind: 'bell', start: now, dur: BELL_MS })
export const popPlay = (part: string, now: number): Play => play({ kind: 'pop', part, start: now, dur: POP_MS })

// ── 此刻的画面 ──────────────────────────────────────────────────────────────

const lerp = (a: Point, b: Point, k: number): Point => ({ x: Math.round(a.x + (b.x - a.x) * k), y: Math.round(a.y + (b.y - a.y) * k) })
const clamp01 = (n: number) => Math.min(1, Math.max(0, n))

export interface FrameInput {
  scene: OfficeScene
  theme: Theme
  now: number
  /** 动画时钟起点：帧序号按 now - t0 算，各人再错开一个哈希偏移，不会整齐划一。 */
  t0: number
  reduced: boolean
  plays: readonly Play[]
}

export interface MemberPose {
  key: string
  seat: number
  status: SceneStatus
  pose: Pose
  idle: string
  look: number
  persona: Persona
}

/** 邻座：同一排（桌面线相同）左右相邻格子里有人、且在岗不忙着别的人。 */
function neighborsOf(scene: OfficeScene, layout: Layout, seat: number): string[] {
  const out: string[] = []
  const y = layout.seats[seat]?.y
  for (const d of [-1, 1]) {
    const k = seat + d
    if (k < 0 || layout.seats[k]?.y !== y) continue
    const m = scene.members.find((x) => x.key === scene.seats[k])
    if (m && (m.status === 'working' || m.status === 'background' || m.status === 'present')) out.push(m.sessionId)
  }
  return out
}

/** 每位坐着的成员此刻的姿态、小动作与造型（也是覆盖层 data-* 的来源）。 */
export function memberPoses(scene: OfficeScene, now: number, reduced: boolean): MemberPose[] {
  const layout = layoutFor(scene.deskCount)
  const out: MemberPose[] = []
  scene.seats.forEach((key, seat) => {
    const m = scene.members.find((x) => x.key === key)
    if (!m) return
    const look = scene.looks.get(m.key) ?? 0
    const persona = personaOf(m.laneKey || m.key, look)
    const idle = reduced ? null : idleStateOf(m.sessionId, m.status, now, persona.habit, neighborsOf(scene, layout, seat))
    out.push({ key: m.key, seat, status: m.status, pose: idle ? idlePose(idle.act) : poseOf(m.status), idle: idle?.act ?? '', look, persona })
  })
  return out
}

function markFor(pose: Pose, elapsed: number, at: Point, reduced: boolean, tempo: number): DrawActor['mark'] {
  if (!pose.mark) return undefined
  const row = markRow(pose.mark)
  if (!row) return undefined
  return { row: pose.mark, frame: frameAt(row, elapsed, { tempo, reduced }), x: at.x, y: at.y }
}

const WALK_ROW: Record<Facing, string> = { side: 'walk', front: 'walkFront', back: 'walkBack' }

export function buildFrame(input: FrameInput): { frame: FrameModel; walkers: Walker[]; poses: MemberPose[] } {
  const { scene, theme, now, t0, reduced } = input
  const layout = layoutFor(scene.deskCount)
  const plays = activePlays(input.plays, now)
  const poses = memberPoses(scene, now, reduced)
  const walking = new Set<string>()
  const actors: DrawActor[] = []
  const walkers: Walker[] = []
  const fly: DrawFly[] = []
  const ripples: FrameModel['ripples'] = []
  let doorFrame = 0
  let popCard = -1
  let popPaper = false
  let stamp: FrameModel['stamp']
  let hostThink = false

  const elapsedOf = (key: string) => Math.max(0, now - t0) + (fnv1a(key) % 1000)
  /** 走动的人：位置、朝向与帧；standFrame 给定时停在该朝向的这一帧（门前转身那一步）；clip 为门洞裁剪。 */
  const walkActor = (key: string, at: Point, facing: Facing, flip: boolean, look: { char: CharId; variant: number; tempo: number }, local: number, opts: { stand?: boolean; clip?: Rect } = {}) => {
    const rowName = WALK_ROW[facing]
    const row = rowOf(look.char, rowName)
    const frame = opts.stand || !row ? 0 : frameAt(row, local, { tempo: look.tempo, reduced })
    actors.push({ key, char: look.char, variant: look.variant, gray: false, row: rowName, frame, x: at.x - WALK_GRID.ax, y: at.y - WALK_GRID.ay, flip, sortY: at.y, clip: opts.clip })
    walking.add(key)
    walkers.push({ body: walkBody(at), footY: at.y })
  }
  const memberView = (key: string) => {
    const m = scene.members.find((x) => x.key === key)
    const p = personaOf(m?.laneKey || key, scene.looks.get(key) ?? 0)
    return { char: p.species, variant: p.variant, tempo: p.tempo }
  }
  const openDoor = (since: number) => {
    doorFrame = Math.max(doorFrame, 1 + Math.min(2, Math.floor(Math.max(0, since) / 100)))
  }

  for (const p of input.plays) {
    const local = now - p.start
    if (now >= playEnd(p)) continue
    // 排队：要进的人轮到前不出现，要走的人轮到前留在座位上（原姿态）。
    if (local < 0) {
      if (p.kind === 'enter' && p.key) walking.add(p.key)
      if (p.kind === 'leave' && p.key && p.ghost) {
        const row = rowOf(p.ghost.char, 'sit')
        if (row) actors.push({ key: p.key, char: p.ghost.char, variant: p.ghost.variant, gray: false, row: 'sit', frame: 0, x: p.ghost.sprite.x, y: p.ghost.sprite.y, flip: false, sortY: p.ghost.sortY, seat: p.seat })
      }
      continue
    }
    const k = clamp01(local / p.dur)
    switch (p.kind) {
      case 'enter': {
        if (!p.key || !p.route) break
        const lead = p.plane ? PLANE_MS : 0
        if (p.plane && local < PLANE_MS) fly.push(planeAt(local / PLANE_MS))
        walking.add(p.key)
        if (local < lead) break
        // 门开 3 帧（人未出现）→ 门洞里正面下行（按门洞裁）→ 门前地面正面站一步 → 沿路线走。
        const w = local - lead - DOOR_MS
        const route = p.route
        const ms = walkMs(route)
        const v = routeLength(route) / Math.max(1, ms)
        const first = routeLength(route.slice(0, 2))
        const tFirst = first / v
        if (w < tFirst + HOLD_MS) openDoor(local - lead)
        if (w < 0) break
        const look = memberView(p.key)
        const tempo = { ...look, tempo: look.tempo * (v / routes.speed) }
        if (w < tFirst) {
          const at = pointAlong(route, w * v)
          walkActor(p.key, at, 'front', false, tempo, w, { clip: doorway })
        } else if (w < tFirst + HOLD_MS) {
          walkActor(p.key, route[1]!, 'front', false, tempo, w, { stand: true })
        } else {
          const at = pointAlong(route, (w - HOLD_MS) * v)
          walkActor(p.key, at, at.facing, at.flip, tempo, w)
        }
        break
      }
      case 'leave': {
        if (!p.key || !p.route || !p.ghost) break
        // 原路反走 → 门前地面转背面站一步 → 背面走进门洞（按门洞裁）→ 再裁两帧消失 → 门关。
        const route = p.route
        const ms = walkMs(route)
        const len = routeLength(route)
        const v = len / Math.max(1, ms)
        const last = routeLength(route.slice(-2))
        const tTurn = (len - last) / v
        const look = { ...p.ghost, tempo: p.ghost.tempo * (v / routes.speed) }
        if (local < tTurn) {
          const at = pointAlong(route, local * v)
          walkActor(p.key, at, at.facing, at.flip, look, local)
        } else if (local < tTurn + HOLD_MS) {
          walkActor(p.key, route[route.length - 2]!, 'back', false, look, local, { stand: true })
          openDoor(local - tTurn)
        } else if (local < ms + HOLD_MS) {
          const at = pointAlong(route, (local - HOLD_MS) * v)
          walkActor(p.key, at, 'back', false, look, local, { clip: doorway })
          openDoor(local - tTurn)
        } else {
          const step = Math.min(routes.doorClipFrames, 1 + Math.floor((local - ms - HOLD_MS) / CLIP_FRAME_MS))
          const h = Math.round(doorway.h * (1 - step / (routes.doorClipFrames + 1)))
          walkActor(p.key, route[route.length - 1]!, 'back', false, look, local, { stand: true, clip: { ...doorway, h } })
          doorFrame = Math.max(doorFrame, 3 - step)
        }
        break
      }
      case 'plane':
        if (local < PLANE_MS) fly.push(planeAt(k))
        break
      case 'note': {
        const seatPt = noteSource(scene, layout, p.slot ?? 0)
        const to = goldNoteSlot(p.slot ?? 0, layout)
        const at = lerp(seatPt, to, k)
        fly.push({ part: 'goldNote', frame: 1, x: at.x, y: at.y - Math.round(Math.sin(k * Math.PI) * 6) })
        break
      }
      case 'noteBack': {
        const from = goldNoteSlot(Math.max(0, scene.desk.notes), layout)
        const to = noteSource(scene, layout, 0)
        const at = lerp(from, to, k)
        fly.push({ part: 'goldNote', frame: 0, x: at.x, y: at.y - Math.round(Math.sin(k * Math.PI) * 6) })
        break
      }
      case 'deliver': {
        const m = scene.members.find((x) => x.key === p.key)
        const seat = m ? scene.seats.indexOf(m.key) : -1
        const from = seat >= 0 ? seatRects(layout, seat).desk : { ...goalTextRect }
        const to = paperSlot(p.slot ?? 0, layout)
        const at = lerp({ x: from.x + 26, y: from.y + 10 }, { x: to.x, y: to.y }, k)
        fly.push({ part: 'paper.plain', frame: 0, x: at.x, y: at.y - Math.round(Math.sin(k * Math.PI) * 8) })
        if (k >= 1) popPaper = true
        break
      }
      case 'stamp':
      case 'merge':
        stamp = { part: p.part! }
        break
      case 'crit':
        popCard = p.index ?? -1
        break
      case 'think':
        hostThink = true
        break
      case 'ripple':
        if (p.point) ripples.push({ x: p.point.x, y: p.point.y, frame: Math.min(3, Math.floor(local / 85)) })
        break
      case 'pop':
        if (p.part === 'paper') popPaper = true
        else popCard = p.index ?? -1
        break
      default:
        break
    }
  }

  // 坐着的成员（正在走动或排队进门的先不画在座位上）。
  for (const mp of poses) {
    if (walking.has(mp.key)) continue
    const member = scene.members.find((m) => m.key === mp.key)
    const r = seatRects(layout, mp.seat)
    const row = rowOf(mp.persona.species, mp.pose.row)
    if (!row) continue
    const idleOnce = mp.idle && row.play === 'once'
    const el = mp.pose.hold ? 0 : elapsedOf(mp.key)
    const reacting = plays.find((p) => p.kind === 'react' && p.key === mp.key)
    const shaking = plays.find((p) => p.kind === 'shake' && p.key === mp.key)
    const happy = reacting ? rowOf(mp.persona.species, 'happy') : undefined
    const useRow = happy ?? row
    const rowName = happy ? 'happy' : mp.pose.row
    const sinceIdle = idleOnce ? idleStateOf(scene.members.find((m) => m.key === mp.key)?.sessionId ?? mp.key, mp.status, now, mp.persona.habit, neighborsOf(scene, layout, mp.seat))?.since ?? 0 : el
    const frame = happy
      ? frameAt(happy, now - reacting!.start, { tempo: mp.persona.tempo, reduced })
      : frameAt(useRow, mp.idle && row.play === 'once' ? sinceIdle : el, { tempo: mp.persona.tempo, slow: mp.pose.slow, reduced })
    const lift = reacting && !reduced ? (now - reacting.start < REACT_MS / 2 ? 3 : 0) : 0
    const dx = shaking ? ([1, -1, 1, -1, 1, 0][Math.min(5, Math.floor((now - shaking.start) / 100))] ?? 0) : 0
    actors.push({
      key: mp.key, char: mp.persona.species, variant: mp.persona.variant, gray: !!mp.pose.gray, row: rowName, frame,
      x: r.sprite.x + dx, y: r.sprite.y - lift, flip: false, sortY: r.feet.y, seat: mp.seat,
      mark: markFor(mp.pose, el, { x: r.mark.x, y: r.mark.y - lift }, reduced, mp.persona.tempo),
      tag: member ? { name: member.name, icon: officialAgentIconOf(member.vendor) } : undefined,
    })
  }

  // 主持：浣熊不走动；think 动作或「在想」状态画托腮，盖章 / 翻稿等由动作临时覆盖。
  let host: DrawActor | null = null
  if (scene.host.present && scene.host.status) {
    const status = scene.host.status
    const hr = plays.find((p) => p.kind === 'react' && p.key === 'host')
    const stampPlay = plays.find((p) => p.kind === 'stamp')
    const pose: Pose = stampPlay ? { row: 'stamp' } : hostThink ? { row: 'think' } : hr ? { row: 'happy' } : poseOf(status, true)
    const row = rowOf('raccoon', pose.row)
    const el = Math.max(0, now - t0)
    host = {
      key: 'host', char: 'raccoon', variant: 0, gray: !!pose.gray, row: pose.row,
      frame: row ? frameAt(row, stampPlay ? now - stampPlay.start : hr ? now - hr.start : el, { slow: pose.slow, reduced }) : 0,
      x: hostSprite.x, y: hostSprite.y - (hr && !reduced && now - hr.start < REACT_MS / 2 ? 3 : 0), flip: false, sortY: hostDesk.y + hostDesk.h,
      mark: markFor(pose, el, { x: hostSprite.x + 4, y: hostSprite.y + 20 }, reduced, 1),
    }
  }

  const frame: FrameModel = {
    theme,
    layout,
    cards: scene.goal.cards,
    moreCards: scene.goal.moreCards,
    deliveries: scene.deliveries,
    doorFrame,
    notes: scene.desk.gold ? scene.desk.notes : 0,
    pages: scene.desk.pages,
    noteFrame: reduced ? 0 : Math.floor(now / 700) % 2,
    popCard,
    popPaper,
    actors,
    host,
    fly,
    ripples,
    stamp,
  }
  return { frame, walkers, poses }
}

function planeAt(k: number): DrawFly {
  const from = { x: hostSprite.x + 4, y: hostSprite.y + 14 }
  const to = { x: doorRect.x + 24, y: doorRect.y + 25 }
  const at = lerp(from, to, k)
  return { part: 'plane', frame: Math.floor(k * 12) % 4, x: at.x, y: at.y - Math.round(Math.sin(k * Math.PI) * 10) }
}

/** 金便签从哪儿飞来：发卡的成员（第一位举手的人）的桌子；没有就从目标板飞出。 */
function noteSource(scene: OfficeScene, layout: Layout, slot: number): Point {
  const raised = scene.members.filter((m) => m.status === 'waiting')
  const m = raised[slot % Math.max(1, raised.length)]
  const seat = m ? scene.seats.indexOf(m.key) : -1
  if (seat >= 0) {
    const r = seatRects(layout, seat).sprite
    return { x: r.x + 26, y: r.y + 2 }
  }
  return { x: goalTextRect.x + 20, y: goalTextRect.y + 10 }
}
