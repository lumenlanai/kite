<script setup lang="ts">
// 设置·关于：控制台版本号 + 帮助/联系入口。
// 版本号承自头像下拉菜单底部小字（Topbar 原 .user-version）——收编后头像菜单只留身份/外链/登出。
import { ref } from 'vue'
import { useRouter } from 'vue-router'
import { useSettingsUiStore } from '../../stores/settingsUi'
import ContactDialog from '../ContactDialog.vue'
import { t } from '../../i18n'

const router = useRouter()
const settingsUi = useSettingsUiStore()
const appVersion = __APP_VERSION__
const contactOpen = ref(false)

// 帮助中心是整页路由（/help）——跳转即离开当前页，故须先关设置弹框，否则回来时它还浮着。
// 按地址跳：帮助页由公网插件登记，团队版没有这个名字，地址会落到收起页面的落点。
function goHelp() {
  settingsUi.close()
  void router.push('/help')
}
</script>

<template>
  <div class="sab" data-testid="settings-about">
    <div class="sab-row">
      <span class="sab-k">{{ t('topbar.user.consoleVersion') }}</span>
      <span class="sab-v mono tnum" data-testid="console-version">{{ appVersion }}</span>
    </div>
    <div class="sab-acts">
      <button type="button" class="sab-btn" data-testid="about-help" @click="goHelp">
        {{ t('help.menu.center') }}
      </button>
      <button type="button" class="sab-btn" data-testid="about-contact" @click="contactOpen = true">
        {{ t('contact.entry') }}
      </button>
    </div>

    <ContactDialog v-if="contactOpen" @close="contactOpen = false" />
  </div>
</template>

<style scoped>
.sab-row {
  display: flex;
  align-items: baseline;
  gap: 12px;
  padding: 12px 14px;
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 10px;
}
.sab-k {
  font-size: 13px;
  color: var(--ink-2);
}
.sab-v {
  font-size: 12.5px;
  color: var(--ink);
}
.mono {
  font-family: var(--mono);
}
.sab-acts {
  display: flex;
  gap: 8px;
  margin-top: 14px;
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
