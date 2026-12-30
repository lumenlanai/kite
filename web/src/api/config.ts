// 运行时端点配置：从 import.meta.env 读取，禁硬编码生产域名（红线）。
// 开发默认走 vite 代理的相对 /ws；mock 模式默认在 dev 开启，可被 env / query 覆盖。
// relay 基址可由移动应用的内嵌页面通过 window.__KITE_RUNTIME__.apiBase 和 wsBase 注入，
// 运行时配置优先。本地包缺少同源反向代理，因此传入绝对地址。

import { buildProfile } from './profile'

function runtime(): KiteRuntime | undefined {
  return typeof window !== 'undefined' ? window.__KITE_RUNTIME__ : undefined
}

function wsBase(): string {
  const injected = runtime()?.wsBase?.trim()
  if (injected) return injected
  const explicit = import.meta.env.VITE_KITE_WS as string | undefined
  if (explicit) return explicit
  const proto = location.protocol === 'https:' ? 'wss' : 'ws'
  return `${proto}://${location.host}/ws/v1/web/connect`
}

function apiBase(): string {
  const injected = runtime()?.apiBase?.trim()
  if (injected) return injected
  const explicit = import.meta.env.VITE_KITE_API as string | undefined
  if (explicit) return explicit
  return '/api' // vite 代理 → relay /v1
}

// 窄屏不再承载云鸢 web 控制台，统一引导到手机应用。下载地址归配置层管理：
// 依次使用运行时配置、部署参数、构建期配置；都没有就是空串，组件据此整块不渲染。
// 组件只读取解析后的地址，不感知环境或生产域名（本仓红线）。
const profile = buildProfile()

function zhaoyeDownloadUrl(): string {
  const injected = runtime()?.zhaoyeDownloadUrl?.trim()
  if (injected) return injected
  const fromProfile = profile.zhaoyeDownloadUrl?.trim()
  if (fromProfile) return fromProfile
  return ((import.meta.env.VITE_ZHAOYE_DOWNLOAD_URL as string | undefined) ?? '').trim()
}

// 手机应用的两个正式下载入口：iOS 走 App Store，Android 走官方下载页。
//
// 两条渠道形态本就不同，不能共用一个地址：App Store 有自己的产品页，Android 由官网下载页
// 承载版本号、SHA-256 与安装说明。同一条取值顺序（运行时注入 > 部署参数 > 构建期 env），
// 组件不感知环境或生产域名（本仓红线）。
//
// 🔴 这一侧配置被清空 = 这个部署不提供手机应用入口：空串就整块不渲染（顶栏的入口、二维码都不出），
// 不再用写死的地址兜底——指向别的地区的下载页比没有更糟。
function zhaoyeIosUrl(): string {
  const injected = runtime()?.zhaoyeIosUrl?.trim()
  if (injected) return injected
  const fromProfile = profile.zhaoyeIosUrl?.trim()
  if (fromProfile) return fromProfile
  return ((import.meta.env.VITE_ZHAOYE_IOS_URL as string | undefined) ?? '').trim()
}

function zhaoyeAndroidUrl(): string {
  const injected = runtime()?.zhaoyeAndroidUrl?.trim()
  if (injected) return injected
  const fromProfile = profile.zhaoyeAndroidUrl?.trim()
  if (fromProfile) return fromProfile
  const explicit = ((import.meta.env.VITE_ZHAOYE_ANDROID_URL as string | undefined) ?? '').trim()
  if (explicit) return explicit
  // Android 没有单独的商店页，官方下载页就是它的正式渠道（版本、SHA-256、安装说明都在那里）。
  return zhaoyeDownloadUrl()
}

// zhaoyeApkUrl 是 Android 手机上「下载」这一下真正落到的地方：安装包直链，点了就开始下。
// 与上面那条 Android 下载页**不共用一个地址、也不能互相替代**：下载页承载版本号、SHA-256 与安装说明，
// 是桌面扫码与需要核对的人该去的地方；而站在手机上的人已经决定要装了，再跳一次页面只是让他多找一次按钮。
// 同一条取值顺序（运行时注入 > 部署参数 > 构建期 env），组件不感知环境或生产域名（本仓红线）。
function zhaoyeApkUrl(): string {
  const injected = runtime()?.zhaoyeApkUrl?.trim()
  if (injected) return injected
  const fromProfile = profile.zhaoyeApkUrl?.trim()
  if (fromProfile) return fromProfile
  return ((import.meta.env.VITE_ZHAOYE_APK_URL as string | undefined) ?? '').trim()
}

