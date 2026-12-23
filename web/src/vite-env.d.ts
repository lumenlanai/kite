/// <reference types="vite/client" />

// 控制台版本号：vite.config.ts 的 define 构建期注入（promote 时 = 正式 tag）。
declare const __APP_VERSION__: string
// 所基于的开源核心版本：核心自己构建时等于上面的版本，下游构建写入它依赖的核心版本。
declare const __KITE_CORE_VERSION__: string
// 部署没写版本时的缺省版本，构建时写入（见 vite.config.ts 与各版构建片段）。
declare const __KITE_DEFAULT_EDITION__: 'cloud' | 'team' | 'solo'
// 部署参数里属于网页的那一段，构建期由 vite 的 define 注入（见 vite.config.ts 与 src/api/profile.ts）。
declare const __KITE_PROFILE__: KiteRuntime

declare module '*.vue' {
  import type { DefineComponent } from 'vue'
  const component: DefineComponent<Record<string, unknown>, Record<string, unknown>, unknown>
  export default component
}

interface ImportMetaEnv {
  // 账号服务的 HTTPS 基址。
  readonly VITE_ACCOUNT_BASE_URL?: string
  // OAuth client_id（kiteapp）；缺省回落 'kiteapp' 字面。
  readonly VITE_OAUTH_CLIENT_ID?: string
  // relay WS / REST 基址；缺省走 vite 代理的相对 /ws、/api。
  readonly VITE_KITE_WS?: string
  readonly VITE_KITE_API?: string
  readonly VITE_KITE_SELECT_MODEL_BASE?: string
  // 窄屏下载分流页的手机应用官方入口。
  readonly VITE_ZHAOYE_DOWNLOAD_URL?: string
  // mock 模式开关（'1'|'true' 开，'0'|'false' 关；缺省 dev 开、prod 关）。
  readonly VITE_KITE_MOCK?: string
}

interface ImportMeta {
  readonly env: ImportMetaEnv
}

// 运行时注入配置（window.__KITE_RUNTIME__）：部署时 nginx sub_filter / 容器 entrypoint 写入，
// 禁 build 期硬编码（红线）。详见 index.html 占位块与 api/config.ts 注释。
interface KiteRuntime {
  /** 部署形态：内网团队版写 'team'，个人版写 'solo'；云端不设。 */
  edition?: 'cloud' | 'team' | 'solo'
  siteUrl?: string
  /** 生态 MCP 的远程地址与各家接法说明页，缺省走稳定入口。 */
  ecosystemMcpUrl?: string
  ecosystemMcpGuideUrl?: string
  accountBaseUrl?: string
  /** 点选识别用的模型文件所在地址（目录，末尾不带斜杠）；没配置就没有「点选」。 */
  selectModelBase?: string
  speechEnabled?: boolean
  /** 生态其它产品独立页面的地址（进入项目管理应用 / 文档应用等），缺省走稳定入口。 */
  ecoUrls?: Partial<Record<'robin' | 'deerlight' | 'beemail' | 'flicker' | 'keytail', string>>
  onboardVideo?: Partial<Record<'mp4' | 'webm' | 'poster' | 'vtt', string>>
  // E5 会话超时：idle 阈值 / 后台静默续期绝对上限 / 严格模式开关。
  idleTimeoutMs?: number
  idleAbsoluteCapMs?: number
  strictAuth?: boolean
  // E13 备案展示位：号码取得属公司域，工程只做展示 + 注入位。
  icpBeian?: string
  policeBeian?: string
  policeBeianCode?: string
  mlpsLevel?: string
  // 通过原生应用桥注入 relay 地址，供没有站内反向代理的 WebView 本地包使用，
  // /api·/ws 同源假设 → 壳打包时把绝对 relay 地址写进 __KITE_RUNTIME__（config.ts 优先读，缺省回落
  // env / 同源）。与 accountBaseUrl 同机制，禁 build 期写死（红线）。
  apiBase?: string
  wsBase?: string
  zhaoyeDownloadUrl?: string
  // 手机应用的两个正式下载入口：iOS 走 App Store，Android 走官方下载页。
  zhaoyeIosUrl?: string
  zhaoyeAndroidUrl?: string
  // Android 安装包直链：手机上点「下载」就该开始下，而不是再跳一次下载页。
  zhaoyeApkUrl?: string
  // 通知里其它产品外链可打开的登记域名；缺省取 Account 所在的上级域。
  notifyLinkDomains?: string[]
  // 运营确认站点基址。省略时取账号服务地址并将首段域名替换为 confirm。
  confirmOrigin?: string
  /** 「联系我们」弹框里的邮箱；空 = 不显示邮箱那一行。 */
  contactEmail?: string
  /** 浏览器语言对不上时的回落语言；也决定构建出的 <html lang>。 */
  fallbackLocale?: 'zh' | 'en'
  /** 「接入 AI 助手」说明页，按界面语言取。 */
  docLinks?: { connect?: { zh: string; en: string } }
}

/** 由移动应用在同源 iframe 中同步注入。ua.ts 通过它识别内嵌页面。 */
interface LumenlanAppRuntime {
  version: string
  platform: string
}

interface Window {
  __KITE_RUNTIME__?: KiteRuntime
  __LUMENLAN_APP__?: LumenlanAppRuntime
}
