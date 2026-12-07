<script setup lang="ts">
import { ref, computed, watch, onMounted, onBeforeUnmount, nextTick } from 'vue'
import { t, locale } from '../i18n'
import { useReducedMotion } from '../composables/useReducedMotion'

// OnboardingTutorial：全屏分步**程序化教程动画**（替代真录视频）。
//   · 三步围绕核心能力：添加主机 / 会话管理 / 分享机器。
//   · 每步一段 Canvas 动画（节点牵线 / 终端字符流 / 分享流转）+ CSS 文案，纯前端绘制、零外部资源。
//   · 首登空状态与顶栏「?」帮助都可主动唤起（open 受控）。
//   · a11y：Esc 关 + 焦点入对话框 + 关闭返回触发元素 + ARIA。
//   · prefers-reduced-motion → 动画跳终帧静态呈现、不循环。
//   · 色值一律从 kite.css 设计变量读取（不硬编码，红线）。

const props = defineProps<{ open: boolean }>()
const emit = defineEmits<{ close: [] }>()

// 动画里演示的安装命令与短链用当前部署自己的主机名：首次登录时还没有接入码，真实命令要先建码；relay 的安装地址未配置时也回落到请求的主机。
const installHost = () => location.host

const STEPS = ['addMachine', 'session', 'share'] as const
type StepKey = (typeof STEPS)[number]
const step = ref(0)
const stepKey = computed<StepKey>(() => STEPS[step.value])
const isLast = computed(() => step.value === STEPS.length - 1)
const reduced = useReducedMotion()

const dialog = ref<HTMLElement | null>(null)
const canvas = ref<HTMLCanvasElement | null>(null)
let triggerEl: HTMLElement | null = null

// ── 设计色板（从 CSS 变量读，避免硬编码）──
type Palette = Record<string, string>
let C: Palette = {}
function readPalette(): Palette {
  const s = typeof window === 'undefined' ? null : getComputedStyle(document.documentElement)
  const get = (k: string, fb: string) => (s?.getPropertyValue(k).trim() || fb)
  return {
    azure: get('--azure', '#2F7CC2'),
    azureSoft: get('--azure-soft', '#9FC0DF'),
    azureWash: get('--azure-wash', '#EAF2FA'),
    azureStrong: get('--azure-strong', '#2A70B2'),
    ink: get('--ink', '#18222E'),
    ink2: get('--ink-2', '#46566A'),
    inkFaint: get('--ink-faint', '#8A99A8'),
    paper: get('--paper', '#F4F7FA'),
    paper2: get('--paper-2', '#FFFFFF'),
    line: get('--line', '#DCE5EE'),
    teal: get('--teal', '#3E9E84'),
    gold: get('--gold', '#E0A23C'),
  }
}

// ── Canvas 动画循环 ──
const W = 800
const H = 430
let raf = 0
let startTs = 0
let ctx: CanvasRenderingContext2D | null = null

function setupCanvas() {
  const cv = canvas.value
  if (!cv) return
  const dpr = Math.min(window.devicePixelRatio || 1, 2)
  cv.width = W * dpr
  cv.height = H * dpr
  // 显示尺寸交给 CSS（width:100% + height:auto），按内在 W:H 比例自适应容器、不失真
  cv.style.width = '100%'
  cv.style.height = 'auto'
  ctx = cv.getContext('2d')
  ctx?.scale(dpr, dpr)
}

function restart() {
  startTs = 0
  cancelAnimationFrame(raf)
  if (reduced.value) {
    // reduced-motion：画一个有代表性的中间帧（对话框已展开），不循环。
    if (ctx) {
      const T = actDuration(stepKey.value)
      render(T * 0.42, T)
    }
    return
  }
  raf = requestAnimationFrame(loop)
}

// 每幕总时长（秒）= 按场景逐个动作累加得出（非统一 period × 比例）。各幕节奏独立。
// 末场景留足停留（不急着循环）；第二幕含贴图/上传/预览演示故最长。
function actDuration(k: StepKey): number {
  if (k === 'session') return 25
  if (k === 'share') return 15.5
  return 16.2
}

// 呼吸律动（慢，周期默认 2.6s）：0.3→1.0，给在线绿点光晕 / 终端光标做有呼吸感的脉动
const breath = (t: number, period = 2.6) => 0.3 + 0.7 * (0.5 + 0.5 * Math.sin((t / period) * Math.PI * 2))

function loop(ts: number) {
  if (!startTs) startTs = ts
  const T = actDuration(stepKey.value)
  const t = ((ts - startTs) / 1000) % T // 当前幕内的绝对秒
  render(t, T)
  raf = requestAnimationFrame(loop)
}

// easeInOut，用于平滑进出
const ease = (x: number) => (x < 0.5 ? 2 * x * x : 1 - Math.pow(-2 * x + 2, 2) / 2)
const clamp01 = (x: number) => Math.max(0, Math.min(1, x))
// 区间进度：把 [a,b]（秒）映射到 0-1（draw 内一律用绝对秒定义动作时序）
const seg = (t: number, a: number, b: number) => clamp01((t - a) / (b - a))

let envAlpha = 1
function render(t: number, T: number) {
  if (!ctx) return
  ctx.clearRect(0, 0, W, H)
  // 循环淡入淡出 envelope（秒）：起 0.25s 淡入、末 0.4s 淡出，消除循环跳变
  envAlpha = clamp01(Math.min(seg(t, 0, 0.25), seg(t, T, T - 0.4)))
  ctx.globalAlpha = envAlpha
  if (stepKey.value === 'addMachine') drawAddMachine(ctx, t)
  else if (stepKey.value === 'session') drawSession(ctx, t)
  else drawShare(ctx, t)
  ctx.globalAlpha = 1
}

// 圆角矩形
function rr(g: CanvasRenderingContext2D, x: number, y: number, w: number, h: number, r: number) {
  g.beginPath()
  g.moveTo(x + r, y)
  g.arcTo(x + w, y, x + w, y + h, r)
  g.arcTo(x + w, y + h, x, y + h, r)
  g.arcTo(x, y + h, x, y, r)
  g.arcTo(x, y, x + w, y, r)
  g.closePath()
}

function nodeDot(g: CanvasRenderingContext2D, x: number, y: number, r: number, fill: string, glow = 0) {
  if (glow > 0) {
    g.save()
    g.globalAlpha = 0.35 * glow
    g.fillStyle = fill
    g.beginPath()
    g.arc(x, y, r + 6 * glow, 0, Math.PI * 2)
    g.fill()
    g.restore()
  }
  g.fillStyle = fill
  g.beginPath()
  g.arc(x, y, r, 0, Math.PI * 2)
  g.fill()
}

const lerp = (a: number, b: number, t: number) => a + (b - a) * t
const lerpRect = (a: number[], b: number[], t: number): number[] => [
  lerp(a[0], b[0], t),
  lerp(a[1], b[1], t),
  lerp(a[2], b[2], t),
  lerp(a[3], b[3], t),
]

