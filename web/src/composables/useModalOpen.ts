// 页面上此刻有没有「可见的」模态弹框（role=dialog + aria-modal）：给右下浮卡这类常驻浮层判断要不要让位。
// 只看真正显示着的——通知抽屉等组件常驻 DOM、靠自身或父级 v-show 收起，属性在但看不见，不能算。
// 监听 body 的结构 / class / style 变化，按帧合并后重算一次，开销是一次 querySelectorAll。

function visible(el: Element): boolean {
  const fn = (el as Element & { checkVisibility?: () => boolean }).checkVisibility
  return fn ? fn.call(el) : el.getClientRects().length > 0
}

// 此刻有没有可见的模态弹框（except 内部的不算）。
export function visibleModalOpen(except?: Element | null): boolean {
  return [...document.querySelectorAll('[aria-modal="true"]')].some((el) => !except?.contains(el) && visible(el))
}
