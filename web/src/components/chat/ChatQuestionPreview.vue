<script setup lang="ts">
// 提问卡里一个选项的预览（等宽原文，不渲染 markdown、不用 v-html）。
// peek：未选中，只露前 3 行（两个方向都不滚，更长的底部渐隐），点它等于点这一项，读屏当装饰略过；
// full：选中（或卡只读时），最多露 16 行，更长折叠并给「展开全部（共 N 行）」，横向在块内滚动。
import { computed, ref, watch } from 'vue'
import { interpolate, locale } from '../../i18n'
import { chatAskMessages } from '../../i18n/chatAsk'

const props = defineProps<{ text: string; mode: 'peek' | 'full'; label: string; id: string }>()
const emit = defineEmits<{ pick: [e: MouseEvent] }>()
const w = computed(() => chatAskMessages[locale.value])
const lines = computed(() => props.text.split('\n').length)
const expanded = ref(false)
// 换选了别的项，这一项自动折回。
watch(() => props.mode, (m) => { if (m === 'peek') expanded.value = false })
const peek = computed(() => props.mode === 'peek')
const more = computed(() => lines.value > (peek.value ? 3 : 16) && !(!peek.value && expanded.value))
</script>

<template>
  <div class="cqc-pv" :class="[peek ? 'peek' : expanded ? 'open' : 'fold', { more }]" data-testid="chat-question-preview" :data-mode="peek ? 'peek' : 'full'">
    <pre
      :id="id"
      class="cqc-pv-pre"
      :aria-hidden="peek ? 'true' : undefined"
      :tabindex="peek ? undefined : 0"
      :role="peek ? undefined : 'region'"
      :aria-label="peek ? undefined : interpolate(w.askPreviewLabel, { label })"
      @click="peek && emit('pick', $event)"
    >{{ text }}</pre>
    <button v-if="!peek && lines > 16" type="button" class="cqc-pv-more" :aria-expanded="expanded" :aria-controls="id" data-testid="chat-question-preview-more" @click="expanded = !expanded">
      {{ expanded ? w.askPreviewLess : interpolate(w.askPreviewMore, { n: lines }) }}
    </button>
  </div>
</template>

<style scoped>
.cqc-pv { position: relative; min-width: 0; border-top: 1px solid var(--line-2); background: var(--paper-3); }
.cqc-pv-pre {
  box-sizing: border-box; display: block; margin: 0; min-width: 0; max-width: 100%; padding: 8px 12px 8px 34px;
  font-family: var(--mono); font-size: 12px; line-height: 18px; color: var(--cmd-ink); white-space: pre; tab-size: 4;
  overflow-x: auto; overflow-y: hidden; overscroll-behavior-x: contain; scrollbar-width: thin;
}
.cqc-pv-pre:focus-visible { outline: 2px solid var(--azure-ghost); outline-offset: -2px; }
.cqc-pv.peek .cqc-pv-pre { max-height: calc(3 * 18px + 16px); overflow: hidden; cursor: pointer; }
.cqc-pv.peek.more .cqc-pv-pre, .cqc-pv.fold.more .cqc-pv-pre { -webkit-mask-image: linear-gradient(to bottom, #000 calc(100% - 22px), transparent); mask-image: linear-gradient(to bottom, #000 calc(100% - 22px), transparent); }
.cqc-pv.fold .cqc-pv-pre { max-height: calc(16 * 18px + 16px); }
.cqc-pv-more { display: flex; align-items: center; min-height: 28px; margin: 0; padding: 0 12px 4px 34px; border: 0; background: none; font: inherit; font-size: 12px; color: var(--azure-ink); cursor: pointer; }
.cqc-pv-more:focus-visible { outline: 2px solid var(--azure-ghost); outline-offset: -2px; }
</style>
