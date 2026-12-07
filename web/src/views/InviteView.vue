<script setup lang="ts">
// 邀请页处理 /invite/:token。登录守卫先确认被邀请者已登录，
// 未注册 / 未登录者先被守卫送去 account 登录 / 注册页、登录后携 redirect 回此）→ 先**只读预览**邀请
// （谁把哪台机分享给你 + 链接有效期），用户点「接受邀请」确认弹框后才承接（消费一次）。phone 不匹配 →
// 不静默失败，提示用对号登录（AC-15）。四态：确认接受 / 承接成功 / 邀请失效 / 号不匹配。
import { computed, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { t } from '../i18n'
import { previewInvite, acceptInvite, type InvitePreview } from '../api/shares'

const route = useRoute()
const router = useRouter()

// loading=预览中；confirm=待用户确认接受；accepting=承接中；ok=已承接；invalid=链接失效；mismatch=号不匹配；error=其它错误。
const state = ref<'loading' | 'confirm' | 'accepting' | 'ok' | 'invalid' | 'mismatch' | 'error'>('loading')
const preview = ref<InvitePreview | null>(null)
const machineLabel = ref('')
const msg = ref('')

const token = computed(() => String(route.params.token || ''))

// 邀请链接有效剩余天数（[真机反馈 #4「7 天免费期限」=邀请链接 TTL]）：向上取整，过期为 0。
const remainDays = computed(() => {
  const exp = preview.value?.expiresAt
  if (!exp) return 0
  const ms = new Date(exp).getTime() - Date.now()
  return Math.max(0, Math.ceil(ms / 86400000))
})

// 链接失效原因 → 友好文案。
const invalidMsg = computed(() => {
  switch (preview.value?.reason) {
    case 'expired':
      return t('invite.invalid.expired')
    case 'used':
      return t('invite.invalid.used')
    case 'revoked':
      return t('invite.invalid.revoked')
    default:
      return t('invite.invalid.notFound')
  }
})

onMounted(async () => {
  if (!token.value) {
    state.value = 'error'
    msg.value = t('invite.failed')
    return
  }
  try {
    const p = await previewInvite(token.value)
    preview.value = p
    machineLabel.value = p.machineLabel
    state.value = p.valid ? 'confirm' : 'invalid'
  } catch (e) {
    state.value = 'error'
    msg.value = (e as Error).message || t('invite.failed')
  }
})

async function accept() {
  state.value = 'accepting'
  try {
    const res = await acceptInvite(token.value)
    machineLabel.value = res.machineLabel || res.machineId
    acceptedMachine.value = res.machineId || ''
    state.value = 'ok'
  } catch (e) {
    const err = e as Error & { status?: number }
    if (err.status === 409) {
      // phone 不匹配（AC-15）：relay 已带脱敏目标号在 error 文案里。
      state.value = 'mismatch'
      msg.value = err.message || t('invite.failed')
    } else if (err.status === 410 || err.status === 404) {
      state.value = 'invalid'
      preview.value = { ...(preview.value as InvitePreview), valid: false, reason: 'expired' }
    } else {
      state.value = 'error'
      msg.value = err.message || t('invite.failed')
    }
  }
}

// 接受成功 → 设备页并选中这台；其余（暂不 / 失效 / 出错）→ 首页。
const acceptedMachine = ref('')
function goFleet() {
  router.push(acceptedMachine.value ? `/devices?machine=${encodeURIComponent(acceptedMachine.value)}` : '/')
}
</script>

<template>
  <div class="invite-wrap">
    <div class="invite-card" role="dialog" aria-modal="true">
      <div class="invite-title">{{ t('invite.title') }}</div>

      <!-- 预览中 -->
      <div v-if="state === 'loading'" class="invite-body">{{ t('invite.loading') }}</div>

      <!-- 待确认接受（核心：弹框确认 + 邀请详情） -->
      <template v-else-if="state === 'confirm'">
        <div class="invite-intro">{{ t('invite.preview.intro', { machine: machineLabel || t('invite.preview.aMachine') }) }}</div>
        <div class="invite-meta">
          <div class="im-row">
            <span class="im-l">{{ t('invite.preview.toLabel') }}</span>
            <span class="im-v">{{ preview?.granteePhoneMasked }}</span>
          </div>
          <div class="im-row">
            <span class="im-l">{{ t('invite.preview.validLabel') }}</span>
            <span class="im-v">{{ t('invite.preview.validDays', { n: remainDays }) }}</span>
          </div>
        </div>
        <div class="invite-tip">{{ t('invite.preview.tip') }}</div>
        <div class="invite-acts">
          <button class="btn ghost" @click="goFleet">{{ t('invite.preview.later') }}</button>
          <button class="btn ok" @click="accept">{{ t('invite.preview.accept') }}</button>
        </div>
      </template>

      <!-- 承接中 -->
      <div v-else-if="state === 'accepting'" class="invite-body">{{ t('invite.accepting') }}</div>

      <!-- 承接成功 -->
      <template v-else-if="state === 'ok'">
        <div class="invite-body ok">{{ t('invite.success', { machine: machineLabel }) }}</div>
        <div class="invite-acts center">
          <button class="btn ok" @click="goFleet">{{ t('invite.goFleet') }}</button>
        </div>
      </template>

      <!-- 链接失效（过期 / 已用 / 已撤回 / 不存在） -->
      <template v-else-if="state === 'invalid'">
        <div class="invite-body warn">{{ invalidMsg }}</div>
        <div class="invite-tip">{{ t('invite.invalid.hint') }}</div>
        <div class="invite-acts center">
          <button class="btn ghost" @click="goFleet">{{ t('invite.goFleet') }}</button>
        </div>
      </template>

      <!-- 手机号不匹配 / 其它错误 -->
      <template v-else>
        <div class="invite-body err">{{ msg }}</div>
        <div class="invite-acts center">
          <button class="btn ghost" @click="goFleet">{{ t('invite.goFleet') }}</button>
        </div>
      </template>
    </div>
  </div>
</template>

<style scoped>
/* 浅色主题（[真机反馈 #3/#4]：原深色 --surface/#131a26 在浅底回落看不清）。 */
/* 移动/微信承接适配：全视口高走 JS 兜底优先级联（治 X5 无 dvh / 100vh 抖动），
   100vh 作旧内核回退（CSS「后者覆盖」：旧浏览器看不懂第二行 → 保留 100vh）；上下吃安全区，
   env() 不支持的旧 X5 被忽略 → max(24px, …) 退到 24px，不崩。 */
.invite-wrap {
  min-height: 100vh;
  min-height: var(--app-vh, 100dvh);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: max(24px, env(safe-area-inset-top, 24px)) 24px max(24px, env(safe-area-inset-bottom, 24px));
}
.invite-card {
  width: min(440px, 92vw);
  background: var(--paper-2);
  color: var(--ink);
  border: 1px solid var(--line);
  border-radius: 14px;
  padding: 26px 28px;
  box-shadow: 0 18px 48px rgba(var(--shadow-rgb), 0.18);
}
.invite-title {
  font-size: 17px;
  font-weight: 600;
  color: var(--ink);
  margin-bottom: 16px;
}
.invite-intro {
  font-size: 15px;
  color: var(--ink);
  line-height: 1.6;
  margin-bottom: 14px;
}
.invite-meta {
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 10px;
  padding: 12px 14px;
  display: flex;
  flex-direction: column;
  gap: 8px;
  margin-bottom: 14px;
}
.im-row {
  display: flex;
  justify-content: space-between;
  font-size: 13px;
}
.im-l {
  color: var(--ink-2);
}
.im-v {
  color: var(--ink);
  font-weight: 600;
  font-variant-numeric: tabular-nums;
}
.invite-tip {
  font-size: 12.5px;
  color: var(--ink-faint);
  line-height: 1.55;
  margin-bottom: 18px;
}
.invite-body {
  font-size: 14px;
  line-height: 1.6;
  color: var(--ink-2);
  margin-bottom: 18px;
}
.invite-body.ok {
  color: var(--teal);
}
.invite-body.warn {
  color: var(--gold-ink);
}
.invite-body.err {
  color: var(--vermilion);
}
.invite-acts {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
}
.invite-acts.center {
  justify-content: center;
}
.btn {
  padding: 8px 20px;
  border-radius: 9px;
  border: 1px solid var(--line);
  cursor: pointer;
  font-size: 13.5px;
  font-family: inherit;
  background: var(--paper-2);
  color: var(--ink-2);
}
.btn.ghost:hover {
  background: var(--paper-3);
}
.btn.ok {
  background: var(--azure);
  border-color: var(--azure);
  color: var(--on-accent);
}
.btn.ok:hover {
  background: var(--azure-strong);
}
/* 移动承接：卡片留边、按钮触控热区 ≥44px、动作区可换行不溢出。 */
@media (max-width: 680px) {
  .invite-card {
    width: min(440px, 94vw);
    padding: 22px 20px;
  }
  .invite-acts {
    flex-wrap: wrap;
  }
  .btn {
    min-height: 44px;
  }
}
</style>
