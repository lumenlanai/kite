<script setup lang="ts">
// 设置·关于：产品版本、所基于的开源核心版本 + 帮助/联系入口。
// 版本号承自头像下拉菜单底部小字（Topbar 原 .user-version）——收编后头像菜单只留身份/外链/登出。
import { ref } from 'vue'
import { useRouter } from 'vue-router'
import { useSettingsUiStore } from '../../stores/settingsUi'
import ContactDialog from '../ContactDialog.vue'
import { t } from '../../i18n'
import { coreRelease } from '../../util/coreRelease'
import { SURFACE, routeVisible, surfaceComponent, userMenuVisible } from '@lumenlanai/kite-web/surface'

const router = useRouter()
const settingsUi = useSettingsUiStore()
const appVersion = __APP_VERSION__
const core = coreRelease()
const contactOpen = ref(false)
const showHelp = routeVisible('/help')
const showContact = userMenuVisible('contact')
// 运营开关由版本给组件，没有就不出现。
const SettingsOpsSwitch = surfaceComponent(SURFACE.opsSwitch)

// 帮助中心是整页路由（/help）——跳转即离开当前页，故须先关设置弹框，否则回来时它还浮着。
// 按地址跳：帮助页由公网插件登记，核心里没有这个名字。
function goHelp() {
  settingsUi.close()
  void router.push('/help')
}
</script>

<template>
  <div class="sab" data-testid="settings-about">
    <div class="sab-row">
      <span class="sab-main" data-testid="console-version">{{ t('settings.about.product') }} <span class="mono tnum">{{ appVersion }}</span></span>
      <span v-if="core" class="sab-core" data-testid="core-version">{{ t('settings.about.core') }} <a class="mono tnum" :href="core.url" target="_blank" rel="noopener noreferrer">{{ core.version }}</a></span>
    </div>
    <div v-if="showHelp || showContact" class="sab-acts">
      <button v-if="showHelp" type="button" class="sab-btn" data-testid="about-help" @click="goHelp">
        {{ t('help.menu.center') }}
      </button>
      <button v-if="showContact" type="button" class="sab-btn" data-testid="about-contact" @click="contactOpen = true">
        {{ t('contact.entry') }}
      </button>
    </div>

    <ContactDialog v-if="contactOpen" @close="contactOpen = false" />
    <component :is="SettingsOpsSwitch" v-if="SettingsOpsSwitch" />
  </div>
</template>

<style scoped>
.sab { display: grid; gap: 14px; min-width: 0; }
.sab-row {
  display: flex;
  flex-direction: column;
  gap: 4px;
  padding: 12px 14px;
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 10px;
}
.sab-main { font-size: 13.5px; color: var(--ink); }
.sab-core { font-size: 12.5px; color: var(--ink-2); }
.sab-core a { color: var(--azure-ink); text-decoration: none; }
.sab-core a:hover { text-decoration: underline; }
.sab-core a:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; border-radius: 3px; }
.mono {
  font-family: var(--mono);
}
.sab-acts {
  display: flex;
  gap: 8px;
}
.sab-btn {
  font: inherit;
  font-size: 13px;
  padding: 7px 14px;
  border-radius: 8px;
  background: none;
  border: 1px solid var(--line);
  color: var(--ink-2);
  cursor: pointer;
}
.sab-btn:hover {
  border-color: var(--azure-soft);
  color: var(--azure);
}
</style>
