<script setup lang="ts">
// 表单与确认的动作栏：挂到设置弹框底栏（settingsFootSlot），「关闭」照旧在最右。
// 一行只有一个主操作，靠右；左侧可放一句结果说明（.pf-msg）。取消靠标题行的返回按钮，动作栏不再重复一个「取消」。
// 单独挂载（没有挂载点）时就地渲染。
import { computed, inject } from 'vue'
import { pluginFootMode, settingsFootSlot } from '../settings/footActions'
import { useSettingsUiStore } from '../../stores/settingsUi'

const footSlot = inject(settingsFootSlot, null)
const target = computed(() => footSlot?.value ?? null)
const hubMode = inject(pluginFootMode, 'plugin')
const ui = useSettingsUiStore()
const visible = computed(() => !target.value || ui.activeTab === (hubMode === 'app' ? 'apps' : 'plugins'))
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
/* 手机上一行放不下：折成两行，仍不高过按钮，底栏高度不变。 */
@media (max-width: 680px) { .pf :deep(.pf-msg) { display: -webkit-box; -webkit-box-orient: vertical; -webkit-line-clamp: 2; line-height: 1.35; white-space: normal; } }
</style>
