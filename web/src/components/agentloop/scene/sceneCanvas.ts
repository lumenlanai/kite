// 办公室场景的画布渲染（画的先后写死）：房间壳（上段 + 中段 × mid + 下段）→ 各桌位块的地面层 → 布景件，按（主题、倍数、排法）缓存成一张；
// 每帧再画排序层——桌位单元（桌位块 → 人的桌面线以上 → 桌前沿 → 接触行 → 桌面配件 → 前景屏，键 = 桌面线 y）、
// 走动的人（键 = 脚底 y，键相等时人先画）、主持桌单元——再画下段前景件（随 dy 下移）、标记与飞行物。
// 所有绘制坐标、位移都是整数逻辑像素，关闭图像平滑；精灵只水平翻转，不缩放、不旋转、不半透明混合。
// 姿态、帧序号等不依赖画布的推导也放在这里（导出给 ActionScene 与单测用）：拿不到 2D 上下文时整体不画，其余照常。
import type { Delivery, GoalCard } from './sceneModel'
import type { IdleAct, SceneStatus } from './scenePersona'
import {
  bandFg, boardPaper, criteriaCardRect, criteriaCell, CRIT_MAX, deskSetOf, doorRect, hostDesk, occludersOf, PAPER_MAX, paperSlot, placements,
  deskCutouts, intersects, seatRects, STAGE_W, tagRects, type Layout, type Point, type Rect,
} from './sceneLayout'
import {
  bandFgRects, sceneUI, charSheetFor, decorRects, domColors, grayCharSheet, markRow, podRects, propOf, propsFor, progressColor, roomRects, rowOf, stepOf,
  type CharId, type Drawable, type SheetState, type Sprites, type Theme,
} from './sceneSprites'
import palette from '../../../assets/scene/px/palette.json'

// ── 姿态 ────────────────────────────────────────────────────────────────────

export interface Pose {
  /** 动作名（sheet.json states.<角色> 的键）。 */
  row: string
  /** 头顶标记（sheet.json marks 的键）。 */
  mark?: string
  /** 半速播放（后台任务还在跑）。 */
  slow?: boolean
  /** 离线：灰度版第 0 帧。 */
  gray?: boolean
  /** 只停在第 0 帧。 */
  hold?: boolean
}

/** 状态 → 姿态：只靠人物的动作表达，头顶不再挂状态角标；主持没有打字动作，working / background 都画「在想」。 */
export function poseOf(status: SceneStatus, host = false): Pose {
  switch (status) {
    case 'working': return { row: host ? 'think' : 'work' }
    case 'background': return { row: host ? 'think' : 'work', slow: true }
    case 'waiting': return { row: 'raise' }
    case 'roundDone': return { row: 'doze' }
    case 'failed':
    case 'stopped': return { row: 'slump' }
    case 'starting': return { row: 'yawn' }
    case 'offline': return { row: 'doze', gray: true, hold: true }
    default: return { row: 'sit' }
  }
}

/** 随机小动作 → 动作与头顶标记；主持没有「聊两句」，翻稿用 read。 */
export function idlePose(act: IdleAct, host = false): Pose {
  if (act === 'hum') return { row: host ? 'sip' : 'work', mark: 'note' }
  if (host && (act === 'look' || act === 'stretch' || act === 'chat')) return { row: 'read' }
  if (act === 'chat') return { row: 'chat', mark: 'dots' }
  return { row: act }
}

/** 第几步（order 的下标）。reduced 时只画静止步；once / sequence 播完停在最后一步；loop 带 pause 时每轮之间停在第 0 步。 */
export function frameAt(row: SheetState, elapsedMs: number, opts: { tempo?: number; slow?: boolean; reduced?: boolean } = {}): number {
  const steps = row.order.length
  if (opts.reduced) return typeof row.still === 'number' ? row.still : Array.isArray(row.still) ? row.still[row.still.length - 1]! : 0
  const base = opts.slow && row.backgroundFps ? row.backgroundFps : row.fps ?? 0
  const fps = base * (opts.tempo ?? 1)
  if (!fps || steps <= 1) return 0
  const t = Math.max(0, elapsedMs) / 1000
  if (row.play === 'once' || row.play === 'sequence') return Math.min(steps - 1, Math.floor(t * fps))
  if (row.pause) {
    const run = steps / fps
    const k = t % (run + row.pause)
    return k < run ? Math.floor(k * fps) : 0
  }
  return Math.floor(t * fps) % steps
}

