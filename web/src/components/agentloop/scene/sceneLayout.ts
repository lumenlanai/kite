// 办公室场景的几何：只读成品里的 office.json（stage、routes、placements）与 sheet.json 的格尺寸，不另写一份坐标。
// 单位是逻辑像素（舞台宽 960，高随排法 540–948，左上为原点）。座位按固定格子：第 i 个座位永远在同一处，
// 桌数变化只是查另一种排法（stage.layouts），谁也不挪。这里只做加工：座位内部的矩形、走位路线、DOM 件的锚定与隐藏、键盘顺序。
import office from '../../../assets/scene/px/office.json'
import sheet from '../../../assets/scene/px/sheet.json'

export const stage = office.stage
export const STAGE_W: number = stage.width
export const routes = office.routes
/** 桌数上限（排法种数）。 */
export const MAX_DESKS = Object.keys(stage.layouts).length
/** 每排的格子数（放不满的格子摆布景，座位号仍按格子算）。 */
const ROW_SLOTS = 4

export interface Point {
  x: number
  y: number
}
export interface Rect extends Point {
  w: number
  h: number
}
/** 锚点取自 office.json：topLeft / topRight / bottomLeft / bottomRight / center 按点定位；bottom / right 按矩形的底沿 / 右沿定位。 */
export interface Anchored extends Point {
  anchor?: string
  w?: number
  h?: number
  right?: number
}

export interface LayoutSeat {
  x: number
  y: number
  pod: string
  deskSet: number
  foot: number
}
export interface Layout {
  desks: number
  rows: number[]
  height: number
  dy: number
  mid: number
  aisles: number[]
  seats: LayoutSeat[]
  decor: { part: string; variant: number; x: number; y: number }[]
}
export interface Pod {
  origin: Point
  w: number
  h: number
  deskSet: number
  floor: number[]
  occluder: number[][][]
}
export const pods = stage.pods as unknown as Record<string, Pod>

const seatGrid = sheet.grids.seat as { anchor: number[]; width: number; height: number }
const walkGrid = sheet.grids.walk as { anchor: number[]; width: number; height: number; body: Rect }
/** 坐姿格：格内第 ay 行对齐桌面线、第 ax 列对齐座位中线。 */
export const SEAT_GRID = { ax: seatGrid.anchor[0]!, ay: seatGrid.anchor[1]!, w: seatGrid.width, h: seatGrid.height }
/** 走动格：脚底锚点与身体框（格内坐标）。 */
export const WALK_GRID = { ax: walkGrid.anchor[0]!, ay: walkGrid.anchor[1]!, w: walkGrid.width, h: walkGrid.height, body: walkGrid.body }

/** 桌数 → 排法（1–20）。 */
export function layoutFor(desks: number): Layout {
  const d = Math.min(MAX_DESKS, Math.max(1, Math.round(desks) || 1))
  const l = (stage.layouts as unknown as Record<string, Omit<Layout, 'desks'>>)[String(d)]!
  return { ...l, desks: d }
}
export const stageHeight = (layout: Layout): number => layout.height

// ── 座位 ────────────────────────────────────────────────────────────────────

const at = (o: Point, r: Rect): Rect => ({ x: o.x + r.x, y: o.y + r.y, w: r.w, h: r.h })

export interface SeatRects {
  origin: Point
  desk: Rect
  /** 坐姿格左上（格中线对齐座位中线，格内 ay 行 = 桌面线）。 */
  sprite: Rect
  body: Rect
  reserve: Rect
  mark: Rect
  bubble: Rect
  /** 桌位块的放置原点。 */
  pod: Point
  /** 排序键：桌面线 y；x 为座位中线。 */
  feet: Point
}

export function seatRects(layout: Layout, seat: number): SeatRects {
  const m = stage.members
  const s = layout.seats[seat]!
  const p = pods[s.pod]!
  const o = { x: s.x, y: s.y }
  return {
    origin: o,
    desk: { x: s.x, y: s.y, w: p.floor[2]!, h: m.h },
    sprite: { x: s.foot - SEAT_GRID.ax, y: s.y - SEAT_GRID.ay, w: SEAT_GRID.w, h: SEAT_GRID.h },
    body: at(o, m.body),
    reserve: at(o, m.reserve),
    mark: at(o, m.mark),
    bubble: at(o, m.bubble),
    pod: { x: s.x + p.origin.x, y: s.y + p.origin.y },
    feet: { x: s.foot, y: s.y },
  }
}

