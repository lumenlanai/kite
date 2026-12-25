// 改一个插件的档位：点一项存一项。服务端每次收的是五项齐全的一整份，所以同一个插件的改动排成一队、按点击顺序存，
// 每次都以服务端现在的那一份为底，只换这一次点的那一项：先点的不会被后点的盖掉，别处刚改的也不会。
// 队列放在模块里：关掉设置再打开，后点的仍排在前面没存完的后面。
import { pluginsApi, type PluginView } from '../../api/plugins'
import type { OpsPolicy, OpsRisk } from '../../wire/events'

export type PolicyEdit = Partial<OpsPolicy>
/** 每存完一项叫一次。plugin 是服务端现在的样子加上还在排队的改动；failed 是这一队里没改成的；done 表示队列空了。 */
type Show = (plugin: PluginView, at: { failed: OpsRisk[]; done: boolean }) => void

const tiers = (edit: PolicyEdit) => Object.keys(edit) as OpsRisk[]
/** 点一下改了哪几项。 */
export const policyEdit = (from: OpsPolicy | undefined, to: OpsPolicy): PolicyEdit => Object.fromEntries(tiers(to).filter((k) => to[k] !== from?.[k]).map((k) => [k, to[k]]))

const queues = new Map<string, { edit: PolicyEdit; show: Show }[]>()

/** before 是点之前的样子：一直读不到服务端时退回它。 */
export async function queuePolicy(before: PluginView, edit: PolicyEdit, show: Show): Promise<void> {
  const id = before.installId
  const waiting = queues.get(id)
  if (waiting) { waiting.push({ edit, show }); return }
  const queue = [{ edit, show }]
  queues.set(id, queue)
  let known = before
  let fresh = false
  const failed = new Set<OpsRisk>()
  const read = async () => { fresh = false; known = await pluginsApi.get(id); fresh = true }
  while (queue.length) {
    const now = queue[0]!
    try {
      if (!fresh) await read()
      known = await pluginsApi.setPolicy(known, { ...known.policy!, ...now.edit })
      for (const k of tiers(now.edit)) failed.delete(k)
    } catch {
      // 可能已经存上、只是回应没收到：以服务端现在的为准。
      await read().catch(() => undefined)
      for (const k of tiers(now.edit)) {
        if (fresh && known.policy?.[k] === now.edit[k]) failed.delete(k)
        else failed.add(k)
      }
    }
    queue.shift()
    if (!queue.length) queues.delete(id)
    now.show({ ...known, policy: Object.assign({}, known.policy, ...queue.map((x) => x.edit)) as OpsPolicy }, { failed: [...failed], done: !queue.length })
  }
}
