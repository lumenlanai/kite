// 「更换密钥」：在插件页上原地弹出它用的那一把的更换框，不换页、不改地址。
//   · 自带保险箱：先找到这一份，再打开保险箱页用的同一个更换框；
//   · 密钥保管应用：在它自己的框里换值（云鸢读不到），换完再问一次要不要重新允许，要就接着去「连接账号」打开它的框。
// 找的时候按钮自己转圈，找到了才开框；没找到或没读到用浮层说。保管应用里是哪一把要问它、可能慢：打开详情时在后台先取一次，不挡页面。
import { nextTick, onBeforeUnmount, ref } from 'vue'
import { pluginsApi, type PluginKeyRef, type PluginView } from '../../api/plugins'
import { vaultApi } from '../../api/vault'
import { t } from '../../i18n'
import { useSettingsUiStore } from '../../stores/settingsUi'
import { useWebCapsStore } from '../../stores/webCaps'
import type { VaultItem } from '../../wire/vault'
import type { FrameOutcome } from '../keytail/frameProtocol'
import { pluginSay } from './pluginToast'
import { pt, usesKey } from './pluginText'

const CHANGED: FrameOutcome[] = ['saved', 'updated', 'saved_unused']

/** where：此刻看着哪一页；找的时候人已经走开，就不再弹框。 */
export function usePluginKey(o: { where: () => string; replace: (p: PluginView) => void; changed: () => void; allowAgain: (installId: string, credentialId: string) => void }) {
  const ui = useSettingsUiStore()
  const caps = useWebCapsStore()
  const keys = ref<Record<string, PluginKeyRef>>({})
  const editing = ref<{ installId: string; credentialId: string; name: string } | null>(null)
  const replacing = ref<{ plugin: PluginView; item: VaultItem } | null>(null)
  /** 正在找哪个插件的那一把。 */
  const opening = ref('')
  let from: Element | null = null
  let gone = false
  onBeforeUnmount(() => { gone = true })

  async function read(id: string): Promise<PluginKeyRef> {
    const k = await pluginsApi.connectionKey(id)
    keys.value = { ...keys.value, [id]: k }
    return k
  }
  function peek(p: PluginView) { if (caps.mcpCredentialVault && usesKey(p)) read(p.installId).catch(() => { /* 先不写名称，点按钮时再取 */ }) }
  /** 换了账号或断开后，原来那一把不算数了。 */
  function forget(id: string) { keys.value = Object.fromEntries(Object.entries(keys.value).filter(([k]) => k !== id)) }
  async function open(p: PluginView) {
    if (opening.value) return
    const at = () => `${ui.activeTab} ${o.where()}`
    const here = at()
    const left = () => gone || at() !== here
    opening.value = p.installId
    try {
      if (caps.mcpCredentialVault) {
        const k = keys.value[p.installId] ?? await read(p.installId)
        if (left()) return
        from = trigger()
        editing.value = { installId: p.installId, credentialId: k.credentialId, name: k.name }
      } else {
        const item = await vaultApi.inUse(p.installId, p.connection?.vaultItem?.id)
        if (left()) return
        from = trigger()
        if (item) replacing.value = { plugin: p, item }
        else pluginSay(t('vault.err.gone'), 'error')
      }
    } catch { if (!left()) pluginSay(pt('plugins.toast.keyUnavailable'), 'error') } finally { opening.value = '' }
  }
  /** 点开它的按钮：正在转圈的那个；详情里有两个一起转，取有焦点的。从菜单里点的，焦点不在按钮上。 */
  const trigger = () => document.querySelector('.wb-wait[aria-busy="true"]:focus') ?? document.querySelector('.wb-wait[aria-busy="true"]')
  /** 焦点回到点开它的按钮；换好后提示条没了，就落到账号行的「更换密钥」。 */
  async function refocus() {
    await nextTick()
    const to = from?.isConnected ? from : document.querySelector('[data-testid="plugin-conn-replace"]')
    if (to instanceof HTMLElement) to.focus()
  }
  function cancel() { replacing.value = null; void refocus() }
  /** 这一份在别处刚换过：换成最新的再试，已填的留着。 */
  async function stale() {
    const r = replacing.value
    const item = r && await vaultApi.inUse(r.plugin.installId, r.item.id).catch(() => undefined)
    if (item && replacing.value === r) replacing.value = { ...r, item }
  }
  /** 换好了：用着这一份的几个插件都重读，各行就地更新。 */
  async function replaced() {
    const users = new Set([replacing.value?.plugin.installId, ...(replacing.value?.item.usedBy ?? []).map((u) => u.installId)])
    replacing.value = null
    o.changed()
    const all = await pluginsApi.list().catch(() => [])
    for (const p of all) if (users.has(p.installId)) o.replace(p)
    await refocus()
  }
  async function done(outcome: FrameOutcome) {
    const e = editing.value
    editing.value = null
    if (!e || !CHANGED.includes(outcome)) return
    const [k, p] = await Promise.all([read(e.installId).catch(() => null), pluginsApi.get(e.installId).catch(() => null)])
    if (p) o.replace(p)
    if (k?.needsAllow) { o.allowAgain(e.installId, k.credentialId); pluginSay(pt('plugins.toast.keyAllow'), 'info'); return }
    pluginSay(k ? t('vault.toast.replaced') : pt('plugins.toast.keyReplaced'))
    await refocus()
  }
  return { keys, editing, replacing, opening, peek, forget, open, cancel, stale, replaced, done }
}
