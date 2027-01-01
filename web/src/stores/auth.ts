import { toRaw } from 'vue'
import { defineStore } from 'pinia'
import type { AuthProvider, KiteUser, Session } from '@lumenlanai/kite-web'
import type { DecisionView } from '../wire/events'

// 键取原始对象：开发时 pinia 每次调用动作都换一层新代理当 this，直接拿 this 当键就找不回来。
const providers = new WeakMap<object, { provider: AuthProvider; unsubscribe?: () => void; leaving?: boolean }>()

function providerFor(store: object): AuthProvider {
  const binding = providers.get(toRaw(store))
  if (!binding) throw new Error('Kite auth provider is not configured')
  return binding.provider
}

// 鉴权薄壳：身份提供方持有会话与续登状态，store 只把 user 和 ready 暴露给页面与路由守卫。
//
// 登录门工作流：
//   - bootstrap()：首屏静默续登（凭 account 会话 cookie）。成功 → 已登录、可连 WS；会话没了 → 未登录、留登录入口；
//     暂时连不上账号中心（网络 / 超时 / 5xx）→ unreachable，登录门给「立即重试」，不当成未登录。
//   - startLogin()：无会话时走 PKCE，跳 account 统一登录页（携 redirect 跨 bounce 回原路）。
//   - handleCallback()：回调页消费 code+state 换 token。
//   - relogin()：受限登录里要办的事，先退出再走 PKCE，回到指定的站内地址。
//   - logout()：吊销会话 + 清内存 access。
export const useAuthStore = defineStore('auth', {
  state: () => ({
    user: null as KiteUser | null,
    ready: false, // bootstrap 是否已跑完（守卫据此避免「未判定先放行」）
    unreachable: false, // 首屏暂时连不上账号中心（不是未登录）
    loginReason: '' as '' | 'disconnected', // 首屏没登上的原因（本人在账号中心断开了本应用），登录门据此写明
    webEntry: false, // 当前是受限登录：有几类事要重新登录才能办，随访问票变化
  }),
  getters: {
    // isAuthed：是否已登录（有 user 即视为登录；access token 由 SDK 内部续登维持）。
    isAuthed(): boolean {
      return !!this.user
    },
    // cardNeedsRelogin：这张卡在当前登录下办不了（服务端在卡上标了，且现在是受限登录）。
    cardNeedsRelogin(): (card: Pick<DecisionView, 'webEntry'>) => boolean {
      return (card) => this.webEntry && card.webEntry === false
    },
  },
  actions: {
    useProvider(provider: AuthProvider) {
      providers.get(toRaw(this))?.unsubscribe?.()
      this.user = null
      this.webEntry = false
      const binding: { provider: AuthProvider; unsubscribe?: () => void; leaving?: boolean } = { provider }
      providers.set(toRaw(this), binding)
      const offSession = provider.subscribe?.((session) => {
        if (!session && binding.leaving) return // 正在重新登录：跳走之前界面不拆，没跳成还能再点
        this.user = session?.user ?? null
        if (session) this.unreachable = false
      })
      const offWebEntry = provider.webEntry?.((restricted) => {
        this.webEntry = restricted
      })
      binding.unsubscribe = () => {
        offSession?.()
        offWebEntry?.()
      }
    },

    // bootstrap：首屏静默续登。返回是否已登录。无论结果都置 ready=true（守卫已可判定）。
    // 加超时（~8s）：account 慢/不可达时不让 main.ts mount 前整页空白卡死——超时按「暂时连不上」处理
    // （unreachable，不是未登录），仍置 ready=true，让登录门 / 骨架解除。后台续登命中已登录时由订阅回写。
    async bootstrap(): Promise<boolean> {
      const TIMEOUT_MS = 8000
      let timer: ReturnType<typeof setTimeout> | undefined
      const provider = providerFor(this)
      const timeout = new Promise<undefined>((resolve) => {
        timer = setTimeout(() => resolve(undefined), TIMEOUT_MS)
      })
      let session: Session | null | undefined
      let transient = false
      let threw = false
      try {
        session = await Promise.race([provider.bootstrap(), timeout])
      } catch (e) {
        // 暂时性失败（网络 / 超时 / 5xx）带 kind='transient'；订阅提供方仍可在后台续登成功后回写会话。
        threw = true
        transient = (e as { kind?: unknown } | null)?.kind === 'transient'
      } finally {
        if (timer) clearTimeout(timer)
      }
      if (session !== undefined) this.user = session?.user ?? null
      this.unreachable = (transient || (session === undefined && !threw)) && !this.user
      this.loginReason = session === null && provider.lastFailure?.() === 'disconnected' ? 'disconnected' : ''
      this.ready = true
      return !!session
    },

    // retryBootstrap：登录门「立即重试」/ 自动重试用；和首屏续登是同一件事。
    async retryBootstrap(): Promise<boolean> {
      return this.bootstrap()
    },

    async startLogin(redirect?: string): Promise<void> {
      await providerFor(this).login(redirect)
    },

    async relogin(returnTo: string): Promise<void> {
      const provider = providerFor(this)
      const binding = providers.get(toRaw(this))!
      binding.leaving = true
      try {
        await provider.logout()
        await provider.login(returnTo)
      } finally {
        binding.leaving = false
      }
    },

    // handleCallback：回调页拿 code+state 换 token。返回登录后应去的路径。
    async handleCallback(code: string, state: string): Promise<string> {
      const provider = providerFor(this)
      if (!provider.completeLogin) throw new Error('Kite auth provider has no completeLogin')
      const { session, redirect } = await provider.completeLogin(code, state)
      this.user = session?.user ?? null
      this.ready = true
      return redirect
    },

    // markUnauthed：SDK onUnauthorized 触发时清 store 登录态（user→null），
    // 让 App.vue watch isAuthed 断 WS、守卫据此打回登录页。导航由 main.ts 注入的回调做。
    markUnauthed() {
      this.user = null
    },

    async logout() {
      await providerFor(this).logout()
      this.user = null
    },
  },
})
