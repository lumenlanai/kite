<script setup lang="ts">
// 记忆星图画布：「全部记忆」是中心的恒星，区域是行星，记忆是绕着区域公转的卫星。
// 层级不画连线也不画轨道：行星围着恒星、卫星围着所属行星，靠位置与公转本身表达从属。
// 点一颗行星，它移到画面中心、它那一支向外舒展，其余淡出；点空白处收回。
// 只画导览索引（标题 / 用途 / 关键词），不含正文；定位与读取仍走目录路径与条目 id。
import { computed, nextTick, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { LAYOUT_REST_ALPHA, buildMemoryGraph, graphBounds, graphNeighborhood, layoutMemoryGraph, stepMemoryGraph, type GraphNode, type MemoryGraph } from '../api/memoryGraph'
import type { MemoryGuideNode } from '../api/memory'
import { useReducedMotion } from '../composables/useReducedMotion'
import { REGION_TONES_DARK, REGION_TONES_LIGHT } from '../api/memoryPalette'

const props = defineProps<{
  nodes: MemoryGuideNode[]
  selected: string
  checked: string[]
  /** 不匹配当前搜索 / 场景 / 待复核条件的节点 id（会被压暗，不移除）。 */
  dimmed: Set<string>
  keywordLinks: boolean
  rootLabel: string
  label: (value: string) => string
  /** 右侧被浮层遮住的宽度；对焦与看全图时让内容落在露出来的那一块。 */
  insetRight?: number
}>()
const emit = defineEmits<{
  selectRegion: [folder: string]
  pickMemory: [folder: string, id: string]
  hover: [node: GraphNode | null, x: number, y: number]
}>()

const LIGHT = REGION_TONES_LIGHT
const DARK = REGION_TONES_DARK
const MIN_ZOOM = 0.08
// 以桌面宽度看全图时的缩放为基准：窄屏看全图时星体跟着变小，不会挤成一团。
const REFERENCE_K = 0.36
/** 展开时，被点中那一支相对它自己向外舒展的倍数。 */
const EXPAND = 1.75

const host = ref<HTMLDivElement | null>(null)
const canvas = ref<HTMLCanvasElement | null>(null)
const graph = shallowRef<MemoryGraph>(buildMemoryGraph([]))
const reduced = useReducedMotion()
/** 布局已停稳（视觉门与单测用来断言「首帧就是最终那张图」）。 */
const settled = ref(false)
/** 首屏布局的时间预算：几十个区域算到停稳在桌面上只要几毫秒（冷启动二三十毫秒），预算只防极端大的库卡住首帧。 */
const FIRST_LAYOUT_BUDGET_MS = 80
const camera = { x: 0, y: 0, k: 1 }
let tween: { from: typeof camera; to: typeof camera; start: number; duration: number } | null = null
let width = 0, height = 0, dpr = 1
let frame = 0
let hoverIndex = -1
let dark = false
let colors = { ink: '#18222E', ink2: '#46566A', faint: '#8A99A8', halo: '#F4F7FA', gold: '#E0A23C', font: 'system-ui, sans-serif' }
let fitted = false
/** 用户自己动过视角后，就不再在冷却时自动看全图。 */
let userMoved = false
let settledOnce = false
let cooledOnce = false
/** 看全图时的缩放，用作「放大了多少」的参照。 */
let overviewK = 1
let overviewKPending = false
/** 公转与呼吸用的时钟（秒）；悬停在星体上时公转暂停，方便点中。 */
let clock = 0
let lastNow = 0
let lastDraw = 0

/** 展开状态：当前那一支逐渐舒展，上一支逐渐收回。 */
interface Expansion { folder: string; from: number; to: number; start: number }
let expanding: Expansion | null = null
let collapsing: Expansion | null = null
const EXPAND_MS = 650

// 背景星尘：确定性伪随机，截图可复现；各自以不同节奏微微闪烁。
const dust = Array.from({ length: 160 }, (_, i) => {
  const r = (n: number) => { const v = Math.sin(i * 12.9898 + n * 78.233) * 43758.5453; return v - Math.floor(v) }
  const z = 0.15 + r(3) * 0.85
  return { x: r(1), y: r(2), z, r: 0.35 + z * 0.9, a: 0.08 + z * 0.22, phase: r(4) * Math.PI * 2, speed: 0.6 + r(5) * 1.6 }
})

const selectedIndex = computed(() => graph.value.nodes.findIndex(node => node.kind === 'region' && node.folder === props.selected))

function readTheme() {
  dark = document.documentElement.getAttribute('data-theme') === 'dark'
  const style = getComputedStyle(document.documentElement)
  const read = (name: string, fallback: string) => style.getPropertyValue(name).trim() || fallback
  // 标签描边取星图底色（深色是夜空，浅色是纸面），不是页面底色。
  colors = { ink: read('--ink', colors.ink), ink2: read('--ink-2', colors.ink2), faint: read('--ink-faint', colors.faint), halo: dark ? '#0E1623' : '#F7FAFC', gold: read('--gold', colors.gold), font: read('--sans', 'system-ui, sans-serif') }
}
function tone(index: number) { return index < 0 ? colors.ink2 : (dark ? DARK : LIGHT)[index % LIGHT.length]! }
function rgb(color: string): [number, number, number] {
  const n = parseInt(color.slice(1), 16)
  return [(n >> 16) & 255, (n >> 8) & 255, n & 255]
}
function alpha(color: string, value: number) {
  if (!/^#[0-9a-f]{6}$/i.test(color)) return color
  const [r, g, b] = rgb(color)
  return `rgba(${r},${g},${b},${value})`
}
/** 往白（amount>0）或往黑（amount<0）调一调颜色，用来画球面的受光面与背光面。 */
function shade(color: string, amount: number, a = 1) {
  const [r, g, b] = rgb(color)
  const mix = (c: number) => Math.round(amount >= 0 ? c + (255 - c) * amount : c * (1 + amount))
  return `rgba(${mix(r)},${mix(g)},${mix(b)},${a})`
}
function hash(value: string) {
  let h = 2166136261
  for (let i = 0; i < value.length; i++) { h ^= value.charCodeAt(i); h = Math.imul(h, 16777619) }
  return (h >>> 0) / 4294967295
}
const easeOut = (p: number) => 1 - Math.pow(1 - p, 3)

function rebuild() {
  // 保留已有节点的位置：数据刷新（改名、归类）不让整张图重新炸开。
  const previous = new Map(graph.value.nodes.map(node => [node.id, node]))
  const next = buildMemoryGraph(props.nodes)
  let reused = 0
  for (const node of next.nodes) {
    const old = previous.get(node.id)
    if (old) { node.x = old.x; node.y = old.y; reused++ }
  }
  const fresh = reused <= next.nodes.length * 0.6
  next.alpha = fresh ? 1 : 0.25
  // 整张图是新的（首次铺开、或数据整体换了一份）：先在内存里算到停稳，首帧画出来的就是最终那张图，
  // 不再让星团在首屏之后慢慢舒展、中途两次重新看全图（用户看到的是「只有星尘，星星迟迟才到」）。
  // 只是刷新（改名、归类，多数节点沿用旧位置）就留一点余量让它轻轻挪到位。减少动效时一律直接算完。
  if (fresh || reduced.value) {
    const done = layoutMemoryGraph(next, { budgetMs: reduced.value ? 400 : FIRST_LAYOUT_BUDGET_MS, keywordLinks: props.keywordLinks, aspect: aspect() })
    // 已经停稳就不再需要冷却途中那两次自动看全图。
    settledOnce = cooledOnce = done.settled
  }
  graph.value = next
  settled.value = next.alpha < LAYOUT_REST_ALPHA
  // 新的一整张图要重新看全图（用户自己动过视角的除外）；尺寸还没量到时由 measure 来做。
  if (width && (!fitted || (fresh && !userMoved))) { fit(false); fitted = true }
  kick()
}

// ── 坐标：世界 → 展示（公转、展开）→ 屏幕 ────────────────────────────────
/** 可见区域的宽高比（扣掉右侧浮层）；还没量到尺寸时按常见的 2:1 铺。 */
function inset() { return width > 700 ? Math.min(props.insetRight ?? 0, width * 0.45) : 0 }
function aspect() { return width && height ? (width - inset()) / height : 2 }
/** 宽画布上把纵向轻压成椭圆（星体大小不变）：整张图铺得开，轨道也像斜着看过去的样子。 */
function squash() { return 1 / Math.min(1.7, Math.max(1, aspect() * 0.78)) }
function inFolder(node: GraphNode, folder: string) { return node.folder === folder || node.folder.startsWith(folder + '/') }
function progress(e: Expansion | null, now: number) {
  if (!e) return 0
  const p = reduced.value ? 1 : Math.min(1, (now - e.start) / EXPAND_MS)
  return e.from + (e.to - e.from) * easeOut(p)
}
/** 卫星的公转角速度：离得越远转得越慢，一圈一两分钟，看得出在动但不晃眼。 */
function omega(node: GraphNode) { return (Math.PI * 2) / (70 + node.orbit * 0.9 + node.spread * 40) }

/** 当前帧每个节点的展示位置（世界坐标）：卫星按时钟公转，被点中那一支按展开进度舒展。 */
function displayPositions(now = performance.now(), expandTarget?: number): { x: number; y: number }[] {
  const nodes = graph.value.nodes
  const out: { x: number; y: number }[] = new Array(nodes.length)
  const slots: { folder: string; s: number; center?: GraphNode }[] = []
  for (const e of [collapsing, expanding]) {
    if (!e) continue
    const amount = e === expanding && expandTarget !== undefined ? expandTarget : progress(e, now)
    const center = nodes.find(node => node.kind === 'region' && node.folder === e.folder)
    if (center && amount > 0.001) slots.push({ folder: e.folder, s: 1 + (EXPAND - 1) * amount, center })
  }
  // 子区域只稍微外推（卫星才是要散开的），不然一展开直属子区域就跑出画面。
  const scaleAround = (node: GraphNode, x: number, y: number) => {
    for (const slot of slots) {
      if (!inFolder(node, slot.folder) || node === slot.center) continue
      const s = 1 + (slot.s - 1) * 0.35
      x = slot.center!.x + (x - slot.center!.x) * s
      y = slot.center!.y + (y - slot.center!.y) * s
    }
    return { x, y }
  }
  nodes.forEach((node, i) => { if (node.kind !== 'memory') out[i] = scaleAround(node, node.x, node.y) })
  nodes.forEach((node, i) => {
    if (node.kind !== 'memory') return
    const parent = out[node.parent]!
    const growth = slots.reduce((g, slot) => (inFolder(node, slot.folder) ? g * slot.s : g), 1)
    const angle = node.angle + clock * omega(node)
    out[i] = { x: parent.x + Math.cos(angle) * node.orbit * growth, y: parent.y + Math.sin(angle) * node.orbit * growth }
  })
  return out
}
let disp: { x: number; y: number }[] = []
/** 这一帧实际画出名字的节点（视觉门用来断言「展开时只标直属子节点」）。 */
let drawnLabels: string[] = []
function screenOf(p: { x: number; y: number }) { return { x: (p.x - camera.x) * camera.k + width / 2, y: (p.y * squash() - camera.y) * camera.k + height / 2 } }
function toWorld(x: number, y: number) { return { x: (x - width / 2) / camera.k + camera.x, y: ((y - height / 2) / camera.k + camera.y) / squash() } }
/** 当前那一支的展开进度（0–1），用来给其余星体淡出、给这一支的卫星亮出名字。 */
function focusAmount(now = performance.now()) { return expanding ? progress(expanding, now) : 0 }
function nodeScale(node: GraphNode, focused: boolean, amount: number) {
  const rel = camera.k / REFERENCE_K
  const base = node.kind === 'memory' ? Math.min(2.2, Math.max(0.45, Math.pow(rel, 0.7))) : Math.min(1.8, Math.max(0.55, Math.pow(rel, 0.55)))
  return base * (focused ? 1 + 0.18 * amount : 1)
}

// ── 视角 ────────────────────────────────────────────────────────────────
function moveCamera(to: typeof camera, animate = true) {
  to.k = Math.min(4, Math.max(MIN_ZOOM, to.k))
  if (!animate || reduced.value) { Object.assign(camera, to); tween = null; draw(); return }
  tween = { from: { ...camera }, to, start: performance.now(), duration: 650 }
  kick()
}
function fitPoints(points: { x: number; y: number; r: number }[], animate = true, maxZoom = 1.6, center?: { x: number; y: number }, minZoom = MIN_ZOOM) {
  if (!width || !height || !points.length) return
  const sy = squash()
  const b = graphBounds(points.map(p => ({ x: p.x, y: p.y * sy, radius: p.r } as GraphNode)))
  const side = inset()
  const pad = Math.min(56, Math.max(20, width * 0.04))
  // 上方让出面包屑与工具条，下方让出图例与统计（窄屏两行更高）；标签画在星体下方，底部再多留一点。
  const top = 56, bottom = width < 900 ? 104 : 64
  let spanX = b.maxX - b.minX, spanY = b.maxY - b.minY + 24
  let cx = (b.minX + b.maxX) / 2, cy = (b.minY + b.maxY + 24) / 2
  if (center) {
    // 以指定的星体为正中：取它到四边最远的那一侧来定缩放。
    cx = center.x; cy = center.y * sy
    spanX = 2 * Math.max(cx - b.minX, b.maxX - cx); spanY = 2 * Math.max(cy - b.minY, b.maxY + 24 - cy)
  }
  const k = Math.max(minZoom, Math.min(maxZoom, (width - side - pad * 2) / Math.max(1, spanX), (height - top - bottom) / Math.max(1, spanY)))
  if (overviewKPending) { overviewK = k; overviewKPending = false }
  moveCamera({ x: cx + side / 2 / k, y: cy - (top - bottom) / 2 / k, k }, animate)
}
// 星少时允许放得更近，免得几颗星缩在画布中间。
function fit(animate = true) {
  overviewKPending = true
  const points = displayPositions(performance.now(), 0).map((p, i) => ({ ...p, r: graph.value.nodes[i]!.radius }))
  fitPoints(points, animate, graph.value.nodes.length < 40 ? 2.4 : 1.6)
}
function beginExpansion(folder: string) {
  const now = performance.now()
  if (expanding && expanding.folder === folder) return
  if (expanding) collapsing = { folder: expanding.folder, from: progress(expanding, now), to: 0, start: now }
  expanding = folder ? { folder, from: 0, to: 1, start: now } : null
  kick()
}
/** 对焦：这颗行星移到正中，它那一支展开；空串即收回并看全图。 */
function focusFolder(folder: string, animate = true) {
  userMoved = true
  beginExpansion(folder)
  if (!folder) { fit(animate); return }
  const nodes = graph.value.nodes
  const target = displayPositions(performance.now(), 1)
  const center = nodes.findIndex(node => node.kind === 'region' && node.folder === folder)
  // 只按「这颗星 + 直属子节点」定视野：孙节点的卫星带不去撑大范围，放大得够近，画面也不乱。
  const depth = folder.split('/').length
  const points = nodes
    .map((node, i) => ({ ...target[i]!, r: node.kind === 'region' && node.folder !== folder ? node.radius * 2.2 : node.radius, node }))
    .filter(({ node }) => node.folder === folder || (node.kind === 'region' && node.depth === depth + 1 && inFolder(node, folder)))
  // 视野以装得下直属子节点为准，不为追求放大把直属子节点挤出画面。
  if (center >= 0) fitPoints(points, animate, Math.max(2.4, overviewK * 6), target[center], overviewK * 1.05)
}
function zoomBy(factor: number, cx = width / 2, cy = height / 2) {
  userMoved = true
  const before = toWorld(cx, cy)
  const k = Math.min(4, Math.max(MIN_ZOOM, camera.k * factor))
  moveCamera({ k, x: before.x - (cx - width / 2) / k, y: before.y * squash() - (cy - height / 2) / k }, false)
}
defineExpose({ fit, focusFolder, zoomBy })

// ── 动画循环 ─────────────────────────────────────────────────────────────
function visible() { return !!host.value && host.value.offsetParent !== null && document.visibilityState !== 'hidden' }
function kick() { if (!frame) frame = requestAnimationFrame(tick) }
function tick(now: number) {
  frame = 0
  const dt = lastNow ? Math.min(0.1, (now - lastNow) / 1000) : 0
  lastNow = now
  // 悬停在星体上、拖动中时不公转，方便点中。
  if (!reduced.value && hoverIndex < 0 && !drag) clock += dt
  let busy = false
  if (graph.value.alpha >= LAYOUT_REST_ALPHA && !reduced.value) {
    stepMemoryGraph(graph.value, { keywordLinks: props.keywordLinks, aspect: aspect() })
    busy = true
    if (graph.value.alpha < 0.02 && !settledOnce) { settledOnce = true; if (!userMoved) fit(true) }
    // 冷却完成时再校正一次：布局在最后这段还会舒展，边缘的星团不能被挤到图例底下。
    if (graph.value.alpha < 0.0025 && !cooledOnce) { cooledOnce = true; if (!userMoved) fit(true) }
    if (graph.value.alpha < LAYOUT_REST_ALPHA) settled.value = true
  }
  if (tween) {
    const p = Math.min(1, (now - tween.start) / tween.duration)
    const e = easeOut(p)
    camera.x = tween.from.x + (tween.to.x - tween.from.x) * e
    camera.y = tween.from.y + (tween.to.y - tween.from.y) * e
    camera.k = tween.from.k * Math.pow(tween.to.k / tween.from.k, e)
    if (p >= 1) tween = null
    busy = true
  }
  for (const e of [expanding, collapsing]) if (e && now - e.start < EXPAND_MS) busy = true
  if (collapsing && now - collapsing.start >= EXPAND_MS) collapsing = null
  // 没有过渡时，公转与呼吸按约 30 帧刷新就够顺，省电。
  if (busy || drag || now - lastDraw > 32) { draw(now); lastDraw = now }
  const alive = !reduced.value && visible()
  if (busy || drag || alive) kick()
  else lastNow = 0
}

// ── 绘制 ─────────────────────────────────────────────────────────────────
function draw(now = performance.now()) {
  const el = canvas.value
  const ctx = el?.getContext?.('2d')
  if (!el || !ctx || !width) return
  const { nodes, links } = graph.value
  // 呼吸与闪烁按真实时间走（悬停时公转暂停，但星体照样呼吸）。
  const t = reduced.value ? 0 : now / 1000
  disp = displayPositions(now)
  const screen = disp.map(screenOf)
  const amount = focusAmount(now)
  const focusFolderName = expanding?.folder ?? ''
  const inFocus = (i: number) => !!focusFolderName && inFolder(nodes[i]!, focusFolderName)
  const isAncestor = (i: number) => !!focusFolderName && nodes[i]!.kind !== 'memory' && (focusFolderName === nodes[i]!.folder || focusFolderName.startsWith(nodes[i]!.folder + '/') || nodes[i]!.kind === 'root')
  const hovered = hoverIndex >= 0 ? graphNeighborhood(graph.value, hoverIndex) : null
  const faded = (i: number) => {
    let a = props.dimmed.has(nodes[i]!.id) ? 0.12 : 1
    if (hovered && !hovered.has(i)) a *= 0.3
    if (amount > 0 && !inFocus(i)) a *= 1 - (isAncestor(i) ? 0.45 : 0.85) * amount
    return a
  }
  const breathe = (seed: string, speed = 1) => (reduced.value ? 0.5 : 0.5 + 0.5 * Math.sin(t * speed * 1.4 + hash(seed) * Math.PI * 2))
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0)
  ctx.clearRect(0, 0, width, height)

  // 背景星尘：屏幕坐标、随视角轻微视差移动，各自慢慢闪。
  ctx.fillStyle = dark ? '#C9D8EE' : '#5B6F86'
  for (const star of dust) {
    const px = ((star.x * width - camera.x * camera.k * star.z * 0.12) % width + width) % width
    const py = ((star.y * height - camera.y * camera.k * star.z * 0.12) % height + height) % height
    const twinkle = reduced.value ? 1 : 0.55 + 0.45 * Math.sin(t * star.speed + star.phase)
    ctx.globalAlpha = star.a * twinkle * (dark ? 1 : 0.55)
    ctx.beginPath(); ctx.arc(px, py, star.r, 0, Math.PI * 2); ctx.fill()
  }

  // 共享关键词（默认关）：跨区域的虚线弧。
  if (props.keywordLinks) {
    ctx.setLineDash([3, 5])
    for (const link of links) {
      if (link.kind !== 'keyword') continue
      const pa = screen[link.source]!, pb = screen[link.target]!
      ctx.globalAlpha = Math.min(faded(link.source), faded(link.target)) * 0.3
      ctx.strokeStyle = colors.faint
      const mx = (pa.x + pb.x) / 2, my = (pa.y + pb.y) / 2
      ctx.beginPath(); ctx.moveTo(pa.x, pa.y); ctx.quadraticCurveTo(mx + (pb.y - pa.y) * 0.18, my - (pb.x - pa.x) * 0.18, pb.x, pb.y); ctx.stroke()
    }
    ctx.setLineDash([])
  }

  // 星体：远的先画、近的后画；行星压在卫星上面。
  const order = nodes.map((_, i) => i).sort((a, b) => (nodes[a]!.kind === 'memory' ? 0 : 1) - (nodes[b]!.kind === 'memory' ? 0 : 1) || nodes[a]!.z - nodes[b]!.z)
  for (const i of order) {
    const node = nodes[i]!, p = screen[i]!
    const focused = inFocus(i)
    const r = node.radius * nodeScale(node, focused, amount)
    if (p.x < -80 || p.y < -80 || p.x > width + 80 || p.y > height + 80) continue
    const color = tone(node.tone)
    const near = i === hoverIndex || props.checked.includes(node.entry?.id ?? '')
    const depthAlpha = node.kind === 'memory' ? 0.35 + 0.65 * node.z : 0.8 + 0.2 * node.z
    ctx.globalAlpha = faded(i) * (near ? 1 : depthAlpha)
    if (node.kind === 'root') drawSun(ctx, p.x, p.y, r, breathe('root', 0.8))
    else if (node.kind === 'region') drawPlanet(ctx, node, i, p.x, p.y, r, color, breathe(node.id, 0.9))
    else drawMoon(ctx, node, i, p.x, p.y, r, color, breathe(node.id, 1.6), near)
  }

  drawLabels(ctx, screen, faded, amount, focusFolderName)
  ctx.globalAlpha = 1
}

/** 中心恒星：冷白的核心加一圈会呼吸的淡蓝光晕，与页面的冷色调一致。 */
function drawSun(ctx: CanvasRenderingContext2D, x: number, y: number, r: number, pulse: number) {
  const base = ctx.globalAlpha
  const core = r * 0.85
  const corona = core * (2.8 + 0.5 * pulse)
  const glow = ctx.createRadialGradient(x, y, core * 0.5, x, y, corona)
  glow.addColorStop(0, dark ? 'rgba(196,220,248,0.38)' : 'rgba(63,116,168,0.20)')
  glow.addColorStop(0.5, dark ? 'rgba(150,190,236,0.10)' : 'rgba(63,116,168,0.06)')
  glow.addColorStop(1, 'rgba(150,190,236,0)')
  ctx.fillStyle = glow
  ctx.beginPath(); ctx.arc(x, y, corona, 0, Math.PI * 2); ctx.fill()
  const body = ctx.createRadialGradient(x - core * 0.25, y - core * 0.25, core * 0.1, x, y, core)
  body.addColorStop(0, '#FFFFFF')
  body.addColorStop(1, dark ? '#CFE0F4' : '#DCE8F5')
  ctx.globalAlpha = base
  ctx.fillStyle = body
  ctx.beginPath(); ctx.arc(x, y, core, 0, Math.PI * 2); ctx.fill()
  ctx.strokeStyle = dark ? 'rgba(255,255,255,0.55)' : 'rgba(63,116,168,0.35)'
  ctx.lineWidth = 1
  ctx.stroke()
}

/** 球体明暗：左上受光、右下背光，明暗交界处柔和过渡，背光边缘一道很淡的轮廓光。
 *  配色保持低饱和，立体感靠明暗而不是高光和外发光。 */
function drawSphere(ctx: CanvasRenderingContext2D, x: number, y: number, r: number, color: string) {
  const lit = ctx.createRadialGradient(x - r * 0.38, y - r * 0.42, r * 0.05, x - r * 0.1, y - r * 0.12, r * 1.15)
  lit.addColorStop(0, shade(color, dark ? 0.42 : 0.38))
  lit.addColorStop(0.35, shade(color, dark ? 0.12 : 0.1))
  lit.addColorStop(0.72, shade(color, dark ? -0.38 : -0.2))
  lit.addColorStop(1, shade(color, dark ? -0.68 : -0.4))
  ctx.fillStyle = lit
  ctx.beginPath(); ctx.arc(x, y, r, 0, Math.PI * 2); ctx.fill()
  if (r < 3) return
  // 背光边缘的轮廓光：让球从夜空里「浮」出来。
  const rim = ctx.createRadialGradient(x - r * 0.25, y - r * 0.25, r * 0.7, x, y, r)
  rim.addColorStop(0, alpha(color, 0))
  rim.addColorStop(0.86, alpha(color, 0))
  rim.addColorStop(1, shade(color, 0.35, dark ? 0.45 : 0.25))
  ctx.fillStyle = rim
  ctx.beginPath(); ctx.arc(x, y, r, 0, Math.PI * 2); ctx.fill()
}

/** 行星：一层很淡、会呼吸的大气光晕 + 有明暗的球体。选中 / 悬停时光晕变亮，不画圈。 */
function drawPlanet(ctx: CanvasRenderingContext2D, _node: GraphNode, i: number, x: number, y: number, r: number, color: string, pulse: number) {
  const emphasized = i === selectedIndex.value || i === hoverIndex
  const atmosphere = r * (1.4 + 0.12 * pulse + (emphasized ? 0.35 : 0))
  const aura = ctx.createRadialGradient(x, y, r * 0.9, x, y, atmosphere)
  aura.addColorStop(0, alpha(color, (dark ? 0.22 : 0.16) * (0.7 + 0.3 * pulse) * (emphasized ? 1.8 : 1)))
  aura.addColorStop(1, alpha(color, 0))
  ctx.fillStyle = aura
  ctx.beginPath(); ctx.arc(x, y, atmosphere, 0, Math.PI * 2); ctx.fill()
  drawSphere(ctx, x, y, r, color)
}

/** 卫星：小一号的球体，远近体现在大小与明暗；悬停 / 勾选时光晕变亮，不画描边。 */
function drawMoon(ctx: CanvasRenderingContext2D, node: GraphNode, i: number, x: number, y: number, r: number, color: string, pulse: number, near: boolean) {
  const base = ctx.globalAlpha
  const active = node.entry!.state === 'active'
  const emphasized = near || i === hoverIndex
  if (emphasized || (dark && r >= 3)) {
    const reach = r * (emphasized ? 3.4 : 2.2)
    const halo = ctx.createRadialGradient(x, y, r * 0.8, x, y, reach)
    halo.addColorStop(0, alpha(color, (dark ? 0.26 : 0.18) * (emphasized ? 1.6 : 0.6 + 0.4 * pulse)))
    halo.addColorStop(1, alpha(color, 0))
    ctx.fillStyle = halo
    ctx.beginPath(); ctx.arc(x, y, reach, 0, Math.PI * 2); ctx.fill()
  }
  // 已停用的记忆画成暗淡的小球（不画空心圈，免得被看成轨道）。
  ctx.globalAlpha = base * (emphasized ? 1 : active ? 0.72 + 0.28 * pulse : 0.3)
  drawSphere(ctx, x, y, r, color)
  ctx.globalAlpha = base
}

/** 标签画在屏幕坐标，不随缩放变形；按优先级摆放，冲突时错位或省略，免得糊成一片。 */
function drawLabels(ctx: CanvasRenderingContext2D, screen: { x: number; y: number }[], faded: (i: number) => number, amount: number, focusFolderName: string) {
  const nodes = graph.value.nodes
  const sel = selectedIndex.value
  ctx.textAlign = 'center'
  ctx.textBaseline = 'top'
  ctx.lineJoin = 'round'
  const placed: { x: number; y: number; w: number; h: number }[] = []
  drawnLabels = []
  const priority = (i: number) => {
    const node = nodes[i]!
    if (i === hoverIndex) return 0
    if (i === sel) return 1
    if (props.checked.includes(node.entry?.id ?? '')) return 2
    if (node.kind === 'root') return 3
    if (node.kind === 'region') return 4 + node.depth - Math.min(0.9, node.count / 200)
    return 20 - node.z
  }
  const order = nodes.map((_, i) => i).sort((a, b) => priority(a) - priority(b))
  for (const i of order) {
    const node = nodes[i]!, p = screen[i]!
    if (p.x < -80 || p.y < -40 || p.x > width + 80 || p.y > height + 40) continue
    const isMemory = node.kind === 'memory'
    const pinned = i === hoverIndex || props.checked.includes(node.entry?.id ?? '')
    // 卫星的名字：放大约两倍、或它所在那一支已经展开时才出现。
    // 展开某一支时只标它自己和直属子节点（子区域、直接挂在它下面的卫星）；孙节点只画星体不写名字。
    const focusDepth = focusFolderName ? focusFolderName.split('/').length : 0
    const inBranch = !!focusFolderName && inFolder(node, focusFolderName)
    const directChild = inBranch && (isMemory ? node.folder === focusFolderName : node.depth <= focusDepth + 1)
    if (inBranch && !directChild && !pinned) continue
    const focusMoon = isMemory && directChild && amount > 0.6
    if (isMemory && !pinned && !focusMoon && (inBranch || camera.k < Math.max(0.9, overviewK * 2.1))) continue
    if (faded(i) < 0.2 && !pinned && i !== sel) continue
    const text = node.kind === 'root' ? props.rootLabel : isMemory ? (node.name || '·') : props.label(node.name)
    const short = text.length > (isMemory ? 16 : 14) ? text.slice(0, isMemory ? 15 : 13) + '…' : text
    const r = node.radius * nodeScale(node, !!focusFolderName && inFolder(node, focusFolderName), amount)
    const size = isMemory ? 11 : node.depth <= 1 ? 13 : 12
    ctx.font = `${isMemory ? 400 : 600} ${size}px ${colors.font}`
    const w = ctx.measureText(short).width + 6
    const hits = (box: { x: number; y: number; w: number; h: number }) => placed.some(o => box.x < o.x + o.w && o.x < box.x + box.w && box.y < o.y + o.h && o.y < box.y + box.h)
    // 行星有环、太阳有日冕，名字往下多让一点。
    const gap = node.kind === 'root' ? r * 1.1 + 8 : i === sel ? r * 0.95 + 8 : node.kind === 'region' && node.depth === 1 ? r * 0.6 + 8 : 6
    const below = p.y + r + gap
    const above = p.y - r - gap - size
    let y = Number.NaN
    for (const candidate of [below, below + size + 3, above, above - size - 3]) {
      if (!hits({ x: p.x - w / 2, y: candidate - 2, w, h: size + 4 })) { y = candidate; break }
    }
    if (Number.isNaN(y)) {
      if (!pinned && i !== sel) continue
      y = below
    }
    placed.push({ x: p.x - w / 2, y: y - 2, w, h: size + 4 })
    drawnLabels.push(node.id)
    ctx.globalAlpha = Math.max(0.25, faded(i)) * (isMemory ? (pinned || focusMoon ? 1 : 0.5 + 0.5 * node.z) : 1)
    ctx.strokeStyle = alpha(colors.halo, 0.88)
    ctx.lineWidth = 4
    ctx.strokeText(short, p.x, y)
    ctx.fillStyle = isMemory ? colors.ink2 : colors.ink
    ctx.fillText(short, p.x, y)
  }
}

// ── 交互：拖画布平移、拖行星、滚轮/双指缩放、点选 ──────────────────────────
const pointers = new Map<number, { x: number; y: number }>()
let drag: { index: number; startX: number; startY: number; camX: number; camY: number; moved: boolean } | null = null
let pinch: { distance: number; k: number } | null = null

function local(event: PointerEvent | WheelEvent | MouseEvent) {
  const rect = canvas.value!.getBoundingClientRect()
  return { x: event.clientX - rect.left, y: event.clientY - rect.top }
}
function hitTest(x: number, y: number) {
  const nodes = graph.value.nodes
  if (!disp.length) disp = displayPositions()
  const amount = focusAmount()
  const folder = expanding?.folder ?? ''
  let best = -1, bestDistance = Infinity
  for (let i = 0; i < nodes.length; i++) {
    const node = nodes[i]!
    const p = screenOf(disp[i]!)
    const reach = node.radius * nodeScale(node, !!folder && inFolder(node, folder), amount) + (node.kind === 'memory' ? 7 : 5)
    const d = Math.hypot(p.x - x, p.y - y)
    if (d <= reach && d < bestDistance) { best = i; bestDistance = d }
  }
  return best
}
function onPointerDown(event: PointerEvent) {
  const p = local(event)
  pointers.set(event.pointerId, p)
  canvas.value?.setPointerCapture?.(event.pointerId)
  if (pointers.size === 2) {
    const [a, b] = [...pointers.values()]
    pinch = { distance: Math.hypot(a!.x - b!.x, a!.y - b!.y), k: camera.k }
    drag = null
    return
  }
  tween = null
  drag = { index: hitTest(p.x, p.y), startX: p.x, startY: p.y, camX: camera.x, camY: camera.y, moved: false }
}
function onPointerMove(event: PointerEvent) {
  const p = local(event)
  if (pointers.has(event.pointerId)) pointers.set(event.pointerId, p)
  if (pinch && pointers.size === 2) {
    const [a, b] = [...pointers.values()]
    const distance = Math.hypot(a!.x - b!.x, a!.y - b!.y)
    zoomBy((pinch.k * distance / pinch.distance) / camera.k, (a!.x + b!.x) / 2, (a!.y + b!.y) / 2)
    return
  }
  if (drag) {
    if (!drag.moved && Math.hypot(p.x - drag.startX, p.y - drag.startY) < 4) return
    drag.moved = true
    userMoved = true
    const node = graph.value.nodes[drag.index]
    // 行星可以拖（卫星跟着走）；展开中不拖，免得和舒展的位置换算打架。卫星与恒星拖动即平移画布。
    if (node && node.kind === 'region' && !expanding) {
      const w = toWorld(p.x, p.y)
      node.fx = w.x; node.fy = w.y
      node.x = w.x; node.y = w.y
      graph.value.alpha = Math.max(graph.value.alpha, 0.18)
      settled.value = false
      draw()
      kick()
    } else {
      camera.x = drag.camX - (p.x - drag.startX) / camera.k
      camera.y = drag.camY - (p.y - drag.startY) / camera.k
      draw()
    }
    emit('hover', null, 0, 0)
    return
  }
  const index = hitTest(p.x, p.y)
  if (index !== hoverIndex) {
    hoverIndex = index
    canvas.value!.style.cursor = index >= 0 ? 'pointer' : 'grab'
    draw()
    kick()
  }
  const node = index >= 0 ? graph.value.nodes[index]! : null
  emit('hover', node && node.kind !== 'root' ? node : null, p.x, p.y)
}
function onPointerUp(event: PointerEvent) {
  pointers.delete(event.pointerId)
  if (pointers.size < 2) pinch = null
  if (!drag) return
  const current = drag
  drag = null
  const node = graph.value.nodes[current.index]
  if (node) { delete node.fx; delete node.fy }
  if (current.moved) return
  if (!node || node.kind === 'root') {
    // 点恒星或空白处：收回展开，回到全图。
    if (expanding || props.selected) { emit('selectRegion', ''); void nextTick(() => focusFolder('')) }
    return
  }
  if (node.kind === 'region') {
    emit('selectRegion', node.folder)
    // 等右侧面板出来（可见区域变窄）再对焦，行星才落在露出来那一块的正中。
    void nextTick(() => focusFolder(node.folder))
  } else {
    emit('pickMemory', node.folder, node.entry!.id)
    void nextTick(() => focusFolder(node.folder))
  }
}
function onPointerLeave() {
  if (hoverIndex !== -1) { hoverIndex = -1; draw() }
  emit('hover', null, 0, 0)
}
function onWheel(event: WheelEvent) {
  const p = local(event)
  tween = null
  zoomBy(Math.exp(-event.deltaY * (event.deltaMode === 1 ? 0.05 : 0.0015)), p.x, p.y)
}
function onDoubleClick(event: MouseEvent) {
  const p = local(event)
  if (hitTest(p.x, p.y) < 0) zoomBy(1.6, p.x, p.y)
}

// ── 尺寸与主题 ────────────────────────────────────────────────────────────
let resize: ResizeObserver | null = null
let themeWatch: MutationObserver | null = null
/** 只量尺寸、设画布像素，不画：首屏布局要先知道画布的宽高比。 */
function readSize(): boolean {
  const el = host.value, c = canvas.value
  if (!el || !c) return false
  const rect = el.getBoundingClientRect()
  if (!rect.width || !rect.height) return false
  const changed = rect.width !== width || rect.height !== height
  width = rect.width; height = rect.height
  dpr = Math.min(2, window.devicePixelRatio || 1)
  c.width = Math.round(width * dpr); c.height = Math.round(height * dpr)
  c.style.width = width + 'px'; c.style.height = height + 'px'
  return changed
}
function measure() {
  const first = !width
  const changed = readSize()
  if (!width) return
  // 画布尺寸变了（窗口缩放、星图跟着视口变高）且用户没自己动过视角：重新看全图，免得星团落到画布外。
  if (first || !fitted || (changed && !userMoved)) { fit(false); fitted = true }
  draw()
  kick()
}
function onVisibility() { if (document.visibilityState === 'visible') kick() }
onMounted(() => {
  readTheme()
  // 先量尺寸再铺图：布局按画布宽高比展开，首帧就看全图。
  readSize()
  rebuild()
  measure()
  if (typeof ResizeObserver !== 'undefined' && host.value) { resize = new ResizeObserver(measure); resize.observe(host.value) }
  if (typeof MutationObserver !== 'undefined') {
    themeWatch = new MutationObserver(() => { readTheme(); draw() })
    themeWatch.observe(document.documentElement, { attributes: true, attributeFilter: ['data-theme'] })
  }
  document.addEventListener('visibilitychange', onVisibility)
  if (import.meta.env.DEV) {
    // 视觉门用：拿到星体当前的屏幕坐标，才能真点到它们。
    ;(window as unknown as { __memoryConstellation?: () => unknown }).__memoryConstellation = () => {
      const positions = displayPositions()
      return graph.value.nodes.map((node, i) => ({ id: node.id, kind: node.kind, folder: node.folder, k: camera.k, expanded: expanding?.folder ?? '', labeled: drawnLabels.includes(node.id), ...screenOf(positions[i]!) }))
    }
  }
})
onBeforeUnmount(() => { if (frame) cancelAnimationFrame(frame); resize?.disconnect(); themeWatch?.disconnect(); document.removeEventListener('visibilitychange', onVisibility) })
watch(() => props.nodes, rebuild)
watch(() => props.keywordLinks, () => draw())
watch([() => props.selected, () => props.checked, () => props.dimmed], () => { draw(); kick() })
</script>

<template>
  <div ref="host" class="constellation">
    <canvas
      ref="canvas"
      class="constellation-canvas"
      data-testid="memory-constellation"
      :data-node-count="graph.nodes.length"
      :data-hidden-memories="graph.hiddenMemories"
      :data-layout-settled="settled"
      @pointerdown="onPointerDown"
      @pointermove="onPointerMove"
      @pointerup="onPointerUp"
      @pointercancel="onPointerUp"
      @pointerleave="onPointerLeave"
      @wheel.prevent="onWheel"
      @dblclick="onDoubleClick"
    ></canvas>
  </div>
</template>

<style scoped>
.constellation{position:absolute;inset:0;overflow:hidden}
.constellation-canvas{display:block;width:100%;height:100%;touch-action:none;cursor:grab}
.constellation-canvas:active{cursor:grabbing}
</style>