// 虚拟摄像机：把世界矩形 [x,y,w,h] 居中铺满 W×H 视口（contain）→ 推近 / 平移聚焦当前操作
function camera(g: CanvasRenderingContext2D, v: number[]) {
  const s = Math.min(W / v[2], H / v[3])
  g.translate(W / 2, H / 2)
  g.scale(s, s)
  g.translate(-(v[0] + v[2] / 2), -(v[1] + v[3] / 2))
}

// 真人操作光标：箭头指针 + 点击波纹（世界坐标，随镜头运镜）。
// alpha 控制淡入淡出，避免「光标凭空消失」的硬切。指针尖端落在 (x, y)。
function cursor(g: CanvasRenderingContext2D, x: number, y: number, click = 0, alpha = 1) {
  const a = envAlpha * alpha
  if (a <= 0.01) return
  if (click > 0 && click < 1) {
    g.save()
    g.globalAlpha = a * 0.5 * (1 - click)
    g.strokeStyle = C.azure
    g.lineWidth = 2.5
    g.beginPath()
    g.arc(x, y, 5 + 20 * click, 0, Math.PI * 2)
    g.stroke()
    g.restore()
  }
  g.save()
  g.globalAlpha = a
  g.translate(x, y)
  if (click > 0 && click < 1) g.translate(1.5, 1.5) // 点击时轻按
  g.fillStyle = '#fff'
  g.strokeStyle = '#1b2430'
  g.lineWidth = 1.4
  g.lineJoin = 'round'
  g.beginPath()
  g.moveTo(0, 0)
  g.lineTo(0, 19)
  g.lineTo(4.8, 14.4)
  g.lineTo(8.1, 21)
  g.lineTo(11, 19.6)
  g.lineTo(7.7, 13.1)
  g.lineTo(13.5, 13.1)
  g.closePath()
  g.fill()
  g.stroke()
  g.restore()
}

