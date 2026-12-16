// 「没生效的设置」浮层：会话起来时、以及之后又有新的一项到达时，在页面顶部按提醒级别弹一次（不占位）。
// 对话页（ChatPane）与终端页（SessionStage）共用这一处，两边行为一致；常驻的那几行文字由调用方自己摆。
// 只有一项时浮层就是那一行原文；几项一起到时写明是哪几项，对话页带「查看」打开模型小卡。
import { computed, watch } from 'vue'
import { t } from '../i18n'
import { useSessionStore } from '../stores/session'
import { unappliedItems, unappliedLines } from '../util/unapplied'
import { toast, type ToastAction } from './useToast'

export function useUnappliedToast(
  sid: () => string,
  opts: {
    /** 为真时这一刻不弹（例如历史记录页）。 */
    skip?: () => boolean
    /** 几项一起到时浮层上的「查看」按钮；没有就不带按钮。 */
    view?: () => ToastAction | undefined
  } = {},
) {
  const sessionStore = useSessionStore()
  const lines = computed(() => unappliedLines(sessionStore.unapplied[sid()]?.value))
  watch(
    () => sessionStore.unapplied[sid()],
    (entry) => {
      if (opts.skip?.() || !entry || entry.added <= 0) return
      sessionStore.ackUnapplied(sid())
      const arrived = unappliedLines(entry.value, entry.fresh)
      if (arrived.length === 1) toast(arrived[0], 6000, 'warn')
      else if (arrived.length > 1) {
        const items = unappliedItems(entry.value, entry.fresh).join(t('unapplied.itemJoin'))
        toast(t('unapplied.toastMany', { n: arrived.length, items }), 8000, 'warn', opts.view?.())
      }
    },
    { immediate: true },
  )
  return { lines }
}
