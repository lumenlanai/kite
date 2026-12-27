<script setup lang="ts">
// 手机上带着「等你决定」来的那一屏：弹框开着时背后是空白底；弹框关掉后说还有没有别的事，可以接着办。
import { computed } from 'vue'
import { t } from '../../i18n'
import { useInboxCount } from '../../composables/useWaitingCount'
import { useDecisionsStore } from '../../stores/decisions'
import { useRouteDialogsStore } from '../../stores/routeDialogs'

const decisions = useDecisionsStore()
const dialogs = useRouteDialogsStore()
const count = useInboxCount()
const failed = computed(() => decisions.loadFailed && !count.value)
const text = computed(() => {
  if (failed.value) return t('decision.queue.loadFailed')
  if (count.value) return t('waiting.rest.more', { n: count.value })
  return decisions.loaded ? t('waiting.rest.none') : ''
})
function resume() {
  if (failed.value) void decisions.load()
  dialogs.open('waiting')
}
</script>

<template>
  <main class="wo" data-testid="waiting-only">
    <template v-if="dialogs.active !== 'waiting' && text">
      <p class="wo-text" role="status" data-testid="waiting-rest">{{ text }}</p>
      <button v-if="failed || count" type="button" class="wo-go" data-testid="waiting-continue" @click="resume">
        {{ failed ? t('decision.queue.retry') : t('waiting.rest.continue') }}
      </button>
    </template>
  </main>
</template>

<style scoped>
.wo { min-height: 100dvh; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 16px; padding: 24px; box-sizing: border-box; background: var(--paper); }
.wo-text { margin: 0; font-size: 15px; color: var(--ink-2); text-align: center; text-wrap: balance; }
.wo-go { min-height: 44px; padding: 0 24px; border: 1px solid var(--btn-primary-line); border-radius: 10px; background: var(--btn-primary-bg); color: var(--btn-primary-ink); font: inherit; font-weight: 600; cursor: pointer; }
</style>
