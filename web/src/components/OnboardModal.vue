<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { onboardMachine, OnboardQuotaError } from '../api/onboard'
import { kiteCap, useUsageGate } from '@lumenlanai/kite-web/hooks'
import { useSoloInstall } from '../composables/useSoloInstall'
import InstallSteps from './install/InstallSteps.vue'
import InstallStepsDialog from './install/InstallStepsDialog.vue'
import ReloginButton from './ReloginButton.vue'
import { useAuthStore } from '../stores/auth'
import { useFleetStore } from '../stores/fleet'
import { config } from '../api/config'
import { authDeviceFlow, authLinksIfAny, type DeviceInfo } from '@lumenlanai/kite-web/auth'
import { proxyTroubleshootSteps } from '../util/osCommands'
import { useBrowserGuard } from '../composables/useBrowserGuard'
import { useViewport } from '../composables/useViewport'
import { isInAppBrowser } from '../util/ua'
import { t } from '../i18n'

const props = defineProps<{ open: boolean }>()
// 设备授权页（账号服务上，用户在任意设备打开它输机器码）。
// 没有账号服务的版本（个人版）：接入命令自带一次性接入码，不需要去授权页，授权页与就地确认那一段都不出现。
const accountDeviceURL = authLinksIfAny()?.device ?? ''
const emit = defineEmits<{ close: [] }>()
// 单人版：命令自带一次性接入码，网页在浏览器内共用一张码；不签机器令牌，也没有授权页与分享。
// 单人版的弹框整个换成 InstallStepsDialog（数据在 useSoloInstall）；下面其余部分只服务非单人版。
const byCode = kiteCap('enrollByCode')
const solo = useSoloInstall()
// 受限登录里签不出接入命令、也不能输码授权：弹框里只给「重新登录后办理」，不发请求。
const auth = useAuthStore()

// 视口：分享按钮只在移动/窄屏出（桌面就地装机方便、且命令与授权页各自有复制按钮，分享按钮多余）。
const { narrow } = useViewport()

// 装机诚实降级：装 daemon 需桌面——微信等内嵌壳里命令可复制（文本不拦），但插提示条 +
// 「在浏览器打开」入口（guard 命中弹降级卡，给复制链接/打开浏览器出口，红线 G1）。
const inApp = computed(() => isInAppBrowser())
const { guard } = useBrowserGuard()
function openInstallInBrowser() {
  guard('install', () => {})
}

// ── OS 选项卡（自动探测默认选中）──
type OS = 'linux' | 'macos' | 'windows'
const osTabs: { id: OS; label: string }[] = [
  { id: 'linux', label: 'Linux' },
  { id: 'macos', label: 'macOS' },
  { id: 'windows', label: 'Windows' },
]
function detectOS(): OS {
  const ua = navigator.userAgent || ''
  if (/Win/i.test(ua)) return 'windows'
  if (/Mac/i.test(ua)) return 'macos'
  return 'linux'
}
const os = ref<OS>(detectOS())

// ── scope 真表单（agent 多选；提交真生效，relay 据此限定 token）──
// 工作区前缀已从接入弹窗移除：接入时 web 不知机器 OS，给的路径示例只能猜、易误导，且旧实现里
// 填了「没生效」的体感来自此。改为**接入成功后**在机群「机器设置」按真实 OS 配置（osCommands.workspaceExample），
// 并与新建终端联动。这里只留 agent 白名单选择。

// ── 接入命令（从 relay onboard API 取，不再占位）──
// 打开弹窗即自动生成（去掉「先点生成接入命令」这一步——它纯属多余）；改 agent 白名单即重新签发。
const loading = ref(false)
const errorMsg = ref('')
// 已识别的操作限制由插件提供原因和恢复操作。
const expiredLock = ref(false)
const accessGate = useUsageGate()
const result = ref<{ install: string; installPs1: string } | null>(null)
// 新机已接入（就地授权成功或看到新机在线）：成功态，随后自动关闭。
const authorized = ref(false)
// 请求序号守门：连点重生成时只让**最新一次**的响应落地，避免旧响应覆盖新结果（乱序竞态）。
let genSeq = 0

const command = computed(() => {
  if (!result.value) return ''
  return os.value === 'windows' ? result.value.installPs1 : result.value.install
})

const copied = ref(false)
function copy() {
  if (!command.value) return
  if (navigator.clipboard) navigator.clipboard.writeText(command.value)
  copied.value = true
  setTimeout(() => (copied.value = false), 1400)
}

// ── 就地输码确认（device flow）──
// user_code 格式按 account cryptoauth/device_code.go：XXXX-XXXX（8 位 base32 子集 + 连字符）。
// base32 子集 = 数字 + 大写字母去掉易混的 0/O/1/I（Crockford 风格）；UI 不强约束字符集，
// 只做大写 + 自动补连字符 + 8 位长度，真正合法性由后端 deviceInfo 裁定（防钓鱼也在后端）。
const DEVICE_CODE_LEN = 8 // 不含连字符
const deviceCode = ref('') // 含连字符的展示值 XXXX-XXXX
const deviceInfo = ref<DeviceInfo | null>(null)
const deviceLoading = ref(false) // deviceInfo 查询中
const authorizing = ref(false) // authorizeDevice 进行中
const deviceErr = ref('')
// 防钓鱼二次确认：归属查到「非官方应用」时，必须勾选此项才放行授权（别让用户无感授权钓鱼应用）。
const unofficialAck = ref(false)

// 授权成功后自动关闭：显一瞬「成功」态让用户看到，再 emit('close')。
const AUTO_CLOSE_MS = 900
let autoCloseTimer: ReturnType<typeof setTimeout> | null = null
function clearAutoCloseTimer() {
  if (autoCloseTimer !== null) {
    clearTimeout(autoCloseTimer)
    autoCloseTimer = null
  }
}

