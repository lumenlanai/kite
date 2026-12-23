import { editionEntry } from '../editionEntries'
// 全局样式只在这里列一份：本仓页面入口 main.ts 与下游各版（经包入口 ./styles）载入的是同一组，不会一边漏引。
import '../styles/kite.css'
import '../styles/deck.css'
import '../styles/workbench.css'
import '../styles/sessionPolish.css'
import '../styles/statusMotion.css'
import '../styles/statusRing.css'
import '../styles/convFrame.css'

export { default as autoConnectIcon } from '../assets/icons/auto-connect.svg?url'
export { default as openExternalIcon } from '../assets/icons/open-external.svg?url'
// 团队空态插画（与 styles/team.css 里 .t-empty .art 用的是同一个文件，构建后同一个带哈希的地址）
export { default as teamEmptyArtLight } from '../assets/team/empty-spool-light.webp?url'

const teamIconModules = import.meta.glob<string>('../assets/team-icons/*.svg', { eager: true, query: '?url', import: 'default' })

// 团队线形图标：键 = 文件名去掉 .svg（如 'cap-yes'），值 = 构建后的地址
export const teamIconUrls: Readonly<Record<string, string>> = Object.freeze(
  Object.fromEntries(
    Object.entries(teamIconModules).map(([path, url]) => [path.slice(path.lastIndexOf('/') + 1, -'.svg'.length), url]),
  ),
)
export const startSolo = () => editionEntry('solo')?.()

export async function loadTeamStyles() {
  // 窄屏顶栏按它区分：团队版保留右侧整排（见 kite.css 680 档与 team.css 720 档）。
  document.documentElement.classList.add('team-console')
  await import('../styles/team-devices.css')
  await import('../styles/team.css')
}