/** 第 seat 个座位的桌面配件（按该桌位块绑定的配件套），坐标已换算到舞台。 */
export function deskSetOf(layout: Layout, seat: number): { part: string; frame: number; x: number; y: number }[] {
  const s = layout.seats[seat]!
  return (stage.members.deskSets[s.deskSet] ?? []).map((p) => ({ part: p.part, frame: p.frame, x: s.x + p.x, y: s.y + p.y }))
}

/** 桌前沿的遮挡多边形（舞台坐标）：人画完后按它重画桌位块。 */
export function occludersOf(layout: Layout, seat: number): Point[][] {
  const s = layout.seats[seat]!
  return pods[s.pod]!.occluder.map((poly) => poly.map(([x, y]) => ({ x: s.x + x!, y: s.y + y! })))
}

/**
 * 工牌（厂商图标）与名牌：画在桌前沿上（桌面以下到桌前沿底），桌面上的电脑与配件一件不挡；
 * 和桌位块同属一个单元，前一排的人自然盖住它们。名牌宽到桌右沿为止。
 */
export function tagRects(layout: Layout, seat: number): { badge: Rect; name: Rect } {
  const m = stage.members
  const s = layout.seats[seat]!
  const p = pods[s.pod]!
  const top = s.y + m.deskSurfaceHeight + 1
  const bottom = s.y + Math.max(...p.occluder.flat().map((pt) => pt[1]!)) - 1
  const badge = { x: s.x + m.badge.x, y: top, w: 20, h: bottom - top }
  const nx = badge.x + badge.w + 2
  return { badge, name: { x: nx, y: top, w: Math.min(m.name.w + 24, s.x + p.floor[2]! - 4 - nx), h: bottom - top } }
}

/** 画桌面配件与前景屏时要让出的那几块：只有工牌、名牌实际所在的范围（在桌前沿上，与桌面配件不相交）。 */
export function deskCutouts(layout: Layout, seat: number): Rect[] {
  const t = tagRects(layout, seat)
  return [t.badge, t.name]
}

/** 第 seat 个座位在第几排（0 起）。 */
export const rowOf = (seat: number): number => Math.floor(seat / ROW_SLOTS)

// ── 走位 ────────────────────────────────────────────────────────────────────

export type Facing = 'front' | 'back' | 'side'

/**
 * 从门洞下沿走到某个座位上方的折线（脚底点），每段只沿一个轴：
 * 门洞下沿 → 门前地面（正面下行）→ 第一排：沿后墙走道横走到座位中线；其余排：横走到左竖道 → 下到本排走道 → 横走到座位中线。到点直接换坐姿。
 */
export function routeTo(layout: Layout, seat: number): Point[] {
  const s = layout.seats[seat]!
  const r = routes
  const start = { x: r.start.x, y: r.start.y }
  const front = { x: r.start.x, y: r.backAisleY }
  const row = rowOf(seat)
  if (row === 0) return [start, front, { x: s.foot, y: r.backAisleY }]
  const aisle = layout.aisles[row]!
  return [start, front, { x: r.laneX, y: r.backAisleY }, { x: r.laneX, y: aisle }, { x: s.foot, y: aisle }]
}

export function routeLength(route: readonly Point[]): number {
  let n = 0
  for (let i = 1; i < route.length; i++) n += Math.abs(route[i]!.x - route[i - 1]!.x) + Math.abs(route[i]!.y - route[i - 1]!.y)
  return n
}

/** 走完这条路线要多久：速度 routes.speed，单程超过 maxWalkSeconds 时提速到正好走完。 */
export const walkMs = (route: readonly Point[]): number => Math.round(Math.min(routeLength(route) / routes.speed, routes.maxWalkSeconds) * 1000)

/** 某段的朝向：向下正面、向上背面、横走侧面（侧面帧朝左，向右镜像）。 */
export function facingOf(a: Point, b: Point): { facing: Facing; flip: boolean } {
  if (b.y > a.y) return { facing: 'front', flip: false }
  if (b.y < a.y) return { facing: 'back', flip: false }
  return { facing: 'side', flip: b.x > a.x }
}

/** 路线的朝向序列（每段一项）。 */
export const facingsOf = (route: readonly Point[]): Facing[] => route.slice(1).map((b, i) => facingOf(route[i]!, b).facing)