// ── 入册事件驱动收敛──
// 用户在**外部授权页**（account /device）输码授权时，本弹框收不到就地确认的成功回调——此前只能
// 干等用户手动关（左侧机器树其实已出现新机）。以 fleet 快照为事件源：打开弹框时记存量机器 id，
// 之后任何**新 id 且在线**的机器出现 = 这台机完成授权入册 → 转成功态 + 自动关闭。
// 就地确认路（authorizeDevice ok）与外链路由此统一收敛；轻微误收（恰有另一台机同时入册）也语义
// 无害——弹框的使命「接入一台新机」确实完成了。
const fleet = useFleetStore()
const baseMachineIds = ref<Set<string>>(new Set())
// baseline 是否已锚定：弹框可能在 fleet 首帧快照前打开（machines 还空、synced=false），此时不能把
// 首帧全量误判成新机——未同步则等首帧快照先作 baseline，其后的新增才算入册事件（空机群首台机场景
// 由此正确覆盖：首帧空集锚定后，下一帧的首台机照常识别）。
const baselineAnchored = ref(false)
const joinedMachine = ref('') // 新入册机器的展示名（成功态文案用）
function anchorBaseline() {
  baseMachineIds.value = new Set(fleet.machines.map((m) => m.id))
  baselineAnchored.value = fleet.synced
}
watch(
  () => fleet.machines,
  (list) => {
    if (!props.open || byCode || authorized.value) return
    if (!baselineAnchored.value) {
      // fleet 首帧快照到达（applySnapshot 每帧换新数组引用，本 watcher 必触发）：全量作 baseline。
      baseMachineIds.value = new Set(list.map((m) => m.id))
      baselineAnchored.value = true
      return
    }
    const fresh = list.find((m) => !baseMachineIds.value.has(m.id) && m.online)
    if (fresh) {
      joinedMachine.value = fresh.displayName || fresh.hostname || fresh.id
      authorized.value = true
      clearAutoCloseTimer()
      autoCloseTimer = setTimeout(() => {
        autoCloseTimer = null
        emit('close')
      }, AUTO_CLOSE_MS * 2) // 外链路用户视线可能不在弹框上，多留一拍看清成功态
    }
  },
  { deep: false },
)

// ── 接入流程可见状态机 ──
// 让用户全程看到「走到哪一步」，而非只有一个 loading 文案干等。
// 各阶段判据（按优先级自下而上覆盖）：
//   generating  生成接入命令中（点了生成、还没拿到 result）
//   waiting     命令已生成、正等目标机连入 + 用户输码（默认稳态）
//   authorizing 设备授权进行中（confirmAuthorize 在跑）
//   success     已授权（即将自动关闭）
type Stage = 'generating' | 'waiting' | 'authorizing' | 'success'
const stage = computed<Stage>(() => {
  if (authorized.value) return 'success'
  if (authorizing.value) return 'authorizing'
  if (loading.value) return 'generating'
  return 'waiting'
})

// 归一：去连字符、大写、限 base32 可见字符、截到 8 位，再每 4 位插连字符。
function normalizeDeviceCode(raw: string): string {
  const body = raw
    .toUpperCase()
    .replace(/[^A-Z0-9]/g, '')
    .slice(0, DEVICE_CODE_LEN)
  return body.length > 4 ? body.slice(0, 4) + '-' + body.slice(4) : body
}

const deviceCodeBody = computed(() => deviceCode.value.replace(/-/g, ''))
const deviceCodeComplete = computed(() => deviceCodeBody.value.length === DEVICE_CODE_LEN)

// 防钓鱼闸门：归属是非官方应用（official === false）。
const isUnofficial = computed(() => deviceInfo.value?.official === false)
// 授权按钮可点的硬闸门（不只是劝阻）：
//   1) 码必须齐；
//   2) 必须先 lookupDevice 成功拿到 deviceInfo（未查 / 查失败一律不放行）；
//   3) 非官方应用须勾选二次确认；
//   4) 不在查询 / 授权进行中。
const canAuthorize = computed(
  () =>
    deviceCodeComplete.value &&
    deviceInfo.value !== null &&
    (!isUnofficial.value || unofficialAck.value) &&
    !deviceLoading.value &&
    !authorizing.value,
)

// 输码防抖：每次按键都重置上次查询结果（避免拿旧应用名误导），但 deviceInfo lookup
// 不每键发——延后 ~300ms，停手才查（失焦 lookupDevice 走即时分支、清掉这个定时器）。
const LOOKUP_DEBOUNCE_MS = 300
let lookupTimer: ReturnType<typeof setTimeout> | null = null
function clearLookupTimer() {
  if (lookupTimer !== null) {
    clearTimeout(lookupTimer)
    lookupTimer = null
  }
}

function onDeviceCodeInput(e: Event) {
  const next = normalizeDeviceCode((e.target as HTMLInputElement).value)
  if (next !== deviceCode.value) deviceCode.value = next
  // 改码即作废上次查询结果与授权态（避免拿旧应用名误导），并清非官方二次确认。
  deviceInfo.value = null
  deviceErr.value = ''
  authorized.value = false
  unofficialAck.value = false
  // 防抖：重排定时器，停手 ~300ms 后才真正查归属——避免每键打 deviceInfo。
  clearLookupTimer()
  if (deviceCodeComplete.value) {
    lookupTimer = setTimeout(() => {
      lookupTimer = null
      void lookupDevice()
    }, LOOKUP_DEBOUNCE_MS)
  }
}

// 失焦：码齐了就查归属（防钓鱼——展示真实应用名 + official 徽标）。
// 失焦是「确定停手」信号 → 清掉防抖定时器、立刻查（不再等 300ms）。
async function lookupDevice() {
  clearLookupTimer()
  if (!deviceCodeComplete.value) return
  if (config.mock) {
    // mock 无真 account：本地造一条演示归属，便于离线预览 UI。
    deviceInfo.value = { clientId: 'kiteapp', name: t('onboard.device.mockApp'), official: true }
    return
  }
  deviceErr.value = ''
  deviceLoading.value = true
  // 重查即清上次的非官方二次确认（避免拿旧应用的勾选放行新码）。
  unofficialAck.value = false
  try {
    deviceInfo.value = await authDeviceFlow().info(deviceCode.value)
  } catch (e) {
    deviceInfo.value = null
    // G1：诚实报错 + 可执行出口（重输码 / 去外链授权），不静默假装。
    deviceErr.value = friendlyDeviceErr(e, t('onboard.device.lookupError'))
  } finally {
    deviceLoading.value = false
  }
}

