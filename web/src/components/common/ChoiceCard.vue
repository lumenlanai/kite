<script setup lang="ts">
// 「选一个」能力卡片里的一张。自上而下固定五段（子网格的行）：卡头 → 原因 → 费用 → 要点 × n → 卡底按钮，
// 所以并排时每张卡的第 i 条要点同高、按钮贴底对齐（行高由 ChoiceCards 的网格统一）。
import { computed } from 'vue'
import { t } from '../../i18n'
import type { ChoiceMode, ChoiceOption } from './choiceCards'

const props = defineProps<{ option: ChoiceOption; mode: ChoiceMode }>()
const emit = defineEmits<{ pick: [id: string] }>()

const isSelect = computed(() => props.mode === 'select')
// 遮罩地址必须带引号：Vite 会把小 SVG 内联成 data URI。
const artStyle = computed(() => (props.option.art ? { '--cc-scene': `url("${props.option.art.src}")`, '--cc-glyph': `url("${props.option.art.mark}")` } : undefined))
const label = computed(() => (isSelect.value && props.option.selected ? t('choice.selected') : props.option.cta))
function onPick() {
  if (props.option.disabled) return
  emit('pick', props.option.id)
}
</script>

<template>
  <article
    class="cc-card" :class="{ emphasized: option.emphasized || (isSelect && option.selected), selected: option.selected, disabled: option.disabled, art: !!option.art }"
    :style="artStyle" :data-tone="option.art?.tone"
    :data-card="option.id" :data-emphasized="option.emphasized || undefined" :data-selected="option.selected || undefined" :data-disabled="option.disabled || undefined" data-testid="choice-card"
  >
    <i v-if="option.art" class="cc-art" data-testid="choice-art" :data-tone="option.art.tone" aria-hidden="true"></i>
    <header class="cc-head">
      <i v-if="option.art" class="cc-glyph" data-testid="choice-mark" :data-tone="option.art.tone" aria-hidden="true"></i>
      <h3 class="cc-name">{{ option.name }}</h3>
      <span v-if="option.badge" class="cc-badge">{{ option.badge }}</span>
    </header>
    <p class="cc-reason" data-testid="choice-reason">{{ option.reason }}</p>
    <div class="cc-fee" data-testid="choice-fee">
      <b v-if="option.fee">{{ option.fee }}</b>
      <small v-if="option.feeSub">{{ option.feeSub }}</small>
    </div>
    <p v-for="row in option.rows" :key="row.key" class="cc-row" :data-row="row.key" :data-mark="row.mark" data-testid="choice-row">
      <i v-if="row.mark !== 'none'" class="cc-mark" :data-mark="row.mark" role="img" :aria-label="row.mark === 'yes' ? t('dev.cap.yes') : t('dev.cap.no')"></i>
      <span class="cc-text"><span class="cc-label">{{ row.label }}</span><span v-if="row.note" class="cc-note">{{ row.note }}</span></span>
    </p>
    <footer class="cc-foot">
      <button
        type="button" class="cc-btn" :disabled="option.disabled" :role="isSelect ? 'radio' : undefined" :aria-checked="isSelect ? !!option.selected : undefined"
        data-testid="choice-cta" @click="onPick"
      >
        <i v-if="isSelect && option.selected" class="cc-tick" aria-hidden="true"></i>{{ label }}
      </button>
    </footer>
  </article>
</template>