// ── 场景①：添加主机 —— 完整故事：空首页 → 推近接入按钮 → 复制命令 → 电脑终端执行安装 → 首页多一台机器 ──
function drawAddMachine(g: CanvasRenderingContext2D, p: number) {
  // p = 幕内绝对秒（总 14.6s）。镜头分镜：全景 → 按钮 → 对话框 → 电脑终端 → 机群区(payoff) → 拉回
  const PANO = [0, 0, 1000, 538]
  const BTN = [740, 46, 330, 178]
  const DLG = [248, 150, 504, 322]
  const TERM = [1080, 70, 600, 400]
  const FLEET = [0, 40, 644, 362]
  let view: number[]
  // 全景0.8s · 推近1.2s · 按钮静止/点击2.2s · 转场1s · 对话框2.6s · 转场1s · 终端2.6s · 转场1s · 机群1.2s · 拉回1s
  if (p < 0.8) view = PANO
  else if (p < 2.0) view = lerpRect(PANO, BTN, ease(seg(p, 0.8, 2.0)))
  else if (p < 4.2) view = BTN
  else if (p < 5.2) view = lerpRect(BTN, DLG, ease(seg(p, 4.2, 5.2)))
  else if (p < 7.8) view = DLG
  else if (p < 8.8) view = lerpRect(DLG, TERM, ease(seg(p, 7.8, 8.8)))
  else if (p < 11.4) view = TERM
  else if (p < 12.4) view = lerpRect(TERM, FLEET, ease(seg(p, 11.4, 12.4)))
  else view = FLEET // 末场景「机群多一台」停留到末尾（不急着拉回循环）

  const bx = 812
  const by = 70
  const bw = 150
  const bh = 40
  const bcx = bx + bw / 2
  const bcy = by + bh / 2
  const btnNear = p > 0.8 && p < 4.2 && ease(seg(p, 1.0, 2.2)) > 0.5
  const dax = 270
  const day = 150
  const daw = 460
  const dah = 300
  const dlg = ease(seg(p, 4.8, 5.6))
  const cpw = 100
  const cph = 36
  const cpx = dax + daw - 24 - cpw
  const cpy = day + dah - 24 - cph
  const ccx = cpx + cpw / 2
  const ccy = cpy + cph / 2
  const copied = seg(p, 7.2, 7.5) > 0
  const arrived = p > 12.2
  const cardA = ease(clamp01(seg(p, 12.5, 13.6)))

  g.save()
  camera(g, view)

  // 桌面底色（铺满各分镜之间的世界区域，避免平移时露空）
  g.fillStyle = C.paper
  g.fillRect(-400, -200, 2400, 1200)

  // 1) kite 控制台首页（空态 → payoff 多一台机器）
  g.fillStyle = C.paper2
  g.fillRect(0, 0, 1000, 50)
  g.strokeStyle = C.line
  g.lineWidth = 1
  g.beginPath()
  g.moveTo(0, 50)
  g.lineTo(1000, 50)
  g.stroke()
  g.textAlign = 'left'
  g.textBaseline = 'middle'
  g.fillStyle = C.ink
  g.font = '700 16px var(--sans, sans-serif)'
  g.fillText(t('brand.name'), 28, 25)
  g.fillStyle = C.inkFaint
  g.font = '11px var(--sans, sans-serif)'
  g.fillText('KITE', 66, 26)
  g.fillStyle = C.ink2
  g.font = '13px var(--sans, sans-serif)'
  g.fillText(t('tutorial.nav.fleet'), 150, 25)
  g.fillText(t('tutorial.nav.sessions'), 202, 25)
  g.fillStyle = C.ink
  g.font = '600 18px var(--sans, sans-serif)'
  g.fillText(t('tutorial.fleet.title'), 40, 86)
  g.fillStyle = C.inkFaint
  g.font = '13px var(--sans, sans-serif)'
  g.fillText(arrived ? t('tutorial.fleet.oneOnline') : t('tutorial.fleet.empty'), 40, 112)
  // 机群区：payoff 机器卡入场 / 空虚线框
  if (arrived && cardA > 0.01) {
    g.save()
    g.globalAlpha = envAlpha * cardA
    const cs = 0.9 + 0.1 * cardA
    const mx = 40
    const my = 140
    const mw = 300
    const mh = 120
    const mcx = mx + mw / 2
    const mcy = my + mh / 2
    g.translate(mcx, mcy)
    g.scale(cs, cs)
    g.translate(-mcx, -mcy)
    rr(g, mx, my, mw, mh, 12)
    g.fillStyle = C.paper2
    g.fill()
    g.strokeStyle = C.azure
    g.lineWidth = 1.6
    g.stroke()
    g.textAlign = 'left'
    g.textBaseline = 'middle'
    g.fillStyle = C.ink
    g.font = '600 15px var(--sans, sans-serif)'
    g.fillText('PC-NEW', mx + 20, my + 30)
    nodeDot(g, mx + 22, my + 60, 5, C.teal, breath(p)) // 慢呼吸绿点（新接入机）
    g.fillStyle = C.teal
    g.font = '13px var(--sans, sans-serif)'
    g.fillText(t('tutorial.machine.claudeOnline'), mx + 36, my + 60)
    g.fillStyle = C.inkFaint
    g.font = '11px var(--sans, sans-serif)'
    g.fillText(t('tutorial.machine.justDialedIn'), mx + 20, my + 88)
    g.restore()
  } else if (!arrived) {
    g.strokeStyle = C.line
    g.lineWidth = 1.5
    g.setLineDash([7, 6])
    rr(g, 40, 140, 320, 120, 12)
    g.stroke()
    g.setLineDash([])
  }
  // 接入按钮（near 时高亮 + 轻放大）
  g.save()
  if (btnNear) {
    g.translate(bcx, bcy)
    g.scale(1.06, 1.06)
    g.translate(-bcx, -bcy)
  }
  rr(g, bx, by, bw, bh, 9)
  g.fillStyle = btnNear ? C.azureStrong : C.azure
  g.fill()
  g.fillStyle = '#fff'
  g.font = '600 15px var(--sans, sans-serif)'
  g.textAlign = 'center'
  g.textBaseline = 'middle'
  g.fillText(t('tutorial.button.addMachine'), bcx, bcy)
  g.restore()

  // 2) 接入对话框（命令 + 复制，切终端时淡出）
  if (dlg > 0.01 && p < 8.4) {
    g.save()
    g.globalAlpha = envAlpha * dlg * (1 - ease(clamp01(seg(p, 7.8, 8.4))))
    const sc = 0.94 + 0.06 * dlg
    g.translate(dax + daw / 2, day + dah / 2)
    g.scale(sc, sc)
    g.translate(-(dax + daw / 2), -(day + dah / 2))
    rr(g, dax, day, daw, dah, 14)
    g.fillStyle = C.paper2
    g.fill()
    g.strokeStyle = C.line
    g.lineWidth = 1.5
    g.stroke()
    g.textAlign = 'left'
    g.textBaseline = 'middle'
    g.fillStyle = C.ink
    g.font = '600 16px var(--sans, sans-serif)'
    g.fillText(t('tutorial.dialog.addMachine'), dax + 24, day + 30)
    g.fillStyle = C.inkFaint
    g.font = '12px var(--sans, sans-serif)'
    g.fillText(t('tutorial.dialog.addMachineHint'), dax + 24, day + 54)
    const oss = ['Linux', 'macOS', 'Windows']
    let ox = dax + 24
    g.font = '12px var(--sans, sans-serif)'
    for (let i = 0; i < oss.length; i++) {
      const tw = 76
      const on = i === 0
      rr(g, ox, day + 72, tw, 26, 7)
      g.fillStyle = on ? C.azureWash : C.paper
      g.fill()
      if (on) {
        g.strokeStyle = C.azure
        g.lineWidth = 1.2
        g.stroke()
      }
      g.fillStyle = on ? C.azureStrong : C.ink2
      g.textAlign = 'center'
      g.fillText(oss[i], ox + tw / 2, day + 85)
      ox += tw + 8
    }
    // 命令框（浅色代码框）
    rr(g, dax + 24, day + 110, daw - 48, 42, 8)
    g.fillStyle = C.paper
    g.fill()
    g.strokeStyle = C.line
    g.lineWidth = 1
    g.stroke()
    g.fillStyle = C.ink
    g.font = '12.5px var(--mono, monospace)'
    g.textAlign = 'left'
    g.fillText(`curl -fsSL ${installHost()}/install | sh`, dax + 36, day + 131)
    // 复制按钮
    const copyNear = p > 5.8 && !copied && ease(seg(p, 5.8, 6.6)) > 0.6
    rr(g, cpx, cpy, cpw, cph, 8)
    g.fillStyle = copied ? C.teal : copyNear ? C.azureStrong : C.azure
    g.fill()
    g.fillStyle = '#fff'
    g.font = '600 13px var(--sans, sans-serif)'
    g.textAlign = 'center'
    g.textBaseline = 'middle'
    g.fillText(copied ? t('tutorial.button.copied') : t('tutorial.button.copyCommand'), cpx + cpw / 2, cpy + cph / 2)
    g.restore()
  }

  // 3) 电脑屏幕终端：命令粘贴执行 + 安装日志滚动
  if (p > 8.2 && p < 12.0) {
    const tx = 1100
    const ty = 92
    const tw = 560
    const th = 356
    g.save()
    g.globalAlpha =
      envAlpha * ease(clamp01(seg(p, 8.2, 8.9))) * (1 - ease(clamp01(seg(p, 11.5, 12.0))))
    rr(g, tx, ty, tw, th, 12)
    g.fillStyle = '#0d1420'
    g.fill()
    g.strokeStyle = 'rgba(255,255,255,0.1)'
    g.lineWidth = 1.2
    g.stroke()
    const dots = ['#ff5f56', '#ffbd2e', '#27c93f']
    dots.forEach((c, i) => {
      g.fillStyle = c
      g.beginPath()
      g.arc(tx + 22 + i * 18, ty + 22, 5, 0, Math.PI * 2)
      g.fill()
    })
    g.fillStyle = 'rgba(255,255,255,0.45)'
    g.font = '12px var(--mono, monospace)'
    g.textAlign = 'center'
    g.textBaseline = 'middle'
    g.fillText(t('tutorial.term.targetMachine'), tx + tw / 2, ty + 22)
    const lines: [string, string][] = [
      [`$ curl -fsSL ${installHost()}/install | sh`, '#ffffff'],
      [t('tutorial.term.downloading'), C.azureSoft],
      [t('tutorial.term.installed'), C.teal],
      [t('tutorial.term.connecting'), C.azureSoft],
      [t('tutorial.term.online'), C.teal],
    ]
    const shown = Math.floor(seg(p, 8.9, 11.0) * (lines.length + 0.6))
    g.textAlign = 'left'
    g.font = '14px var(--mono, monospace)'
    for (let i = 0; i < Math.min(shown, lines.length); i++) {
      g.fillStyle = lines[i][1]
      g.fillText(lines[i][0], tx + 24, ty + 70 + i * 34)
    }
    if (shown <= lines.length && Math.floor(p * 16) % 2 === 0) {
      g.fillStyle = C.azureSoft
      g.fillRect(tx + 24, ty + 62 + Math.min(shown, lines.length) * 34, 9, 16)
    }
    g.restore()
  }

  // 4) 光标（箭头·点击在镜头静止期完成→停顿→淡出，再转场；秒级）
  let cwx = 0
  let cwy = 0
  let clk = 0
  let cursorA = 0
  if (p < 4.6) {
    // 移到接入按钮(1.0-2.6s) → 点击(3.0-3.6s) → 停顿 → 淡出(3.8-4.4s)
    const m = ease(seg(p, 1.0, 2.6))
    cwx = lerp(560, bcx, m)
    cwy = lerp(300, bcy, m)
    const c = seg(p, 3.0, 3.6)
    if (c > 0 && c < 1) clk = c
    cursorA = 1 - ease(clamp01(seg(p, 3.8, 4.4)))
  } else if (p < 8.4) {
    // 对话框内淡入 → 移到复制(5.9-6.6s) → 点击(6.6-7.2s) → 淡出(7.4-8.0s)
    const m = ease(seg(p, 5.9, 6.6))
    cwx = lerp(440, ccx, m)
    cwy = lerp(300, ccy, m)
    const c = seg(p, 6.6, 7.2)
    if (c > 0 && c < 1) clk = c
    cursorA = ease(clamp01(seg(p, 5.2, 5.6))) * (1 - ease(clamp01(seg(p, 7.4, 8.0))))
  }
  cursor(g, cwx, cwy, clk, cursorA)

  g.restore()
}

