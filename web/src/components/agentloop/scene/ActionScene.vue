<script setup lang="ts">
// 行动概览的办公室场景：画布画像素舞台，上面盖一层 DOM 覆盖层——文字、工牌、计数、可点的热区都在 DOM 里，
// 读屏、键盘、最小字号和测试断言都靠它们；画布只画图形。点击先有反应（≤0.7 秒），再出浮层 / 弹框；提示一律不占位。
// 舞台铺满容器宽（到上限为止），容器宽不足舞台宽时换成紧凑列表，两者读同一份快照；画布内按整数倍最近邻放大、关闭平滑，像素不糊。
import { computed, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import type { DossierView } from '../../../api/actionDossier'
import { getMemberEvents } from '../../../api/memberEvents'
import { agentDisplayOf, officialAgentIconOf, setAgentLooks } from '../../../util/agentDisplay'
import { fetchSupportedAgents } from '../../../api/supportedAgents'
import { agentModelLabel } from '../../../util/modelLabel'
import { useTaskWaiting } from '../../../composables/useWaitingCount'
import { useActionConcurrency } from '../../../composables/useActionConcurrency'
import { useThemeStore } from '../../../stores/theme'
import type { WorkGroup } from '../../../stores/agentWork'
import { t, type MessageKey } from '../../../i18n'
import MemberAlertsRow from '../MemberAlertsRow.vue'
import AnchoredPopover from '../../AnchoredPopover.vue'
import SceneCompact from './SceneCompact.vue'
import SceneDeliveriesDialog from './SceneDeliveriesDialog.vue'
import SceneGoalDialog from './SceneGoalDialog.vue'
import SceneLeftDialog from './SceneLeftDialog.vue'
import { officeSceneOf, sceneChanges, type OfficeScene, type SceneMember } from './sceneModel'
import { sayOf, type SceneStatus } from './scenePersona'
import {
  activePlays, bellPlay, buildFrame, memberPoses, playLabel, playsFor, popPlay, REACT_MS, reactPlay, ripplePlay, type Play,
} from './sceneDirector'
import {
  anchoredStyle, bandRect, bandStyle, boardRect, critArea, criteriaCell, type Anchored, emptyHintRect, goalTextRect, hiddenAt, hooksRect, hostBadge, hostBubble, hostDesk, hostSprite,
  layoutFor, seatRects, stage, STAGE_W, rectStyle, type Rect, reminderRect, tagRects, waitPagesSign, waitSign,
} from './sceneLayout'
import { SceneRenderer } from './sceneCanvas'
import { bubbleFrameUrl, loadSprites, ROOM_SIDE_URLS, roomSideAtlasSize, roomSides, SCENE_UI_URLS, sceneCssVars, sceneUI, stageScale, type Sprites } from './sceneSprites'
import './scene.css'

const props = defineProps<{ dossier: DossierView; group?: WorkGroup }>()
const emit = defineEmits<{ openSession: [sessionId: string]; openGoal: []; openDoc: [path: string]; openDecisions: []; changed: [] }>()

const themeStore = useThemeStore()
const theme = computed(() => (themeStore.resolved === 'dark' ? 'dark' : 'light'))
const taskId = computed(() => props.dossier.action.id)
const waiting = useTaskWaiting(taskId)
// 并发上限与页头徽标读同一份；首帧最多等 1.2 秒（显示骨架），读不到按新建默认排，之后读到再按规则增删末尾空桌。
const concurrency = useActionConcurrency(() => taskId.value)

// ── 环境：容器宽、设备像素比、减少动态效果、页面与舞台可见 ───────────────────

const root = ref<HTMLElement>()
const box = ref({ width: 0, height: 0, dpr: typeof window === 'undefined' ? 1 : window.devicePixelRatio || 1 })
const measured = ref(false)
const reduced = ref(false)
// 整张放进概览的可用区域（容器宽 × 页头以下到视口底）：按宽和高取较小的缩放；低于可读下限时停在下限、改为拖动。
const sc = computed(() => stageScale(box.value.width, box.value.dpr, STAGE_W, { height: box.value.height, stageH: layout.value.height }))
const compact = computed(() => sc.value.compact)
const s = computed(() => sc.value.s)
let inView = true
let visible = typeof document === 'undefined' ? true : !document.hidden
let awayAt = 0
let pending: OfficeScene | null = null
let ro: ResizeObserver | undefined
let io: IntersectionObserver | undefined
let dprQuery: MediaQueryList | undefined
let motionQuery: MediaQueryList | undefined

function readSize(w?: number, h?: number) {
  const width = w ?? root.value?.clientWidth ?? 0
  const height = h ?? root.value?.clientHeight ?? 0
  if (width !== box.value.width || height !== box.value.height) box.value = { ...box.value, width, height }
  measured.value = true
}
function watchDpr() {
  dprQuery?.removeEventListener?.('change', onDprChange)
  if (typeof matchMedia !== 'function') return
  dprQuery = matchMedia(`(resolution: ${box.value.dpr}dppx)`)
  dprQuery.addEventListener?.('change', onDprChange)
}
function onDprChange() {
  // 窗口拖到另一块屏：即使容器宽不变，也重算缩放与 DOM 里的像素图倍数。
  box.value = { ...box.value, dpr: window.devicePixelRatio || 1 }
  watchDpr()
}
function onMotion() {
  reduced.value = !!motionQuery?.matches
  if (reduced.value) plays.value = []
  render()
}

// ── 场景快照与动作 ─────────────────────────────────────────────────────────

const input = () => ({ dossier: props.dossier, group: props.group, waiting: waiting.value, maxConcurrent: concurrency.value.value })
let current: OfficeScene = officeSceneOf(input())
const scene = shallowRef<OfficeScene>(current)
const started = ref(false)
const layout = computed(() => layoutFor(scene.value.deskCount))
const plays = shallowRef<Play[]>([])
const now = ref(Date.now())
const t0 = Date.now()

function apply(next: OfficeScene, silent: boolean) {
  const prev = current
  current = next
  scene.value = next
  if (silent || reduced.value) return
  const changes = sceneChanges(prev, next)
  if (changes.length) {
    const active = activePlays(plays.value, Date.now())
    plays.value = [...active, ...playsFor(changes, prev, next, Date.now(), active)]
    kick()
  }
}

// 页面一直可见时，安静多久之后的变化都照常播；页面不可见或舞台不在视口累计超过 60 秒后回来，直接落到新状态、不补播。
const AWAY_SILENT_MS = 60_000
watch(
  () => officeSceneOf(input(), current),
  (next) => {
    if (!started.value) return
    if (!visible || !inView) {
      pending = next
      return
    }
    apply(next, false)
  },
)
function setAway(away: boolean) {
  if (away) {
    if (!awayAt) awayAt = Date.now()
    return
  }
  if (!awayAt) return
  const silent = Date.now() - awayAt > AWAY_SILENT_MS
  awayAt = 0
  if (pending) {
    const next = pending
    pending = null
    apply(next, silent)
  }
  kick()
}
// 首帧：本次使用中第一次打开这条行动时等上限读到（最多 1.2 秒）；之后按行动缓存，直接画。
watch(
  taskId,
  async (id) => {
    started.value = false
    await concurrency.ready()
    if (id !== taskId.value) return
    current = officeSceneOf(input())
    scene.value = current
    plays.value = []
    started.value = true
    kick()
  },
  { immediate: true },
)

function onVisibility() {
  visible = !document.hidden
  setAway(!visible || !inView)
}

// ── 素材与画布 ─────────────────────────────────────────────────────────────

const canvas = ref<HTMLCanvasElement>()
const sprites = shallowRef<Sprites | null>(null)
let renderer: SceneRenderer | null = null
let rendererEl: HTMLCanvasElement | null = null
const hidden = ref<ReadonlySet<string>>(new Set())
let loadSeq = 0

watch(
  theme,
  async (th) => {
    const seq = ++loadSeq
    try {
      const loaded = await loadSprites(th)
      if (seq === loadSeq) {
        sprites.value = loaded
        render()
      }
    } catch {
      if (seq === loadSeq) sprites.value = null
    }
  },
  { immediate: true },
)
watch(
  () => [canvas.value, sc.value.K, sc.value.s, layout.value.height] as const,
  ([el, K, scale, height]) => {
    if (!el || compact.value) {
      renderer = null
      rendererEl = null
      return
    }
    if (!renderer || rendererEl !== el) {
      renderer = new SceneRenderer(el)
      renderer.onAsset = () => render()
      rendererEl = el
    }
    renderer.resize(K, scale, height)
    render()
  },
  { flush: 'post' },
)

// DOM 件的逻辑矩形与所属单元的键（墙上的件为 0）：走动的人挡住时该件临时 visibility:hidden（位置与尺寸不变）。
// 成员的工牌、名牌画在画布的桌位单元里，由画的先后自然遮挡，不在这里。
function domRects(): Record<string, Rect & { key: number }> {
  return { door: { ...stage.doorSign, key: 0 }, left: { ...stage.leftCount, key: 0 }, board: { ...goalTextRect, key: 0 } }
}

function render() {
  const sp = sprites.value
  const frameNow = Date.now()
  const built = buildFrame({ scene: scene.value, theme: theme.value, now: frameNow, t0, reduced: reduced.value, plays: plays.value })
  const next = built.walkers.length ? hiddenAt(built.walkers, domRects()) : new Set<string>()
  const same = next.size === hidden.value.size && [...next].every((id) => hidden.value.has(id))
  if (!same) hidden.value = next
  if (!sp || !renderer?.ready || compact.value || !started.value) return
  renderer.draw(sp, built.frame)
}

// 只在「在视口、页面可见、有循环或有在播动作」时跑 requestAnimationFrame，节流到 30 fps；减少动态效果时只在变化时画一帧。
let raf = 0
let last = 0
function running(): boolean {
  return visible && inView && !compact.value && !reduced.value && started.value && !!renderer?.ready
}
function kick() {
  if (raf || typeof requestAnimationFrame !== 'function') return
  if (!running()) {
    render()
    return
  }
  raf = requestAnimationFrame(frame)
}
function frame(ts: number) {
  raf = 0
  if (!running()) return
  if (ts - last >= 33) {
    last = ts
    render()
  }
  raf = requestAnimationFrame(frame)
}

let clock: ReturnType<typeof setInterval> | undefined

// ── 覆盖层数据 ─────────────────────────────────────────────────────────────

const poses = computed(() => memberPoses(scene.value, now.value, reduced.value))
const poseOf = (key: string) => poses.value.find((p) => p.key === key)
const seated = computed(() =>
  scene.value.seats.map((key, seat) => {
    const m = scene.value.members.find((x) => x.key === key)
    return m ? { m, seat, pose: poseOf(m.key) } : null
  }).filter((x): x is { m: SceneMember; seat: number; pose: ReturnType<typeof poseOf> } => !!x),
)
const overflowMembers = computed(() => scene.value.overflow.map((k) => scene.value.members.find((m) => m.key === k)).filter((m): m is SceneMember => !!m))
const overflowWaiting = computed(() => overflowMembers.value.filter((m) => m.status === 'waiting').length)
const wait = computed(() => waiting.value)
const hostSession = computed(() => (scene.value.host.sessionId ? props.group?.sessions.find((x) => x.id === scene.value.host.sessionId) : undefined))
const hostVendor = computed(() => hostSession.value?.vendor ?? '')
const stoppedCount = ref(0)
const openable = computed(() => new Set(props.group?.sessions.map((x) => x.id) ?? []))

watch(
  taskId,
  async (id) => {
    stoppedCount.value = 0
    try {
      const page = await getMemberEvents(id, { limit: 40 })
      stoppedCount.value = Math.min(3, page.events.filter((e) => e.kind === 'session.stalled_by_model').length)
    } catch {
      stoppedCount.value = 0
    }
  },
  { immediate: true },
)

const k = (key: string, p?: Record<string, string | number>) => t(`actionCodename.scene.${key}` as MessageKey, p)
const statusText = (st: SceneStatus) => k(`status.${st}`)
const labelOf = (m: SceneMember) => `${m.name} · ${statusText(m.status)}`
const whoOf = (m: SceneMember) => [agentDisplayOf(m.agent) ?? m.agent, agentModelLabel(m.model, m.effort)].filter(Boolean).join(' · ')
const summary = computed(() => k('summary', { running: scene.value.running, waiting: wait.value.count, deliveries: scene.value.deliveries.length }))
const goalText = computed(() => (scene.value.goal.brief ? scene.value.goal.brief : k('goal.none')))
const overflowText = computed(() => {
  const n = overflowMembers.value.length
  const q = overflowWaiting.value
  if (!q) return k('overflow', { n })
  return k(s.value < 2 ? 'overflowWaitingShort' : 'overflowWaiting', { n, k: q })
})

// 读屏摘要只在计数变化时播报。
const announce = ref('')
watch(summary, (text) => { announce.value = text }, { immediate: true })

const stageStyle = computed(() => {
  const w = STAGE_W * s.value
  const d = box.value.dpr
  const left = Math.floor(Math.max(0, (box.value.width - w) / 2) * d) / d
  const moved = sc.value.pan ? { transform: `translate(${Math.round(pan.value.x * d) / d}px, ${Math.round(pan.value.y * d) / d}px)` } : {}
  return { width: `${w}px`, height: `${layout.value.height * s.value}px`, marginLeft: `${left}px`, ...moved }
})

// ── 拖动平移：整张放不下时在舞台里按住拖动（鼠标 / 触摸），不出滚动条、不接管滚轮；移动不超过 4px 仍算点击 ──
const pan = ref({ x: 0, y: 0 })
const dragging = ref(false)
const clampPan = (p: { x: number; y: number }) => ({
  x: Math.min(0, Math.max(Math.min(0, box.value.width - STAGE_W * s.value), p.x)),
  y: Math.min(0, Math.max(Math.min(0, box.value.height - layout.value.height * s.value), p.y)),
})
// 默认视野：主持（放得下连人带桌，否则只算桌）与你的工位上下居中放进视野；还放不下时两头各让一点。
function homeView() {
  if (!sc.value.pan) {
    pan.value = { x: 0, y: 0 }
    return
  }
  const you = bandRect(stage.you.desk, layout.value)
  const bottom = (you.y + you.h) * s.value
  const H = box.value.height
  const top = (bottom - hostSprite.y * s.value <= H ? hostSprite.y : hostDesk.y) * s.value
  pan.value = clampPan({ x: 0, y: H / 2 - (top + bottom) / 2 })
}
// 只在缩放、桌数或容器尺寸真变了时回到默认视野；成员进出、状态刷新不打断拖到的位置。
watch([() => sc.value.pan, () => sc.value.s, () => layout.value.height, () => box.value.width, () => box.value.height], homeView, { immediate: true })
let press: { id: number; x: number; y: number; from: { x: number; y: number } } | null = null
let swallowClick = false
function onPress(e: PointerEvent) {
  swallowClick = false
  if (!sc.value.pan || e.button !== 0) return
  press = { id: e.pointerId, x: e.clientX, y: e.clientY, from: { ...pan.value } }
  window.addEventListener('pointermove', onDrag)
  window.addEventListener('pointerup', onRelease)
  window.addEventListener('pointercancel', onRelease)
}
function onDrag(e: PointerEvent) {
  if (!press || e.pointerId !== press.id) return
  const dx = e.clientX - press.x
  const dy = e.clientY - press.y
  if (!dragging.value) {
    if (Math.hypot(dx, dy) <= 4) return
    dragging.value = true
    closeDetail(false)
  }
  pan.value = clampPan({ x: press.from.x + dx, y: press.from.y + dy })
}
function onRelease(e: PointerEvent) {
  if (!press || e.pointerId !== press.id) return
  swallowClick = dragging.value
  dragging.value = false
  press = null
  window.removeEventListener('pointermove', onDrag)
  window.removeEventListener('pointerup', onRelease)
  window.removeEventListener('pointercancel', onRelease)
}
const rootVars = computed(() => sceneCssVars(theme.value, box.value.dpr))
// 舞台两侧的延展房间：左右各一段（宽取素材），上段、按房间中段数重复的中段、下段，随舞台缩放、随拖动平移，被容器裁到边——宽屏多露、窄屏少露；素材以外才铺同色底。只是布景，不放可点的件。
const sides = computed(() => {
  const set = roomSides[theme.value]
  const url = ROOM_SIDE_URLS[theme.value]
  if (!url) return []
  const px = (n: number) => `${n * s.value}px`
  const atlas = roomSideAtlasSize(theme.value)
  return (['left', 'right'] as const).map((key) => ({
    key,
    // 侧景贴舞台的那一列与房间边缘列是同一列像素，各向舞台内收 1 列压在画布边缘下：非整数缩放时两个图层各自取样，交界处才不会透出底色成一道竖线。
    style: { left: px(key === 'left' ? 1 - set[key].top.w : STAGE_W - 1), width: px(set[key].top.w) },
    parts: (['top', ...Array<'mid'>(layout.value.mid).fill('mid'), 'bottom'] as const).map((part) => {
      const r = set[key][part]
      return { height: px(r.h), backgroundImage: `url(${url})`, backgroundSize: `${px(atlas.width)} ${px(atlas.height)}`, backgroundPosition: `${px(-r.x)} ${px(-r.y)}` }
    }),
  }))
})
const place = (a: Anchored) => anchoredStyle(a, s.value, layout.value.height)
const band = (a: Anchored) => bandStyle(a, layout.value, s.value)
const seatBox = (seat: number) => seatRects(layout.value, seat)
const box2 = (r: Rect) => rectStyle(r, s.value)
const hotRect = (seat: number): Rect => {
  const r = seatBox(seat)
  return { x: r.origin.x, y: r.sprite.y, w: r.desk.w, h: r.desk.y + r.desk.h - r.sprite.y }
}
const hide = (id: string) => (hidden.value.has(id) ? { visibility: 'hidden' as const } : {})
// 主持桌上的智能体图标：和成员工牌一样大，居中放在原来工牌的位置；没有这家的官方图标就不放。
const hostIcon = computed(() => officialAgentIconOf(hostVendor.value))
const hostTag = computed((): Rect => {
  const b = tagRects(layout.value, 0).badge
  return { x: hostBadge.x + Math.round((hostBadge.w - b.w) / 2), y: hostBadge.y + Math.round((hostBadge.h - b.h) / 2), w: b.w, h: b.h }
})
// 「+N」卡占两格，紧接在最后一张条件卡后面（与画布上画的那块同位）。
const moreCell = computed(() => rectStyle({ ...criteriaCell(scene.value.goal.cards.length), w: stage.crit.cellW * 2 + stage.crit.gap }, s.value))

// ── 点击：先有反应，再出浮层 / 弹框 ─────────────────────────────────────────

type DetailKind = 'member' | 'host' | 'desk' | 'overflow' | 'alerts' | 'goal' | 'deliveries' | 'left'
interface Detail {
  kind: DetailKind
  key?: string
  trigger: HTMLElement | null
}
const detail = ref<Detail | null>(null)
const reacting = ref<ReadonlySet<string>>(new Set())
const bubble = ref<{ key: string; text: string } | null>(null)
const clicks = new Map<string, number>()
const timers = new Set<ReturnType<typeof setTimeout>>()
const later = (fn: () => void, ms: number) => {
  const id = setTimeout(() => { timers.delete(id); fn() }, ms)
  timers.add(id)
}

function push(...p: Play[]) {
  plays.value = [...activePlays(plays.value, Date.now()), ...p]
  kick()
}
function openDetail(kind: DetailKind, trigger: HTMLElement | null, key?: string) {
  detail.value = { kind, key, trigger }
}
function closeDetail(restore = true) {
  const d = detail.value
  detail.value = null
  if (restore) d?.trigger?.focus?.()
}
function react(id: string) {
  reacting.value = new Set([...reacting.value, id])
  later(() => {
    const n = new Set(reacting.value)
    n.delete(id)
    reacting.value = n
  }, reduced.value ? 1800 : 700)
}
function say(key: string, status: SceneStatus, sessionId: string) {
  const n = (clicks.get(key) ?? 0) + 1
  clicks.set(key, n)
  const picked = sayOf(status, sessionId, n)
  bubble.value = { key, text: k(`say.${picked.status}.${picked.index}`) }
  later(() => { if (bubble.value?.key === key) bubble.value = null }, 1800)
}
function hotCenter(r: Rect): { x: number; y: number } {
  return { x: r.x + r.w / 2, y: r.y + r.h / 2 }
}

function activate(kind: DetailKind, ev: Event, m?: SceneMember) {
  // 拖完松手那一下不当点击（不开成员、交付等浮层）。
  if (swallowClick) return void (swallowClick = false)
  const trigger = ev.currentTarget as HTMLElement | null
  const at = Date.now()
  const delay = reduced.value ? 0 : REACT_MS
  if (kind === 'member' && m) {
    react(m.key)
    say(m.key, m.status, m.sessionId)
    push(reactPlay(m.key, at, reduced.value))
  } else if (kind === 'host') {
    react('host')
    if (scene.value.host.status) say('host', scene.value.host.status, scene.value.host.sessionId)
    push(reactPlay('host', at, reduced.value))
  } else if (kind === 'desk') {
    react('desk')
    push(bellPlay(at))
  } else if (kind === 'deliveries') {
    react('deliveries')
    push(popPlay('paper', at))
  } else if (kind === 'goal') {
    react('goal')
    push(ripplePlay(hotCenter(boardRect), at))
  } else if (kind === 'left') {
    react('left')
    push(ripplePlay(hotCenter(hooksRect), at))
  }
  later(() => openDetail(kind, trigger, m?.key), delay)
}

const popOpen = computed(() => !!detail.value && !['goal', 'deliveries', 'left'].includes(detail.value.kind))
// 对话气泡：成员和主持的气泡浮在人头顶上（放不下时落到下面），其余贴着被点的件往下开。
// 落好位以后量一次气泡在被点的东西哪一侧、尾巴横向该在哪，尾巴就指着那个人 / 件。
const popPlacement = computed(() => (detail.value?.kind === 'member' || detail.value?.kind === 'host' ? 'top-start' : 'bottom-start'))
const tail = ref<{ side: 'up' | 'down'; x: number } | null>(null)
// 气泡用素材的九宫格纸面与四向尾巴（昼夜各一套）；素材还没解出来时先用样式画同样的气泡。
const bubbleFrame = ref<string | null>(null)
watch(theme, (t) => void bubbleFrameUrl(t).then((u) => { if (t === theme.value) bubbleFrame.value = u }), { immediate: true })
const popVars = computed(() => ({
  ...rootVars.value,
  '--tail-x': tail.value ? `${tail.value.x}px` : undefined,
  '--bubble': bubbleFrame.value ? `url(${bubbleFrame.value})` : undefined,
  '--ui-atlas': SCENE_UI_URLS[theme.value] ? `url(${SCENE_UI_URLS[theme.value]})` : undefined,
  '--bubble-text': sceneUI[theme.value].bubble.text,
}))
function aimTail(): boolean {
  const pop = document.querySelector<HTMLElement>('[data-testid="scene-pop"]')
  const at = detail.value?.trigger
  if (!pop || !at || !pop.classList.contains('placed')) return false
  const p = pop.getBoundingClientRect()
  const r = at.getBoundingClientRect()
  tail.value = { side: p.bottom <= r.top + 1 ? 'down' : 'up', x: Math.round(Math.min(p.width - 20, Math.max(20, r.left + r.width / 2 - p.left))) }
  return true
}
watch([popOpen, () => detail.value?.trigger], ([open]) => {
  tail.value = null
  if (!open || typeof requestAnimationFrame !== 'function') return
  let tries = 0
  const step = () => { if (!aimTail() && ++tries < 8) requestAnimationFrame(step) }
  requestAnimationFrame(step)
}, { flush: 'post' })
const popLabel = computed(() => (detail.value ? k(`pop.${detail.value.kind}`) : ''))
const detailMember = computed(() => (detail.value?.kind === 'member' ? scene.value.members.find((m) => m.key === detail.value?.key) : undefined))
const laneOf = (m: SceneMember) => props.dossier.lanes.find((l) => l.laneKey === m.laneKey)
const deliveriesOf = (m: SceneMember) => scene.value.deliveries.filter((d) => d.laneKey === m.laneKey).length
const reportOf = (m: SceneMember) => laneOf(m)?.reportDoc?.trim() ?? ''
function decide() {
  closeDetail(false)
  emit('openDecisions')
}
function talk(id: string) {
  closeDetail(false)
  emit('openSession', id)
}
function openDocOf(path: string) {
  closeDetail(false)
  emit('openDoc', path)
}
const hostTodoList = computed(() => props.dossier.todos.filter((x) => x.who === 'host' && x.state === 'open').slice(0, 5))

onMounted(() => {
  // 工牌图标按 /agents/supported 的登记表取；单独打开概览时登记表可能还没人拉过。
  void fetchSupportedAgents().then(setAgentLooks).catch(() => {})
  readSize()
  if (typeof ResizeObserver === 'function' && root.value) {
    ro = new ResizeObserver((entries) => readSize(entries[entries.length - 1]?.contentRect.width, entries[entries.length - 1]?.contentRect.height))
    ro.observe(root.value)
  }
  if (typeof IntersectionObserver === 'function' && root.value) {
    io = new IntersectionObserver((entries) => {
      inView = entries[entries.length - 1]?.isIntersecting ?? true
      setAway(!visible || !inView)
    })
    io.observe(root.value)
  }
  watchDpr()
  if (typeof matchMedia === 'function') {
    motionQuery = matchMedia('(prefers-reduced-motion: reduce)')
    reduced.value = !!motionQuery.matches
    motionQuery.addEventListener?.('change', onMotion)
  }
  document.addEventListener('visibilitychange', onVisibility)
  // 1 秒时钟：覆盖层的姿态，与走动遮挡的隐藏集合（拿不到画布时也照常跳）。
  clock = setInterval(() => {
    now.value = Date.now()
    render()
  }, 1000)
  kick()
})
onBeforeUnmount(() => {
  window.removeEventListener('pointermove', onDrag)
  window.removeEventListener('pointerup', onRelease)
  window.removeEventListener('pointercancel', onRelease)
  ro?.disconnect()
  io?.disconnect()
  dprQuery?.removeEventListener?.('change', onDprChange)
  motionQuery?.removeEventListener?.('change', onMotion)
  document.removeEventListener('visibilitychange', onVisibility)
  if (raf) cancelAnimationFrame(raf)
  clearInterval(clock)
  timers.forEach(clearTimeout)
})

defineExpose({ scene })
const playing = computed(() => activePlays(plays.value, now.value).map(playLabel).join(' '))
const rowsAttr = computed(() => layout.value.rows.join(','))
</script>

<template>
  <div ref="root" class="scene-root" :style="{ ...rootVars, '--scene-outer': roomSides[theme].outerFill }" :data-compact="compact ? '1' : '0'" :data-scale="sc.s" :data-k="sc.K" :data-pan="sc.pan ? '1' : undefined" :data-dragging="dragging ? '1' : undefined" :data-plays="playing" :data-desks="started ? layout.desks : undefined" :data-rows="started ? rowsAttr : undefined" data-testid="action-scene">
    <p class="scene-sr" role="status" aria-live="polite">{{ announce }}</p>

    <SceneCompact
      v-if="measured && compact"
      :scene="scene"
      :poses="poses"
      :sprites="sprites"
      :dpr="box.dpr"
      :waiting="wait"
      :stopped="stoppedCount"
      :host-vendor="hostVendor"
      @activate="activate"
      @decide="decide"
    />

    <div v-else-if="measured && !started" class="scene-stage" :style="stageStyle" aria-hidden="true"></div>
    <div v-else-if="measured" class="scene-stage" :style="stageStyle" data-testid="scene-stage" role="group" :aria-label="k('stage')" @pointerdown="onPress">
      <div v-for="side in sides" :key="side.key" class="scene-side" :style="side.style" :data-side="side.key" aria-hidden="true"><i v-for="(p, i) in side.parts" :key="i" :style="p"></i></div>
      <canvas ref="canvas" class="scene-canvas" aria-hidden="true"></canvas>
      <div class="scene-overlay">
        <!-- 键盘顺序：你的工位 → 目标板 → 成员（按座位）→ 溢出牌 → 主持 → 交付区 → 已下班 → 提醒。 -->
        <button type="button" class="scene-hot" :style="box2(bandRect(stage.you.desk, layout))" data-testid="scene-desk" :aria-label="wait.count ? k('desk.count', { n: wait.count }) : k('desk.none')" :data-reacting="reacting.has('desk') ? '1' : undefined" @click="activate('desk', $event)"></button>
        <span class="scene-pill scene-desk-pill" :data-gold="wait.gold ? '1' : undefined" :style="band(waitSign)" data-testid="scene-desk-count">{{ wait.count ? k('desk.count', { n: wait.count }) : k('desk.none') }}</span>
        <span v-if="!wait.gold && wait.views.length" class="scene-pill scene-pill-sub" :style="band(waitPagesSign)">{{ k('desk.pages', { n: wait.views.length }) }}</span>

        <button type="button" class="scene-hot" :style="box2(boardRect)" data-testid="scene-board" :aria-label="k('goal.dialog')" :data-reacting="reacting.has('goal') ? '1' : undefined" @click="activate('goal', $event)"></button>
        <div class="scene-board-text" :style="{ ...box2(goalTextRect), '--bs': Math.min(1, s), ...hide('board') }" data-testid="scene-board-text">
          <b class="scene-board-head"><span>{{ k('goal.label') }}</span><span class="scene-board-met" data-testid="scene-goal-met">{{ k('goal.met', { met: scene.goal.met, total: scene.goal.total }) }}</span></b>
          <p class="scene-board-brief" :data-lines="s >= 1.2 ? 2 : 1">{{ goalText }}</p>
          <i class="scene-board-bar" :style="{ '--p': scene.goal.total ? scene.goal.met / scene.goal.total : 0 }"></i>
        </div>
        <span v-if="!scene.goal.total" class="scene-note" :style="rectStyle(critArea, s)">{{ k('goal.noCriteria') }}</span>
        <span v-if="scene.goal.moreCards" class="scene-more" :style="moreCell" data-testid="scene-more">+{{ scene.goal.moreCards }}</span>

        <span class="scene-pill scene-door-pill" :style="{ ...place(stage.doorSign), ...hide('door') }" data-testid="scene-running">{{ k('door', { n: scene.running }) }}</span>

        <template v-for="x in seated" :key="x.m.key">
          <button
            type="button"
            class="scene-hot scene-member"
            :style="box2(hotRect(x.seat))"
            :aria-label="labelOf(x.m)"
            :data-key="x.m.key"
            :data-lane="x.m.laneKey"
            :data-seat="x.seat"
            :data-status="x.m.status"
            :data-pose="x.pose?.pose.row"
            :data-look="x.pose?.look"
            :data-species="x.pose?.persona.species"
            :data-idle="x.pose?.idle ?? ''"
            :data-say="bubble?.key === x.m.key ? bubble.text : ''"
            :data-reacting="reacting.has(x.m.key) ? '1' : undefined"
            data-testid="scene-member"
            @click="activate('member', $event, x.m)"
          ></button>
          <span v-if="bubble?.key === x.m.key" class="scene-bubble" :style="box2(seatBox(x.seat).bubble)" role="status">{{ bubble.text }}</span>
        </template>
        <p v-if="!scene.members.length" class="scene-empty" :style="rectStyle(emptyHintRect, s)">{{ k('empty') }}</p>

        <button v-if="overflowMembers.length" type="button" class="scene-pill scene-overflow" :data-gold="overflowWaiting ? '1' : undefined" :style="band(stage.overflow)" data-testid="scene-overflow" @click="activate('overflow', $event)">{{ overflowText }}</button>

        <button type="button" class="scene-hot" :style="box2(hostDesk)" data-testid="scene-host" :aria-label="k('host.title')" :data-status="scene.host.status ?? 'none'" :data-reacting="reacting.has('host') ? '1' : undefined" @click="activate('host', $event)"></button>
        <span class="scene-name scene-host-name" :style="box2(stage.host.hostName)">{{ k('host.title') }}</span>
        <span v-if="hostIcon" class="scene-badge scene-tag" :style="box2(hostTag)" data-testid="scene-host-badge"><img :src="hostIcon" alt="" /></span>
        <span v-if="scene.host.todos" class="scene-pill" :style="place(stage.host.todo)" data-testid="scene-host-todos">{{ k('host.todos', { n: scene.host.todos }) }}</span>
        <span v-if="bubble?.key === 'host'" class="scene-bubble" :style="box2(hostBubble)" role="status">{{ bubble.text }}</span>

        <button type="button" class="scene-hot" :style="box2(bandRect(stage.deliveries.delivHot, layout))" data-testid="scene-deliveries" :aria-label="k('deliveries.dialog')" :data-reacting="reacting.has('deliveries') ? '1' : undefined" @click="activate('deliveries', $event)"></button>
        <span class="scene-pill" :style="band(stage.deliveries.delivCount)" data-testid="scene-deliveries-count">{{ k('deliveries.count', { n: scene.deliveries.length }) }}</span>

        <button type="button" class="scene-hot" :style="box2(hooksRect)" data-testid="scene-left" :aria-label="k('left.dialog')" :data-reacting="reacting.has('left') ? '1' : undefined" @click="activate('left', $event)"></button>
        <span class="scene-pill" :style="{ ...place(stage.leftCount), ...hide('left') }" data-testid="scene-left-count">{{ k('left.count', { n: scene.left.length }) }}</span>

        <button type="button" class="scene-hot scene-bell" :style="box2(reminderRect)" data-testid="scene-alerts" :aria-label="k('alerts.title')" @click="activate('alerts', $event)">
          <i class="wb-ico" style="--src: url(/icons/wb/waiting.svg)" aria-hidden="true"></i>
          <b v-if="stoppedCount" class="scene-count" data-testid="scene-alerts-count">{{ stoppedCount }}</b>
        </button>
      </div>
    </div>

    <AnchoredPopover :open="popOpen" :anchor="detail?.trigger ?? null" :placement="popPlacement" :gap="14" :width="296" :label="popLabel" role="dialog" testid="scene-pop" @close="closeDetail()">
    <div v-if="detail && popOpen" class="scene-pop" :style="popVars" :data-art="bubbleFrame ? '1' : undefined" :data-tail="tail?.side" :data-kind="detail.kind" data-testid="scene-pop-body">
      <template v-if="detail.kind === 'member' && detailMember">
        <h3>{{ detailMember.name }}</h3>
        <dl>
          <dt>{{ k('member.state') }}</dt><dd>{{ statusText(detailMember.status) }}</dd>
          <template v-if="whoOf(detailMember)"><dt>{{ k('member.who') }}</dt><dd>{{ whoOf(detailMember) }}</dd></template>
          <template v-if="detailMember.title"><dt>{{ k('member.task') }}</dt><dd>{{ detailMember.title }}</dd></template>
          <template v-if="deliveriesOf(detailMember)"><dt>{{ k('member.deliveries') }}</dt><dd>{{ deliveriesOf(detailMember) }}</dd></template>
        </dl>
        <p v-if="detailMember.status === 'waiting' && detailMember.approvalOnly" class="scene-faint">{{ k('member.approval') }}</p>
        <div class="scene-actions">
          <button v-if="detailMember.status === 'waiting' && !detailMember.approvalOnly" type="button" class="scene-primary" data-autofocus data-testid="scene-pop-decide" @click="decide">{{ k('member.decide') }}</button>
          <button v-if="reportOf(detailMember)" type="button" class="scene-link" data-testid="scene-pop-report" @click="openDocOf(reportOf(detailMember))">{{ t('actionCodename.overview.colReport') }}</button>
          <button v-if="openable.has(detailMember.sessionId)" type="button" class="scene-link" :data-autofocus="detailMember.status !== 'waiting' || detailMember.approvalOnly ? '' : undefined" data-testid="scene-pop-talk" @click="talk(detailMember.sessionId)">{{ k('member.talk') }}</button>
        </div>
      </template>
      <template v-else-if="detail.kind === 'host'">
        <h3>{{ k('host.title') }}</h3>
        <p v-if="!scene.host.present" class="scene-faint">{{ k('host.none') }}</p>
        <section v-if="scene.host.recent.length">
          <h4>{{ k('host.recent') }}</h4>
          <ul><li v-for="e in scene.host.recent" :key="e.id">{{ e.body }}</li></ul>
        </section>
        <section v-if="scene.planned.length">
          <h4>{{ k('host.planned') }}</h4>
          <ul><li v-for="p in scene.planned" :key="p.laneKey">{{ p.laneKey }}<small v-if="p.title"> · {{ p.title }}</small></li></ul>
        </section>
        <section v-if="hostTodoList.length">
          <h4>{{ k('host.todoTitle') }}</h4>
          <ul><li v-for="td in hostTodoList" :key="td.id">{{ td.body }}</li></ul>
        </section>
        <div class="scene-actions">
          <button v-if="scene.host.sessionId && openable.has(scene.host.sessionId)" type="button" class="scene-link" data-autofocus data-testid="scene-pop-talk" @click="talk(scene.host.sessionId)">{{ k('member.talk') }}</button>
        </div>
      </template>
      <template v-else-if="detail.kind === 'desk'">
        <h3>{{ k('desk.title') }}</h3>
        <p>{{ wait.count ? k('desk.count', { n: wait.count }) : k('desk.none') }}</p>
        <p v-if="wait.views.length" class="scene-faint">{{ k('desk.pages', { n: wait.views.length }) }}</p>
        <div class="scene-actions">
          <button v-if="wait.count" type="button" class="scene-primary" data-autofocus data-testid="scene-pop-decide" @click="decide">{{ k('desk.decide') }}</button>
        </div>
      </template>
      <template v-else-if="detail.kind === 'overflow'">
        <h3>{{ k('overflow.title') }}</h3>
        <ul class="scene-roster">
          <li v-for="m in overflowMembers" :key="m.key">
            <button type="button" class="scene-link" :data-status="m.status" @click="openable.has(m.sessionId) ? talk(m.sessionId) : closeDetail()">{{ m.name }} · {{ statusText(m.status) }}</button>
          </li>
        </ul>
      </template>
      <template v-else-if="detail.kind === 'alerts'">
        <h3>{{ k('alerts.title') }}</h3>
        <MemberAlertsRow :task-id="taskId" :writable="dossier.action.state !== 'ended'" />
      </template>
    </div>
    </AnchoredPopover>

    <SceneGoalDialog v-if="detail?.kind === 'goal'" :dossier="dossier" @close="closeDetail()" @open-goal="closeDetail(false); emit('openGoal')" @changed="emit('changed')" />
    <SceneDeliveriesDialog v-else-if="detail?.kind === 'deliveries'" :deliveries="scene.deliveries" @close="closeDetail()" />
    <SceneLeftDialog v-else-if="detail?.kind === 'left'" :members="scene.left" :openable="openable" @close="closeDetail()" @open-session="talk" />
  </div>
</template>
