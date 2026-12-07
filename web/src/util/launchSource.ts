// 「由 X 发起」：应用（如语音助手设备、项目管理应用）替用户发起的会话 / 行动，列表行与页头上用一枚小标签说清是谁。
// relay 只给应用的码（launchClient）；这里按码查已登记应用的产品名（i18n/ecoApps，文案里的 {app.*} 也从那里取），查不到的落「其他应用」——任何位置都不露码本身。
import { locale, t } from '../i18n'
import { registeredAppName } from '../i18n/ecoApps'

/** 应用码 → 当前语言的产品名（与文案里的 {app.*} 同一份已登记应用数据）；没登记的返回空串。 */
export function appDisplayName(client: string | undefined): string {
  const code = (client ?? '').trim()
  return code ? registeredAppName(code, locale.value) : ''
}

/** 标签上的整句；本人发起的（没有 launchClient）返回空串，不显示标签。 */
export function launchedByText(client: string | undefined): string {
  if (!(client ?? '').trim()) return ''
  const name = appDisplayName(client)
  return name ? t('action.launchedBy', { app: name }) : t('action.launchedBy.fallback')
}
