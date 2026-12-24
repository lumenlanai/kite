// kite/host.open：应用请宿主打开宿主自己的界面（只给自带应用；app.permissions 任何应用可用）。这里只开界面，不执行任何操作；
// 凭据、确认、报价都在宿主自己的弹框里完成，应用看不到。弹框关上之后才回包，回包里带「有没有改动」，应用据此重读。
import { ref, type Ref } from 'vue'
import type { RouteLocationRaw } from 'vue-router'
import { pluginsLink } from '../components/plugins/pluginsLink'
import { opsApi } from '../api/ops'
import { useDecisionsStore } from '../stores/decisions'
import { useTerminalDockStore } from '../stores/terminalDock'
import type { OpsCredentialRef } from '../api/mcpServices'
import type { OpsCatalogEntry, OpsConnection } from '../wire/events'

/** 宿主弹框的当前状态；同一时刻只开一个。 */
export type HostDialog =
  | { kind: 'connect'; catalogId: string; catalog: OpsCatalogEntry[]; replacement?: OpsConnection; credential?: OpsCredentialRef; done: (changed: boolean) => void }
  | { kind: 'join'; serverId: string; name: string; address: string; done: (changed: boolean) => void }
  | { kind: 'release'; serverId: string; name: string; done: (changed: boolean) => void }
  | { kind: 'permissions'; installId: string; done: (changed: boolean) => void }

interface HostOpenDeps {
  push: (to: RouteLocationRaw) => void
  here: () => { path: string; query: Record<string, string> }
}

const str = (v: unknown) => (typeof v === 'string' ? v : '')

/** 打开宿主界面。返回 null = 不认识这个 target；否则返回一个在界面关上后给出 { changed } 的承诺。 */
export function useHostOpen(deps: HostOpenDeps): { dialog: Ref<HostDialog | null>; open: (target: string, params: Record<string, unknown>) => Promise<{ changed: boolean }> | null } {
  const dialog = ref<HostDialog | null>(null)
  const decisions = useDecisionsStore()
  const dock = useTerminalDockStore()
  const unchanged = Promise.resolve({ changed: false })
  const show = (make: (done: (changed: boolean) => void) => HostDialog) =>
    new Promise<{ changed: boolean }>((resolve) => {
      dialog.value = make((changed) => { dialog.value = null; resolve({ changed }) })
    })

  function open(target: string, params: Record<string, unknown>) {
    switch (target) {
      case 'plugin': {
        const installId = str(params.installId)
        if (!installId) return null
        // focus=egress：直接打开这个插件的「从哪里访问」。
        deps.push(pluginsLink({ plugin: installId, ...(params.focus === 'egress' ? { focus: 'egress' } : {}) }, deps.here()))
        return unchanged
      }
      case 'device': {
        // 资源行上的「设备卡片」：去设备页，定位到这台电脑。
        const machineId = str(params.machineId)
        if (!machineId) return null
        deps.push({ path: '/devices', query: { machine: machineId } })
        return unchanged
      }
      case 'plugin.add':
        deps.push(pluginsLink({ add: 'find', category: 'ops' }, deps.here()))
        return unchanged
      case 'ops.connect': {
        const catalogId = str(params.catalogId)
        const replaceServiceId = str(params.replaceServiceId)
        const credentialId = str(params.credentialId)
        const card = str(params.card)
        return (async () => {
          const [catalog, overview] = await Promise.all([opsApi.catalog(), replaceServiceId ? opsApi.overview() : Promise.resolve([] as OpsConnection[])])
          const replacement = replaceServiceId ? overview.find((c) => c.serviceId === replaceServiceId) : undefined
          // 智能体建议的凭据：从那张卡的内容里取（地址里只有卡号）；没有这张卡就不预选。
          const credential = decisions.items.find((d) => d.id === card)?.opsCall?.credential
          return show((done) => ({ kind: 'connect', catalogId: catalogId || replacement?.catalogId || '', catalog, replacement, credential: credential ?? (credentialId ? { id: credentialId, name: '', fit: 'matched' } : undefined), done }))
        })()
      }
      case 'server.terminal': {
        const serverId = str(params.serverId)
        if (!serverId) return null
        dock.openFor({ kind: params.kind === 'host' ? 'host' : 'ssh', serverId, name: str(params.name) })
        return unchanged
      }
      case 'server.join': {
        const serverId = str(params.serverId)
        return show((done) => ({ kind: 'join', serverId, name: str(params.name), address: str(params.address), done }))
      }
      case 'server.release': {
        const serverId = str(params.serverId)
        if (!serverId) return null
        return show((done) => ({ kind: 'release', serverId, name: str(params.name), done }))
      }
      case 'app.permissions': {
        // 编号由宿主给（应用自己的那一个），应用带不进别的；已经开着一个弹框时不再叠一个。
        const installId = str(params.installId)
        if (!installId) return null
        return dialog.value ? unchanged : show((done) => ({ kind: 'permissions', installId, done }))
      }
      default:
        return null
    }
  }
  return { dialog, open }
}
