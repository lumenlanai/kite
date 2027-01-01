<script setup lang="ts">
// 标题、来源由应用页按卡的种类写好传进来；决定还没到时没有标题，只写来自哪个应用。
// 应用发起需要确认的操作时，宿主在应用区上方画这张确认卡（浮层，盖在应用区之上，应用拿不到卡上的按钮）。
// 卡本身就是「等你决定」里的那张运维卡（DecisionCard），外框加来源行与「稍后」；
// 卡上的按钮真正画出来（决定到了）500ms 后才能点（应用不能借「用户正要点那个位置」的时机发调用）；决定还没到时的「正在打开」不算。出现与消失不改变顶栏与应用区的位置、大小。
import { onBeforeUnmount, ref, watch } from 'vue'
import { t } from '../i18n'
import DecisionCard from '../components/agentloop/DecisionCard.vue'
import type { DecisionView } from '../wire/events'

const props = withDefaults(defineProps<{ decision: DecisionView | null; title: string; from: string; irreversible: boolean; armMs?: number }>(), { armMs: 500 })
const emit = defineEmits<{ later: [] }>()

const armed = ref(false)
let timer: ReturnType<typeof setTimeout> | undefined
// 决定出现才开始计时；没有决定、或换成另一张，就重新计。
watch(() => props.decision?.id, (id) => {
  clearTimeout(timer)
  armed.value = false
  if (id) timer = setTimeout(() => { armed.value = true }, props.armMs)
}, { immediate: true })
onBeforeUnmount(() => clearTimeout(timer))
// 还没到时间：卡里的按钮点了无效（在捕获阶段拦掉）。
function guard(e: Event) {
  if (armed.value) return
  e.stopPropagation()
  e.preventDefault()
}
function onKey(e: KeyboardEvent) {
  if (e.key === 'Escape') { e.stopPropagation(); emit('later') }
}
</script>

<template>
  <div class="ac-veil" data-testid="app-confirm" @click.self="emit('later')" @keydown="onKey">
    <div class="ac-card" role="alertdialog" aria-modal="true" :aria-label="title || t('apps.loading')" :data-armed="armed">
      <p v-if="title" class="ac-title" data-testid="app-confirm-title">{{ title }}</p>
      <div class="ac-body" @click.capture="guard">
        <DecisionCard v-if="decision" :decision="decision" hide-question />
        <p v-else class="ac-wait" role="status">{{ t('apps.loading') }}</p>
      </div>
      <p class="ac-from" data-testid="app-confirm-from">{{ from }}<template v-if="irreversible"> · {{ t('apps.confirm.irrev') }}</template></p>
      <div class="ac-acts">
        <button type="button" class="ac-later" data-testid="app-confirm-later" @click="emit('later')">{{ t('apps.confirm.later') }}</button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.ac-veil { position: absolute; inset: 0; z-index: 5; display: flex; justify-content: center; align-items: flex-start; padding-top: 16px; background: rgba(var(--mask-rgb), .28); }
.ac-card { box-sizing: border-box; width: min(440px, 92%); max-height: calc(100% - 32px); overflow-y: auto; padding: 14px 14px 12px; border: 1px solid var(--line); border-radius: 14px; background: var(--paper-2); box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .45); }
.ac-title { margin: 0 4px 8px; color: var(--ink); font-size: 15px; font-weight: 600; line-height: 1.45; }
.ac-wait { margin: 0; padding: 16px 4px; color: var(--ink-faint); font-size: 13px; text-align: center; }
.ac-from { margin: 8px 4px 0; color: var(--ink-faint); font-size: 12px; line-height: 1.6; }
.ac-acts { display: flex; margin-top: 8px; }
.ac-later { padding: 6px 4px; border: 0; background: none; color: var(--azure-ink); font: inherit; font-size: 12.5px; cursor: pointer; }
</style>
