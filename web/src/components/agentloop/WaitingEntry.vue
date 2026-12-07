<script setup lang="ts">
// 「等你决定 · N」的行内小入口：行动页分路行里用，只数这一路在等你答复的几张卡，点开在当前页打开「等你决定」并落到第一张。
// 「等你决定」的常驻入口在顶栏，本组件只用于行内入口。
import { computed } from 'vue'
import { useRouteDialogsStore } from '../../stores/routeDialogs'
import { t } from '../../i18n'

const props = defineProps<{ decisions: string[] }>()
const dialogs = useRouteDialogsStore()
const count = computed(() => props.decisions.length)
const label = computed(() => (count.value === 1 ? t('inbox.countLabel.one') : t('inbox.countLabel', { n: count.value })))
function open() {
  dialogs.open('waiting', { decision: props.decisions[0] })
}
</script>

<template>
  <button
    v-if="count > 0"
    type="button"
    class="we"
    data-testid="waiting-entry"
    aria-haspopup="dialog"
    :aria-label="label"
    :title="label"
    @click="open"
  >
    <span class="we-dot" aria-hidden="true"></span>
    <span class="we-label">{{ t('decision.queue.title') }}</span>
    <span class="we-count" data-testid="waiting-entry-count">{{ count > 99 ? '99+' : count }}</span>
  </button>
</template>

<style scoped>
.we {
  display: inline-flex;
  max-width: 100%;
  font: inherit;
  text-align: left;
  align-items: center;
  gap: 6px;
  min-width: 0;
  padding: 2px 4px 2px 8px;
  color: var(--gold-ink);
  background: var(--gold-wash);
  border: 1px solid var(--gold-line);
  border-radius: 999px;
  cursor: pointer;
}
.we:hover {
  border-color: var(--gold);
}
.we-dot {
  flex: none;
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: var(--gold);
}
.we-label {
  flex: 1 1 auto;
  min-width: 0;
  font-size: 12px;
  font-weight: 600;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.we-count {
  flex: none;
  min-width: 16px;
  height: 16px;
  padding: 0 5px;
  box-sizing: border-box;
  border-radius: 999px;
  background: var(--gold);
  color: var(--on-accent);
  font-size: 10.5px;
  font-weight: 700;
  line-height: 16px;
  text-align: center;
  font-variant-numeric: tabular-nums;
}
</style>
