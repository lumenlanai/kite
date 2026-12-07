// 告知同意状态：服务端权威（GET/POST /v1/consents），store 持已同意版本 map +
// 计算是否仍需同意 + 一键提交全部待同意项。
//
// POLICY_VERSIONS 是版本 SSOT：bump 某条版本号 → needsConsent 立即重新为真 → ConsentGate 再次弹出
// （重新告知同意，满足「政策更新须重新征得同意」合规要求）。
import { defineStore } from 'pinia'
import { getConsents, postConsent, type ConsentKind } from '../api/consent'
import { config } from '../api/config'

// 当前生效的政策版本（导出常量；改版即在此 bump）。
const POLICY_VERSIONS: Record<ConsentKind, string> = {
  privacy: 'v1',
  terms: 'v1',
  voice: 'v1',
}

// 同意门强制项：首登门只拦隐私政策 + 用户协议；语音（voice）属敏感个人信息单独同意（R3 录音时弹），
// 不在通用首登门内。
const GATE_KINDS: ConsentKind[] = ['privacy', 'terms']

export const useConsentStore = defineStore('consent', {
  state: () => ({
    agreed: {} as Record<string, string>, // kind → 已同意版本
    loaded: false,
    submitting: false,
  }),
  getters: {
    // needsConsent：首登门任一强制项的已同意版本 != 当前版本（缺记录 / 旧版本都算需同意）。
    needsConsent(state): boolean {
      if (!state.loaded) return false // 未拉到权威前不弹门（避免闪现）
      return GATE_KINDS.some((kind) => state.agreed[kind] !== POLICY_VERSIONS[kind])
    },
  },
  actions: {
    // load 拉服务端权威已同意 map。mock 模式短路（原型不弹门、不发网络）。
    async load(): Promise<void> {
      if (config.mock) {
        this.loaded = true
        return
      }
      this.agreed = await getConsents()
      this.loaded = true
    },

    // agree 对每个仍需同意的强制项 POST 落库 + 更新本地 map。任一失败抛错（调用方诚实提示，红线 G1）。
    async agree(): Promise<void> {
      this.submitting = true
      try {
        for (const kind of GATE_KINDS) {
          const ver = POLICY_VERSIONS[kind]
          if (this.agreed[kind] === ver) continue
          await postConsent(kind, ver)
          this.agreed = { ...this.agreed, [kind]: ver }
        }
      } finally {
        this.submitting = false
      }
    },

    reset(): void {
      this.agreed = {}
      this.loaded = false
      this.submitting = false
    },
  },
})