// mock 模式：
// **prod 编译期硬关**——开头 `import.meta.env.PROD` 短路 return false，Vite 把 prod 产物里
// config.mock 折叠成死常量 false，?mock=1 query / VITE_KITE_MOCK 在 prod 物理无路径可激活
// （堵死生产免登录后门）。dev 才走 query/env/DEV。
function useMock(): boolean {
  if (import.meta.env.PROD) return false // prod 死常量：mock 路径不存在
  const q = new URLSearchParams(location.search).get('mock')
  if (q === '1') return true
  if (q === '0') return false
  const env = import.meta.env.VITE_KITE_MOCK as string | undefined
  if (env === '1' || env === 'true') return true
  if (env === '0' || env === 'false') return false
  return import.meta.env.DEV
}

// 二进制 PTY 子流：web 是否请求走 websocket.BinaryMessage 镜像 PTY 字节
// （去 base64 ~33% 膨胀 + JSON 信封 + 绕 4MB 单帧顶撞）。**默认 on**：连接 query 带 termBinary=1，relay 据此与本
// 连接走二进制（且仅当对端 daemon 也协商了二进制才真发二进制，否则 relay 回落 base64 JSON——web 两路都能解，零回归）。
// 显式 ?termBinary=0 / VITE_KITE_TERM_BINARY=0/false 回落 base64（灰度/排障逃生口）。
// ?wfmock=1（仅 mock 模式）：行动页的列表里多出几场示例工作流行动（在跑 / 问你 / 等批计划 /
// 完成 / 失败），给视觉门与「支给用户看」用。默认不出现：旧行动页的用例与视觉门都按「只有旧行动」写的。
//
// 🔴 在 config（开机即加载）里取值：路由进入 /actions 之后 query 会被整个清掉，
// 懒加载的模块再去读 location.search 就什么都读不到（与 criticalmock / winmock 同一条纪律）。
function useWorkflowMock(): boolean {
  if (import.meta.env.PROD) return false
  return new URLSearchParams(location.search).get('wfmock') === '1'
}

// ?mockModel=（仅 dev，视觉门用）：扮演可选模型的几种服务端形态——old=机器上的接入程序太旧、
// none=还不认模型的老服务端、copilot=机器上多一家不开放选模型的智能体。与 wfmock 同一条纪律：开机即取值。
function useMockModelMode(): string {
  if (import.meta.env.PROD) return ''
  return new URLSearchParams(location.search).get('mockModel') ?? ''
}

// ?mockOc=requested|confirmed|rejected|detached（仅 dev，视觉门用）：多一条 OpenCode 会话，页头分别显示
// 深度确认中 / 实际深度 / 这个模型不支持这一档 / 云鸢工具没有接上。开机即取值。
function useMockOcState(): string {
  if (import.meta.env.PROD) return ''
  const v = new URLSearchParams(location.search).get('mockOc') ?? ''
  return ['requested', 'confirmed', 'rejected', 'detached'].includes(v) ? v : ''
}

// ?mockLong=1（仅 dev，视觉门用）：示例行动里多一条没有代号、目标是一整句、目录很长的行动（会话页头的长文本场景）。
// 开机即取值：进 /actions 后地址栏的 query 会被清掉。
function useMockLongAction(): boolean {
  if (import.meta.env.PROD) return false
  return new URLSearchParams(location.search).get('mockLong') === '1'
}

// 回看（历史会话是只读对话 + 记录栏、左栏有历史检索）在 mock 下默认就是这套；下面两个开关只换它的形态（视觉门 / 支给用户看用）：
// ?mockContinue=ready|resuming|none|failed:<原因> 换记录栏「继续」的形态；
// ?mockConv=partial|textOnly|pending|failed|gone 换对话记录的几种不完整 / 取不到的形态。开机即取值。
function useMockContinue(): string {
  if (import.meta.env.PROD) return ''
  return new URLSearchParams(location.search).get('mockContinue') ?? 'ready'
}
function useMockConv(): string {
  if (import.meta.env.PROD) return ''
  return new URLSearchParams(location.search).get('mockConv') ?? ''
}