// ── 场景②：会话管理 —— 线路：进入会话(创建终端) → 对话 → 文件夹操作(特色) → 关闭终端 ──
function drawSession(g: CanvasRenderingContext2D, p: number) {
  const ENTRY = [0, 150, 340, 205]
  const TERM = [370, 90, 580, 410]
  const FILES = [640, 110, 600, 400]
  let view: number[]
  // p = 幕内绝对秒（总 25s）。入口2.7·转场1·终端[对话+贴图]5.9·转场1·文件[选/上传/预览]停留到末尾
  if (p < 2.7) view = ENTRY
  else if (p < 3.7) view = lerpRect(ENTRY, TERM, ease(seg(p, 2.7, 3.7)))
  else if (p < 9.6) view = TERM
  else if (p < 10.6) view = lerpRect(TERM, FILES, ease(seg(p, 9.6, 10.6)))
  else view = FILES // 文件夹操作停留到末尾（不急着循环）

  // 终端存活：创建(3.7-4.4s)→切到文件抽屉时关闭(9.6-10.6s)
  const termIn = ease(clamp01(seg(p, 3.7, 4.4)))
  const termOut = ease(clamp01(seg(p, 9.6, 10.6)))
  const termAlive = termIn * (1 - termOut)

  g.save()
  camera(g, view)
  g.fillStyle = C.paper
  g.fillRect(-400, -200, 2400, 1200)

  // 1) 会话入口卡（点「进入会话」创建终端）
  const ebx = 58
  const eby = 288
  const ebw = 184
  const ebh = 36
  const ecx = ebx + ebw / 2
  const ecy = eby + ebh / 2
  rr(g, 40, 178, 220, 156, 12)
  g.fillStyle = C.paper2
  g.fill()
  g.strokeStyle = C.line
  g.lineWidth = 1.5
  g.stroke()
  g.textAlign = 'left'
  g.textBaseline = 'middle'
  g.fillStyle = C.ink
  g.font = '600 15px var(--sans, sans-serif)'
  g.fillText('PC-A', 60, 206)
  nodeDot(g, 60, 234, 5, C.teal)
  g.fillStyle = C.ink2
  g.font = '12px var(--sans, sans-serif)'
  g.fillText(t('tutorial.machine.claudeOnline'), 74, 234)
  g.fillStyle = C.inkFaint
  g.font = '11px var(--sans, sans-serif)'
  g.fillText('~/work/repo', 60, 260)
  const entryNear = p < 2.7 && ease(seg(p, 0.5, 1.6)) > 0.5
  rr(g, ebx, eby, ebw, ebh, 8)
  g.fillStyle = entryNear ? C.azureStrong : C.azure
  g.fill()
  g.fillStyle = '#fff'
  g.font = '600 13px var(--sans, sans-serif)'
  g.textAlign = 'center'
  g.fillText(t('tutorial.button.openSession'), ecx, ecy)

  // 2) 终端窗口（真实样式：白格头 PC-A·claude·workspace + 深色体 #1a1b26 + 淡蓝前景 #c0caf5）
  const tx = 392
  const ty = 110
  const tw = 556
  const th = 372
  const closeX = tx + tw - 20
  const closeY = ty + 17
  if (termAlive > 0.01) {
    g.save()
    g.globalAlpha = envAlpha * termAlive
    const ts = 0.94 + 0.06 * termIn
    g.translate(tx + tw / 2, ty + th / 2)
    g.scale(ts, ts)
    g.translate(-(tx + tw / 2), -(ty + th / 2))
    // 体 + 白格头（clip 到圆角）
    g.save()
    rr(g, tx, ty, tw, th, 10)
    g.clip()
    g.fillStyle = '#1a1b26'
    g.fillRect(tx, ty, tw, th)
    g.fillStyle = C.paper2
    g.fillRect(tx, ty, tw, 34)
    g.strokeStyle = C.line
    g.lineWidth = 1
    g.beginPath()
    g.moveTo(tx, ty + 34)
    g.lineTo(tx + tw, ty + 34)
    g.stroke()
    g.restore()
    rr(g, tx, ty, tw, th, 10)
    g.strokeStyle = C.line
    g.lineWidth = 1.2
    g.stroke()
    // 格头：teal 运行点 + machine·agent·workspace + ×
    nodeDot(g, tx + 18, ty + 17, 4, C.teal)
    g.textAlign = 'left'
    g.textBaseline = 'middle'
    g.fillStyle = C.ink2
    g.font = '600 12px var(--sans, sans-serif)'
    g.fillText('PC-A · claude · ~/work/repo', tx + 30, ty + 17)
    g.fillStyle = C.inkFaint
    g.font = '15px var(--sans, sans-serif)'
    g.textAlign = 'center'
    g.fillText('×', closeX, closeY)
    // 对话（前景 #c0caf5 / 蓝 #7aa2f7 / 绿 #9ece6a，对标 xterm 调色板）
    const conv: [string, string][] = [
      [t('tutorial.session.prompt'), '#c0caf5'],
      ['⏺ Read auth.go', '#7aa2f7'],
      [t('tutorial.session.reply'), '#9ece6a'],
      [t('tutorial.session.replyDetail'), '#a9b1d6'],
    ]
    const shownC = Math.floor(seg(p, 4.4, 6.0) * (conv.length + 0.6))
    const nShown = Math.min(shownC, conv.length)
    g.textAlign = 'left'
    g.font = '13px var(--mono, monospace)'
    for (let i = 0; i < nShown; i++) {
      g.fillStyle = conv[i][1]
      g.fillText(conv[i][0], tx + 20, ty + 62 + i * 30)
    }
    // 光标块：呼吸感（非硬闪）
    if (nShown < conv.length) {
      g.save()
      g.globalAlpha = envAlpha * termAlive * breath(p, 1.5)
      g.fillStyle = '#c0caf5'
      g.fillRect(tx + 20, ty + 55 + nShown * 30, 8, 15)
      g.restore()
    }
    // 贴图交互演示（产品增强：拖拽 / Ctrl+V 直接把图片贴给 agent）
    const pasteA = ease(clamp01(seg(p, 6.6, 7.6)))
    if (pasteA > 0.01) {
      g.save()
      g.globalAlpha = envAlpha * termAlive * pasteA
      const imw = 130
      const imh = 80
      const imx = tx + 22
      const imy = ty + 184 + (1 - pasteA) * 10
      // 缩略图（模拟一张界面截图）
      g.save()
      rr(g, imx, imy, imw, imh, 6)
      g.clip()
      g.fillStyle = '#0f1830'
      g.fillRect(imx, imy, imw, imh)
      g.fillStyle = '#22304e'
      g.fillRect(imx, imy, imw, 16)
      g.fillStyle = '#7aa2f7'
      g.fillRect(imx + 10, imy + 28, 78, 7)
      g.fillStyle = '#9ece6a'
      g.fillRect(imx + 10, imy + 42, 56, 6)
      g.fillStyle = '#3b5a86'
      g.fillRect(imx + 10, imy + 56, 96, 6)
      g.restore()
      g.strokeStyle = 'rgba(192,202,245,0.35)'
      g.lineWidth = 1
      rr(g, imx, imy, imw, imh, 6)
      g.stroke()
      // 标签
      g.textAlign = 'left'
      g.textBaseline = 'middle'
      g.fillStyle = '#c0caf5'
      g.font = '12px var(--mono, monospace)'
      g.fillText(t('tutorial.compose.imagePasted'), imx + imw + 16, imy + 24)
      g.fillStyle = '#7f8bb0'
      g.font = '11px var(--sans, sans-serif)'
      g.fillText(t('tutorial.compose.imageHint'), imx + imw + 16, imy + 48)
      g.restore()
    }
    g.restore()
  }

  // 3) 文件抽屉（真实 FileDrawer：浏览 → 选文件 → 上传 → 预览，停留到末尾）
  const filesIn = ease(clamp01(seg(p, 10.4, 11.4)))
  if (filesIn > 0.01) {
    const fx = 968
    const fy = 150
    const fw = 256
    const fh = 320
    g.save()
    g.globalAlpha = envAlpha * filesIn
    g.translate((1 - filesIn) * 30, 0)
    rr(g, fx, fy, fw, fh, 12)
    g.fillStyle = C.paper2
    g.fill()
    g.strokeStyle = C.line
    g.lineWidth = 1.5
    g.stroke()
    // 头部「文件」+ 三个工具按钮（上传/新建/刷新）
    g.textAlign = 'left'
    g.textBaseline = 'middle'
    g.fillStyle = C.ink2
    g.font = '600 13px var(--sans, sans-serif)'
    g.fillText(t('tutorial.files.title'), fx + 16, fy + 22)
    for (let i = 0; i < 3; i++) {
      const bxk = fx + fw - 22 - i * 26
      rr(g, bxk - 9, fy + 13, 18, 18, 5)
      g.fillStyle = '#EDF2F7'
      g.fill()
    }
    // 面包屑 workspace /
    g.fillStyle = C.azure
    g.font = '11.5px var(--sans, sans-serif)'
    g.fillText('workspace', fx + 16, fy + 44)
    g.fillStyle = C.inkFaint
    g.fillText('/', fx + 76, fy + 44)
    // 分隔线
    g.strokeStyle = C.line
    g.lineWidth = 1
    g.beginPath()
    g.moveTo(fx, fy + 56)
    g.lineTo(fx + fw, fy + 56)
    g.stroke()
    // 文件行：文件夹蓝图标 / 文件灰图标 + 名称 + 大小右对齐
    const files: [string, boolean, string][] = [
      ['src', true, ''],
      ['auth.go', false, '2.4 KB'],
      ['main.go', false, '1.1 KB'],
      ['docs', true, ''],
      ['README.md', false, '860 B'],
    ]
    let fyy = fy + 78
    files.forEach(([nm, isDir, size], i) => {
      const picked = (i === 1 && p > 11.6) || (i === 4 && p > 16.6)
      if (picked) {
        rr(g, fx + 6, fyy - 12, fw - 12, 26, 6)
        g.fillStyle = C.azureWash
        g.fill()
      }
      if (isDir) {
        g.fillStyle = C.azure
        rr(g, fx + 16, fyy - 5, 6, 2.5, 1)
        g.fill()
        rr(g, fx + 16, fyy - 3, 13, 9, 1.5)
        g.fill()
      } else {
        g.fillStyle = C.inkFaint
        rr(g, fx + 17, fyy - 6, 11, 13, 1.5)
        g.fill()
      }
      g.fillStyle = isDir ? C.ink : picked ? C.azureStrong : C.ink2
      g.font = '12.5px var(--sans, sans-serif)'
      g.textAlign = 'left'
      g.fillText(nm, fx + 36, fyy)
      if (size) {
        g.fillStyle = C.inkFaint
        g.font = '11px var(--sans, sans-serif)'
        g.textAlign = 'right'
        g.fillText(size, fx + fw - 16, fyy)
      }
      fyy += 30
    })
    // 上传状态条（右键菜单点「上传」后：上传中 → 完成）
    if (p > 14.3 && p < 16.4) {
      const done = p >= 15.4
      rr(g, fx + 14, fy + fh - 40, fw - 28, 28, 7)
      g.fillStyle = done ? '#E9F6F0' : C.azureWash
      g.fill()
      g.textAlign = 'left'
      g.textBaseline = 'middle'
      const iy = fy + fh - 26
      if (done) {
        nodeDot(g, fx + 28, iy, 4, C.teal)
        g.fillStyle = C.teal
        g.font = '600 11.5px var(--sans, sans-serif)'
        g.fillText(t('tutorial.files.uploaded'), fx + 42, iy)
      } else {
        // 转圈（简化为弧）
        g.save()
        g.strokeStyle = C.azure
        g.lineWidth = 2
        g.beginPath()
        g.arc(fx + 28, iy, 5, p * 6, p * 6 + Math.PI * 1.4)
        g.stroke()
        g.restore()
        g.fillStyle = C.azure
        g.font = '600 11.5px var(--sans, sans-serif)'
        g.fillText(t('tutorial.files.uploading'), fx + 42, iy)
      }
    }
    g.restore()
  }

  // 3a) 右键上下文菜单（演示文件上传：右键文件 → 弹菜单 → 点「上传」）
  const menuA = ease(clamp01(seg(p, 12.5, 12.9))) * (1 - ease(clamp01(seg(p, 14.1, 14.5))))
  if (menuA > 0.01) {
    const mx = 1004
    const my = 262
    const mw = 132
    const mh = 116
    g.save()
    g.globalAlpha = envAlpha * menuA
    rr(g, mx, my, mw, mh, 8)
    g.fillStyle = C.paper2
    g.fill()
    g.strokeStyle = C.line
    g.lineWidth = 1
    g.stroke()
    const items = [
    t('tutorial.files.menuUpload'),
    t('tutorial.files.menuDownload'),
    t('tutorial.files.menuRename'),
    t('tutorial.files.menuDelete'),
  ]
    items.forEach((it, i) => {
      const iy = my + 18 + i * 26
      const onUp = i === 0 && p > 13.4 // 光标移到「上传」项
      if (onUp) {
        rr(g, mx + 5, iy - 11, mw - 10, 22, 5)
        g.fillStyle = C.azureWash
        g.fill()
      }
      g.fillStyle = i === 3 ? '#CF5A45' : onUp ? C.azureStrong : C.ink2
      g.font = '12px var(--sans, sans-serif)'
      g.textAlign = 'left'
      g.textBaseline = 'middle'
      g.fillText(it, mx + 16, iy)
    })
    g.restore()
  }

  // 3b) 文件预览卡（演示在线预览：点 README.md → 弹预览）
  const prevA = ease(clamp01(seg(p, 17.4, 18.4))) * (1 - ease(clamp01(seg(p, 19.0, 19.6))))
  if (prevA > 0.01) {
    const vx = 648
    const vy = 152
    const vw = 300
    const vh = 300
    g.save()
    g.globalAlpha = envAlpha * prevA
    g.translate(0, (1 - ease(clamp01(seg(p, 17.4, 18.4)))) * 16)
    rr(g, vx, vy, vw, vh, 12)
    g.fillStyle = C.paper2
    g.fill()
    g.strokeStyle = C.line
    g.lineWidth = 1.5
    g.stroke()
    // 预览头
    g.textAlign = 'left'
    g.textBaseline = 'middle'
    g.fillStyle = C.ink
    g.font = '600 13px var(--sans, sans-serif)'
    g.fillText('README.md', vx + 18, vy + 24)
    g.fillStyle = C.inkFaint
    g.font = '15px var(--sans, sans-serif)'
    g.textAlign = 'right'
    g.fillText('×', vx + vw - 16, vy + 24)
    g.strokeStyle = C.line
    g.lineWidth = 1
    g.beginPath()
    g.moveTo(vx, vy + 44)
    g.lineTo(vx + vw, vy + 44)
    g.stroke()
    // 预览内容（mono 文本）
    const pv: [string, string][] = [
      ['# kite-daemon', C.ink],
      [t('tutorial.preview.daemonLine'), C.ink2],
      ['', C.ink2],
      [t('tutorial.preview.installHeading'), C.ink],
      [`curl -fsSL ${installHost()}/install \\`, C.azure],
      ['  | sh', C.azure],
      ['', C.ink2],
      [t('tutorial.preview.capsHeading'), C.ink],
      [t('tutorial.preview.capTui'), C.ink2],
      [t('tutorial.preview.capFiles'), C.ink2],
    ]
    g.textAlign = 'left'
    g.font = '11.5px var(--mono, monospace)'
    pv.forEach((ln, i) => {
      g.fillStyle = ln[1]
      g.fillText(ln[0], vx + 18, vy + 64 + i * 22)
    })
    g.restore()
  }

  // 4) 光标（箭头·点击在镜头静止期完成→停顿→淡出）
  let cwx = 0
  let cwy = 0
  let clk = 0
  let ca = 0
  if (p < 3.0) {
    // 「进入会话」：移到(0.5-1.6s)→点击(1.8-2.4s)→停顿→淡出(2.6-3.0s)
    const m = ease(seg(p, 0.5, 1.6))
    cwx = lerp(180, ecx, m)
    cwy = lerp(360, ecy, m)
    const c = seg(p, 1.8, 2.4)
    if (c > 0 && c < 1) clk = c
    ca = 1 - ease(clamp01(seg(p, 2.6, 3.0)))
  } else if (p > 10.6 && p < 19.4) {
    // 文件连续路径：移到 auth.go → 右键弹菜单(12.0-12.5) → 移到「上传」项点击(13.8-14.3) → 点 README 预览(16.8-17.4)
    if (p < 13.0) {
      // 移到 auth.go 行并右键
      const m = ease(seg(p, 10.8, 11.6))
      cwx = lerp(1090, 1010, m)
      cwy = lerp(330, 258, m)
      const c = seg(p, 12.0, 12.5) // 右键弹出菜单
      if (c > 0 && c < 1) clk = c
    } else if (p < 16.0) {
      // 移到菜单「上传」项并点击
      const m = ease(seg(p, 13.2, 13.7))
      cwx = lerp(1010, 1020, m)
      cwy = lerp(258, 280, m)
      const c = seg(p, 13.8, 14.3)
      if (c > 0 && c < 1) clk = c
    } else {
      // 移到 README.md 行并点击预览
      const m = ease(seg(p, 16.2, 16.8))
      cwx = lerp(1020, 1010, m)
      cwy = lerp(280, 348, m)
      const c = seg(p, 16.8, 17.4)
      if (c > 0 && c < 1) clk = c
    }
    ca = ease(clamp01(seg(p, 10.8, 11.2))) * (1 - ease(clamp01(seg(p, 18.8, 19.4))))
  }
  cursor(g, cwx, cwy, clk, ca)

  g.restore()
}