// ── 要画什么 ────────────────────────────────────────────────────────────────

export interface DrawActor {
  key: string
  char: CharId
  variant: number
  gray: boolean
  row: string
  /** 第几步（order 的下标）。 */
  frame: number
  /** 格左上（逻辑坐标，已含抬起与抖动，不含动作自带的位移）。 */
  x: number
  y: number
  flip: boolean
  /** 排序键：坐着的人 = 桌面线 y，走动的人 = 脚底 y。 */
  sortY: number
  /** 坐在第几张桌（走动的人没有）。 */
  seat?: number
  /** 只画在这块矩形里（进出门时按门洞裁）。 */
  clip?: Rect
  /** 坐着的成员：桌前沿上的名牌与工牌（厂商图标地址）。 */
  tag?: { name: string; icon?: string }
  mark?: { row: string; frame: number; x: number; y: number }
}

export interface DrawFly {
  part: string
  frame: number
  x: number
  y: number
}

export interface FrameModel {
  theme: Theme
  layout: Layout
  cards: GoalCard[]
  moreCards: number
  deliveries: Delivery[]
  /** 门：0 关；1–3 开门三帧。 */
  doorFrame: number
  /** 金便签数（最多 5）、页面卡数、光圈的帧。 */
  notes: number
  pages: number
  noteFrame: number
  /** 目标板上被弹一下的卡（序号）与交付区堆顶被弹一下。 */
  popCard: number
  popPaper: boolean
  actors: DrawActor[]
  host: DrawActor | null
  fly: DrawFly[]
  ripples: { x: number; y: number; frame: number }[]
  /** 交付区落章：显示哪一种章的纸。 */
  stamp?: { part: string }
}

// ── 绘制 ────────────────────────────────────────────────────────────────────

type Ctx = CanvasRenderingContext2D
type Surface = HTMLCanvasElement | OffscreenCanvas

export class SceneRenderer {
  private ctx: Ctx | null
  private K = 1
  private bg: { key: string; surface: Surface } | null = null
  private H = 540
  private icons = new Map<string, HTMLImageElement>()
  /** 名牌字体跟页面一致（第一次用到时读一次）。 */
  private fontFamily = ''
  private get font(): string {
    if (!this.fontFamily) this.fontFamily = (typeof getComputedStyle === 'function' && getComputedStyle(this.canvas).fontFamily) || 'sans-serif'
    return this.fontFamily
  }
  /** 图标等异步素材加载好时调用（外面据此补画一帧）。 */
  onAsset?: () => void

  constructor(private canvas: HTMLCanvasElement) {
    this.ctx = canvas.getContext('2d')
  }

  get ready(): boolean {
    return !!this.ctx
  }

  /** 后备尺寸 = 逻辑尺寸 × K；CSS 尺寸 = 逻辑尺寸 × s（由浏览器把后备缩放过去）。画布高 = 排法的舞台高。 */
  resize(K: number, s: number, height: number): void {
    this.K = Math.max(1, K)
    this.H = height
    this.canvas.width = STAGE_W * this.K
    this.canvas.height = height * this.K
    this.canvas.style.width = `${STAGE_W * s}px`
    this.canvas.style.height = `${height * s}px`
    this.bg = null
  }

  draw(sprites: Sprites, f: FrameModel): void {
    const ctx = this.ctx
    if (!ctx) return
    ctx.imageSmoothingEnabled = false
    if (f.layout.height !== this.H) return
    const bg = this.background(sprites, f.layout)
    ctx.clearRect(0, 0, this.canvas.width, this.canvas.height)
    if (bg) ctx.drawImage(bg as CanvasImageSource, 0, 0)
    this.foreground(ctx, sprites, f)
  }