/** 走了 `dist` 个逻辑像素之后在哪、朝哪走（segment 为第几段）；整数坐标。 */
export function pointAlong(route: readonly Point[], dist: number): Point & { facing: Facing; flip: boolean; segment: number } {
  let left = Math.max(0, dist)
  for (let i = 1; i < route.length; i++) {
    const a = route[i - 1]!
    const b = route[i]!
    const len = Math.abs(b.x - a.x) + Math.abs(b.y - a.y)
    if (left <= len || i === route.length - 1) {
      const k = len === 0 ? 1 : Math.min(1, left / len)
      return { x: Math.round(a.x + (b.x - a.x) * k), y: Math.round(a.y + (b.y - a.y) * k), ...facingOf(a, b), segment: i - 1 }
    }
    left -= len
  }
  const p = route[0] ?? { x: 0, y: 0 }
  return { x: p.x, y: p.y, facing: 'side', flip: false, segment: 0 }
}

/** 走动的人此刻的身体框（脚底点 + 走动格的身体框）。 */
export function walkBody(foot: Point): Rect {
  const b = WALK_GRID.body
  return { x: foot.x - WALK_GRID.ax + b.x, y: foot.y - WALK_GRID.ay + b.y, w: b.w, h: b.h }
}

export interface Walker {
  body: Rect
  /** 脚底 y（排序键）。 */
  footY: number
}

/** 被走动的人挡住的 DOM 件：与身体框相交、且所属单元的键（桌面线 y；墙上的件为 0）小于人的脚底 y。 */
export function hiddenAt(walkers: readonly Walker[], rects: Record<string, Rect & { key: number }>): Set<string> {
  const out = new Set<string>()
  for (const [id, r] of Object.entries(rects)) if (walkers.some((w) => r.key < w.footY && intersects(w.body, r))) out.add(id)
  return out
}

// ── 其余元素 ────────────────────────────────────────────────────────────────

export const doorRect: Rect = stage.door
export const doorway: Rect = routes.doorway
export const hooksRect: Rect = stage.hooks
/** 「等你决定」牌：挂在你的工位桌前沿（台面前沿在桌位框顶下 60 行），右缘对齐桌子右缘，随桌子缩放、随 dy 下移；旁边的「N 页」牌叠在它上面。 */
export const waitSign: Anchored = { anchor: 'right', x: stage.you.desk.x, w: stage.you.desk.w - 4, y: stage.you.desk.y + 60 }
export const waitPagesSign: Anchored = { ...waitSign, y: waitSign.y - 22 }
export const boardRect: Rect = stage.board
/**
 * 目标板：墙上画的是四张分开的小纸，字和条件格子放上去难免跨纸缝。板框里铺一整张便签纸当写字区（画布上画），
 * 四边留白一致：左边写目标（标题行、目标句、进度条），右边放条件格子（靠右、上下居中）。
 */
export const BOARD_PAD = 9
export const boardPaper: Rect = { x: stage.board.x + 8, y: stage.board.y + 14, w: stage.board.w - 16, h: 64 }
const critSize = { w: stage.crit.cols * (stage.crit.cellW + stage.crit.gap) - stage.crit.gap, h: stage.crit.rows * (stage.crit.cellH + stage.crit.gap) - stage.crit.gap }
export const critArea: Rect = { x: boardPaper.x + boardPaper.w - BOARD_PAD - critSize.w, y: boardPaper.y + BOARD_PAD, w: critSize.w, h: boardPaper.h - 2 * BOARD_PAD }
const critOrigin = { x: critArea.x, y: critArea.y + Math.floor((critArea.h - critSize.h) / 2) }
export const goalTextRect: Rect = { x: boardPaper.x + BOARD_PAD, y: boardPaper.y + BOARD_PAD, w: critArea.x - 12 - (boardPaper.x + BOARD_PAD), h: boardPaper.h - 2 * BOARD_PAD }
export const hostDesk: Rect = stage.host.desk
export const hostSprite: Rect = stage.host.sprite
export const hostBadge: Rect = stage.host.hostBadge
export const hostBubble: Rect = stage.host.hostBubble
export const reminderRect: Rect = stage.reminder
export const emptyHintRect: Rect = stage.emptyHint
export const placements: { part: string; x: number; y: number }[] = office.placements as { part: string; x: number; y: number }[]
export const bandFg = stage.bandFg as { part: string; x: number; y: number }[]