// 确认授权这台机器（带已登录 kiteapp 身份）。
async function confirmAuthorize() {
  // 防钓鱼硬闸门：未查归属 / 查失败 / 非官方未二次确认 一律不放行（不只是按钮置灰，逻辑上也拦）。
  if (!canAuthorize.value) return
  deviceErr.value = ''
  authorizing.value = true
  try {
    const r = await authDeviceFlow().authorize(deviceCode.value)
    if (!r.ok) throw new Error(t('onboard.device.authError'))
    authorized.value = true
    // 授权成功 → 先显极短「成功」态再自动关闭，别让用户停在对话框里以为没成功。
    clearAutoCloseTimer()
    autoCloseTimer = setTimeout(() => {
      autoCloseTimer = null
      emit('close')
    }, AUTO_CLOSE_MS)
  } catch (e) {
    authorized.value = false
    // G1：失败诚实显示 + 留外链出口，绝不假装授权成功。
    deviceErr.value = friendlyDeviceErr(e, t('onboard.device.authError'))
  } finally {
    authorizing.value = false
  }
}

// fetch 层异常（网络断 / CORS 预检被拦 / 混合内容）浏览器只给一句英文 `Failed to fetch`——
// 对用户不可操作（真机反馈原样透出）。翻译成人话 + 指去上方外链授权页
// （外链路走 account 同源页面，不受本站跨域配置影响，是可靠的兜底出口）。
function friendlyDeviceErr(e: unknown, fallback: string): string {
  if (e instanceof TypeError) return t('onboard.device.netError')
  return e instanceof Error ? e.message : fallback
}

// 设备授权页 URL（从 accountBaseURL 派生、不硬编码）+ 复制。
const deviceURLCopied = ref(false)
function copyDeviceURL() {
  if (navigator.clipboard) navigator.clipboard.writeText(accountDeviceURL)
  deviceURLCopied.value = true
  setTimeout(() => (deviceURLCopied.value = false), 1400)
}

// 分享 / 复制接入信息（[真机反馈 #5]）：移动端就地装 daemon 不便 → 把「目标机要跑的命令 + 授权页 + 安全警告」
// 打包成一段文本，优先 navigator.share（手机上可直接发到微信），无 Web Share（多数桌面）则回退复制到剪贴板。
// ★安全红线：分享文本里**必带威胁警告**——这条命令会装 daemon 并授权远程操控目标机，只能发给自己 / 信任的人。
const shared = ref(false)
const canShare = typeof navigator !== 'undefined' && typeof (navigator as Navigator).share === 'function'
function buildShareText(): string {
  const osLabel = osTabs.find((x) => x.id === os.value)?.label ?? os.value
  if (!accountDeviceURL) return t('onboard.share.textCommandOnly', { os: osLabel, command: command.value })
  return t('onboard.share.text', { os: osLabel, command: command.value, url: accountDeviceURL })
}
async function shareEnroll() {
  if (!command.value) return
  const text = buildShareText()
  const nav = navigator as Navigator & { share?: (d: { title?: string; text?: string }) => Promise<void> }
  if (typeof nav.share === 'function') {
    // 原生分享面板（手机可选微信）。用户取消 / 失败静默（已看到面板，不打扰）。
    try {
      await nav.share({ title: t('onboard.share.title'), text })
    } catch {
      /* 取消或不支持目标，忽略 */
    }
    return
  }
  // 桌面无 Web Share → 复制到剪贴板，给「已复制」反馈。
  if (navigator.clipboard) await navigator.clipboard.writeText(text).catch(() => {})
  shared.value = true
  setTimeout(() => (shared.value = false), 1600)
}

async function generate() {
  const seq = ++genSeq // 本次请求序号；仅当响应回来时仍是最新才落地
  errorMsg.value = ''
  expiredLock.value = false
  loading.value = true
  try {
    // mock 模式无真 relay：本地造一条演示命令（域名从 location 推导，仍不硬编码）。
    if (config.mock) {
      const base = `${location.protocol}//${location.host}`
      if (seq === genSeq) {
        result.value = {
          install: `curl -fsSL ${base}/install | sh`,
          installPs1: `powershell -NoProfile -ExecutionPolicy Bypass -Command "irm ${base}/install.ps1 | iex"`,
        }
      }
      return
    }
    const resp = await onboardMachine({
      machineId: '', // relay 自分配（device flow 入册时也会再确认机器身份）
      // 接入不再选智能体范围（探测到即可用 = 不限）：砍掉理解成本最高的一步，
      // 接入后在「机器设置」随时收紧（scope 配置页）。workspaces 同理（更早已移）。
      agents: [],
    })
    if (seq === genSeq) result.value = { install: resp.install, installPs1: resp.installPs1 }
  } catch (e) {
    // 接入额度 / 到期闸（402）：按 reason 分流。懒取 store（仅 402 路径需要）：
    // 避免无 pinia 场景在 setup 期硬依赖（与既有 OnboardModal 测试解耦）。
    if (e instanceof OnboardQuotaError) {
      const ent = useUsageGate()
      if (ent.isPersistent?.(e.upgrade.reason)) {
        // 到期不再弹升级弹窗（promptUpgrade 对到期已收口忽略）； 就地呈现从
        // 「报错文案」改为琥珀引导态（统一文案家族 + 立即续费 CTA，面板不关），并 refetch 权威快照
        // 点亮常驻承载面（顶部 expired 横幅带续费入口 + 新建置灰）。
        void ent.refetch()
        if (seq === genSeq) expiredLock.value = true
        return
      }
      // 额度 402（一次性显式操作的 gating）仍走升级引导弹窗（带「数据已保留」承诺）并关接入弹窗。
      ent.presentLimit?.({
        reason: e.upgrade.reason,
        status: e.upgrade.status,
        maxMachines: e.upgrade.maxMachines,
        currentMachines: e.upgrade.currentMachines,
        message: e.message,
      })
      emit('close')
      return
    }
    if (seq === genSeq) errorMsg.value = e instanceof Error ? e.message : t('onboard.gen.error')
  } finally {
    if (seq === genSeq) loading.value = false
  }
}

