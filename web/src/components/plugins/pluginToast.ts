// 插件页的浮层提示：一次只留一条，出现与消失都不占文档流（ToastHost 在页面之上），不挤动任何行、卡片、区块。
import { dismissToast, toast, useToasts } from '../../composables/useToast'

const toasts = useToasts().items
export function pluginSay(msg: string, kind: 'info' | 'success' | 'error' = 'success') {
  for (const it of [...toasts.value]) dismissToast(it.id)
  toast(msg, kind === 'error' ? 5000 : 3500, kind)
}
