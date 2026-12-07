import { onScopeDispose, ref, watch } from 'vue'

// 发出停止后这一轮迟迟不结束（契约 E11）：到点仍是同一轮在跑，就说出「没停下来」。
// 不替用户结束进程（用户 2026-11-04 定）——只负责判断「该不该提示」；这一轮一结束或换了一轮立刻收起。
const STOP_STUCK_MS = 30_000

export function useStopStuck(key: () => string, runningTurn: () => string, wait = STOP_STUCK_MS) {
  const stuck = ref(false)
  let watching = ''
  let timer: ReturnType<typeof setTimeout> | undefined
  const clear = () => {
    clearTimeout(timer)
    timer = undefined
    watching = ''
    stuck.value = false
  }
  // 记下「这一轮已经要停了」；同一轮再按不重新计时。
  const noteStop = () => {
    const turn = runningTurn()
    if (!turn) return
    const id = `${key()}|${turn}`
    if (watching === id) return
    clear()
    watching = id
    timer = setTimeout(() => {
      if (`${key()}|${runningTurn()}` === id) stuck.value = true
    }, wait)
  }
  watch(() => `${key()}|${runningTurn()}`, (now) => {
    if (watching && now !== watching) clear()
  })
  onScopeDispose(clear)
  return { stuck, noteStop, clear }
}