// 打开时重置一次（避免上次的命令残留）+ 自动生成接入命令（去掉「先点生成」这一步）。
watch(
  () => props.open && !auth.webEntry,
  (isOpen) => {
    if (!isOpen) {
      genSeq++ // 关闭：让在途响应作废，不再落地
      solo.stop()
      return
    }
    if (byCode) {
      solo.os.value = detectOS()
      void solo.begin() // 手里有没过期、没用过的码就接着用，不另签
      return
    }
    result.value = null
    errorMsg.value = ''
    expiredLock.value = false
    os.value = detectOS()
    // 重置就地输码区（避免上次的码 / 应用归属 / 授权态残留）。
    deviceCode.value = ''
    deviceInfo.value = null
    deviceErr.value = ''
    authorized.value = false
    deviceLoading.value = false
    authorizing.value = false
    unofficialAck.value = false
    // 入册事件基线：记当前存量机器，之后 fleet 出现的新在线机 = 授权入册成功。
    joinedMachine.value = ''
    anchorBaseline()
    // 清掉上轮可能挂起的防抖 / 自动关闭定时器，避免跨次开关串扰。
    clearLookupTimer()
    clearAutoCloseTimer()
    void generate() // 打开即生成（无需用户先点按钮）
  },
  { immediate: true }, // 以 open=true 挂载（如测试 / 直接打开）也要生成；open=false 时上面提前返回
)

// 卸载时兜底清定时器，防回调在组件销毁后乱跑。
onBeforeUnmount(() => {
  clearLookupTimer()
  clearAutoCloseTimer()
})

// ── 连通性排查折叠区──
// 「机器没出现 / 连不上（含整机靠代理出网）」的自助步骤。命令按当前 OS 选项卡取（osCommands 单一真相源，
// 不在组件硬编码）。OnboardModal 的 os 用 'macos'，osCommands 用 'darwin'，此处映射。
const troubleshootOpen = ref(false)
const proxySteps = computed(() => proxyTroubleshootSteps(os.value === 'macos' ? 'darwin' : os.value))

const { os: soloOs, steps: soloSteps, error: soloError, validityText: soloValidity, generating: soloGenerating, progress: soloProgress, failing: soloFailing } = solo
// 「查看这台电脑」：跳到设备页那台电脑，并关掉弹框。
function onViewComputer(machineId: string) {
  solo.view(machineId)
  emit('close')
}

function onBackdrop(e: MouseEvent) {
  if (e.target === e.currentTarget) emit('close')
}
</script>

