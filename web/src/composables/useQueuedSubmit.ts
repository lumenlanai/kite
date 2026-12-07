import { ref } from 'vue'

// 「核对期间点开始不丢」：按钮在核对中也能点，点了不吞，而是排队，核对一回来自动接着提交。
// 启动行动弹框（预览重算）与新建会话弹框（清单、代号核对）共用这一套，不各写一份。
//
// 约定：
//  · checking —— 核对还没回来（防抖等待中或请求在途）。
//  · ready —— 核对回来之后现在能不能提交。
//  · blocked —— 核对回来却不能提交：由调用方把不能的原因摆出来，别让点击悄悄消失。
//  · 点了「开始」之后用户又改了东西：那一下点的是改之前的内容，调 cancel()，别替用户提交。
export function useQueuedSubmit(options: {
  checking: () => boolean
  ready: () => boolean
  submit: () => void | Promise<void>
  blocked?: () => void
}) {
  const queued = ref(false)

  function click() {
    if (options.checking()) {
      queued.value = true
      return
    }
    void options.submit()
  }
  function cancel() {
    queued.value = false
  }
  // 核对回来了：排着队的那一下该兑现了。能提交就提交，不能就停下并交给调用方说明原因。
  function settle() {
    if (!queued.value) return
    queued.value = false
    if (options.ready()) void options.submit()
    else options.blocked?.()
  }
  return { queued, click, cancel, settle }
}