// ?mockNav=1（仅 dev，视觉门用）：示例行动里多两条轻量行动（各一个会话）和一条还没有任何会话的进行中行动，
// 看行动列表里两种行动同列、零会话行动的「结束行动」入口。开机即取值。
function useMockNav(): boolean {
  if (import.meta.env.PROD) return false
  return new URLSearchParams(location.search).get('mockNav') === '1'
}

// ?mockStorage=over|unknown|fail|文档应用|card|many（仅 dev，视觉门用）：存储页的几种服务端形态——over=Pro 20 GB 已超额，
// unknown=用量暂时核对不了，fail=用量接口读不到，文档应用=文档应用没连上，card=「等你决定」里多一张智能体发起的清理确认卡，many=「较早的会话归档」一条建议超过一次能处理的项数。开机即取值（进 /storage 后地址栏的 query 会被清掉）。
function useMockStorage(): string {
  if (import.meta.env.PROD) return ''
  const v = new URLSearchParams(location.search).get('mockStorage') ?? ''
  return ['over', 'unknown', 'fail', 'docs', 'card', 'many'].includes(v) ? v : ''
}

// ?mockCleanup=partial|exhausted|failed（仅 dev，视觉门用）：确认清理之后没清完的三种形态——partial=最后一项没成、稍后会自动再试
// （再看一次结果时补完），exhausted=最后一项试满了不会再试，failed=一项都没成且都试满了。缺省 = 全部完成。开机即取值。
function useMockCleanup(): '' | 'partial' | 'exhausted' | 'failed' {
  if (import.meta.env.PROD) return ''
  const v = new URLSearchParams(location.search).get('mockCleanup')
  return v === 'partial' || v === 'exhausted' || v === 'failed' ? v : ''
}

// ?mockRecord=fail|notmine（仅 dev，视觉门用）：行动记录接口读不到——fail 是服务暂不可用（可重试），notmine 是 404（记录归别的账号）。
// 开机即取值（之后路由会换掉地址栏的查询串）。
function useMockRecord(): '' | 'fail' | 'notmine' {
  if (import.meta.env.PROD) return ''
  const v = new URLSearchParams(location.search).get('mockRecord')
  return v === 'fail' || v === 'notmine' ? v : ''
}

// ?mockForeign=1（仅 dev，视觉门用）：多一条没有代号的会话，它在你的电脑上、却是别的账号发起的（行动记录归发起人），
// 看页头不再给只有发起人能做的入口。开机即取值。
function useMockForeign(): boolean {
  if (import.meta.env.PROD) return false
  return new URLSearchParams(location.search).get('mockForeign') === '1'
}

// ?mockIdentity=（仅 dev，视觉门 / 支给用户看用）：移除旧电脑、合并到新电脑的演示服务，逗号可叠加——
// 空 = 一路成功；stale = 执行时预览已过期；online = 对方在线被拒；gone = 重复删除（已经不在了）；merged = 重复合并（已经合并过）；
// fail = 暂时办不了；foreign = 记录里混有别的账号的凭据；invalidInto = 选的新电脑不可用；cards = 「等你决定」里放一张移除卡和一张合并卡。
function useMockIdentity(): string {
  if (import.meta.env.PROD) return ''
  return new URLSearchParams(location.search).get('mockIdentity') ?? ''
}

// ?mockMcpCards=1（仅 dev，视觉门 / 支给用户看用）：「等你决定」里放两张 MCP 服务变更卡（登记、删除）和一张 Skill 变更卡（改前改后对照）。
function useMockMcpCards(): boolean {
  if (import.meta.env.PROD) return false
  return new URLSearchParams(location.search).get('mockMcpCards') === '1'
}

// ?mockDelivery=1（仅 dev，联调用）：对话连真实的 relay 与智能体，只有「发送 / 草稿 / 送达」这一侧用演示服务
// （那一侧的服务端还没合入）。演示服务收下消息后原样写进真实终端，对话里出现的回复都是真智能体的。
function useMockDelivery(): boolean {
  if (import.meta.env.PROD) return false
  return new URLSearchParams(location.search).get('mockDelivery') === '1'
}

// ?mockTiers=1（仅 dev，视觉门用）：示例数据里带一份已设置好的派活分档；不带这个参数时示例账号没有设置分档（与没有这个功能时一致）。
function useMockTiers(): boolean {
  if (import.meta.env.PROD) return false
  return new URLSearchParams(location.search).get('mockTiers') === '1'
}

