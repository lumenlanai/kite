// 「没生效的设置」浮层：会话起来时、以及之后又有新的一项到达时，在角落弹一次（不占位）。
// 对话页（ChatPane）与终端页（SessionStage）共用这一处，两边行为一致；常驻的那几行文字由调用方自己摆。
import { computed, watch } from 'vue'
import { t } from '../i18n'
import { useSessionStore } from '../stores/session'
import { unappliedLines } from '../util/unapplied'
import { toast, type ToastAction } from './useToast'

export function useUnappliedToast(
  sid: () => string,
  opts: {
    /** 为真时这一刻不弹（例如历史记录页）。 */
    skip?: () => boolean
    /** 浮层上的「查看」按钮；没有就不带按钮。 */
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
      if (!lines.value.length) return
      toast(t('unapplied.toastTitle', { n: lines.value.length }), 6000, 'info', opts.view?.())
    },
    { immediate: true },
  )
  return { lines }
}
