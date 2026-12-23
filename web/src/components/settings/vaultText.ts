// 保险箱的文字拼装：设置页与连接账号页说同一句话。
import { locale, t } from '../../i18n'
import type { VaultItem } from '../../wire/vault'
import { useWebCapsStore } from '../../stores/webCaps'
import { formatDate } from '../../util/datetime'
import { lt } from '../../util/opsFormat'

const en = () => locale.value === 'en'
const quoted = (x: VaultItem) => x.usedBy.map((u) => (u.installId && !en() ? `「${u.name}」` : u.name))
/** 用在哪些插件：最多写两个，其余写总数。 */
export function usedText(x: VaultItem): string {
  const names = quoted(x)
  if (!names.length) return t('vault.used.none')
  const head = names.slice(0, 2).join(en() ? ', ' : '')
  return names.length > 2 ? t('vault.used.more', { names: head, n: names.length }) : head
}
export function expiryText(x: VaultItem): string {
  if (x.status === 'rejected') return t('vault.exp.rejected')
  if (!x.expiresAt) return t(x.kind === 'login' ? 'vault.exp.auto' : x.kind === 'agent_key' ? 'vault.exp.agent' : 'vault.exp.none')
  const day = formatDate(x.expiresAt)
  return t(x.status === 'expired' ? 'vault.exp.past' : x.status === 'expiring' ? 'vault.exp.soon' : 'vault.exp.on', { day })
}
/** 密钥由谁保管：装了守狸就是守狸，没装就是云鸢自带的保险箱。 */
export const keeperName = () => t(useWebCapsStore().mcpCredentialVault ? 'vault.app.name' : 'vault.nav')
/** 连接时能不能选：「对方不再接受」只记在用它的那个连接上，仍可选，选了会再验一次；过期的不能选。 */
export const pickable = (x: VaultItem) => x.status !== 'expired'
export const kindText = (x: VaultItem) => `${lt(x.site)} · ${x.kind === 'login' ? t('vault.type.login') : lt(x.type)}`