// ?mockKey=（仅 dev，视觉门用）：示例账号的 DeepSeek 密钥处在哪种状态。
// sync_pending / not_allowed：保存的密钥当前用不了（公网）；none：还没有保存（none_missing / none_verified：本机证实没有 / 证实有自己的密钥）；
// vault_key_unavailable：保存的密钥解不开；vault_storage_unconfigured：部署还没配好保存的条件（后三种是云鸢自己保存密钥的部署）。
const MOCK_KEY_ISSUES = ['sync_pending', 'not_allowed', 'none', 'none_missing', 'none_verified', 'vault_key_unavailable', 'vault_storage_unconfigured', 'vault_locked'] as const
type MockKeyIssue = (typeof MOCK_KEY_ISSUES)[number]
function useMockKeyIssue(): MockKeyIssue | '' {
  if (import.meta.env.PROD) return ''
  const v = new URLSearchParams(location.search).get('mockKey') ?? ''
  return (MOCK_KEY_ISSUES as readonly string[]).includes(v) ? (v as MockKeyIssue) : ''
}

// ?mockKeyFill=<码>（仅 dev，视觉门用）：核心自带的密钥填写框提交时按这个码失败（invalid_request / conflict / vault_storage_unconfigured …）；
// slow = 提交停 2 秒再成功（看「保存中」）。
function useMockKeyFill(): string {
  if (import.meta.env.PROD) return ''
  return new URLSearchParams(location.search).get('mockKeyFill') ?? ''
}

// ?mockGates=（仅 dev，视觉门 / 支给用户看用）：「等你决定」里放验收方案卡，逗号可叠加——
// plan = 一张验收方案卡；planLong = 一张条目很多的方案卡；all = plan；
// cfm = 创作里智能体发起的出图 / 改图确认卡各形态（理好的描述 / 改图 / 按原话 / 没理成 / 余额不足 / 已过期）；
// pmq = 平台出图报价卡各形态（待批准 / 灵光点不够 / 已过期 / 刚在别处处理过 / 连不上 / 已开工 / 余额变了 / 提交很慢 / 长标题与无标题视频）；
// keyFill = 一张请你填写 DeepSeek 密钥的卡（不随 all 出现）；
// planChanged = 点答复时方案刚被改过（409，换成最新的）；planDown = 点答复时验收应用连不上（503）；flickerDown = 收件箱里验收应用读不到，方案卡先不出。
function useMockGates(): string {
  if (import.meta.env.PROD) return ''
  return new URLSearchParams(location.search).get('mockGates') ?? ''
}

// ?sessionSync=paused|legacy|still|reloadFail（仅 dev，视觉门 / 支给用户看用）：对话页「这里暂停更新了」提示条的几种形态——
// paused = 会话快照带着暂停（点「重新载入」后撤掉不了的真实形态要用 still）；legacy = 旧版电脑上报的实时旧码（重新载入后撤掉）；
// still = 暂停，且重新载入成功后仍是暂停（出第二步「换成极客模式」）；reloadFail = 暂停，且重新载入一直拿不到（出失败行）。
function useMockSessionSync(): string {
  if (import.meta.env.PROD) return ''
  return new URLSearchParams(location.search).get('sessionSync') ?? ''
}

// ?mockLaunch=1（仅 dev，视觉门 / 支给用户看用）：让两条行动带上「由 X 发起」的标签——登录页改版是已登记的应用，整理 v2.3 发布说明是没登记过的应用，其余仍是本人发起（不出标签）。
function useMockLaunch(): boolean {
  if (import.meta.env.PROD) return false
  return new URLSearchParams(location.search).get('mockLaunch') === '1'
}

// ?mockRules=empty|full|over（仅 dev，视觉门用）：守则页的示例形态——empty 没有守则；full 在用刚好 20 条；over 在用 22 条（超过上限）；不带参数是一份常见示例。
function useMockRules(): string {
  if (import.meta.env.PROD) return ''
  return new URLSearchParams(location.search).get('mockRules') ?? ''
}

// ?mockMax=unlimited（仅 dev，视觉门用）：会员接口与套餐目录扮演「Max 档并发不限」（maxConcurrent: 999 + concurrentUnlimited）；
// unlimited-catalog 只让套餐目录里的 Max 不限。
function useMockMax(): string {
  if (import.meta.env.PROD) return ''
  return new URLSearchParams(location.search).get('mockMax') ?? ''
}