<template>
  <!-- 单人版：命令自带一次性接入码。分步命令、有效期行与接入状态条都在 InstallSteps，弹框外壳在 InstallStepsDialog。 -->
  <InstallStepsDialog v-if="byCode && open" :title="t('dev.addComputer')" @close="emit('close')">
    <ReloginButton v-if="auth.webEntry" class="wb-btn primary" />
    <!-- 微信/内嵌壳装机降级提示：装 daemon 需桌面，给「在浏览器打开」诚实出口。 -->
    <div v-if="inApp && !auth.webEntry" class="install-inapp" data-testid="onboard-inapp">
      <span class="install-inapp-txt">{{ t('browserOnly.install.body') }}</span>
      <button type="button" class="install-inapp-btn" @click="openInstallInBrowser">
        {{ t('browserOnly.openBtn') }}
      </button>
    </div>
    <InstallSteps
      v-if="!auth.webEntry"
      v-model:os="soloOs"
      :steps="soloSteps"
      :validity-text="soloValidity"
      :regenerate-disabled="false"
      :generating="soloGenerating"
      :progress="soloProgress"
      :progress-error="soloFailing"
      :error="soloError"
      @regenerate="solo.regenerate()"
      @view="onViewComputer"
    />
  </InstallStepsDialog>
  <div v-else-if="!byCode" class="ovl" :class="{ open }" @click="onBackdrop">
    <div class="dlg">
      <h3>{{ t('onboard.title') }}</h3>
      <ReloginButton v-if="auth.webEntry" class="wb-btn primary" />
      <template v-else>
      <p>{{ t('onboard.intro') }}</p>

      <!-- 接入不再让用户选智能体范围（默认探测到即可用）：一句说明去哪收紧即可。 -->
      <p class="scope-note">{{ t('onboard.scope.note') }}</p>

      <!-- 到期引导态：琥珀非血红（到期是账务状态不是故障），统一文案家族 + 续费 CTA。 -->
      <div v-if="expiredLock" class="expired-hint" data-testid="onboard-expired-hint">
        {{ accessGate.lockHint?.('enroll') }}
        <button type="button" class="expired-cta" data-testid="onboard-expired-cta" @click="accessGate.resolveBlock?.()">
          {{ accessGate.nextStep?.() }}
        </button>
      </div>

      <!-- 生成失败时才出错误 + 重试（正常打开即自动生成，无需用户先点按钮）。 -->
      <div v-else-if="errorMsg" class="gen-row">
        <button class="add-btn" :disabled="loading" @click="generate()">
          {{ loading ? t('onboard.gen.loading') : t('onboard.gen.retry') }}
        </button>
        <span class="err">{{ errorMsg }}</span>
      </div>
      <div v-else-if="loading && !result" class="gen-loading">{{ t('onboard.gen.loading') }}</div>

      <!-- 接入流程可见状态机：让用户看到「走到哪一步」，而非只有 loading 文案干等。
           生成命令中 → 等待目标机连入 → 设备授权中 → 成功，逐段点亮（已过的打勾、当前高亮）。 -->
      <div v-if="result || loading" class="stage-bar" :data-stage="stage">
        <div class="stage-step" :class="{ active: stage === 'generating', done: stage !== 'generating' }">
          <span class="stage-dot"></span>
          <span class="stage-lbl">{{ t('onboard.stage.generating') }}</span>
        </div>
        <div
          class="stage-step"
          :class="{
            active: stage === 'waiting',
            done: stage === 'authorizing' || stage === 'success',
          }"
        >
          <span class="stage-dot"></span>
          <span class="stage-lbl">{{ t('onboard.stage.waiting') }}</span>
        </div>
        <div
          class="stage-step"
          :class="{ active: stage === 'authorizing', done: stage === 'success' }"
        >
          <span class="stage-dot"></span>
          <span class="stage-lbl">{{ t('onboard.stage.authorizing') }}</span>
        </div>
        <div class="stage-step" :class="{ active: stage === 'success' }">
          <span class="stage-dot"></span>
          <span class="stage-lbl">{{ t('onboard.stage.success') }}</span>
        </div>
      </div>

      <!-- 入册确认：fleet 出现新在线机 = 授权入册闭环（就地确认与外链授权
           两条路统一由此收敛），显机器名后自动关闭。 -->
      <div v-if="joinedMachine" class="joined-ok" data-testid="onboard-joined">
        {{ t('onboard.joined', { name: joinedMachine }) }}
      </div>

      <!-- 生成后：OS 选项卡 + 对应一键命令（自动换行、无横向滚动条；复制按钮与命令同行） -->
      <template v-if="result">
        <!-- 微信/内嵌壳装机降级提示：装 daemon 需桌面，给「在浏览器打开」诚实出口。 -->
        <div v-if="inApp" class="install-inapp" data-testid="onboard-inapp">
          <span class="install-inapp-txt">{{ t('browserOnly.install.body') }}</span>
          <button type="button" class="install-inapp-btn" @click="openInstallInBrowser">
            {{ t('browserOnly.openBtn') }}
          </button>
        </div>
        <div class="os-tabs">
          <button
            v-for="t in osTabs"
            :key="t.id"
            type="button"
            class="os-tab"
            :class="{ on: os === t.id }"
            @click="os = t.id"
          >
            {{ t.label }}
          </button>
        </div>
        <div class="cmd-box">
          <code class="cmd mono">{{ command }}</code>
          <button type="button" class="cmd-copy" @click="copy">
            {{ copied ? t('onboard.copied') : t('onboard.copy') }}
          </button>
        </div>

        <!-- 分享接入信息（[真机反馈 #5]）：移动端就地装机不便 → 一键把命令 + 授权页 + 安全警告发到微信 / 复制，
             发给自己再到目标电脑上跑。分享卡自带威胁警告（命令可授权远程操控目标机），就地也再提示一次。
             桌面端隐藏：桌面就地装机方便，命令框与授权页各自已有复制按钮，此分享按钮多余。 -->
        <div v-if="narrow" class="enroll-share" data-testid="enroll-share">
          <button type="button" class="enroll-share-btn" @click="shareEnroll">
            <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <path d="M4 12v7a1 1 0 0 0 1 1h14a1 1 0 0 0 1-1v-7" /><path d="M16 6l-4-4-4 4" /><path d="M12 2v13" />
            </svg>
            {{ shared ? t('onboard.copied') : canShare ? t('onboard.share.btn') : t('onboard.share.btnCopy') }}
          </button>
          <span class="enroll-share-warn">{{ t('onboard.share.warn') }}</span>
        </div>

        <template v-if="accountDeviceURL">
          <p class="device-note">{{ t('onboard.deviceNote') }}</p>

          <!-- 设备授权页：真可点链接（URL 从 accountBaseURL 派生、不埋说明文字）+ 复制 -->
          <div class="device-link-row">
            <span class="device-link-lbl">{{ t('onboard.device.urlLabel') }}</span>
            <a class="device-link mono" :href="accountDeviceURL" target="_blank" rel="noopener noreferrer">{{
              accountDeviceURL
            }}</a>
            <button type="button" class="link-copy" @click="copyDeviceURL">
              {{ deviceURLCopied ? t('onboard.copied') : t('onboard.device.copyUrl') }}
            </button>
          </div>

          <!-- 就地输码确认：已在目标机看到机器码？直接在控制台里确认，无需开外链 -->
          <div class="device-confirm">
            <div class="dc-title">{{ t('onboard.device.confirmTitle') }}</div>
            <div class="dc-hint">{{ t('onboard.device.confirmHint') }}</div>

            <div class="dc-input-row">
              <input
                class="dc-input mono"
                type="text"
                inputmode="text"
                autocapitalize="characters"
                spellcheck="false"
                maxlength="9"
                placeholder="XXXX-XXXX"
                :value="deviceCode"
                :aria-label="t('onboard.device.confirmTitle')"
                @input="onDeviceCodeInput"
                @blur="lookupDevice"
              />
              <span v-if="deviceLoading" class="dc-spin">{{ t('onboard.device.looking') }}</span>
            </div>

            <!-- 防钓鱼：失焦查到归属 → 显应用名 + 官方徽标 -->
            <div v-if="deviceInfo" class="dc-app">
              <span class="dc-app-name">{{ deviceInfo.name }}</span>
              <span v-if="deviceInfo.official" class="dc-badge" :title="t('onboard.device.officialTip')">{{
                t('onboard.device.official')
              }}</span>
              <span v-else class="dc-badge unofficial" :title="t('onboard.device.unofficialTip')">{{
                t('onboard.device.unofficial')
              }}</span>
            </div>

            <div v-if="deviceErr" class="dc-err">{{ deviceErr }}</div>

            <!-- 防钓鱼闸门提示：码齐但未确认归属（未查 / 查失败）→ 提示先确认归属，授权按钮置灰 -->
            <div
              v-if="!authorized && deviceCodeComplete && !deviceInfo && !deviceLoading && !deviceErr"
              class="dc-gate"
            >
              {{ t('onboard.device.lookupFirst') }}
            </div>

            <!-- 防钓鱼二次确认：归属是非官方应用 → 必须勾选才放行授权 -->
            <label v-if="!authorized && isUnofficial" class="dc-ack">
              <input type="checkbox" class="dc-ack-box" v-model="unofficialAck" />
              <span>{{ t('onboard.device.unofficialAck') }}</span>
            </label>

            <div v-if="authorized" class="dc-ok">{{ t('onboard.device.authorized') }}</div>

            <button
              v-if="!authorized"
              type="button"
              class="dc-go"
              :disabled="!canAuthorize"
              @click="confirmAuthorize"
            >
              {{ authorizing ? t('onboard.device.authorizing') : t('onboard.device.authorize') }}
            </button>
          </div>
        </template>

        <!-- 连通性排查折叠区：机器没出现 / 连不上（含整机靠代理出网）的自助步骤。
             命令按当前 OS 选项卡取（osCommands 单一真相源）。默认折叠，不喧宾夺主。 -->
        <div class="trouble">
          <button
            type="button"
            class="ts-toggle"
            :aria-expanded="troubleshootOpen"
            @click="troubleshootOpen = !troubleshootOpen"
          >
            <span class="ts-caret" :class="{ open: troubleshootOpen }">▸</span>
            {{ t('onboard.trouble.title') }}
          </button>
          <div v-if="troubleshootOpen" class="ts-body">
            <ol class="ts-list">
              <li>{{ t('onboard.trouble.checkRunning') }}</li>
              <li>
                <div class="ts-intro">{{ t('onboard.trouble.proxyIntro') }}</div>
                <div v-for="s in proxySteps" :key="s.os" class="ts-os">
                  <div v-if="proxySteps.length > 1" class="ts-os-label">{{ s.label }}</div>
                  <div class="ts-path mono">{{ t('onboard.trouble.confPath', { path: s.confPath }) }}</div>
                  <code class="ts-cmd mono">{{ s.setProxyCmd }}</code>
                  <div class="ts-or">{{ t('onboard.trouble.or') }}</div>
                  <code class="ts-cmd mono">{{ s.useSystemProxyCmd }}</code>
                  <div class="ts-then">{{ t('onboard.trouble.thenRestart') }}</div>
                  <code class="ts-cmd mono">{{ s.restartCmd }}</code>
                </div>
              </li>
              <li>{{ t('onboard.trouble.guidanceFile') }}</li>
            </ol>
          </div>
        </div>
      </template>

      </template>
      <div class="dlg-foot">
        <button class="x" @click="emit('close')">{{ t('common.close') }}</button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.ovl {
  display: none;
  position: fixed;
  inset: 0;
  background: rgba(var(--mask-rgb), 0.4);
  z-index: var(--z-drawer);
  align-items: center;
  justify-content: center;
  padding: 20px;
  overflow: auto;
}
.ovl.open {
  display: flex;
}
.dlg {
  background: var(--paper-2);
  border-radius: 14px;
  max-width: 620px;
  width: 100%;
  padding: 22px 24px;
  box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), 0.4);
  max-height: calc(100vh - 40px);
  overflow-y: auto;
}
.dlg h3 {
  font-size: 17px;
  font-weight: 600;
  margin-bottom: 6px;
}
.dlg p {
  font-size: 13px;
  color: var(--ink-2);
  margin-bottom: 14px;
  line-height: 1.6;
}

