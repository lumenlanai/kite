<script setup lang="ts">
// 远程看调试页。
//
// 用户的动作只有两步：看看这台机器上有什么在跑 → 点一个打开。打开之后是**顶层导航**到那个
// 地址（新标签页），不是 iframe——隧道子域相对控制台是第三方，跨站 iframe 里的 cookie
// 在 Safari 上根本发不出去。页面里的云鸢控件由服务端注入的悬浮条提供。
//
// 评审稿（主持转用户 v5 评审 B）：手填端口与页面路径两个输入框去掉——只列这台电脑上探到在监听的端口，
// 每行整行一点就打开（根路径，进去之后在页面里再换路径）；已经开着的那一行点了回到那一页。
// 从「有个调试页想给你看」点进来时，请求里带的端口排在最前、带着它的页面路径，同样一点就开。
// 弹框挂到 body：在行动「设备」页签里开时，详情区是 fixed 的包含块，遮罩只盖住右半区。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import {
  closeDebugTunnel,
  listDebugTunnels,
  listListeningPorts,
  openDebugTunnel,
  reenterDebugTunnel,
  type DebugTunnel,
  type ListeningPort,
} from '../api/debugTunnels'
import { t } from '../i18n'

const props = defineProps<{
  open: boolean
  machineId: string
  machineLabel: string
  online: boolean
  /** 从通知点进来时带的端口：排在列表最前，用户点一下就开。 */
  initialPort?: number
  /** 同上：带的页面路径。 */
  initialPath?: string
}>()
const emit = defineEmits<{ (e: 'close'): void }>()

const ports = ref<ListeningPort[]>([])
const portsStatus = ref<'idle' | 'loading' | 'ok' | 'unavailable' | 'error'>('idle')
const tunnels = ref<DebugTunnel[]>([])
const err = ref('')
const busyPort = ref<number | null>(null)
const now = ref(Date.now())

let timer: ReturnType<typeof setInterval> | null = null

// 只列这台机器上的隧道：别的机器的调试页在别的机器那儿看。
const machineTunnels = computed(() => tunnels.value.filter((x) => x.machineId === props.machineId))

// 已经开着的端口不再重复给「打开」——用户要的是回到那一个，不是再开一条。
const openedPorts = computed(() => new Set(machineTunnels.value.map((x) => x.port)))
function tunnelOf(port: number): DebugTunnel | undefined {
  return machineTunnels.value.find((x) => x.port === port)
}

// 请求里带来的那个端口：探到了就把那一行提到最前并带上页面路径；探不到（或这台电脑探不了）也照样给这一行——
// 端口是请你看的那一方说的，不是让你手填的。
interface PortRow extends ListeningPort {
  path?: string
  asked?: boolean
}
const rows = computed<PortRow[]>(() => {
  const ask = props.initialPort && props.initialPort > 0 ? props.initialPort : 0
  const list: PortRow[] = ports.value.map((p) => (p.port === ask ? { ...p, asked: true, path: props.initialPath || undefined } : p))
  if (!ask) return list
  const hit = list.findIndex((p) => p.port === ask)
  if (hit < 0) return [{ port: ask, openable: true, asked: true, path: props.initialPath || undefined }, ...list]
  return [list[hit], ...list.slice(0, hit), ...list.slice(hit + 1)]
})

function onRow(row: PortRow) {
  const opened = tunnelOf(row.port)
  if (opened) return void reenter(opened)
  if (!row.openable) return
  void openPort(row.port, row.command, row.path)
}

function reasonText(reason?: string): string {
  if (reason === 'port_privileged') return t('debug.port.privileged')
  if (reason === 'port_blocked') return t('debug.port.blocked')
  if (reason === 'port_invalid') return t('debug.port.invalid')
  return ''
}

/** 剩余时间：只给分钟级，够用且不制造「秒表」式的焦虑。 */
function leftText(iso: string): string {
  const ms = Date.parse(iso) - now.value
  if (Number.isNaN(ms)) return ''
  if (ms <= 0) return t('debug.expired')
  const mins = Math.floor(ms / 60000)
  const dur = mins >= 60 ? `${Math.floor(mins / 60)}h ${mins % 60}m` : `${Math.max(mins, 1)}m`
  return t('debug.expiresIn', { duration: dur })
}

