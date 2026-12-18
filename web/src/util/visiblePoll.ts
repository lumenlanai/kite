// 页面可见时才走的定时轮询：隐藏时不调 fn，回到前台时如果错过过至少一拍就立即补一次，之后按原间隔。
// 返回的函数清掉定时器与监听。
export function startVisiblePoll(fn: () => void, ms: number): () => void {
  let missed = false
  const timer = setInterval(() => {
    if (typeof document !== 'undefined' && document.hidden) {
      missed = true
      return
    }
    fn()
  }, ms)
  const onVisible = () => {
    if (document.hidden || !missed) return
    missed = false
    fn()
  }
  if (typeof document !== 'undefined') document.addEventListener('visibilitychange', onVisible)
  return () => {
    clearInterval(timer)
    if (typeof document !== 'undefined') document.removeEventListener('visibilitychange', onVisible)
  }
}