/* scope 表单 */
.scope {
  border: 1px solid var(--line);
  border-radius: 10px;
  padding: 13px 14px;
  background: var(--paper);
}
.scope-row {
  display: flex;
  align-items: center;
  gap: 12px;
}
.scope-row.col {
  flex-direction: column;
  align-items: stretch;
  gap: 6px;
  margin-top: 12px;
}
.scope-lbl {
  font-size: 13px;
  color: var(--ink-2);
  white-space: nowrap;
}
.scope-lbl small {
  color: var(--ink-faint);
  font-size: 11px;
}
.chips {
  display: flex;
  gap: 7px;
  flex-wrap: wrap;
}
.chip {
  font-size: 12.5px;
  font-family: var(--mono);
  color: var(--ink-2);
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 999px;
  padding: 4px 12px;
  cursor: pointer;
}
.chip.on {
  color: var(--on-accent);
  background: var(--azure);
  border-color: var(--azure);
}
.scope-hint {
  font-size: 11.5px;
  color: var(--ink-faint);
  margin-top: 6px;
}
.gen-row {
  display: flex;
  align-items: center;
  gap: 12px;
  margin: 16px 0 4px;
}
.gen-row .add-btn {
  flex: none;
  white-space: nowrap; /* 说明文字较长时，「重试」不被挤成竖排 */
}
.gen-row .err {
  font-size: 12.5px;
  color: var(--vermilion);
}
.gen-loading {
  font-size: 12.5px;
  color: var(--ink-faint);
  margin: 16px 0 4px;
}

/* 接入流程可见状态机：四段横向 stepper，已过段打勾、当前段高亮（靛蓝）、未到段灰。 */
.stage-bar {
  display: flex;
  flex-wrap: wrap;
  gap: 6px 14px;
  margin-top: 12px;
  padding: 9px 12px;
  border: 1px solid var(--line);
  border-radius: 8px;
  background: var(--paper);
}
.stage-step {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  color: var(--ink-faint);
}
.stage-dot {
  width: 9px;
  height: 9px;
  border-radius: 999px;
  border: 1.5px solid var(--ink-faint);
  background: transparent;
  flex-shrink: 0;
  box-sizing: border-box;
}
.stage-step.active {
  color: var(--azure);
  font-weight: 600;
}
.stage-step.active .stage-dot {
  border-color: var(--azure);
  background: var(--azure);
}
.stage-step.done {
  color: var(--ink-2);
}
.stage-step.done .stage-dot {
  border-color: var(--teal);
  background: var(--teal);
}