// ── 场景③：分享机器 —— 镜头：机器卡点分享 → 填表生成链接 → 平移到同事侧·共享机出现 ──
function drawShare(g: CanvasRenderingContext2D, p: number) {
  // 镜头分镜：owner 机器卡 → 分享对话框 → 平移到同事侧（放慢转场、结果充分停留）
  const OWNER = [10, 150, 320, 210]
  const DLG = [300, 96, 470, 360]
  const INV = [760, 120, 400, 360]
  let view: number[]
  // p = 幕内绝对秒（总 15.5s）。owner2.8s·转场1·对话框5.2s·转场1.4s·同事侧停留到末尾(不急着循环)
  if (p < 2.8) view = OWNER
  else if (p < 3.8) view = lerpRect(OWNER, DLG, ease(seg(p, 2.8, 3.8)))
  else if (p < 9.0) view = DLG
  else if (p < 10.4) view = lerpRect(DLG, INV, ease(seg(p, 9.0, 10.4)))
  else view = INV // 末场景「同事侧·共享机出现」停留到末尾

  g.save()
  camera(g, view)

  // 1) owner 机器卡 + 分享按钮（世界坐标）
  const card = { x: 40, y: 178, w: 220, h: 150 }
  rr(g, card.x, card.y, card.w, card.h, 12)
  g.fillStyle = C.paper2
  g.fill()
  g.strokeStyle = C.line
  g.lineWidth = 1.5
  g.stroke()
  g.textAlign = 'left'
  g.textBaseline = 'middle'
  g.fillStyle = C.ink
  g.font = '600 15px var(--sans, sans-serif)'
  g.fillText('PC-A', card.x + 18, card.y + 28)
  nodeDot(g, card.x + 17, card.y + 56, 5, C.teal)
  g.fillStyle = C.ink2
  g.font = '12px var(--sans, sans-serif)'
  g.fillText(t('tutorial.machine.claudeOnline'), card.x + 30, card.y + 56)
  g.fillStyle = C.inkFaint
  g.font = '11px var(--sans, sans-serif)'
  g.fillText('~/work/repo', card.x + 18, card.y + 82)
  const sb = { x: card.x + 18, y: card.y + 102, w: 110, h: 32 }
  const scx = sb.x + sb.w / 2
  const scy = sb.y + sb.h / 2
  const sNear = p < 2.8 && ease(seg(p, 0.5, 1.6)) > 0.5
  g.save()
  if (sNear) {
    g.translate(scx, scy)
    g.scale(1.06, 1.06)
    g.translate(-scx, -scy)
  }
  rr(g, sb.x, sb.y, sb.w, sb.h, 7)
  g.fillStyle = sNear ? C.azureStrong : C.azure
  g.fill()
  g.fillStyle = '#fff'
  g.font = '600 12px var(--sans, sans-serif)'
  g.textAlign = 'center'
  g.fillText(t('tutorial.share.button'), scx, scy)
  g.restore()

  // 2) 分享对话框（弹入缩放）
  const dlg = ease(seg(p, 3.8, 4.6))
  const dax = 320
  const day = 110
  const daw = 430
  const dah = 300
  const gbw = 134
  const gbh = 36
  const gbx = dax + daw - 24 - gbw
  const gby = day + dah - 24 - gbh
  const gcx = gbx + gbw / 2
  const gcy = gby + gbh / 2
  if (dlg > 0.01) {
    g.save()
    g.globalAlpha = envAlpha * dlg
    const sc = 0.94 + 0.06 * dlg
    g.translate(dax + daw / 2, day + dah / 2)
    g.scale(sc, sc)
    g.translate(-(dax + daw / 2), -(day + dah / 2))
    rr(g, dax, day, daw, dah, 14)
    g.fillStyle = C.paper2
    g.fill()
    g.strokeStyle = C.line
    g.lineWidth = 1.5
    g.stroke()
    g.textAlign = 'left'
    g.textBaseline = 'middle'
    g.fillStyle = C.ink
    g.font = '600 16px var(--sans, sans-serif)'
    g.fillText(t('tutorial.share.dialogTitle'), dax + 22, day + 28)
    g.fillStyle = C.ink2
    g.font = '12px var(--sans, sans-serif)'
    g.fillText(t('tutorial.share.phoneLabel'), dax + 22, day + 58)
    rr(g, dax + 22, day + 70, daw - 44, 34, 7)
    g.fillStyle = C.paper
    g.fill()
    g.strokeStyle = C.line
    g.lineWidth = 1.2
    g.stroke()
    const phone = '138 0000 1234'
    const typed = phone.slice(0, Math.floor(seg(p, 4.8, 5.8) * phone.length))
    g.font = '13px var(--mono, monospace)'
    g.textAlign = 'left'
    g.fillStyle = typed ? C.ink : C.inkFaint
    g.fillText(typed || t('tutorial.share.phonePlaceholder'), dax + 34, day + 88)
    g.fillStyle = C.ink2
    g.font = '12px var(--sans, sans-serif)'
    g.fillText(t('tutorial.share.dirsLabel'), dax + 22, day + 124)
    const dirs = [
      { n: '~/work/repo', on: seg(p, 6.0, 6.6) > 0 },
      { n: '~/notes', on: false },
    ]
    let dyy = day + 144
    for (const d of dirs) {
      rr(g, dax + 22, dyy, 16, 16, 4)
      g.fillStyle = d.on ? C.azure : C.paper
      g.fill()
      g.strokeStyle = d.on ? C.azure : C.line
      g.lineWidth = 1.3
      g.stroke()
      if (d.on) {
        g.strokeStyle = '#fff'
        g.lineWidth = 2
        g.beginPath()
        g.moveTo(dax + 26, dyy + 8)
        g.lineTo(dax + 29, dyy + 11)
        g.lineTo(dax + 34, dyy + 5)
        g.stroke()
      }
      g.fillStyle = C.ink
      g.font = '12.5px var(--mono, monospace)'
      g.textAlign = 'left'
      g.fillText(d.n, dax + 46, dyy + 8)
      dyy += 24
    }
    const generated = seg(p, 8.0, 8.4) > 0
    if (!generated) {
      const gNear = p > 6.8 && ease(seg(p, 6.8, 7.6)) > 0.6
      rr(g, gbx, gby, gbw, gbh, 8)
      g.fillStyle = gNear ? C.azureStrong : C.azure
      g.fill()
      g.fillStyle = '#fff'
      g.font = '600 13px var(--sans, sans-serif)'
      g.textAlign = 'center'
      g.fillText(t('tutorial.share.generateLink'), gcx, gcy)
    } else {
      rr(g, dax + 22, gby - 2, daw - 44, gbh + 4, 8)
      g.fillStyle = C.azureWash
      g.fill()
      g.strokeStyle = C.azure
      g.lineWidth = 1.3
      g.stroke()
      g.fillStyle = C.azureStrong
      g.font = '12px var(--mono, monospace)'
      g.textAlign = 'left'
      g.fillText(`${installHost()}/i/aQ9x…`, dax + 34, gcy)
      g.fillStyle = C.teal
      g.font = '600 12px var(--sans, sans-serif)'
      g.textAlign = 'right'
      g.fillText(t('tutorial.button.copied'), dax + daw - 34, gcy)
    }
    g.restore()
  }

  // 3) 同事侧：收到共享机（被邀请方画面）
  const inv = ease(clamp01(seg(p, 10.4, 11.2)))
  if (inv > 0.01) {
    const px = 800
    const py = 150
    const pw = 320
    const ph = 280
    g.save()
    g.globalAlpha = envAlpha * inv
    rr(g, px, py, pw, ph, 14)
    g.fillStyle = C.paper2
    g.fill()
    g.strokeStyle = C.line
    g.lineWidth = 1.5
    g.stroke()
    g.textAlign = 'left'
    g.textBaseline = 'middle'
    g.fillStyle = C.ink
    g.font = '600 15px var(--sans, sans-serif)'
    g.fillText(t('tutorial.share.theirKite'), px + 22, py + 28)
    g.fillStyle = C.inkFaint
    g.font = '12px var(--sans, sans-serif)'
    g.fillText(t('tutorial.share.theyGotOne'), px + 22, py + 52)
    g.restore()
    // 共享机卡片入场（缩放弹入）
    const cardA = ease(clamp01(seg(p, 11.4, 12.6)))
    if (cardA > 0.01) {
      g.save()
      g.globalAlpha = envAlpha * cardA
      const cs = 0.9 + 0.1 * cardA
      const mcx = px + pw / 2
      const mcy = py + 132
      g.translate(mcx, mcy)
      g.scale(cs, cs)
      g.translate(-mcx, -mcy)
      rr(g, px + 24, py + 84, pw - 48, 96, 12)
      g.fillStyle = C.paper
      g.fill()
      g.strokeStyle = C.azure
      g.lineWidth = 1.6
      g.stroke()
      g.textAlign = 'left'
      g.textBaseline = 'middle'
      g.fillStyle = C.ink
      g.font = '600 14px var(--sans, sans-serif)'
      g.fillText('PC-A', px + 40, py + 110)
      nodeDot(g, px + 42, py + 138, 5, C.teal, breath(p)) // 慢呼吸绿点
      g.fillStyle = C.teal
      g.font = '12px var(--sans, sans-serif)'
      g.fillText(t('tutorial.share.connectedShared'), px + 56, py + 138)
      g.fillStyle = C.inkFaint
      g.font = '11px var(--sans, sans-serif)'
      g.fillText(t('tutorial.share.fromFleet'), px + 40, py + 162)
      g.restore()
    }
  }

  // 4) 光标（小手·连续路径 + 淡入淡出；平移到同事侧前淡出，不硬切）
  let cwx = 0
  let cwy = 0
  let clk = 0
  let ca = 0
  if (p < 3.0) {
    // owner「分享机器」按钮：移到(0.5-1.6s) → 点击(1.8-2.4s) → 停顿 → 淡出(2.6-3.0s)
    const m = ease(seg(p, 0.5, 1.6))
    cwx = lerp(120, scx, m)
    cwy = lerp(360, scy, m)
    const c = seg(p, 1.8, 2.4)
    if (c > 0 && c < 1) clk = c
    ca = 1 - ease(clamp01(seg(p, 2.6, 3.0)))
  } else if (p < 9.0) {
    // 对话框内淡入 → 移到「生成邀请链接」(6.8-7.6s) → 点击(7.6-8.2s) → 淡出(8.4-9.0s)
    const m = ease(seg(p, 6.8, 7.6))
    cwx = lerp(dax + 120, gcx, m)
    cwy = lerp(day + 96, gcy, m)
    const c = seg(p, 7.6, 8.2)
    if (c > 0 && c < 1) clk = c
    ca = ease(clamp01(seg(p, 4.0, 4.4))) * (1 - ease(clamp01(seg(p, 8.4, 9.0))))
  }
  cursor(g, cwx, cwy, clk, ca)

  g.restore()
}

