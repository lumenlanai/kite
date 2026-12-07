// 单人版「添加电脑」的数据：整个页面共用的那张接入码 + 这张码的接入进度。
// 弹框与空设备页都用它；谁先打开谁起查，关闭 / 卸载时停止。
//   · 进度第一次报「已认领 / 不能再用」：清掉手里的码，命令框随之显示「已用过 / 请先重新生成」。
//   · 重开时存着的码一查就已用过或不能再用：自动签新码；仍可用就接着用。
//   · 浏览器端的有效期倒计时到 0 时不自己判过期，立刻查一次，以服务端结果为准。
import { computed, inject, ref, watch } from 'vue'
import { routerKey } from 'vue-router'
import { fetchInstallProgress, InstallCodeError, type InstallOS } from '../api/onboard'
import { detectInstallOS, type InstallStep } from '../components/install/installSteps'
import { t } from '../i18n'
import { useEnrollProgress } from './useEnrollProgress'
import { useInstallCommand } from './useInstallCommand'

export function useSoloInstall() {
  const code = useInstallCommand()
  const router = inject(routerKey, null)
  const os = ref<InstallOS>(detectInstallOS())
  const poll = useEnrollProgress(fetchInstallProgress, { onUsed })

  // 自动换新码每次打开最多一次：新码一查仍是「已用 / 不能再用」时就停下显示，不再循环签发。
  let autoRenewed = false

  function onUsed(firstReply: boolean) {
    code.consume()
    if (firstReply && !autoRenewed) {
      autoRenewed = true
      void renew()
    }
  }

  async function renew() {
    await code.regenerate(os.value)
    if (code.code.value) poll.start(code.code.value)
  }

  /** 打开时调用：手里有没过期的码就接着用，没有就签一张；然后开始查进度。 */
  async function begin() {
    autoRenewed = false
    await code.ensure(os.value)
    if (code.code.value) poll.start(code.code.value)
  }

  /** 用户点「重新生成」或签发失败后点「重试」。 */
  async function regenerate() {
    autoRenewed = true
    poll.stop()
    poll.progress.value = null
    await renew()
  }

  function view(machineId: string) {
    void router?.push({ path: '/devices', query: { machine: machineId } })
  }

  watch(
    () => code.expired.value,
    (expired) => {
      if (expired) poll.refresh()
    },
  )

  const steps = computed<InstallStep[]>(() => {
    const c = code.commands.value
    return c ? [{ kind: 'install', command: c[os.value] }] : []
  })
  const error = computed(() => {
    const e = code.error.value
    if (!e) return ''
    return e instanceof InstallCodeError && e.code === 'database_required' ? t('onboard.code.dbRequired') : e.message || t('onboard.gen.error')
  })
  const validityText = computed(() => {
    if (!code.commands.value || code.loading.value || code.expired.value) return ''
    const min = code.minutesLeft.value
    return min <= 1 ? t('onboard.code.validityLast') : t('onboard.code.validity', { min })
  })

  return {
    os,
    steps,
    error,
    validityText,
    generating: code.loading,
    progress: poll.progress,
    failing: poll.failing,
    begin,
    regenerate,
    stop: poll.stop,
    view,
  }
}