  // 背景：房间壳三段（中段重复 mid 次）+ 主持地毯补块 + 布景件（与素材参考合成同序）+ 各桌位块的地面层（地垫、落影）；只在（主题、倍数、排法）变化时重画。
  private background(s: Sprites, layout: Layout): Surface | null {
    const key = `${s.theme}:${this.K}:${layout.desks}`
    if (this.bg?.key === key) return this.bg.surface
    const surface: Surface = typeof OffscreenCanvas === 'function' ? new OffscreenCanvas(this.canvas.width, this.canvas.height) : Object.assign(document.createElement('canvas'), { width: this.canvas.width, height: this.canvas.height })
    const ctx = surface.getContext('2d') as Ctx | null
    if (!ctx) return null
    ctx.imageSmoothingEnabled = false
    const rooms = roomRects[s.theme]
    let y = 0
    for (const part of ['top', ...Array<'mid'>(layout.mid).fill('mid'), 'bottom'] as const) {
      const r = rooms[part]
      this.blit(ctx, s.room, r, 0, y, this.K)
      y += r.h
    }
    this.blit(ctx, s.room, rooms.hostRug, rooms.hostRug.stageX, rooms.hostRug.stageY, this.K)
    const decor = decorRects[s.theme]
    if (s.decor && decor) {
      for (const d of layout.decor) {
        const r = decor[d.part]?.[d.variant]
        if (r) this.blit(ctx, s.decor, r, d.x, d.y, this.K)
      }
    }
    layout.seats.forEach((seat, i) => {
      const r = podRects[s.theme][seat.pod]
      if (r) this.blit(ctx, s.pods, r.ground, seatRects(layout, i).pod.x, seatRects(layout, i).pod.y, this.K)
    })
    this.bg = { key, surface }
    return surface
  }

  private foreground(ctx: Ctx, s: Sprites, f: FrameModel): void {
    const K = this.K
    const props = propsFor(s)
    // 门：开门三帧盖在底图的门上（底沿对齐门框）。
    if (f.doorFrame > 0) {
      const p = propOf('door.open', f.doorFrame - 1)
      if (p) this.blit(ctx, props, p, doorRect.x, doorRect.y + doorRect.h - p.h, K)
    }
    this.cards(ctx, f)
    this.papers(ctx, props, f)
    this.desk(ctx, props, f, s)

    // 排序层：桌位单元（键 = 桌面线 y）、走动的人（键 = 脚底 y）、主持桌单元；键相等时人先画。
    type Item = { sortY: number; walker: boolean; run: () => void }
    const items: Item[] = []
    const seated = new Map<number, DrawActor>()
    for (const a of f.actors) if (a.seat !== undefined) seated.set(a.seat, a)
    f.layout.seats.forEach((seat, i) => {
      items.push({ sortY: seat.y, walker: false, run: () => this.drawSeatUnit(ctx, s, props, f.layout, i, seated.get(i)) })
    })
    for (const a of f.actors) if (a.seat === undefined) items.push({ sortY: a.sortY, walker: true, run: () => this.actor(ctx, s, a) })
    items.push({
      sortY: hostDesk.y + hostDesk.h,
      walker: false,
      run: () => {
        if (f.host) this.actor(ctx, s, f.host, hostDesk.y)
        if (f.host) for (const p of placements) this.part(ctx, props, p.part, p.x, p.y, 0)
      },
    })
    items.sort((a, b) => a.sortY - b.sortY || Number(b.walker) - Number(a.walker))
    for (const it of items) it.run()
    // 下段前景件（你的工位台灯头、花瓶）：排在各排之后，随 dy 下移。
    const fgBoxes: Rect[] = []
    for (const item of bandFg) {
      const r = bandFgRects[s.theme][item.part]
      if (!r) continue
      this.blit(ctx, s.bandFg, r, item.x, item.y + f.layout.dy, K)
      fgBoxes.push({ x: item.x, y: item.y + f.layout.dy, w: r.w, h: r.h })
    }
    // 工牌、名牌不被前景件压住：和台灯、花瓶相交的那几位，在前景件之上补画一次。
    for (const [seat, a] of seated) {
      const tags = tagRects(f.layout, seat)
      if (a.tag && fgBoxes.some((b) => intersects(b, tags.badge) || intersects(b, tags.name))) this.drawTag(ctx, s.theme, tags, a.tag)
    }
    for (const a of [...f.actors, ...(f.host ? [f.host] : [])]) if (a.mark) this.mark(ctx, s, a.mark)
    for (const fly of f.fly) this.part(ctx, props, fly.part, fly.x, fly.y, fly.frame)
    for (const r of f.ripples) this.mark(ctx, s, { row: 'ripple', frame: r.frame, x: r.x - 12, y: r.y - 12 })
  }

