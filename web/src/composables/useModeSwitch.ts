// 对话模式 / 极客模式的统一切换：所有入口（对话页的卡片与提示条、极客模式页头、设置页）都走这一个函数。
// 它会等结果：失败或冲突时给一句中性的话（不弹红色 toast），入口留着可以重试。
// 每个使用方各自一个实例，所以提示只出现在点了的那一侧。
import { computed, ref } from 'vue'
import type { UiMode } from '../api/uiPrefs'
import { locale } from '../i18n'
import { uiModeMessages } from '../i18n/uiMode'
import { useUiModeStore } from '../stores/uiMode'

export type ModeSwitchState = 'idle' | 'saving' | 'failed' | 'conflict'

export function useModeSwitch() {
  const uiMode = useUiModeStore()
  const state = ref<ModeSwitchState>('idle')
  const note = computed(() => {
    const w = uiModeMessages[locale.value]
    return state.value === 'saving' ? w.saving : state.value === 'failed' ? w.saveFailed : state.value === 'conflict' ? w.saveConflict : ''
  })
  async function switchTo(next: UiMode): Promise<boolean> {
    // 别处正在保存：不把它误报成这一次的失败。
    if (uiMode.saving) return false
    state.value = 'saving'
    const ok = await uiMode.choose(next)
    // 没成功也没报错 = 别处正在保存、这次没发出去：不当成失败。
    state.value = ok || !uiMode.saveError ? 'idle' : uiMode.saveError === 'conflict' ? 'conflict' : 'failed'
    return ok
  }
  return { state, note, switchTo }
}