async function refresh() {
  err.value = ''
  try {
    const list = await listDebugTunnels()
    tunnels.value = list.tunnels
  } catch (e) {
    err.value = (e as Error).message
  }
  if (!props.online) {
    portsStatus.value = 'idle'
    ports.value = []
    return
  }
  portsStatus.value = 'loading'
  try {
    const res = await listListeningPorts(props.machineId)
    ports.value = res.ports
    portsStatus.value = res.status === 'ok' ? 'ok' : 'unavailable'
  } catch (e) {
    ports.value = []
    portsStatus.value = 'error'
    err.value = (e as Error).message
  }
}

// 名字不叫 open：`<script setup>` 里的同名标识符会在模板作用域里**盖掉同名 prop**，
// 于是 v-if="open" 拿到的是这个函数（恒真），对话框一加载就是开的。这条踩过，别再踩。
async function openPort(port: number, label?: string, path?: string) {
  if (busyPort.value !== null) return
  busyPort.value = port
  err.value = ''
  try {
    const tunnel = await openDebugTunnel(props.machineId, port, { label, path: path?.trim() || undefined })
    tunnels.value = [tunnel, ...tunnels.value.filter((x) => x.id !== tunnel.id)]
    // 顶层导航打开：新标签页里是那台机器上的调试页本身。
    if (tunnel.enterUrl) window.open(tunnel.enterUrl, '_blank', 'noopener')
  } catch (e) {
    err.value = (e as Error).message
  } finally {
    busyPort.value = null
  }
}

// 已经开着的那条再进去：先领一张新票——换台设备、换个浏览器，手上没有那枚 cookie，
// 裸地址就是「已失效」。
const reentering = ref('')
async function reenter(tunnel: DebugTunnel) {
  if (reentering.value) return
  reentering.value = tunnel.id
  err.value = ''
  try {
    const fresh = await reenterDebugTunnel(tunnel.id)
    if (fresh.enterUrl) window.open(fresh.enterUrl, '_blank', 'noopener')
  } catch (e) {
    err.value = (e as Error).message
  } finally {
    reentering.value = ''
  }
}

async function close(tunnel: DebugTunnel) {
  err.value = ''
  try {
    await closeDebugTunnel(tunnel.id)
    tunnels.value = tunnels.value.filter((x) => x.id !== tunnel.id)
  } catch (e) {
    err.value = (e as Error).message
  }
}

const copied = ref('')
async function copyLink(tunnel: DebugTunnel) {
  try {
    await navigator.clipboard.writeText(tunnel.openUrl || tunnel.url)
    copied.value = tunnel.id
    setTimeout(() => {
      if (copied.value === tunnel.id) copied.value = ''
    }, 1500)
  } catch {
    err.value = t('common.copyFailed')
  }
}

watch(
  () => props.open,
  (on) => {
    if (on) {
      void refresh()
      timer = setInterval(() => (now.value = Date.now()), 30000)
    } else if (timer) {
      clearInterval(timer)
      timer = null
    }
  },
  { immediate: true },
)

onBeforeUnmount(() => {
  if (timer) clearInterval(timer)
})
</script>

