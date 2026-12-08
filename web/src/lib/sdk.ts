// kite-web 全局 AccountSDK 单例。
//
// 接入模式 = 生态轻 BFF 跨子域 SSO（对齐邮件应用 / lumi-studio）：
//   - 首屏 await sdk.bootstrap()：凭 account 域父域会话 cookie `__lumenlan_sess`
//     调 ${baseURL}/v1/auth/session/token 静默换 access → 零 redirect 进入。
//   - 无会话（真首登 / 换浏览器）才回落 PKCE：sdk.startPKCE() → 跳 ${baseURL}/v1/auth/authorize
//     → account portal 渲染统一登录页 → /callback?code+state → sdk.exchangePKCE() 换 token。
//
// 配置注入（红线：禁硬编码 client_id / redirect / 域名）：
//   - accountBase = window.__KITE_RUNTIME__?.accountBaseUrl（容器运行时模板优先）
//                 || 部署参数的 accountBaseUrl（构建期 __KITE_PROFILE__）
//                 || import.meta.env.VITE_ACCOUNT_BASE_URL（构建期注入）
//                 || 空（登录页提示账号地址没有配置）
//   - clientID = import.meta.env.VITE_OAUTH_CLIENT_ID（kiteapp）|| product 字面回落
//   - redirect_uri 一律 window.location.origin + '/callback'（在 SDK 内固定，禁外部传）
//
// kiteapp client 须在 account service 仓 oauth-clients.yaml 注册（trusted_first_party + 该域 origin
// 进 session/token Origin 白名单）——本 WS 的跨仓依赖，见 PR 说明。

import { AccountSDK } from './account-sdk'
import { getShellAccessToken, isInShell, notifySessionExpired } from '../shell/bridgeAdapter'
import { isTeamEdition } from './edition'
import { notifyUnauthorized } from '@lumenlanai/kite-web/auth'
import { buildProfile } from '../api/profile'
import { t } from '../i18n'
import { dismissToast, toast, useToasts } from '../composables/useToast'

// 容器运行时注入点（对齐 lumi 三段式）：部署侧用 server 模板写 window.__KITE_RUNTIME__。
// 类型 SSOT = src/vite-env.d.ts 的全局 `interface KiteRuntime` / `interface Window`（accountBaseUrl 等字段在那里统一声明，
// 避免多处各声明一份窄类型互相冲突——）。

// 内网团队版使用部署自带的账号服务。缺少注入配置时报配置错误，避免回落到公网账号服务。
const teamEdition = isTeamEdition()

function detectBaseURL(): string {
  const fromRuntime = window.__KITE_RUNTIME__?.accountBaseUrl?.trim()
  if (fromRuntime) return fromRuntime
  if (teamEdition) return ''
  const fromProfile = buildProfile().accountBaseUrl?.trim()
  if (fromProfile) return fromProfile
  return (import.meta.env.VITE_ACCOUNT_BASE_URL as string | undefined)?.trim() ?? ''
}

function detectClientID(): string {
  // 生产 client_id 走 env 注入 VITE_OAUTH_CLIENT_ID=kiteapp；缺省回落 'kiteapp' 字面（与 platform
  // 仓 oauth-clients.yaml 预注册名一致，[product][type] 直拼、无连字符，同 D10 域名约定）。
  const fromEnv = (import.meta.env.VITE_OAUTH_CLIENT_ID as string | undefined)?.trim()
  return fromEnv || 'kiteapp'
}

function ensureDeviceId(): string {
  const key = 'lumenlan.kite.deviceId'
  const existing = localStorage.getItem(key)
  if (existing) return existing
  const fresh = crypto.randomUUID()
  localStorage.setItem(key, fresh)
  return fresh
}

export const accountBaseURL = detectBaseURL()
/** 没有拿到账号地址（团队版没注入、其它版本部署参数也是空）：登录页据此显示配置提示，而不是去请求别处。 */
export const accountConfigMissing = !accountBaseURL
export const oauthClientID = detectClientID()

// 账号中心域名（从 baseURL 派生），给登录页文案用——避免硬编码出与实际验签域对不上的串。
export const accountHost = (() => {
  try {
    return new URL(accountBaseURL).host
  } catch {
    return window.location.host
  }
})()

// 设备授权页 URL（从 accountBaseURL 派生，禁硬编码）：用户在任意设备打开此页输机器码授权。
// 对齐 account device flow 的 verificationUri（daemon account.go 同源 `${base}/device`）。
export const accountDeviceURL = accountBaseURL.replace(/\/+$/, '') + '/device'

// 个人主页 URL（[F 批]，从 accountBaseURL 派生、禁硬编码）：头像菜单「个人主页」跳 account 的 `/me` 页
// 看 / 改本人资料。account portal 已托管该页（与 /device 同为门户页路由）。
export const accountProfileURL = accountBaseURL.replace(/\/+$/, '') + '/me'

// onUnauthorized 中转：lib 层不直接依赖 router 单例，经核心的会话失效通知口（kite-core/auth）交给启动时
// 注入的「跳登录页」处理，并自带防抖（401 持续触发时不重复导航）。还没注入时回落整页跳兜底。
let unauthorizedDebounce = 0

export const sdk = new AccountSDK({
  baseURL: accountBaseURL,
  product: 'kite',
  clientID: oauthClientID,
  deviceId: ensureDeviceId(),
  scopes: ['identity', 'kite'],
  mode: teamEdition ? 'team' : undefined,
  // 内嵌 WebView 通过原生应用桥读取 token，网页无需访问会话端点，
  // 不依赖 cookie。__LUMENLAN_APP__ 由壳在 bundle 执行前同步注入，模块装载期判定即定。
  tokenProvider: isInShell() ? getShellAccessToken : undefined,
  onUnauthorized: (reason) => {
    // 防抖：1.5s 内的重复 401 只导航一次，避免续登反复失败时连环跳。
    const now = Date.now()
    if (now - unauthorizedDebounce < 1500) return
    unauthorizedDebounce = now
    // 壳内：**永不整页跳 /login**（登录门归壳）——通知壳会话失效，由壳收敛（刷新/回登录门）。
    if (isInShell()) {
      notifySessionExpired()
      return
    }
    if (notifyUnauthorized(reason)) return
    // 兜底（回调未注入，如极早期 / 测试）：整页跳，避免卡死。
    if (typeof window !== 'undefined' && !window.location.pathname.startsWith('/login')) {
      window.location.assign(`/login?reason=${reason === 'disconnected' ? 'disconnected' : 'expired'}`)
    }
  },
  // 续期连续失败时弹一条全局浮层（不占位），恢复后收起；浮层按文案在显示列表里找回，不重复弹。
  onRenewTrouble: (state) => {
    const message = t('auth.renew.unstable')
    const shown = () => useToasts().items.value.find((it) => it.message === message)
    if (state === 'recovered') {
      const item = shown()
      if (item) dismissToast(item.id)
    } else if (!shown()) {
      toast(message, 5 * 60 * 1000)
    }
  },
})

// 网络恢复 / 页面回到前台：已登录且票快到期（或没票）就立即续期，不等定时器。
if (typeof window !== 'undefined') {
  window.addEventListener('online', () => sdk.wake())
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible') sdk.wake()
  })
}

export type { User, DeviceInfo } from './account-sdk'
