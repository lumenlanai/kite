<script setup lang="ts">
// 控制台与创作台共享的账号头像菜单。
// 从 Topbar.vue 原样抽出（真实头像 / 首字占位、已登录为、个人主页、会员中心、运营操作、联系我们、退出登录），
// 两边同一个样子、同一组条目、同一个位置（顶栏最右）。偏好类的东西（语言、外观）不在这里：
// 控制台在顶栏语言胶囊与设置弹框，创作台在「管理 · 语言与外观」。
import { computed, ref } from 'vue'
import { storeToRefs } from 'pinia'
import { useRouter } from 'vue-router'
import { toastError } from '../composables/useToast'
import { useAuthStore } from '../stores/auth'
import { opsDeskHook, useUsageGate } from '@lumenlanai/kite-web/hooks'
import { t, type MessageKey } from '../i18n'
import { authLinks } from '@lumenlanai/kite-web/auth'
import { SURFACE, surfaceCopy, userMenuVisible } from '@lumenlanai/kite-web/surface'
import AnchoredPopover from './AnchoredPopover.vue'
import ContactDialog from './ContactDialog.vue'

const auth = useAuthStore()
const usage = useUsageGate()
// 账号运营的确认入口：版本给，没有就不出现。
const opsDesk = opsDeskHook()
const router = useRouter()
const { user } = storeToRefs(auth)
const opsEligible = computed(() => opsDesk?.eligible() ?? false)

const shown = user
const userLabel = computed(() => shown.value?.nickname?.trim() || shown.value?.id || '')
const userInitial = computed(() => (userLabel.value ? userLabel.value.slice(0, 1).toUpperCase() : '·'))
// 真实头像：有 avatarUrl 且没裂图就显图，否则回落首字。
const avatarBroken = ref(false)
const showAvatarImg = computed(() => !!shown.value?.avatarUrl && !avatarBroken.value)

const open = ref(false)
const btn = ref<HTMLElement | null>(null)
const loggingOut = ref(false)
const contactOpen = ref(false)

// 会员中心只在有版本提供用量闸时出现（个人版没有会员，点了也打不开任何东西）。
const showItem = userMenuVisible
// 「个人主页」：插件可以换成站内一页与自己的叫法（团队版没有账号服务的个人主页：「我的账号」是站内一页）。
const profileEntry = surfaceCopy(SURFACE.profileEntry, '*')

function goProfile() {
  open.value = false
  if (profileEntry?.open) {
    profileEntry.open()
    return
  }
  if (profileEntry?.action) {
    void router.push(profileEntry.action)
    return
  }
  window.open(authLinks().profile, '_blank', 'noopener,noreferrer')
}
function openAccountEntry() {
  open.value = false
  usage.resolveBlock?.()
}
function goAdminOps() {
  open.value = false
  opsDesk?.openControl()
}
function openContact() {
  open.value = false
  contactOpen.value = true
}
async function onLogout() {
  if (loggingOut.value) return
  loggingOut.value = true
  open.value = false
  try {
    await auth.logout()
  } catch {
    open.value = true
    toastError(t('devices.error'))
    return
  } finally {
    loggingOut.value = false
  }
  await router.push('/login')
}
defineExpose({ close: () => (open.value = false) })
</script>

<template>
  <div v-if="shown" class="um">
    <button ref="btn" type="button" class="avatar-btn" :aria-label="t('topbar.user.menu')" :title="userLabel" data-testid="user-menu" @click="open = !open">
      <img v-if="showAvatarImg" class="avatar-img" :src="shown.avatarUrl" :alt="userLabel" referrerpolicy="no-referrer" @error="avatarBroken = true" />
      <span v-else class="avatar">{{ userInitial }}</span>
    </button>
    <AnchoredPopover :open="open" :anchor="btn" placement="bottom-end" :gap="4" role="menu" @close="open = false">
      <div class="menu user-menu" data-testid="user-menu-list">
        <div class="user-id">
          <span class="user-id-label">{{ t('topbar.user.signedInAs') }}</span>
          <span class="user-id-name" :title="userLabel">{{ userLabel }}</span>
        </div>
        <button type="button" class="menu-item" data-testid="profile-menu-entry" @click="goProfile">{{ profileEntry ? t(profileEntry.key as MessageKey) : t('topbar.user.profile') }}</button>
        <button v-if="usage.menuEntry" type="button" class="menu-item" :data-testid="usage.menuEntry.testId" @click="openAccountEntry">{{ usage.menuEntry.label }}</button>
        <button v-if="opsEligible && showItem('ops')" type="button" class="menu-item" data-testid="admin-ops-menu-entry" @click="goAdminOps">{{ t('adminOps.menu') }}</button>
        <button v-if="showItem('contact')" type="button" class="menu-item" data-testid="contact-menu-entry" @click="openContact">{{ t('contact.entry') }}</button>
        <button type="button" class="menu-item logout" :disabled="loggingOut" @click="onLogout">{{ t('topbar.user.logout') }}</button>
      </div>
    </AnchoredPopover>
    <ContactDialog v-if="contactOpen" @close="contactOpen = false" />
  </div>
</template>

<style scoped>
.um { position: relative; display: inline-flex; }
.menu { min-width: 128px; }
.menu-item { display: block; width: 100%; text-align: left; font-size: 13px; color: var(--ink-2); background: none; border: none; border-radius: 6px; padding: 7px 10px; cursor: pointer; font-family: inherit; }
.menu-item:hover { background: var(--paper-3); }
.avatar-btn { display: inline-flex; align-items: center; justify-content: center; padding: 0; border: none; background: none; cursor: pointer; border-radius: 50%; }
.avatar { display: inline-flex; align-items: center; justify-content: center; width: 28px; height: 28px; border-radius: 50%; font-size: 12px; font-weight: 600; color: var(--on-accent); background: var(--avatar-bg); line-height: 1; }
.avatar-btn:hover .avatar { filter: brightness(1.08); }
.avatar-img { display: block; width: 28px; height: 28px; border-radius: 50%; object-fit: cover; }
.avatar-btn:hover .avatar-img { filter: brightness(1.05); }
.user-menu { min-width: 168px; }
.user-id { display: flex; flex-direction: column; gap: 2px; padding: 7px 10px 9px; border-bottom: 1px solid var(--line); margin-bottom: 4px; }
.user-id-label { font-size: 11px; color: var(--ink-faint); }
.user-id-name { font-size: 13px; color: var(--ink-2); font-weight: 600; max-width: 200px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.menu-item.logout { color: var(--vermilion); }
.menu-item.logout:hover { background: rgba(192, 57, 43, 0.08); }
.menu-item.logout:disabled { opacity: 0.55; cursor: default; }
</style>