/** 下段的件（你的工位、交付区、溢出牌、Z3、下段前景件）随排法的 dy 下移。 */
export const bandRect = (r: Rect, layout: Layout): Rect => ({ x: r.x, y: r.y + layout.dy, w: r.w, h: r.h })

/** 目标板上条件卡的位置：每行 cols 张、最多 rows 行；「+N」卡占两格。 */
export function criteriaCell(index: number): Rect {
  const c = stage.crit
  return { x: critOrigin.x + (index % c.cols) * (c.cellW + c.gap), y: critOrigin.y + Math.floor(index / c.cols) * (c.cellH + c.gap), w: c.cellW, h: c.cellH }
}
export const CRIT_MAX = stage.crit.cols * stage.crit.rows

/** 交付区第 n 份（0 起，先堆满左摞再堆右摞）的位置；随 dy 下移。 */
export function paperSlot(n: number, layout: Layout): Rect {
  const d = stage.deliveries
  const stack = Math.floor(n / d.stackMax)
  const level = n % d.stackMax
  return { x: d.stackXs[stack]!, y: d.stackBaseY + layout.dy - d.paperH * (level + 1), w: d.paperW, h: d.paperH }
}
export const PAPER_MAX = stage.deliveries.stackMax * stage.deliveries.stackXs.length

const goldNote = (sheet.props as Record<string, Rect[]>).goldNote![0]!
const cardSheet = (sheet as unknown as { sceneUI: { light: { criteriaCard: { frame: Rect; contact: [number, number] } } } }).sceneUI.light.criteriaCard
/** 你桌上的条件卡：夹板立在桌垫上（文件盒与叫号铃之间），接触行 = 卡顶 + contact[1]；随 dy 下移。 */
export function criteriaCardRect(layout: Layout): Rect & { contactY: number } {
  const y = 455 + layout.dy
  return { x: 136, y, w: cardSheet.frame.w, h: cardSheet.frame.h, contactY: y + cardSheet.contact[1] }
}
/** 便签飞进 / 飞出的落点：条件卡正中（k 张时每张向右上错开 1 逻辑像素）。 */
export function goldNoteSlot(k: number, layout: Layout): Rect {
  const c = criteriaCardRect(layout)
  return { x: c.x + Math.floor((c.w - goldNote.w) / 2) + k, y: c.y + Math.floor((c.h - goldNote.h) / 2) - k, w: goldNote.w, h: goldNote.h }
}

// ── DOM 件的锚定 ───────────────────────────────────────────────────────────

/** 锚点（逻辑坐标）→ 覆盖层里的绝对定位样式（CSS 像素）：靠右、靠底的件按右沿、底沿定位；H 为舞台高。 */
export function anchoredStyle(a: Anchored, s: number, H: number = stage.height): Record<string, string> {
  const px = (n: number) => `${n * s}px`
  const anchor = a.anchor ?? 'topLeft'
  if (anchor === 'center') return { left: px(a.x), top: px(a.y), transform: 'translate(-50%, -50%)' }
  if (anchor === 'bottom') return { left: px(a.x), bottom: px(H - (a.y + (a.h ?? 0))) }
  if (anchor === 'right') return { right: px(STAGE_W - (a.right ?? a.x + (a.w ?? 0))), top: px(a.y) }
  const left = anchor === 'topLeft' || anchor === 'bottomLeft'
  const top = anchor === 'topLeft' || anchor === 'topRight'
  return { [left ? 'left' : 'right']: px(left ? a.x : STAGE_W - a.x), [top ? 'top' : 'bottom']: px(top ? a.y : H - a.y) }
}

/** 下段 DOM 件：加 dy，靠底的件按 layout.height − (y + dy) 定位。 */
export function bandStyle(a: Anchored, layout: Layout, s: number): Record<string, string> {
  return anchoredStyle({ ...a, y: a.y + layout.dy }, s, layout.height)
}

export function rectStyle(r: Rect, s: number): Record<string, string> {
  return { left: `${r.x * s}px`, top: `${r.y * s}px`, width: `${r.w * s}px`, height: `${r.h * s}px` }
}

export const intersects = (a: Rect, b: Rect): boolean => a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h

/** 键盘走过的顺序：你的工位 → 目标板 → 成员 → 溢出牌 → 主持 → 交付区 → 已下班 → 提醒。 */
export const keyboardOrder: readonly string[] = ['you', 'board', 'members', 'overflow', 'host', 'deliveries', 'hooks', 'reminder']