// ── 步骤切换 ──
function go(d: number) {
  const next = step.value + d
  if (next < 0) return
  if (next >= STEPS.length) {
    close()
    return
  }
  step.value = next
}
function close() {
  emit('close')
}
function onKeydown(e: KeyboardEvent) {
  if (e.key === 'Escape') {
    e.stopPropagation()
    close()
  } else if (e.key === 'ArrowRight') {
    go(1)
  } else if (e.key === 'ArrowLeft') {
    go(-1)
  }
}

// open / step / 语言 变化 → 重置画布动画（immediate：兜「组件挂载时 open 已为 true」的情形，否则 setupCanvas 不触发→画布空白）
//
// 🔴 locale 必须在依赖里：画布上的字是 fillText 画上去的**像素**，
// 不是响应式模板——切了语言而不重画，那一屏会一直停在旧语言上。
watch(
  () => [props.open, step.value, locale.value],
  async () => {
    if (!props.open) {
      cancelAnimationFrame(raf)
      ctx = null // v-if 关闭即销毁 canvas → 丢弃旧 ctx；否则下次打开 ctx 非空、setupCanvas 被跳过 → 画到废弃画布、新画布空白
      return
    }
    await nextTick()
    if (!ctx) setupCanvas()
    C = readPalette()
    restart()
  },
  { immediate: true },
)
watch(
  () => props.open,
  async (o) => {
    if (o) {
      triggerEl = (document.activeElement as HTMLElement) || null
      step.value = 0
      await nextTick()
      dialog.value?.focus()
    } else {
      cancelAnimationFrame(raf)
      triggerEl?.focus()
      triggerEl = null
    }
  },
)