/* 微信/内嵌壳装机降级提示条：金 wash「注意」语义 + 「在浏览器打开」诚实出口。 */
.install-inapp {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
  margin-top: 12px;
  padding: 8px 11px;
  border: 1px solid var(--gold-line);
  background: var(--gold-wash);
  border-radius: 8px;
}
.install-inapp-txt {
  flex: 1;
  min-width: 0;
  font-size: 12px;
  color: var(--gold-ink);
  line-height: 1.5;
}
.install-inapp-btn {
  flex: none;
  min-height: 32px;
  font-size: 12px;
  color: var(--azure);
  background: var(--paper-2);
  border: 1px solid var(--azure-soft);
  border-radius: 7px;
  padding: 5px 11px;
  cursor: pointer;
  font-family: inherit;
  white-space: nowrap;
}
.install-inapp-btn:hover {
  background: var(--azure-wash);
}

/* OS 选项卡 */
.os-tabs {
  display: flex;
  gap: 4px;
  margin: 14px 0 0;
  border-bottom: 1px solid var(--line);
}
.os-tab {
  font-size: 13px;
  color: var(--ink-2);
  background: none;
  border: none;
  border-bottom: 2px solid transparent;
  padding: 7px 13px;
  cursor: pointer;
  font-family: inherit;
}
.os-tab.on {
  color: var(--ink);
  font-weight: 600;
  border-bottom-color: var(--azure);
}

/* 命令框：复制按钮与命令同行（flex）；命令单行展示，过长则**细横向滚动条**（不换行，更整齐）。 */
.cmd-box {
  display: flex;
  align-items: center;
  gap: 10px;
  margin-top: 12px;
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 10px 13px;
}
.cmd {
  flex: 1;
  min-width: 0; /* 允许 flex 子项收缩，使长命令在框内横向滚动而非把整框撑宽 */
  font-size: 12.5px;
  color: var(--cmd-ink);
  white-space: pre; /* 单行：不换行 */
  overflow-x: auto;
  padding-bottom: 2px; /* 给细滚动条留一点呼吸，不贴命令文字 */
  scrollbar-width: thin; /* Firefox：细滚动条 */
}
/* WebKit：把横向滚动条做细、淡，悬浮才明显，整体更清爽。 */
.cmd::-webkit-scrollbar {
  height: 5px;
}
.cmd::-webkit-scrollbar-track {
  background: transparent;
}
.cmd::-webkit-scrollbar-thumb {
  background: transparent;
  border-radius: 3px;
}
.cmd:hover::-webkit-scrollbar-thumb,
.cmd:focus-within::-webkit-scrollbar-thumb {
  background: var(--ink-faint);
}
.cmd-copy {
  flex: none;
  font-size: 11.5px;
  color: var(--azure);
  background: var(--paper-2);
  border: 1px solid var(--azure-soft);
  border-radius: 7px;
  padding: 4px 11px;
  cursor: pointer;
  font-family: inherit;
  white-space: nowrap;
}
.cmd-copy:hover:not(:disabled) {
  background: var(--azure-wash);
}
.cmd-copy:disabled {
  opacity: 0.55;
  cursor: not-allowed;
}
/* 分享接入信息（[真机反馈 #5]）：醒目主按钮 + 紧随的安全威胁警告（金 wash「注意」语义）。 */
.enroll-share {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
  margin-top: 12px;
}
.enroll-share-btn {
  flex: none;
  display: inline-flex;
  align-items: center;
  gap: 7px;
  font-size: 13px;
  font-weight: 600;
  color: var(--on-accent);
  background: var(--azure);
  border: none;
  border-radius: 8px;
  padding: 9px 15px;
  cursor: pointer;
  font-family: inherit;
}
.enroll-share-btn:hover {
  background: var(--azure-strong);
}
.enroll-share-btn svg {
  width: 15px;
  height: 15px;
}
.enroll-share-warn {
  flex: 1;
  min-width: 180px;
  font-size: 11.5px;
  color: var(--gold-ink);
  line-height: 1.45;
}
.device-note {
  font-size: 12px;
  color: var(--ink-2);
  margin-top: 12px !important;
  line-height: 1.65;
}

/* 设备授权页可点链接 + 复制 */
.device-link-row {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  margin-top: 8px;
}
.device-link-lbl {
  font-size: 12px;
  color: var(--ink-2);
  white-space: nowrap;
}
.device-link {
  font-size: 12.5px;
  color: var(--azure);
  text-decoration: underline;
  word-break: break-all;
}
.link-copy {
  font-size: 11.5px;
  color: var(--ink-2);
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 7px;
  padding: 3px 9px;
  cursor: pointer;
  font-family: inherit;
}

/* 就地输码确认区 */
.device-confirm {
  margin-top: 14px;
  border: 1px solid var(--line);
  border-radius: 10px;
  padding: 13px 14px;
  background: var(--paper);
}
.dc-title {
  font-size: 13px;
  font-weight: 600;
  color: var(--ink);
}
.dc-hint {
  font-size: 11.5px;
  color: var(--ink-faint);
  margin-top: 4px;
  line-height: 1.55;
}
.dc-input-row {
  display: flex;
  align-items: center;
  gap: 10px;
  margin-top: 10px;
}
.dc-input {
  font-size: 16px;
  letter-spacing: 0.16em;
  text-transform: uppercase;
  color: var(--ink);
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 8px 12px;
  width: 160px;
  text-align: center;
}
.dc-input:focus {
  outline: none;
  border-color: var(--azure);
}
.dc-spin {
  font-size: 12px;
  color: var(--ink-faint);
}
.dc-app {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-top: 10px;
}
.dc-app-name {
  font-size: 13px;
  font-weight: 600;
  color: var(--ink);
}
/* 归属徽标：复用顶栏 pending 徽标的轻量描边范式（非满色实心 pill），
   官方 = 靛蓝 wash（可信 / 信息）、非官方 = 金 wash（注意 / 先核验）——
   两色各自承载语义，不堆第二套绿主色，也不再是廉价土黄 badge。 */