  /**
   * 一张桌的单元：桌位块 →（有人时）人的桌面线以上 → 按遮挡多边形重画桌位块（桌前沿）→ 接触行（桌面线以下 depth 行）→ 桌面配件（被动作代替的除外）→ 前景屏。
   * 空座只画桌位块（椅子推在桌下、台灯照常亮、桌面不摆配件）。工牌、名牌所在的那块（desktopUnderlays）画布上不画配件与前景屏。
   */
  private drawSeatUnit(ctx: Ctx, s: Sprites, props: Drawable, layout: Layout, seat: number, a: DrawActor | undefined): void {
    const K = this.K
    const rects = seatRects(layout, seat)
    const unit = podRects[s.theme][layout.seats[seat]!.pod]?.unit
    if (unit) this.blit(ctx, s.pods, unit, rects.pod.x, rects.pod.y, K)
    if (!a) return
    const row = rowOf(a.char, a.row)
    const sheet = a.gray ? grayCharSheet(s, a.char, a.variant) : charSheetFor(s, a.char, a.variant)
    const st = row && stepOf(row, a.frame)
    if (!row || !sheet || !st) return
    const desk = rects.desk
    const top = a.y + st.dy
    const x = a.x + st.dx
    const above = Math.max(0, Math.min(st.rect.h, desk.y - top))
    const depth = row.deskContact?.depth ?? 0
    // 1. 桌面线以上。
    if (above > 0) this.blitRows(ctx, sheet, st.rect, 0, above, x, top, st.flip)
    // 2. 桌前沿：遮挡多边形内重画桌位块。
    if (unit) {
      for (const poly of occludersOf(layout, seat)) {
        ctx.save()
        this.path(ctx, poly)
        ctx.clip()
        this.blit(ctx, s.pods, unit, rects.pod.x, rects.pod.y, K)
        ctx.restore()
      }
    }
    // 3. 接触行：桌面线以下 depth 行。
    const below = Math.max(0, Math.min(st.rect.h - above, desk.y + depth - Math.max(top, desk.y)))
    if (below > 0) this.blitRows(ctx, sheet, st.rect, above, below, x, top + above, st.flip)
    // 4–5. 配件与前景屏；只让出工牌、名牌实际所在的那两块（在桌前沿上，不压桌面）。
    const tags = tagRects(layout, seat)
    ctx.save()
    ctx.beginPath()
    ctx.rect(0, 0, this.canvas.width, this.canvas.height)
    for (const u of deskCutouts(layout, seat)) ctx.rect(u.x * K, u.y * K, u.w * K, u.h * K)
    ctx.clip('evenodd')
    const replaces = new Set(row.deskContact?.replaces ?? [])
    for (const p of deskSetOf(layout, seat)) if (!replaces.has(p.part)) this.part(ctx, props, p.part, p.x, p.y, p.frame)
    const fg = row.deskContact?.foreground
    if (fg) this.part(ctx, props, fg.part, desk.x + fg.x, desk.y + fg.y, fg.frame)
    ctx.restore()
    // 6. 桌前沿上的工牌与名牌。
    if (a.tag) this.drawTag(ctx, s.theme, tags, a.tag)
  }

  /** 工牌：白底框里放厂商图标；名牌：浅底框里写名字，放不下时截断加省略号。 */
  private drawTag(ctx: Ctx, theme: Theme, r: { badge: Rect; name: Rect }, tag: { name: string; icon?: string }): void {
    const K = this.K
    const color = (k: string) => domColors[k]![theme]
    const plate = (b: Rect, fill: string) => {
      ctx.fillStyle = color('badgeEdge')
      ctx.fillRect(b.x * K, b.y * K, b.w * K, b.h * K)
      ctx.fillStyle = fill
      ctx.fillRect((b.x + 1) * K, (b.y + 1) * K, (b.w - 2) * K, (b.h - 2) * K)
    }
    // 没有这家的官方图标就不画工牌，名牌往左占满（不用通用图标顶替）。
    if (tag.icon) {
      plate(r.badge, color('badge'))
      const icon = this.icon(tag.icon)
      if (icon) {
        const h = r.badge.h - 4
        const w = Math.round((h * icon.naturalWidth) / Math.max(1, icon.naturalHeight))
        ctx.imageSmoothingEnabled = true
        ctx.drawImage(icon, (r.badge.x + (r.badge.w - w) / 2) * K, (r.badge.y + 2) * K, w * K, h * K)
        ctx.imageSmoothingEnabled = false
      }
    } else r = { ...r, name: { ...r.name, x: r.badge.x, w: r.name.x + r.name.w - r.badge.x } }
    plate(r.name, color('pill'))
    ctx.font = `${10 * K}px ${this.font}`
    ctx.textBaseline = 'middle'
    ctx.fillStyle = color('pillText')
    const max = (r.name.w - 6) * K
    let text = tag.name
    if (ctx.measureText(text).width > max) {
      while (text.length > 1 && ctx.measureText(`${text}…`).width > max) text = text.slice(0, -1)
      text = `${text}…`
    }
    ctx.textAlign = 'center'
    ctx.fillText(text, (r.name.x + r.name.w / 2) * K, (r.name.y + r.name.h / 2 + 0.5) * K, max)
    ctx.textAlign = 'start'
  }

