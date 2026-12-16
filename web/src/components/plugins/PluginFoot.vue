<script setup lang="ts">
// 表单与确认的动作栏：整页外壳挂到右侧主区底部（pluginPageFootSlot），设置页签外壳挂到设置弹框底栏（settingsFootSlot）。
// 一行只有一个主操作，靠右；左侧可放一句结果说明（.pf-msg）。取消靠标题行的「‹ 返回」，动作栏不再重复一个「取消」。
// 单独挂载（两个挂载点都没有）时就地渲染。
import { computed, inject } from 'vue'
import { settingsFootSlot } from '../settings/footActions'
import { useSettingsUiStore } from '../../stores/settingsUi'
import { pluginPageFootSlot } from './usePluginsHub'

const pageSlot = inject(pluginPageFootSlot, null)
const footSlot = inject(settingsFootSlot, null)
const target = computed(() => pageSlot?.value ?? footSlot?.value ?? null)
const ui = useSettingsUiStore()
const visible = computed(() => !target.value || !!pageSlot?.value || ui.activeTab === 'plugins')
</script>

<template>
  <Teleport v-if="visible" :to="target ?? 'body'" :disabled="!target">
    <div class="pf" :class="{ inline: !target }"><slot /></div>
  </Teleport>
</template>

<style scoped>
.pf { display: flex; align-items: center; justify-content: flex-end; gap: 10px; min-width: 0; flex: 1 1 auto; }
.pf :deep(.pf-msg) { margin-right: auto; }
.pf.inline { padding: 12px 18px; border-top: 1px solid var(--line-2); }
/* 底栏按钮外观由设置弹框兜底（.sd-foot-actions button / button.primary）；这里只补危险操作。 */
.pf :deep(button.danger) { border-color: var(--vermilion); background: var(--vermilion); color: var(--on-accent); min-width: 132px; }
.pf :deep(.pf-msg) { min-width: 0; color: var(--ink-2); font-size: 12.5px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.pf :deep(.pf-msg.bad) { color: var(--verm-ink); }
</style>