<style scoped>
.cc-card {
  position: relative; min-width: 0; padding: 14px 16px 16px; border: 1px solid var(--line); border-radius: 14px; background: var(--paper-2); color: var(--ink);
}
.cc-card.emphasized { border-color: var(--choice-accent-border); background: var(--choice-accent-bg); box-shadow: inset 0 0 0 1px var(--choice-accent-border); }
.cc-head { display: flex; align-items: center; gap: 8px; min-width: 0; padding-bottom: 6px; }
.cc-name { margin: 0; font-size: 15px; font-weight: 600; overflow-wrap: anywhere; }
.cc-badge { flex: none; padding: 0 7px; border-radius: 999px; font-size: 11px; line-height: 18px; background: var(--azure-wash); color: var(--azure-ink); }
.cc-reason { margin: 0; font-size: 12.5px; line-height: 1.55; color: var(--ink-faint); }
.cc-reason:not(:empty) { padding-top: 6px; }
.cc-fee { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
.cc-fee:not(:empty) { padding: 8px 0 4px; }
.cc-fee b { font-size: 13px; font-weight: 600; color: var(--ink); }
.cc-fee small { font-size: 12px; line-height: 1.5; color: var(--ink-faint); }
.cc-row { display: flex; align-items: flex-start; gap: 8px; min-width: 0; margin: 0; padding: 6px 0; font-size: 13px; line-height: 1.5; }
.cc-mark { flex: none; width: 16px; height: 16px; margin-top: 2px; background-color: var(--cap-no); -webkit-mask: url(/icons/cap-no.svg) center/contain no-repeat; mask: url(/icons/cap-no.svg) center/contain no-repeat; }
.cc-mark[data-mark='yes'] { background-color: var(--cap-yes); -webkit-mask-image: url(/icons/cap-yes.svg); mask-image: url(/icons/cap-yes.svg); }
.cc-text { min-width: 0; overflow-wrap: anywhere; }
.cc-label { color: var(--ink); }
.cc-row[data-mark='no'] .cc-label { color: var(--ink-2); }
.cc-note { margin-left: 8px; font-size: 12px; color: var(--ink-faint); }
.cc-foot { display: flex; align-items: flex-end; padding-top: 12px; }
.cc-btn {
  display: inline-flex; align-items: center; justify-content: center; gap: 6px; width: 100%; min-height: 40px; padding: 8px 12px; border: 1px solid var(--line); border-radius: 9px;
  background: var(--paper-2); color: var(--ink-2); font: inherit; font-size: 13px; cursor: pointer;
}
.cc-btn:hover:not(:disabled) { border-color: var(--azure); color: var(--azure-ink); }
.cc-btn:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.cc-card.emphasized .cc-btn { background: var(--choice-btn-bg); border-color: var(--choice-btn-border); color: var(--choice-btn-ink); font-weight: 600; }
.cc-card.emphasized .cc-btn:hover:not(:disabled) { color: var(--choice-btn-ink); }
/* 场景条：卡顶 68px 色带 + 线描（左右内缩 12、高 60）；卡名前 18px 标志。颜色按配色名取 kite.css 的设备色。 */
.cc-card[data-tone='computer'] { --cc-ink: var(--dk-computer-ink); --cc-wash: var(--dk-computer-wash); }
.cc-card[data-tone='cloud_host'] { --cc-ink: var(--dk-host-ink); --cc-wash: var(--dk-host-wash); }
.cc-card[data-tone='cloud_server'] { --cc-ink: var(--dk-server-ink); --cc-wash: var(--dk-server-wash); }
.cc-card[data-tone='container'] { --cc-ink: var(--dk-ctr-ink); --cc-wash: var(--dk-ctr-wash); }
.cc-card.art { overflow: hidden; padding-top: 82px; }
.cc-art {
  position: absolute; inset: 0 0 auto 0; height: 68px; pointer-events: none; background: var(--cc-wash);
  border-bottom: 1px solid color-mix(in srgb, var(--cc-ink) 14%, transparent);
}
.cc-art::after {
  content: ''; position: absolute; inset: 4px 12px auto 12px; height: 60px; background-color: var(--cc-ink);
  -webkit-mask: var(--cc-scene) center / contain no-repeat; mask: var(--cc-scene) center / contain no-repeat;
}
.cc-card.art .cc-head { gap: 7px; }
.cc-glyph {
  flex: none; width: 18px; height: 18px; background-color: var(--cc-ink);
  -webkit-mask: var(--cc-glyph) center / contain no-repeat; mask: var(--cc-glyph) center / contain no-repeat;
}
.cc-tick { width: 14px; height: 14px; background-color: currentColor; -webkit-mask: url(/icons/cap-yes.svg) center/contain no-repeat; mask: url(/icons/cap-yes.svg) center/contain no-repeat; }
.cc-card.disabled, .cc-card.disabled .cc-name, .cc-card.disabled .cc-label, .cc-card.disabled .cc-fee b { color: var(--ink-faint); }
.cc-card.disabled .cc-btn { color: var(--ink-faint); cursor: not-allowed; background: var(--paper-3); }
</style>
