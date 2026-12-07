// 「创作 | 开发」切换：两边顶栏的切换、手机上手机应用页的「回到创作」都走这里。
// 切过去就把默认模式写成那一边；过场只在这里起，首登、深链、刷新不经过这里，所以不播。
import type { Router } from 'vue-router'
import { config } from '../api/config'
import type { useFocusStore, Focus } from '../stores/focus'
import { beginModeTransition, finishModeTransition } from './modeTransition'

export async function switchMode(next: Focus, current: Focus, focus: ReturnType<typeof useFocusStore>, router: Router): Promise<void> {
  if (next === current || focus.saving) return
  beginModeTransition(next === 'creator' ? 'toCreate' : 'toDevelop')
  const ok = await focus.choose(next)
  if (!ok) {
    finishModeTransition()
    return
  }
  // 地址栏里的 utm_* 不带过去；开发预览的 ?mock=1 照原样保留。
  const query: Record<string, string> = config.mock ? { mock: '1' } : {}
  try {
    await router.push({ path: next === 'creator' ? '/create' : '/actions', query })
  } catch {
    finishModeTransition()
  }
}
