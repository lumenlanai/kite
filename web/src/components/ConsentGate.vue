<script setup lang="ts">
// 告知同意门：首登 / 政策更新后全屏遮罩门——两项勾选 + 全文链接，两项都勾才可
// 用户在页面内选择「同意并继续」，微信 WebView 中也可直接阅读和操作。
// z-index 高于 OnboardingHost / Tutorial（同意先于一切引导）。失败给诚实错误提示（红线 G1）。
//
// 门的显隐由 App.vue 的 v-if（auth.isAuthed && !mock && consent.needsConsent && 非 /policy 页）控制；
// agree() 成功后 needsConsent 转假 → 本组件随 v-if 卸载，无需自闭。
import { ref } from 'vue'
import { useConsentStore } from '../stores/consent'
import { t } from '../i18n'

const consent = useConsentStore()
const agreePrivacy = ref(false)
const agreeTerms = ref(false)
const error = ref('')

async function onContinue() {
  if (!agreePrivacy.value || !agreeTerms.value || consent.submitting) return
  error.value = ''
  try {
    await consent.agree()
    // 成功后 needsConsent → false，App.vue v-if 卸载本门。
  } catch (e) {
    error.value = e instanceof Error ? e.message : t('consent.failed')
  }
}
</script>

<template>
  <div class="cg-mask" role="dialog" aria-modal="true" :aria-label="t('consent.title')">
    <div class="cg-card">
      <div class="cg-title">{{ t('consent.title') }}</div>
      <p class="cg-intro">{{ t('consent.intro') }}</p>

      <label class="cg-check">
        <input v-model="agreePrivacy" type="checkbox" data-testid="consent-privacy" />
        <span class="cg-check-txt">
          {{ t('consent.agreePrivacy') }}
          <router-link class="cg-link" :to="{ name: 'policy', params: { kind: 'privacy' } }">{{
            t('consent.privacyName')
          }}</router-link>
        </span>
      </label>

      <label class="cg-check">
        <input v-model="agreeTerms" type="checkbox" data-testid="consent-terms" />
        <span class="cg-check-txt">
          {{ t('consent.agreeTerms') }}
          <router-link class="cg-link" :to="{ name: 'policy', params: { kind: 'terms' } }">{{
            t('consent.termsName')
          }}</router-link>
        </span>
      </label>

      <p v-if="error" class="cg-err">{{ error }}</p>

      <button
        type="button"
        class="cg-go"
        data-testid="consent-continue"
        :disabled="!agreePrivacy || !agreeTerms || consent.submitting"
        @click="onContinue"
      >
        {{ consent.submitting ? t('consent.submitting') : t('consent.continue') }}
      </button>
    </div>
  </div>
</template>

<style scoped>
.cg-mask {
  position: fixed;
  inset: 0;
  background: rgba(var(--mask-rgb), 0.5);
  display: flex;
  align-items: center;
  justify-content: center;
  /* 高于 OnboardingHost/Tutorial(60) / ConfirmDialog(120)；同意须先于一切引导。 */
  z-index: var(--z-gate);
  padding: 20px;
  /* 安全区：刘海屏 / home indicator 不遮挡。 */
  padding-bottom: max(20px, env(safe-area-inset-bottom));
}
.cg-card {
  width: min(420px, 94vw);
  max-height: calc(100vh - 40px);
  overflow-y: auto;
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-top: 2px solid var(--azure);
  border-radius: 14px;
  padding: 26px 24px 22px;
  box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), 0.4);
}
.cg-title {
  font-size: 17px;
  font-weight: 600;
  color: var(--ink);
}
.cg-intro {
  margin-top: 10px;
  font-size: 13px;
  line-height: 1.65;
  color: var(--ink-2);
}
.cg-check {
  display: flex;
  align-items: flex-start;
  gap: 9px;
  margin-top: 16px;
  font-size: 13px;
  line-height: 1.6;
  color: var(--ink);
  cursor: pointer;
}
.cg-check input {
  margin-top: 3px;
}
.cg-check-txt {
  flex: 1;
  min-width: 0;
}
.cg-link {
  color: var(--azure);
  text-decoration: underline;
}
.cg-err {
  margin-top: 14px;
  font-size: 12.5px;
  color: var(--vermilion);
  background: var(--verm-wash);
  border: 1px solid var(--verm-wash);
  border-radius: 8px;
  padding: 8px 11px;
}
.cg-go {
  margin-top: 22px;
  width: 100%;
  /* 为移动端保留足够的触控区域。 */
  min-height: 44px;
  border-radius: 10px;
  border: 1px solid var(--azure);
  background: var(--azure);
  color: var(--on-accent);
  font-size: 14px;
  font-weight: 600;
  font-family: inherit;
  cursor: pointer;
}
.cg-go:hover:not(:disabled) {
  background: var(--azure-strong);
}
.cg-go:disabled {
  opacity: 0.55;
  cursor: default;
}
</style>
