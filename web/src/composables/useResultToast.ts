import { watch, type Ref } from 'vue'
import { toast } from './useToast'

// 决定卡上「点了按钮之后才有、过一会儿就没用了」的结果提示（刚被改动请重看、暂时没能完成……）：
// 一律弹浮层，不在卡里插一条提示条——卡里任何内容的位置与高度都不因提示出现或消失而变。
// 由记下结果码的仓储来弹，不看卡片挂没挂着：点了确认、结果回来前翻到别的卡，这次失败照样弹出来。
// 按卡号去重：某张卡的码从没有变成有值（或换了一个码）的那一刻弹一次；码原样留着、卡被翻回来都不重弹。
export interface ResultToast {
  text: string
  /** 办没成的用 error，其余（换成了最新的、已处理过）用 info。 */
  tone?: 'info' | 'error'
}

export function watchResultCodes<T extends string>(codes: Ref<Record<string, T>>, build: (id: string, code: T) => ResultToast | null): void {
  let seen: Record<string, T> = { ...codes.value }
  watch(
    codes,
    (next) => {
      for (const [id, code] of Object.entries(next)) {
        if (!code || seen[id] === code) continue
        const r = build(id, code)
        if (r) toast(r.text, r.tone === 'error' ? 6000 : 4000, r.tone ?? 'info')
      }
      seen = { ...next }
    },
    { flush: 'sync' },
  )
}
