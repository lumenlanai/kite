// 输入框里「@ 提到电脑」能列出的电脑：对话页与新建页同一份口径。
// 名字是 relay 随机器列表下发的（同名时已带区分），这里只用不算。
import { computed } from 'vue'
import { useFleetStore } from '../stores/fleet'
import type { MentionMachine } from '../components/chat/mention/mentionText'

/**
 * hereId：对话页传这个对话所在的那台（排最前、标「这个对话在这台上」）；新建页没有「这台」，不传。
 *
 * 只能提到归属人就是本人的电脑：别人分享的、无主的，选了也发不出去（服务端按同一口径校验），所以候选里不列。
 * 只认机群快照里的 mentionable（relay 按账号算，提到名也只在这批电脑里算）；缺这一项的老格式数据一律不列，不按 owned 或名字猜。
 */
export function useMentionMachines(hereId?: () => string | undefined) {
  const fleet = useFleetStore()
  return computed<MentionMachine[]>(() =>
    fleet.activeMachines.filter((m) => m.mentionable === true).map((m) => {
      const name = m.displayName || m.hostname || m.id
      return {
        id: m.id,
        name,
        label: m.mentionName || name,
        hostname: m.hostname,
        os: m.os,
        online: m.online,
        purposes: (m.purposes ?? []).map((p) => p.name),
        running: fleet.sessionsOf(m.id, null).filter((s) => s.running).length,
        offlineSince: m.offlineSince || m.lastSeen,
        here: !!hereId && m.id === hereId(),
      }
    }),
  )
}