<template>
  <Teleport v-if="props.open" to="body">
  <div class="dt-mask" @click.self="emit('close')">
    <div class="dt" role="dialog" aria-modal="true" data-testid="debug-tunnel-dialog">
      <header class="dt-head">
        <div>
          <h3>{{ t('debug.section') }}</h3>
          <p class="dt-sub">{{ machineLabel }}</p>
        </div>
        <button type="button" class="dt-x" :aria-label="t('common.close')" @click="emit('close')">×</button>
      </header>

      <p class="dt-hint">{{ t('debug.sectionHint') }}</p>
      <p v-if="err" class="dt-err" data-testid="debug-error">{{ err }}</p>

      <!-- 已经打开的 -->
      <section class="dt-sec">
        <h4>{{ t('debug.active') }}</h4>
        <p v-if="!machineTunnels.length" class="dt-empty" data-testid="debug-active-empty">
          {{ t('debug.activeEmpty') }}
        </p>
        <ul v-else class="dt-list">
          <li v-for="x in machineTunnels" :key="x.id" class="dt-item" data-testid="debug-active-item">
            <div class="dt-item-main">
              <span class="dt-port">{{ x.title || t('debug.port', { port: x.port }) }}</span>
              <span v-if="x.path" class="dt-cmd">{{ t('debug.ask.portPage', { port: x.port, path: x.path }) }}</span>
              <span class="dt-left">{{ leftText(x.expiresAt) }}</span>
            </div>
            <div class="dt-acts">
              <button type="button" class="dt-btn" :disabled="!!reentering" data-testid="debug-reenter" @click="reenter(x)">
                {{ reentering === x.id ? t('debug.opening') : t('debug.open') }}
              </button>
              <button type="button" class="dt-btn" @click="copyLink(x)">
                {{ copied === x.id ? t('common.copied') : t('debug.copyLink') }}
              </button>
              <button type="button" class="dt-btn danger" @click="close(x)">{{ t('debug.close') }}</button>
            </div>
          </li>
        </ul>
      </section>

      <!-- 正在监听的端口 -->
      <section class="dt-sec">
        <div class="dt-sec-head">
          <h4>{{ t('debug.ports.title') }}</h4>
          <button type="button" class="dt-link" :disabled="!online" @click="refresh">
            {{ t('debug.ports.refresh') }}
          </button>
        </div>

        <p v-if="!online" class="dt-empty" data-testid="debug-ports-offline">{{ t('debug.err.machineOffline') }}</p>
        <p v-else-if="portsStatus === 'loading' && !rows.length" class="dt-empty">{{ t('debug.ports.loading') }}</p>
        <ul v-if="online && rows.length" class="dt-ports">
          <li v-for="p in rows" :key="p.port">
            <button
              type="button"
              class="dt-port-row"
              :class="{ asked: p.asked, opened: openedPorts.has(p.port) }"
              :disabled="(!p.openable && !openedPorts.has(p.port)) || busyPort !== null || !!reentering"
              data-testid="debug-port-item"
              @click="onRow(p)"
            >
              <span class="dt-port-num">{{ p.port }}</span>
              <span class="dt-port-main">
                <span class="dt-port-cmd">{{ p.command || (p.asked ? t('debug.ports.asked') : t('debug.ports.unknownCmd')) }}</span>
                <span v-if="!p.openable && !openedPorts.has(p.port)" class="dt-why">{{ reasonText(p.reason) }}</span>
                <span v-else-if="p.path" class="dt-path">{{ p.path }}</span>
              </span>
              <span class="dt-port-go" data-testid="debug-open-port">
                <template v-if="busyPort === p.port || reentering === tunnelOf(p.port)?.id">{{ t('debug.opening') }}</template>
                <template v-else-if="openedPorts.has(p.port)">{{ t('debug.ports.backTo') }}</template>
                <template v-else-if="p.openable">{{ t('debug.open') }}</template>
              </span>
            </button>
          </li>
        </ul>
        <p v-else-if="online && portsStatus === 'unavailable'" class="dt-empty" data-testid="debug-ports-unavailable">{{ t('debug.ports.unavailable') }}</p>
        <p v-else-if="online && portsStatus === 'ok'" class="dt-empty" data-testid="debug-ports-empty">{{ t('debug.ports.empty') }}</p>
      </section>
    </div>
  </div>
  </Teleport>
</template>