onMounted(() => {
  C = readPalette()
})
onBeforeUnmount(() => cancelAnimationFrame(raf))
</script>

<template>
  <Teleport to="body">
    <div
      v-if="open"
      class="tut-backdrop"
      @click.self="close"
    >
      <div
        ref="dialog"
        class="tut"
        role="dialog"
        aria-modal="true"
        :aria-label="t('onboard.tutorial.title')"
        tabindex="-1"
        @keydown="onKeydown"
      >
        <header class="tut-head">
          <strong>{{ t(`onboard.tutorial.step.${stepKey}.title`) }}</strong>
          <button type="button" class="tut-x" :aria-label="t('onboard.tutorial.skip')" @click="close">✕</button>
        </header>

        <div class="tut-stage">
          <canvas ref="canvas" class="tut-canvas" :aria-label="t(`onboard.tutorial.step.${stepKey}.title`)" />
        </div>

        <p class="tut-desc">{{ t(`onboard.tutorial.step.${stepKey}.desc`) }}</p>

        <footer class="tut-foot">
          <button type="button" class="tut-skip" @click="close">{{ t('onboard.tutorial.skip') }}</button>
          <span class="tut-dots" aria-hidden="true">
            <i v-for="(s, i) in STEPS" :key="s" :class="{ on: i === step }" />
          </span>
          <span class="tut-nav">
            <button type="button" class="tut-btn ghost" :disabled="step === 0" @click="go(-1)">
              {{ t('onboard.tutorial.prev') }}
            </button>
            <button type="button" class="tut-btn primary" @click="go(1)">
              {{ isLast ? t('onboard.tutorial.done') : t('onboard.tutorial.next') }}
            </button>
          </span>
        </footer>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.tut-backdrop {
  position: fixed;
  inset: 0;
  z-index: 60;
  background: rgba(13, 20, 32, 0.55);
  backdrop-filter: blur(2px);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
}
.tut {
  width: min(800px, 96vw);
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 14px;
  box-shadow: 0 18px 46px -14px rgba(var(--shadow-rgb), 0.45);
  padding: 18px 20px 16px;
  outline: none;
}
.tut-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 12px;
}
.tut-head strong {
  font-size: 16px;
  color: var(--ink);
}
.tut-x {
  border: 0;
  background: transparent;
  color: var(--ink-faint);
  font-size: 15px;
  cursor: pointer;
  padding: 4px 8px;
  border-radius: 7px;
}
.tut-x:hover {
  background: var(--paper-3);
  color: var(--ink);
}
.tut-stage {
  background: var(--paper);
  border: 1px solid var(--line-2);
  border-radius: 10px;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 10px;
  overflow: hidden;
}
.tut-canvas {
  display: block;
  width: 100%;
  max-width: 760px;
  height: auto;
}
.tut-desc {
  margin: 14px 4px 16px;
  color: var(--ink-2);
  font-size: 14px;
  line-height: 1.6;
  min-height: 44px;
}
.tut-foot {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}
.tut-skip {
  border: 0;
  background: transparent;
  color: var(--ink-faint);
  font-size: 13px;
  cursor: pointer;
  padding: 6px 4px;
}
.tut-skip:hover {
  color: var(--ink-2);
}
.tut-dots {
  display: inline-flex;
  gap: 7px;
}
.tut-dots i {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: var(--line);
  transition: background 0.2s, width 0.2s;
}
.tut-dots i.on {
  background: var(--azure);
  width: 18px;
  border-radius: 4px;
}
.tut-nav {
  display: inline-flex;
  gap: 8px;
}
.tut-btn {
  border-radius: 8px;
  padding: 8px 16px;
  font-size: 13px;
  font-weight: 600;
  cursor: pointer;
  border: 1px solid transparent;
}
.tut-btn.ghost {
  background: var(--paper-2);
  border-color: var(--line);
  color: var(--ink-2);
}
.tut-btn.ghost:hover:not(:disabled) {
  background: var(--paper-3);
}
.tut-btn.ghost:disabled {
  opacity: 0.45;
  cursor: not-allowed;
}
.tut-btn.primary {
  background: var(--azure);
  color: var(--on-accent);
}
.tut-btn.primary:hover {
  background: var(--azure-strong);
}
@media (max-width: 680px) {
  .tut-desc {
    font-size: 13px;
  }
}
</style>