function useTermBinary(): boolean {
  const q = new URLSearchParams(location.search).get('termBinary')
  if (q === '1' || q === 'true') return true
  if (q === '0' || q === 'false') return false
  const env = import.meta.env.VITE_KITE_TERM_BINARY as string | undefined
  if (env === '0' || env === 'false') return false
  return true
}

// 浏览器端语音识别默认关闭。启用时音频可能由浏览器供应商处理。
// 运行时模板（nginx 注入 window.__KITE_RUNTIME__.speechEnabled，源自部署 env KITE_WEB_CLIENT_SPEECH_ENABLED）
// > 部署参数 > 构建期 env（VITE_KITE_CLIENT_SPEECH_ENABLED）> false。境内合规主路是 Layer2（getUserMedia → relay /v1/asr）。
function speechEnabled(): boolean {
  const rt =
    typeof window !== 'undefined'
      ? (window as unknown as { __KITE_RUNTIME__?: { speechEnabled?: boolean } }).__KITE_RUNTIME__
          ?.speechEnabled
      : undefined
  if (typeof rt === 'boolean') return rt
  if (typeof profile.speechEnabled === 'boolean') return profile.speechEnabled
  const env = import.meta.env.VITE_KITE_CLIENT_SPEECH_ENABLED as string | undefined
  return env === '1' || env === 'true'
}

// 首登宣传视频源：OSS 静态资源，**禁 build 期写死域名**（红线）→ 运行时模板
// window.__KITE_RUNTIME__.onboardVideo 优先，次构建期 env（本地/CI 调试），缺省全空串。
// mp4 是微信/iOS 主路（必填才会渲视频），webm 选填（省流），全空 → FleetView 自动回落 Canvas 教程，不白屏。
// 与 accountBaseUrl 同机制：部署模板（nginx sub_filter / 容器 entrypoint）须同步映射本字段。
function onboardVideo(): { mp4: string; webm: string; poster: string; vtt: string } {
  const rt =
    typeof window !== 'undefined'
      ? (
          window as unknown as {
            __KITE_RUNTIME__?: { onboardVideo?: Partial<Record<'mp4' | 'webm' | 'poster' | 'vtt', string>> }
          }
        ).__KITE_RUNTIME__?.onboardVideo
      : undefined
  const env = import.meta.env as Record<string, string | undefined>
  return {
    mp4: rt?.mp4 || env.VITE_KITE_ONBOARD_VIDEO_MP4 || '',
    webm: rt?.webm || env.VITE_KITE_ONBOARD_VIDEO_WEBM || '',
    poster: rt?.poster || env.VITE_KITE_ONBOARD_VIDEO_POSTER || '',
    vtt: rt?.vtt || env.VITE_KITE_ONBOARD_VIDEO_VTT || '',
  }
}

// 生态里其它产品的独立页面（「进入项目管理应用 / 文档应用」）。运行时注入 > 部署参数 > 构建期 env，组件不感知环境。
// 这个部署没有配某个产品的地址就返回空串：调用方不出链接、密钥保管应用框直接出退路，不会对线上发任何请求。
// 要联调就显式配 VITE_ECO_<产品>_URL（测试站或本机）。
// 生态产品码表：保留名与产品入口共用的唯一来源，组件不逐个写死产品名。
export const ECO_PRODUCT_CODES = ['robin', 'deerlight', 'beemail', 'flicker', 'keytail', 'lumi'] as const

