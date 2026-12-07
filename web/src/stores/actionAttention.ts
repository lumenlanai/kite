// 导航上「行动」入口的红点（口径与回源见）。
//
// 🔴 行动阻塞此前是**静默**的：领队问出一个问题、行动停在那里等人拍板，而用户只要不在行动
// 那一页，就完全不知道。推送在没配出站通道时什么也不做，于是一场行动可以停一整夜，
// 用户以为它在干活。
//
// 红点不依赖任何外部通道：只要有事在等人，那个入口就亮着。它是最后一道、也是最可靠的
// 一道提醒。
//
// 🔴 这一版修的是「只增不减」（用户 2026-08-17 报「行动的红点不会消失」）。三条一起改：
//
//  1. **乐观量必须被权威值追上**。此前只有 `+1`、没有 `-1`，而服务端此前数的是「有几个项目
//     停在等人拍板」——同一场行动连问两次，界面显示 2、权威值是 1，从此永久偏移。现在每次
//     乐观 +1 都排一次去抖回源，让权威值把它纠正回来；服务端口径也改成了逐条计数。
//  2. **结清路径都要回源**。答复、取消、暂停、跑到终态、切回页面，每一条都回源一次。
//  3. **读不到就保持上一次的数**。把红点清成 0 是一句我们并不知道的话，
//     而它恰好是最坏的一种错——用户会以为没事等他。
import { defineStore } from 'pinia'
import { computed, ref } from 'vue'

import { getActionAttention } from '../api/actionCenter'

// 乐观 +1 之后多久去问一次权威值。取 1.2 秒：一次连着问三个问题的推送会被折成一次回源，
// 而用户从看到红点亮起到点进去至少也要这么久——他看到的第一眼就已经是纠正过的数。
const reconcileDelayMs = 1_200

export const useActionAttentionStore = defineStore('actionAttention', () => {
  const waiting = ref(0)
  const projectIds = ref<string[]>([])

  const badgeText = computed(() => (waiting.value > 99 ? '99+' : String(waiting.value)))

  let reconcileTimer: ReturnType<typeof setTimeout> | undefined
  // 回源会被并发触发（答复之后、切回页面、去抖纠正各一次）。晚发的那次未必晚回，
  // 而红点是**当前**的事实：一个先发后到的旧响应把答完之后的 0 又写回 1，
  // 用户看到的就是「答了还在响」——正是这一版要消灭的那件事。
  let latestRequest = 0

  async function refresh() {
    if (reconcileTimer !== undefined) {
      clearTimeout(reconcileTimer)
      reconcileTimer = undefined
    }
    const request = ++latestRequest
    try {
      const authoritative = await getActionAttention()
      if (request !== latestRequest) return
      waiting.value = authoritative.waiting
      projectIds.value = authoritative.projectIds
    } catch {
      // 读不到就保持上一次的数（见文件头第 3 条）。
    }
  }

  /**
   * WS 推来「有人在等你答复」时的乐观提前量。
   *
   * 它**只是提前量**：红点要立刻亮起来（用户此刻多半不在行动那一页，而这正是他需要知道的
   * 时候），但那个数字随后必须由权威值接管。此前少的就是这一步。
   */
  function noteDecisionRequested() {
    waiting.value += 1
    if (reconcileTimer !== undefined) clearTimeout(reconcileTimer)
    reconcileTimer = setTimeout(() => {
      reconcileTimer = undefined
      void refresh()
    }, reconcileDelayMs)
  }

  /**
   * 服务端推来的权威值。
   *
   * 提问、答复、作废三处服务端都推：答复发生在手机或另一个标签页时，这边此前一个字都
   * 收不到，红点就一直亮着、点开又什么都没有。权威值到了就直接接管，取消还在路上的回源。
   */
  function apply(snapshot: { waiting?: number; projectIds?: string[] }) {
    if (reconcileTimer !== undefined) {
      clearTimeout(reconcileTimer)
      reconcileTimer = undefined
    }
    latestRequest += 1
    waiting.value = Math.max(0, Math.trunc(snapshot.waiting ?? 0))
    projectIds.value = Array.isArray(snapshot.projectIds)
      ? snapshot.projectIds.filter((id): id is string => typeof id === 'string' && id.trim() !== '')
      : []
  }
  return { waiting, projectIds, badgeText, refresh, noteDecisionRequested, apply }
})
