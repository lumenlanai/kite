<script setup lang="ts">
// 送达提示条（同一个组件，两处挂载：轻松模式输入框上方、极客模式终端上方）：
// 「有 1 条消息等你发出或清空输入框后送达 · 查看 · 取消」。
// 取消只是提交取消请求，最终以消息的状态为准；已经开始送达的取消不了，按钮置灰并说明。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { useDeliveriesStore } from '../../stores/deliveries'
import { locale } from '../../i18n'
import { convMessages } from '../../i18n/conv'
import { canCancel, deliveryUi, isQueued, type DeliveryRecord } from '../../util/deliveryModel'

const props = defineProps<{ sessionId: string }>()
const store = useDeliveriesStore()
const words = computed(() => convMessages[locale.value])

let release: (() => void) | null = null
watch(
  () => props.sessionId,
  (id) => {
    release?.()
    release = id ? store.track(id) : null
  },
  { immediate: true },
)
onBeforeUnmount(() => release?.())

const rows = computed(() => store.waiting(props.sessionId))
const queued = computed(() => rows.value.filter(isQueued))
const locked = computed(() => rows.value.filter((d) => d.cancelLocked))
const open = ref(false)
watch(rows, (r) => {
  if (!r.length) open.value = false
})

const headline = computed(() => {
  if (!queued.value.length) return words.value.noticeCancelLocked
  const n = queued.value.length
  const w = words.value
  const has = (ui: string) => queued.value.some((d) => deliveryUi(d) === ui)
  // 多种等法并存时，先说用户自己能解开的那一种。
  const one = n === 1
  const text = has('queued_draft')
    ? (one ? w.noticeDraft : w.noticeDraftMany)
    : has('queued_answer')
      ? (one ? w.noticeAnswer : w.noticeAnswerMany)
      : has('queued_terminal')
        ? (one ? w.noticeTerminal : w.noticeTerminalMany)
        : one ? w.noticeBusy : w.noticeBusyMany
  return text.replace('{n}', String(n))
})

const cancelable = computed(() => queued.value.filter(canCancel))
const pending = computed(() => queued.value.some((d) => d.cancelRequested))
const denied = computed(() => queued.value.some((d) => d.cancelDenied))

function cancelAll() {
  for (const d of cancelable.value) void store.cancel(props.sessionId, d.deliveryId)
}
function cancelOne(d: DeliveryRecord) {
  void store.cancel(props.sessionId, d.deliveryId)
}
function preview(text: string): string {
  const one = text.replace(/\s+/g, ' ').trim()
  return one.length > 80 ? `${one.slice(0, 80)}…` : one
}
</script>

<template>
  <div v-if="rows.length" class="dn" role="status" :aria-label="words.noticeAria" data-testid="delivery-notice">
    <div class="dn-bar">
      <i class="dn-dot" aria-hidden="true"></i>
      <span class="dn-text" data-testid="delivery-notice-text">{{ headline }}</span>
      <span class="dn-acts">
        <button v-if="queued.length" type="button" class="dn-btn" :aria-expanded="open" data-testid="delivery-notice-view" @click="open = !open">
          {{ open ? words.noticeHide : words.noticeView }}
        </button>
        <!-- 已经开始写入的取消不了：按钮留着但置灰，原因写在左边那句话里。 -->
        <button
          type="button"
          class="dn-btn"
          :disabled="!cancelable.length"
          data-testid="delivery-notice-cancel"
          @click="cancelAll"
        >{{ pending && !cancelable.length ? words.noticeCancelling : words.noticeCancel }}</button>
      </span>
    </div>
    <p v-if="pending" class="dn-sub" data-testid="delivery-notice-pending">{{ words.noticeCancelPending }}</p>
    <p v-else-if="denied" class="dn-sub warn" data-testid="delivery-notice-denied">{{ words.noticeCancelFailed }}</p>
    <p v-if="locked.length && queued.length" class="dn-sub" data-testid="delivery-notice-locked">{{ words.noticeCancelLocked }}</p>
    <ul v-if="open && queued.length" class="dn-list" data-testid="delivery-notice-list">
      <li v-for="d in queued" :key="d.deliveryId">
        <span class="dn-msg">{{ preview(d.text) }}</span>
        <button type="button" class="dn-btn" :disabled="!canCancel(d)" data-testid="delivery-notice-cancel-one" @click="cancelOne(d)">
          {{ d.cancelRequested ? words.noticeCancelling : words.noticeCancel }}
        </button>
      </li>
    </ul>
  </div>
</template>

<style scoped>
.dn { flex: none; box-sizing: border-box; padding: 7px 12px; min-width: 0; font-size: 12.5px; color: var(--ink-2); background: var(--gold-wash, var(--paper-3)); border-top: 1px solid var(--gold-line); border-bottom: 1px solid var(--gold-line); }
.dn-bar { display: flex; align-items: center; gap: 8px; min-width: 0; flex-wrap: wrap; }
.dn-dot { flex: none; width: 7px; height: 7px; border-radius: 50%; background: var(--gold); }
.dn-text { flex: 1 1 220px; min-width: 0; text-wrap: pretty; line-break: strict; }
.dn-acts { flex: none; display: inline-flex; gap: 6px; margin-left: auto; }
.dn-btn {
  padding: 2px 10px; font: inherit; font-size: 12px; font-weight: 600; color: var(--azure-ink); cursor: pointer; white-space: nowrap;
  background: var(--paper-2); border: 1px solid var(--line); border-radius: 6px;
}
.dn-btn:hover:not(:disabled) { border-color: var(--azure-soft); }
.dn-btn:disabled { color: var(--ink-faint); cursor: default; }
.dn-btn:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.dn-sub { margin: 4px 0 0 15px; font-size: 12px; color: var(--ink-faint); }
.dn-sub.warn { color: var(--vermilion); }
.dn-list { list-style: none; margin: 6px 0 0 15px; padding: 0; display: flex; flex-direction: column; gap: 6px; }
.dn-list li { display: flex; align-items: center; gap: 8px; min-width: 0; }
.dn-msg { flex: 1 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ink); }
</style>