export function ecoProductUrl(product: 'robin' | 'deerlight' | 'beemail' | 'flicker' | 'keytail'): string {
  const injected = runtime()?.ecoUrls?.[product]?.trim()
  const fromProfile = profile.ecoUrls?.[product]?.trim()
  const explicit = (import.meta.env as Record<string, string | undefined>)[`VITE_ECO_${product.toUpperCase()}_URL`]?.trim()
  return (injected || fromProfile || explicit || '').replace(/\/+$/, '')
}
// ?inbox=（仅 dev，「等你决定」并入调试页提示的样例用）：decisions=只有要你决定的、views=只有想请你看的页面、
// mixed=两者都有、many=两者都有且页面很多。不带时与原来一致。开机即取值（同 wfmock）。
// ?mockFleet=empty（仅 dev，视觉门 / 支给用户看用）：扮演一个还没接入任何电脑、也没有语音助手设备硬件的新账号
// （首页落设备页空态）。不带时与原来一致。开机即取值（同 wfmock）。
// ?mockFleet=kindUnknown：示例机群里 PC-D 的用途读不到（relay 暂时确认不了），看「用途暂未确认」各处的显示。
// ?mockFleet=shellUnknown：PC-A 看不出终端是否可用（新建终端里看未上报的状态）；?mockFleet=shellLocalOff / shellUpdate：PC-A 的终端不可用（本机关掉了 / 云鸢需要更新）。
// ?mockFleet=manyEfforts：Codex 报满 7 档思考深度；?mockFleet=deliveryOld：PC-B 接入程序太旧、对话消息送不进去。
// ?mockFleet=install / installNoSize / installDoneOnly / installComplete：「编码工具」样本，OpenCode 那一行分别是 42 MB / 98 MB、还没有数字、只知道已下载量、下载已完成。
function useMockFleet(): string {
  if (import.meta.env.PROD) return ''
  return new URLSearchParams(location.search).get('mockFleet') ?? ''
}
// ?ov=zero|two|eight|done|writers|workspace|workspace-tour（仅 dev，视觉门用）：行动「牵线」概览里的示例数据——没有 / 2 件事 + 10 条条件 / 8 件事 /
// 条件全部达成 / 条件由不同的人写过 / 办公室场景（十位成员、各种状态、交付与等你决定）/ 办公室场景的演示剧情（虚构名字，录屏用）。?ovConflict=1：第一次写入撞上「刚被改过」，看静默刷新和那一句提示。
// ?cc=pending|applied|rejected|stale|unknown（仅 dev）：「等你决定」里放一张主持申请改条件的卡——
// 点「同意修改」得到的结局分别是 已生效 / 没同意（点「不同意」）/ 条件已变；unknown 是页面不认得的新种类。
function useOverviewMock(): { scene: string; conflict: boolean; cc: string } {
  if (import.meta.env.PROD) return { scene: '', conflict: false, cc: '' }
  const q = new URLSearchParams(location.search)
  return { scene: q.get('ov') ?? '', conflict: q.get('ovConflict') === '1', cc: q.get('cc') ?? '' }
}
function useMockInbox(): string {
  if (import.meta.env.PROD) return ''
  return new URLSearchParams(location.search).get('inbox') ?? ''
}

// 「点选」识别用的模型文件（约 40 MB，第一次点「点选」才下载）放在自家 CDN；地址只走配置（运行时注入 > 部署参数 > 构建期 env），不硬编码域名，没配就没有这个按钮。
function selectModelBase(): string {
  return (runtime()?.selectModelBase || profile.selectModelBase || (import.meta.env.VITE_KITE_SELECT_MODEL_BASE as string | undefined) || '').trim().replace(/\/+$/, '')
}

// 站点与生态 MCP 的地址：运行时注入 > 部署参数 > 构建期 env > 空；空就不渲染对应入口。
function settingUrl(injected: string | undefined, fromProfile: string | undefined, fromEnv: string | undefined): string {
  return (injected || fromProfile || fromEnv || '').trim().replace(/\/+$/, '')
}