  /** 厂商图标：第一次用到时加载，加载好后通知外面重画一帧。 */
  private icon(src: string): HTMLImageElement | null {
    const hit = this.icons.get(src)
    if (hit) return hit.complete && hit.naturalWidth > 0 ? hit : null
    if (typeof Image !== 'function') return null
    const img = new Image()
    img.onload = () => this.onAsset?.()
    img.src = src
    this.icons.set(src, img)
    return null
  }

  /** 目标板上那张整块的便签纸：外描边 1 + 纸框 2（四角各缺 1 像素成圆角）+ 纸面，顶上两枚图钉。 */
  private boardSheet(ctx: Ctx, theme: Theme): void {
    const K = this.K
    const { x, y, w, h } = boardPaper
    const fill = (c: string, r: Rect) => { ctx.fillStyle = c; ctx.fillRect(r.x * K, r.y * K, r.w * K, r.h * K) }
    const ring = (c: string, d: number) => { fill(c, { x: x + d + 1, y: y + d, w: w - 2 * d - 2, h: h - 2 * d }); fill(c, { x: x + d, y: y + d + 1, w: w - 2 * d, h: h - 2 * d - 2 }) }
    ring(palette.outline.light, 0)
    ring(domColors.noteEdge![theme], 1)
    ring(domColors.notePaper![theme], 3)
    for (const px of [x + 14, x + w - 17]) { fill(palette.outline.light, { x: px, y: y + 2, w: 3, h: 3 }); fill(domColors.noteEdge![theme], { x: px + 1, y: y + 3, w: 1, h: 1 }) }
  }

  private cards(ctx: Ctx, f: FrameModel): void {
    const K = this.K
    this.boardSheet(ctx, f.theme)
    const edge = palette.outline.light
    const paper = domColors.notePaper![f.theme]
    const fill = progressColor[f.theme]
    const cells = f.cards.length + (f.moreCards ? 2 : 0)
    const box = (r: Rect, inner: string | null, ratio: number) => {
      ctx.fillStyle = edge
      ctx.fillRect(r.x * K, r.y * K, r.w * K, r.h * K)
      ctx.fillStyle = paper
      ctx.fillRect((r.x + 1) * K, (r.y + 1) * K, (r.w - 2) * K, (r.h - 2) * K)
      if (!inner || ratio <= 0) return
      const h = Math.max(1, Math.round((r.h - 2) * ratio))
      ctx.fillStyle = inner
      ctx.fillRect((r.x + 1) * K, (r.y + r.h - 1 - h) * K, (r.w - 2) * K, h * K)
    }
    // 进行中按进度从下往上填进度色；达成后满色。填充是唯一的非精灵绘制：用色板实色画整数矩形。
    for (let i = 0; i < Math.min(cells, CRIT_MAX); i++) {
      const isMore = f.moreCards > 0 && i >= f.cards.length
      if (isMore && i > f.cards.length) continue // 「+N」占两格：第二格由第一格一起画
      const r = criteriaCell(i)
      const y = r.y - (f.popCard === i ? 1 : 0)
      if (isMore) {
        box({ ...r, y, w: r.w * 2 + 2 }, null, 0)
        continue
      }
      const c = f.cards[i]!
      box({ ...r, y }, fill, c.state === 'met' ? 1 : c.state === 'active' ? (c.progress ?? 0) / 100 : 0)
    }
  }

