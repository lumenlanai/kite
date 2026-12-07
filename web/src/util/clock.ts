import { onBeforeUnmount, ref, type Ref } from 'vue'

/**
 * 一个每秒走一次的钟，给「已用多久」这类**必须活着**的数字用。
 *
 * 🔴 停住的计时比没有计时更糟：用户会把它当成「卡住了」。整理与领队调用都可能跑上几分钟，
 * 那几分钟里这个数字是唯一能证明「它还在动」的东西。
 * 组件卸载即停，不留后台定时器。
 */
export function useNowTick(intervalMs = 1000): Ref<number> {
  const now = ref(Date.now())
  const timer = setInterval(() => {
    now.value = Date.now()
  }, intervalMs)
  onBeforeUnmount(() => clearInterval(timer))
  return now
}