<style scoped>
.dt-mask {
  position: fixed;
  inset: 0;
  background: rgba(var(--mask-rgb), 0.42);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: 60;
  padding: 16px;
}
.dt {
  width: min(560px, 100%);
  max-height: min(78vh, 720px);
  overflow-y: auto;
  background: var(--paper-2);
  color: var(--ink);
  border-radius: 14px;
  padding: 18px 20px 20px;
  box-shadow: 0 18px 48px rgba(var(--shadow-rgb), 0.24);
}
.dt-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
}
.dt-head h3 {
  margin: 0;
  font-size: 16px;
}
.dt-sub {
  margin: 2px 0 0;
  font-size: 12px;
  color: var(--ink-2);
  word-break: break-all;
}
.dt-x {
  border: none;
  background: transparent;
  font-size: 22px;
  line-height: 1;
  cursor: pointer;
  color: var(--ink-2);
  min-width: 32px;
  min-height: 32px;
}
.dt-hint {
  margin: 8px 0 0;
  font-size: 12px;
  color: var(--ink-2);
}
.dt-err {
  margin: 10px 0 0;
  font-size: 13px;
  color: var(--verm-ink);
}
.dt-sec {
  margin-top: 18px;
}
.dt-sec-head {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 8px;
}
.dt-sec h4 {
  margin: 0 0 8px;
  font-size: 13px;
  color: var(--ink-2);
  font-weight: 600;
}
.dt-empty {
  margin: 0;
  font-size: 13px;
  color: var(--ink-2);
}
.dt-list {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.dt-item {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  padding: 8px 10px;
  border: 1px solid var(--line);
  border-radius: 8px;
}
.dt-item-main {
  display: flex;
  align-items: baseline;
  gap: 8px;
  min-width: 0;
  flex: 1 1 200px;
}
.dt-port {
  font-weight: 600;
  font-size: 13px;
}
.dt-cmd,
.dt-left,
.dt-why {
  font-size: 12px;
  color: var(--ink-2);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.dt-acts {
  display: flex;
  gap: 6px;
  flex-wrap: wrap;
}
.dt-btn,
.dt-link {
  min-height: 30px;
  padding: 0 10px;
  border-radius: 6px;
  border: 1px solid var(--line);
  background: var(--paper-2);
  color: var(--ink);
  font-size: 12px;
  cursor: pointer;
  text-decoration: none;
  white-space: nowrap;
  display: inline-flex;
  align-items: center;
}
.dt-btn.primary {
  background: var(--azure);
  border-color: var(--azure);
  color: var(--on-accent);
}
.dt-btn.danger {
  color: var(--verm-ink);
  border-color: color-mix(in srgb, var(--verm-ink) 40%, transparent);
}
.dt-btn:disabled,
.dt-link:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
.dt-link {
  border: none;
  background: none;
  color: var(--ink-2);
  padding: 0;
}
.dt-ports {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  border: 1px solid var(--line);
  border-radius: 10px;
  overflow: hidden;
}
.dt-ports li + li {
  border-top: 1px solid var(--line);
}
/* 整行就是按钮：端口号一列定宽，进程名与路径居中一列，右侧一个「打开 ›」提示点哪儿都行。 */
.dt-port-row {
  display: grid;
  grid-template-columns: 4.5em minmax(0, 1fr) auto;
  align-items: center;
  gap: 10px;
  width: 100%;
  min-height: 44px;
  padding: 8px 12px;
  font: inherit;
  text-align: left;
  color: var(--ink);
  background: transparent;
  border: 0;
  cursor: pointer;
}
.dt-port-row:hover:not(:disabled) {
  background: var(--azure-wash);
}
.dt-port-row:disabled {
  cursor: default;
}
.dt-port-row:disabled .dt-port-num,
.dt-port-row:disabled .dt-port-cmd {
  color: var(--ink-faint);
}
.dt-port-row.asked {
  box-shadow: inset 3px 0 0 var(--azure);
}
.dt-port-num {
  font: 600 14px/1.3 ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-variant-numeric: tabular-nums;
}
.dt-port-main {
  display: flex;
  flex-direction: column;
  gap: 1px;
  min-width: 0;
}
.dt-port-cmd {
  font-size: 13px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.dt-path {
  font: 12px/1.4 ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  color: var(--ink-2);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.dt-port-go {
  font-size: 12.5px;
  color: var(--azure);
  white-space: nowrap;
}
.dt-port-go:not(:empty)::after {
  content: ' ›';
}
.dt-port-row.opened .dt-port-go {
  color: var(--ink-2);
}
.dt-port-row:focus-visible {
  outline: 2px solid var(--azure);
  outline-offset: -2px;
}
@media (max-width: 480px) {
  .dt {
    padding: 14px;
    max-height: 88vh;
  }
  .dt-item {
    align-items: flex-start;
  }
  .dt-acts {
    width: 100%;
  }
  .dt-acts .dt-btn {
    flex: 1 1 auto;
    justify-content: center;
  }
}
</style>