  private papers(ctx: Ctx, props: Drawable, f: FrameModel): void {
    const list = f.deliveries.slice(-PAPER_MAX)
    list.forEach((d, n) => {
      const r = paperSlot(n, f.layout)
      const part = d.state === 'host_passed' ? 'paper.passed' : d.state === 'host_returned' ? 'paper.returned' : d.state === 'shown_to_user' ? 'paper.bookmark' : 'paper.plain'
      const top = n === list.length - 1 && f.popPaper ? 1 : 0
      this.part(ctx, props, part, r.x, r.y - top, 0)
    })
    if (f.stamp && list.length) {
      const r = paperSlot(list.length - 1, f.layout)
      this.part(ctx, props, f.stamp.part, r.x, r.y, 0)
    }
  }

  /** 你的桌面：有事等你决定时，桌垫上立着条件卡（与桌上摆件同一接触行）；只有页面要看时放一张页面卡。 */
  private desk(ctx: Ctx, props: Drawable, f: FrameModel, s: Sprites): void {
    const card = criteriaCardRect(f.layout)
    if (f.notes > 0 && s.ui) this.blit(ctx, s.ui, sceneUI[s.theme].criteriaCard.frame, card.x, card.y, this.K)
    else if (f.pages > 0) {
      const p = propOf('pageCard')
      if (p) this.part(ctx, props, 'pageCard', card.x + Math.floor((card.w - p.w) / 2), card.contactY - p.h, 0)
    }
  }

  /** 走动的人与主持：整格画（主持只画到桌面线 clipY 以上）。 */
  private actor(ctx: Ctx, s: Sprites, a: DrawActor, clipY?: number): void {
    const sheet = a.gray ? grayCharSheet(s, a.char, a.variant) : charSheetFor(s, a.char, a.variant)
    const row = rowOf(a.char, a.row)
    const st = row && stepOf(row, a.frame)
    if (!sheet || !st) return
    const top = a.y + st.dy
    const rows = clipY === undefined ? st.rect.h : Math.max(0, Math.min(st.rect.h, clipY - top))
    if (rows <= 0) return
    if (a.clip) {
      const K = this.K
      ctx.save()
      ctx.beginPath()
      ctx.rect(a.clip.x * K, a.clip.y * K, a.clip.w * K, a.clip.h * K)
      ctx.clip()
    }
    this.blitRows(ctx, sheet, st.rect, 0, rows, a.x + st.dx, top, a.flip !== st.flip)
    if (a.clip) ctx.restore()
  }

  private mark(ctx: Ctx, s: Sprites, m: { row: string; frame: number; x: number; y: number }): void {
    const row = markRow(m.row)
    const st = row && stepOf(row, m.frame)
    if (!st) return
    this.blit(ctx, s.marks, st.rect, m.x + st.dx, m.y + st.dy, this.K)
  }

  /** 道具图集里的一个件（第 frame 帧）。 */
  private part(ctx: Ctx, img: Drawable, key: string, x: number, y: number, frame: number): void {
    const p = propOf(key, frame)
    if (p) this.blit(ctx, img, p, x, y, this.K)
  }

  private path(ctx: Ctx, poly: Point[]): void {
    const K = this.K
    ctx.beginPath()
    poly.forEach((p, i) => (i ? ctx.lineTo(p.x * K, p.y * K) : ctx.moveTo(p.x * K, p.y * K)))
    ctx.closePath()
  }

  /** 帧矩形里第 from 行起的 rows 行，画到 (dx, dy)。 */
  private blitRows(ctx: Ctx, img: Drawable, r: Rect, from: number, rows: number, dx: number, dy: number, flip: boolean): void {
    this.blit(ctx, img, { x: r.x, y: r.y + from, w: r.w, h: rows }, dx, dy, this.K, flip)
  }

  private blit(ctx: Ctx, img: Drawable, r: Rect, dx: number, dy: number, K: number, flip = false): void {
    const src = img as CanvasImageSource
    if (!flip) {
      ctx.drawImage(src, r.x, r.y, r.w, r.h, Math.round(dx) * K, Math.round(dy) * K, r.w * K, r.h * K)
      return
    }
    ctx.save()
    ctx.translate((Math.round(dx) + r.w) * K, Math.round(dy) * K)
    ctx.scale(-1, 1)
    ctx.drawImage(src, r.x, r.y, r.w, r.h, 0, 0, r.w * K, r.h * K)
    ctx.restore()
  }
}
