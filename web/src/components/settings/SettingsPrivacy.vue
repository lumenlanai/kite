<script setup lang="ts">
// 设置·隐私：PIPL「查询 / 更正 / 删除 / 注销」四个承载位。
// 内容承自 PrivacyRightsView（原路由 /privacy/rights）。**该页此前在桌面是入口孤岛**——路由与功能
// 。隐私设置为桌面用户提供这些合规入口。
// 工程只做承载位，实际后端清除（删除 / 注销）属 E9。
import { ref } from 'vue'
import { useRouter } from 'vue-router'
import { storeToRefs } from 'pinia'
import { useAuthStore } from '../../stores/auth'
import { useSettingsUiStore } from '../../stores/settingsUi'
import ConfirmDialog from '../ConfirmDialog.vue'
import { SURFACE, surfaceComponent } from '@lumenlanai/kite-web/surface'
import { t } from '../../i18n'

const router = useRouter()
const auth = useAuthStore()
const settingsUi = useSettingsUiStore()
const { user } = storeToRefs(auth)

const showInfo = ref(false) // 查询：展开账号信息
const showCorrect = ref(false) // 更正：展开联系入口
const showDelete = ref(false) // 删除：展开联系入口
const askLogout = ref(false) // 注销：二次确认

async function confirmLogout() {
  askLogout.value = false
  try {
    await auth.logout()
  } catch {
    auth.markUnauthed() // 服务端没退成也离开控制台：登录页见到已登录的人会直接送走
  } finally {
    // 注销成功即离开控制台——设置弹框须一并关掉，否则会浮在登录页之上（迁入弹框后新增的收尾，
    // 原 PrivacyRightsView 是整页、跳转即天然销毁，无此问题）。
    settingsUi.close()
    await router.push({ name: 'login' })
  }
}
// 邮件里的图片怎么显示：由版本给（只在有邮件的版本里出现）。
const mailImages = surfaceComponent(SURFACE.mailImages)
</script>

<template>
  <div class="pr" data-testid="settings-privacy">
    <component :is="mailImages" v-if="mailImages" />
    <p class="pr-intro">{{ t('privacyRights.intro') }}</p>

    <!-- 查询 -->
    <section class="pr-card">
      <div class="pr-card-h">{{ t('privacyRights.query') }}</div>
      <p class="pr-card-d">{{ t('privacyRights.queryDesc') }}</p>
      <button type="button" class="pr-btn" data-testid="pr-query" @click="showInfo = !showInfo">
        {{ showInfo ? t('privacyRights.close') : t('privacyRights.query') }}
      </button>
      <div v-if="showInfo" class="pr-info">
        <div class="pr-info-row">
          <span class="pr-info-k">{{ t('privacyRights.nickname') }}</span>
          <span class="pr-info-v">{{ user?.nickname || '—' }}</span>
        </div>
        <div class="pr-info-row">
          <span class="pr-info-k">{{ t('privacyRights.accountId') }}</span>
          <span class="pr-info-v mono">{{ user?.id || '—' }}</span>
        </div>
      </div>
    </section>

    <!-- 更正 -->
    <section class="pr-card">
      <div class="pr-card-h">{{ t('privacyRights.correct') }}</div>
      <p class="pr-card-d">{{ t('privacyRights.correctDesc') }}</p>
      <button type="button" class="pr-btn" data-testid="pr-correct" @click="showCorrect = !showCorrect">
        {{ showCorrect ? t('privacyRights.close') : t('privacyRights.correct') }}
      </button>
      <p v-if="showCorrect" class="pr-contact">
        {{ t('privacyRights.contact') }}<span class="pr-contact-ph">{{ t('privacyRights.contactPlaceholder') }}</span>
      </p>
    </section>

    <!-- 删除 -->
    <section class="pr-card">
      <div class="pr-card-h">{{ t('privacyRights.delete') }}</div>
      <p class="pr-card-d">{{ t('privacyRights.deleteDesc') }}</p>
      <button type="button" class="pr-btn" data-testid="pr-delete" @click="showDelete = !showDelete">
        {{ showDelete ? t('privacyRights.close') : t('privacyRights.delete') }}
      </button>
      <p v-if="showDelete" class="pr-contact">
        {{ t('privacyRights.contact') }}<span class="pr-contact-ph">{{ t('privacyRights.contactPlaceholder') }}</span>
      </p>
    </section>

    <!-- 注销 -->
    <section class="pr-card">
      <div class="pr-card-h">{{ t('privacyRights.cancel') }}</div>
      <p class="pr-card-d">{{ t('privacyRights.cancelDesc') }}</p>
      <button type="button" class="pr-btn danger" data-testid="pr-cancel" @click="askLogout = true">
        {{ t('privacyRights.logout') }}
      </button>
    </section>

    <ConfirmDialog
      :open="askLogout"
      danger
      :title="t('privacyRights.cancel')"
      :message="t('privacyRights.cancelDesc')"
      :confirm-label="t('privacyRights.logout')"
      :cancel-label="t('common.cancel')"
      @confirm="confirmLogout"
      @cancel="askLogout = false"
    />
  </div>
</template>

<style scoped>
.pr-intro {
  margin: 0 0 16px;
  font-size: 13px;
  line-height: 1.65;
  color: var(--ink-2);
}
.pr-card {
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 12px;
  padding: 14px 16px;
  margin-bottom: 12px;
}
.pr-card:last-of-type {
  margin-bottom: 0;
}
.pr-card-h {
  font-size: 14px;
  font-weight: 600;
  color: var(--ink);
}
.pr-card-d {
  margin: 6px 0 12px;
  font-size: 12.5px;
  line-height: 1.6;
  color: var(--ink-2);
}
.pr-btn {
  padding: 7px 16px;
  border-radius: 9px;
  border: 1px solid var(--azure);
  background: var(--azure-wash);
  color: var(--azure-strong);
  font-size: 13px;
  font-weight: 600;
  font-family: inherit;
  cursor: pointer;
}
.pr-btn:hover {
  background: var(--paper-2);
}
/* 注销=不可逆动作，警朱如实标；但语气克制、不预选、与其它按钮权重对等（设计语言 §安全红线）。 */
.pr-btn.danger {
  border-color: var(--vermilion);
  background: var(--verm-wash);
  color: var(--vermilion);
}
.pr-info {
  margin-top: 12px;
  border-top: 1px solid var(--line-2);
  padding-top: 10px;
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.pr-info-row {
  display: flex;
  gap: 10px;
  font-size: 13px;
}
.pr-info-k {
  flex: none;
  width: 76px;
  color: var(--ink-faint);
}
.pr-info-v {
  flex: 1;
  min-width: 0;
  color: var(--ink);
  word-break: break-all;
}
.mono {
  font-family: var(--mono);
  font-size: 12px;
}
.pr-contact {
  margin-top: 12px;
  font-size: 12.5px;
  color: var(--ink-2);
  line-height: 1.6;
}
.pr-contact-ph {
  color: var(--ink-faint);
}
</style>
