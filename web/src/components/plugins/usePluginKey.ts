// 「更换密钥」：从插件直达它用的那一把。
//   · 自带保险箱：切到设置 · 保险箱，由那一页找到这一份、标出来并打开更换框；
//   · 密钥保管应用：在它自己的框里换值（云鸢读不到），换完再问一次要不要重新允许，要就接着去「连接账号」打开它的框。
// 是哪一把由服务端另给（要问保管应用，可能慢）：打开详情时在后台取一次，不挡页面。
import { ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { pluginsApi, type PluginKeyRef, type PluginView } from '../../api/plugins'
import { t } from '../../i18n'
import { useSettingsUiStore } from '../../stores/settingsUi'
import { useWebCapsStore } from '../../stores/webCaps'
import type { FrameOutcome } from '../keytail/frameProtocol'
import { pluginSay } from './pluginToast'
import { pt, usesKey } from './pluginText'

const CHANGED: FrameOutcome[] = ['saved', 'updated', 'saved_unused']

export function usePluginKey(o: { replace: (p: PluginView) => void; allowAgain: (installId: string, credentialId: string) => void }) {
  const route = useRoute()
  const router = useRouter()
  const ui = useSettingsUiStore()
  const caps = useWebCapsStore()
  const keys = ref<Record<string, PluginKeyRef>>({})
  const editing = ref<{ installId: string; credentialId: string; name: string } | null>(null)
  let opening = false

  async function read(id: string): Promise<PluginKeyRef> {
    const k = await pluginsApi.connectionKey(id)
    keys.value = { ...keys.value, [id]: k }
    return k
  }
  function peek(p: PluginView) { if (caps.mcpCredentialVault && usesKey(p)) read(p.installId).catch(() => { /* 先不写名称，点按钮时再取 */ }) }
  /** 换了账号或断开后，原来那一把不算数了。 */
  function forget(id: string) { keys.value = Object.fromEntries(Object.entries(keys.value).filter(([k]) => k !== id)) }
  async function open(p: PluginView) {
    if (!caps.mcpCredentialVault) {
      ui.switchTab('vault')
      const item = p.connection?.vaultItem?.id
      await router.replace({ path: route.path, query: { ...route.query, ...(item ? { vaultItem: item } : { vaultPlugin: p.installId }) } })
      return
    }
    if (opening) return
    opening = true
    try {
      const k = keys.value[p.installId] ?? await read(p.installId)
      editing.value = { installId: p.installId, credentialId: k.credentialId, name: k.name }
    } catch { pluginSay(pt('plugins.toast.keyUnavailable'), 'error') } finally { opening = false }
  }
  async function done(outcome: FrameOutcome) {
    const e = editing.value
    editing.value = null
    if (!e || !CHANGED.includes(outcome)) return
    const [k, p] = await Promise.all([read(e.installId).catch(() => null), pluginsApi.get(e.installId).catch(() => null)])
    if (p) o.replace(p)
    if (!k) { pluginSay(pt('plugins.toast.keyReplaced')); return }
    if (k.needsAllow) { o.allowAgain(e.installId, k.credentialId); pluginSay(pt('plugins.toast.keyAllow'), 'info') } else pluginSay(t('vault.toast.replaced'))
  }
  return { keys, editing, peek, forget, open, done }
}
