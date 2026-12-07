// 单人版「添加电脑」的接入命令：整个页面共用一张码。
// 服务端每签一张新码就让同一管理员上一张失效，所以这里在浏览器内复用——重开弹框、
// 在弹框与空设备页之间来回都拿同一条命令，不会因为多看一眼就把用户手里已经复制走的那条作废。
import { computed, ref } from 'vue'
import { InstallCodeError, issueInstallCommand, type InstallCommand, type InstallOS } from '../api/onboard'

const commands = ref<InstallCommand['commands'] | null>(null)
const code = ref('') // 这张码本身，查接入进度要带它
const deadline = ref(0) // 收到响应时的 Date.now() + expiresInSec，之后只比浏览器自己的时钟
const loading = ref(false)
const error = ref<Error | null>(null)
const now = ref(Date.now())

const TICK_MS = 30_000
let inflight: Promise<void> | null = null
let tick: ReturnType<typeof setInterval> | undefined
let expiry: ReturnType<typeof setTimeout> | undefined

function stopTimers() {
  clearInterval(tick)
  clearTimeout(expiry)
  tick = expiry = undefined
}

function startTimers() {
  stopTimers()
  const refresh = () => (now.value = Date.now())
  tick = setInterval(refresh, TICK_MS)
  expiry = setTimeout(() => {
    refresh()
    stopTimers()
  }, Math.max(0, deadline.value - Date.now()))
}

const expired = computed(() => commands.value !== null && now.value >= deadline.value)
const minutesLeft = computed(() => Math.max(0, Math.ceil((deadline.value - now.value) / 60_000)))

function issue(os: InstallOS): Promise<void> {
  loading.value = true
  error.value = null
  inflight = (async () => {
    try {
      const got = await issueInstallCommand(os)
      commands.value = got.commands
      code.value = got.code
      now.value = Date.now()
      deadline.value = now.value + got.expiresInSec * 1000
      startTimers()
    } catch (e) {
      error.value = e instanceof Error ? e : new InstallCodeError(String(e), '')
    } finally {
      loading.value = false
      inflight = null
    }
  })()
  return inflight
}

/** 有没过期的命令就直接用；有请求在途就等它；否则签一张。 */
function ensure(os: InstallOS): Promise<void> {
  if (inflight) return inflight
  if (commands.value && !expired.value && !error.value) return Promise.resolve()
  return issue(os)
}

/** 用户点「重新生成」：不管手里有没有，都签新的（在途时仍等在途那一个）。 */
function regenerate(os: InstallOS): Promise<void> {
  return inflight ?? issue(os)
}

/** 这张码已经被一台电脑用掉：清空，下次再要就是新的。 */
function consume() {
  stopTimers()
  commands.value = null
  code.value = ''
  deadline.value = 0
  error.value = null
}

export function useInstallCommand() {
  return { commands, code, loading, error, expired, minutesLeft, ensure, regenerate, consume }
}
