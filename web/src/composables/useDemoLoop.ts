import { onBeforeUnmount, onMounted, ref, watch, type Ref } from 'vue'

// 选择框卡片里的演示动画用的小时间轴：一轮 cycleMs，按 stepsMs 里的时刻把 phase 依次推进（0 起，第 n 步到点后 phase = n+1）；
// 到 cycleMs - fadeMs 时 fading 置真（整幅淡出），到 cycleMs 归零重来。视觉都交给 CSS 过渡，这里只管「现在演到第几步」。
//   · still 为真（系统要求减少动效，或只要一张定格帧）：不起任何计时器，phase 直接停在最后一步，fading 恒假——
//     这就是「定格的最后一帧」。
//   · 组件卸载、still 变化时清掉所有计时器。
export function useDemoLoop(stepsMs: Readonly<Ref<number[]>>, cycleMs: number, still: Readonly<Ref<boolean>>, fadeMs = 400) {
  const phase = ref(0)
  const fading = ref(false)
  let timers: ReturnType<typeof setTimeout>[] = []
  let mounted = false

  function clear() {
    for (const id of timers) clearTimeout(id)
    timers = []
  }

  function run() {
    clear()
    fading.value = false
    if (still.value) {
      phase.value = stepsMs.value.length
      return
    }
    phase.value = 0
    stepsMs.value.forEach((at, i) => {
      timers.push(setTimeout(() => (phase.value = i + 1), at))
    })
    timers.push(setTimeout(() => (fading.value = true), cycleMs - fadeMs))
    timers.push(setTimeout(run, cycleMs))
  }

  onMounted(() => {
    mounted = true
    run()
  })
  watch([still, stepsMs], () => {
    if (mounted) run()
  })
  onBeforeUnmount(() => {
    mounted = false
    clear()
  })

  return { phase, fading }
}