export const config = {
  selectModelBase: selectModelBase(),
  siteUrl: settingUrl(runtime()?.siteUrl, profile.siteUrl, import.meta.env.VITE_KITE_SITE_URL as string | undefined),
  ecosystemMcpUrl: settingUrl(runtime()?.ecosystemMcpUrl, profile.ecosystemMcpUrl, import.meta.env.VITE_KITE_ECOSYSTEM_MCP_URL as string | undefined),
  ecosystemMcpGuideUrl: settingUrl(runtime()?.ecosystemMcpGuideUrl, profile.ecosystemMcpGuideUrl, import.meta.env.VITE_KITE_ECOSYSTEM_MCP_GUIDE_URL as string | undefined),
  // 「接入 AI 助手」说明页：按界面语言取；这个部署没配就是空对象，调用方不出链接。
  docLinks: runtime()?.docLinks ?? profile.docLinks ?? {},
  wsURL: wsBase(),
  apiBase: apiBase(),
  zhaoyeDownloadUrl: zhaoyeDownloadUrl(),
  zhaoyeIosUrl: zhaoyeIosUrl(),
  zhaoyeAndroidUrl: zhaoyeAndroidUrl(),
  zhaoyeApkUrl: zhaoyeApkUrl(),
  mock: useMock(),
  workflowMock: useWorkflowMock(),
  mockModelMode: useMockModelMode(),
  mockOcState: useMockOcState(),
  mockLongAction: useMockLongAction(),
  mockNav: useMockNav(),
  mockContinue: useMockContinue(),
  mockConv: useMockConv(),
  mockStorage: useMockStorage(),
  mockCleanup: useMockCleanup(),
  mockRecord: useMockRecord(),
  mockForeign: useMockForeign(),
  mockIdentity: useMockIdentity(),
  mockMcpCards: useMockMcpCards(),
  mockDelivery: useMockDelivery(),
  mockTiers: useMockTiers(),
  mockKey: useMockKeyIssue(),
  mockKeyFill: useMockKeyFill(),
  mockRules: useMockRules(),
  mockGates: useMockGates(),
  mockSessionSync: useMockSessionSync(),
  mockLaunch: useMockLaunch(),
  mockMax: useMockMax(),
  mockInbox: useMockInbox(),
  overviewMock: useOverviewMock(),
  axStateMock: import.meta.env.DEV && new URLSearchParams(location.search).get('axStates') === '1',
  // ?bound=ok|unavailable|done（仅 dev）：「牵线」绑定了里程碑，概览显示里程碑判据的达成进度 / 读不到 / 全部达成。
  boundMock: import.meta.env.DEV ? (new URLSearchParams(location.search).get('bound') ?? '') : '',
  // ?dossier=ok|near|full|max|grow（仅 dev；max = 已到上限；grow = 页面开着时从快满走到满了）：「牵线」会话档案的用量——正常 / 快满 / 满了；带它时「等你决定」里也有一张加大卡。
  dossierMock: import.meta.env.DEV ? (new URLSearchParams(location.search).get('dossier') ?? '') : '',
  dossierEmpty: import.meta.env.DEV && new URLSearchParams(location.search).get('dossierEmpty') === '1',
  // 启动链路演示（仅 dev）：?startFailure=PC-B 让没人主持的行动带上「在 PC-B 上没能启动」；
  // ?startExited=PC-B 让在这台电脑上点开始得到「没能启动」；?planDelayMs=1800 让预览慢回（看「正在核对…」）。
  startFailureMock: import.meta.env.DEV ? (new URLSearchParams(location.search).get('startFailure') ?? '') : '',
  startExitedMock: import.meta.env.DEV ? (new URLSearchParams(location.search).get('startExited') ?? '') : '',
  planDelayMock: import.meta.env.DEV ? Number(new URLSearchParams(location.search).get('planDelayMs')) || 0 : 0,
  // ?dep=waiting|mixed|ready|broken|many（仅 dev）：先存下的「夜航」带着启动依赖，看依赖没满足 / 部分满足 / 全部满足 / 读不到或已不存在 / 很多条时的页面。
  depMock: import.meta.env.DEV ? (new URLSearchParams(location.search).get('dep') ?? '') : '',
  // ?pj=（仅 dev）：项目页夹具的场景。启动时就读下来：路由一跳转地址里的 query 就没了，而夹具模块是按需加载的，晚读会读成空。
  pjMock: import.meta.env.DEV ? (new URLSearchParams(location.search).get('pj') ?? '') : '',
  // ?mockRestart=（仅 dev，视觉门 / 自验用）：重启接入程序的几种结局——manual=只能在本机重启、syncing=刚连上还在核对上次结果、rejected=电脑拒绝了这次重启、stale=预览过期、slow=重启后一直连不上、pending=已安排好等会话停下来、empty=这场行动没用到任何电脑、down=读不到。
  restartMock: import.meta.env.DEV ? (new URLSearchParams(location.search).get('mockRestart') ?? '') : '',
  // ?mockUpdate=（仅 dev，视觉门 / 自验用）：电脑更新的几种处境——idle=开着的对话都空闲、scheduled=已排队空闲时安装、installing=正在更新、manual=接入程序太旧要手动更新、paused=暂停推送、bad=新版本被拦下、partial=刚更新完有对话没接回、held=自动更新已暂停（只能本人逐台升级）、frozen=自动更新已暂停时的各种电脑（没有对话 / 对话空闲 / 一轮在跑 / 还不知道对话 / 离线各一台）、none=没有任何更新的事（对照）、many=预览里有 20 个对话、stale=第一次确认时预览已过期、down=预览读不到、off=不走夹具。
  updateMock: import.meta.env.DEV ? (new URLSearchParams(location.search).get('mockUpdate') ?? '') : '',
  mockFleet: useMockFleet(),
  termBinary: useTermBinary(),
  speechEnabled: speechEnabled(),
  onboardVideo: onboardVideo(),
}
