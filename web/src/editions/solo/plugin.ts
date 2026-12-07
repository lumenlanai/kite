import type { KitePlugin } from '@lumenlanai/kite-web'
import { SURFACE } from '@lumenlanai/kite-web/surface'
import { soloSetupGuard } from './guards'
import { soloMessages } from './messages'
import { passwordDialogOpen } from './passwordDialog'
import SoloRootDialogs from './SoloRootDialogs.vue'

// 个人版（自托管，一个人用）：在核心之上只加一张只列电脑的设备页，并收起个人部署后端没有的入口。
// 会员、流量、密钥保管应用、桌面设备、创作台这些都在公网插件里，个人版不装它，自然没有，不另写隐藏规则。
// DeepSeek 密钥用核心自带的输入框填写（没有插件在插槽 agentKey.fill 给填写框）。
// 登录是自带的管理员登录（./auth）：部署后先到初始化页设密码，之后在登录页只输密码；改密码在头像菜单里。
export const soloPlugin: KitePlugin = {
  id: 'solo',
  messages: soloMessages,
  routes: [
    // 没有电脑时首页会转来这里：核心没有设备页，必须有这一张，否则首页与兜底来回转。
    { path: '/devices', name: 'devices', component: () => import('../../views/MachineHubView.vue') },
    { path: '/setup', name: 'solo-setup', component: () => import('./SoloSetupView.vue'), meta: { gate: true, public: true } },
  ],
  registry: [
    { key: 'devices', kind: 'page', entry: { via: 'nav' } },
    // i18n-allow-block: 登记表里的 why / note 是写给开发者看的说明，不会出现在界面上
    { key: 'solo-setup', kind: 'page', entry: { via: 'external', why: '还没设置管理员时，守卫把任何地址送到这里' } },
    // i18n-allow-block-end
  ],
  routeComponents: { login: () => import('./SoloLoginView.vue') },
  routeMeta: { login: { gate: true } },
  guards: [soloSetupGuard],
  surfaces: {
    [SURFACE.notifyCategory]: { hidden: true },
    [SURFACE.platformAnnouncements]: { hidden: true },
    [SURFACE.notifyAuthority]: { hidden: true },
    // 「生态应用接入」一节给的是生态账号的接入入口，个人部署接不上。
    [SURFACE.agentAccessEco]: { hidden: true },
    [SURFACE.rootDialogs]: { component: SoloRootDialogs },
    // 头像菜单里「个人主页」的位置：个人版没有账号中心，换成修改登录密码。
    [SURFACE.profileEntry]: { copy: { '*': { key: 'solo.pw.change', action: null, open: () => (passwordDialogOpen.value = true) } } },
  },
  // 收起的只是个人部署后端确实没有的（逐条对过 contracts/relay-routes-solo.json）：
  // 打招呼、通知的对外渠道（这一页只有对外渠道）、隐私与账号注销没有接口；连接一页的内容来自公网插件；
  // 顶栏和头像菜单中的下载、支持及账号管理入口指向外部站点。
  hidden: {
    settingsTabs: ['sayHi', 'notify', 'privacy', 'connections'],
    topbar: ['apps', 'contact', 'helpCenter'],
    userMenu: ['contact', 'ops'],
  },
  // 窄屏照常用网页，不转去手机 App 的下载页（个人部署没有手机 App）。
  caps: { narrowKeepsConsole: true, enrollByCode: true },
}