.dc-badge {
  font-size: 11px;
  font-weight: 600;
  color: var(--azure);
  background: var(--azure-wash);
  border: 1px solid var(--azure-soft);
  border-radius: 6px;
  padding: 1px 8px;
}
.dc-badge.unofficial {
  color: var(--gold-ink);
  background: var(--gold-wash);
  border-color: var(--gold-line);
}
.dc-err {
  font-size: 12px;
  color: var(--vermilion);
  margin-top: 10px;
  line-height: 1.5;
}
.dc-gate {
  font-size: 12px;
  color: var(--ink-faint);
  margin-top: 10px;
  line-height: 1.5;
}
.dc-ack {
  display: flex;
  align-items: flex-start;
  gap: 8px;
  font-size: 12px;
  color: var(--gold-ink);
  margin-top: 10px;
  line-height: 1.45;
  cursor: pointer;
}
.dc-ack-box {
  margin-top: 2px;
  flex-shrink: 0;
  cursor: pointer;
}
.dc-ok {
  font-size: 12.5px;
  color: var(--teal);
  font-weight: 600;
  margin-top: 10px;
}
/* 入册确认横条：teal 成功语义，与 dc-ok 同族。 */
.joined-ok {
  margin-top: 10px;
  font-size: 13px;
  font-weight: 600;
  color: var(--teal);
}
.dc-go {
  margin-top: 12px;
  font-size: 13px;
  color: var(--on-accent);
  background: var(--azure);
  border: none;
  border-radius: 8px;
  padding: 8px 16px;
  cursor: pointer;
  font-family: inherit;
}
.dc-go:hover:not(:disabled) {
  background: var(--azure-strong);
}
.dc-go:disabled {
  opacity: 0.55;
  cursor: not-allowed;
}

/* 连通性排查折叠区：默认折叠的克制小节，命令框等宽换行、可读。 */
.trouble {
  margin-top: 14px;
  border-top: 1px solid var(--line);
  padding-top: 12px;
}
.ts-toggle {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 12.5px;
  font-family: inherit;
  color: var(--ink-2);
  background: none;
  border: none;
  padding: 0;
  cursor: pointer;
}
.ts-toggle:hover {
  color: var(--ink);
}
.ts-caret {
  display: inline-block;
  font-size: 11px;
  color: var(--ink-faint);
  transition: transform 0.15s ease;
}
.ts-caret.open {
  transform: rotate(90deg);
}
.ts-body {
  margin-top: 10px;
}
.ts-list {
  margin: 0;
  padding-left: 18px;
  font-size: 12.5px;
  color: var(--ink-2);
  line-height: 1.65;
}
.ts-list > li {
  margin-bottom: 8px;
}
.ts-intro {
  margin-bottom: 8px;
}
.ts-os-label {
  font-size: 11.5px;
  color: var(--ink-faint);
  font-weight: 600;
  margin: 6px 0 4px;
}
.ts-path {
  font-size: 11.5px;
  color: var(--ink-faint);
  margin-bottom: 6px;
  word-break: break-all;
}
.ts-cmd {
  display: block;
  font-size: 12px;
  color: var(--cmd-ink);
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 7px;
  padding: 7px 10px;
  margin: 4px 0;
  white-space: pre-wrap;
  word-break: break-all;
}
.ts-or,
.ts-then {
  font-size: 11.5px;
  color: var(--ink-faint);
  margin: 4px 0;
}
@media (prefers-reduced-motion: reduce) {
  .ts-caret {
    transition: none;
  }
}
.dlg-foot {
  margin-top: 18px;
  display: flex;
  justify-content: flex-end;
  gap: 9px;
}
.dlg-foot .x {
  font-size: 13px;
  color: var(--ink-2);
  border: 1px solid var(--line);
  background: var(--paper-2);
  border-radius: 8px;
  padding: 8px 15px;
  cursor: pointer;
  font-family: inherit;
}
.add-btn:disabled {
  opacity: 0.6;
  cursor: not-allowed;
}

/* 移动适配（[真机反馈 #5]：接入弹窗没做移动端适配）：窄屏改贴底全宽 sheet——
   底部升起、顶部圆角、占满可视高度内部滚动、留安全区，比居中小卡更趁手（拇指可达、不挤）。 */
@media (max-width: 680px) {
  .ovl {
    align-items: flex-end;
    padding: 0;
  }
  .ovl.open {
    animation: ob-sheet-in 0.24s cubic-bezier(0.22, 0.61, 0.36, 1);
  }
  .dlg {
    width: 100%;
    max-width: none;
    border-radius: 16px 16px 0 0;
    max-height: 92dvh;
    padding: 18px 16px calc(18px + env(safe-area-inset-bottom, 0px));
  }
  /* 命令过长在窄屏可换行展示，避免横向滚动条难触达。 */
  .cmd {
    white-space: pre-wrap;
    word-break: break-all;
  }
  /* OS 选项卡、命令、授权区在窄屏给足点击高度。 */
  .os-tab {
    padding: 9px 14px;
  }
  .enroll-share-btn,
  .cmd-copy,
  .link-copy {
    min-height: 38px;
  }
}
@keyframes ob-sheet-in {
  from {
    transform: translateY(8%);
    opacity: 0.6;
  }
  to {
    transform: translateY(0);
    opacity: 1;
  }
}
@media (prefers-reduced-motion: reduce) {
  .ovl.open {
    animation: none;
  }
}
/* 到期引导态：琥珀非血红（计费 tone 红线），CTA 与横幅「立即续费」同款语义。 */
.expired-hint {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  font-size: 12.5px;
  color: var(--gold-ink);
  background: var(--gold-wash);
  border-radius: 8px;
  padding: 9px 12px;
}
.expired-cta {
  flex: none;
  font-size: 12px;
  font-weight: 600;
  font-family: inherit;
  border-radius: 7px;
  padding: 3px 10px;
  cursor: pointer;
  border: 1px solid currentColor;
  background: transparent;
  color: inherit;
}
.expired-cta:hover {
  background: rgba(255, 255, 255, 0.55);
}
/* 接入简化说明行：替代原智能体选择步的克制一句话。 */
.scope-note {
  margin: 2px 0 10px;
  font-size: 12.5px;
  color: var(--ink-faint);
  line-height: 1.6;
}
</style>
