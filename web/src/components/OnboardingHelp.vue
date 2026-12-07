<script setup lang="ts">
import { ref } from 'vue'
import { useRouter } from 'vue-router'
import { useOnboardingStore } from '../stores/onboarding'
import { t } from '../i18n'
import AnchoredPopover from './AnchoredPopover.vue'
import { topbarEntryVisible } from '@lumenlanai/kite-web/surface'

// OnboardingHelp 是顶栏的帮助入口。
// 点「?」弹小下拉，统一承载两项：「帮助中心」（跳 /help 独立页：产品介绍 / 常见问题 / 故障排查）
// 与「看上手教程」（重播全屏分步交互教程）。菜单由 AnchoredPopover 承载（点外面 / Esc 即收）。
const ob = useOnboardingStore()
const router = useRouter()
const open = ref(false)
const btn = ref<HTMLElement | null>(null)

function toggle() {
  open.value = !open.value
}
function close() {
  open.value = false
}
function goHelp() {
  close()
  void router.push('/help')
}
function watchTour() {
  close()
  ob.openTutorial()
}
</script>

<template>
  <div class="pill-wrap">
    <button
      ref="btn"
      type="button"
      class="pill icon-pill"
      :title="t('help.tip')"
      :aria-label="t('help.tip')"
      aria-haspopup="menu"
      :aria-expanded="open"
      data-testid="onboarding-help"
      @click="toggle"
    >
      <svg viewBox="0 0 24 24" width="17" height="17" fill="none" stroke="currentColor" stroke-width="2">
        <circle cx="12" cy="12" r="9" />
        <path d="M9.5 9a2.5 2.5 0 1 1 3.2 2.4c-.8.3-1.2.9-1.2 1.7v.4" stroke-linecap="round" />
        <circle cx="11.5" cy="16.6" r="0.6" fill="currentColor" stroke="none" />
      </svg>
    </button>
    <AnchoredPopover :open="open" :anchor="btn" placement="bottom-end" :gap="4" role="menu" @close="close">
      <div class="menu">
        <button v-if="topbarEntryVisible('helpCenter')" type="button" class="menu-item" role="menuitem" data-testid="help-center-link" @click="goHelp">
          {{ t('help.menu.center') }}
        </button>
        <button type="button" class="menu-item" role="menuitem" data-testid="help-watch-tour" @click="watchTour">
          {{ t('onboard.help.watch') }}
        </button>
      </div>
    </AnchoredPopover>
  </div>
</template>

<style scoped>
.pill-wrap {
  position: relative;
}
.pill {
  font-size: 13px;
  color: var(--ink-2);
  padding: 6px 11px;
  border-radius: 7px;
  cursor: pointer;
  background: none;
  border: none;
  font-family: inherit;
}
.pill:hover {
  background: var(--paper-3);
}
.pill.icon-pill {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  line-height: 1;
  padding: 7px 8px;
  color: var(--ink-faint);
}
.pill.icon-pill:hover {
  color: var(--ink-2);
}
.menu {
  min-width: 140px;
}
.menu-item {
  display: block;
  width: 100%;
  text-align: left;
  font-size: 13px;
  color: var(--ink-2);
  background: none;
  border: none;
  border-radius: 6px;
  padding: 7px 10px;
  cursor: pointer;
  font-family: inherit;
}
.menu-item:hover {
  background: var(--paper-3);
}
</style>
