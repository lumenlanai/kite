<script setup lang="ts">
// 记录页上「没发出去的内容」：对话结束时输入框里还没发的字（服务端存着的草稿）与本机暂存的附件名。
// 放在记录栏正上方；草稿为空且没有附件、或者读草稿失败（不猜）时不渲染。能继续时说明续上后会放回输入框，接不上时给「复制」让用户带去新对话。
import { nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { getDraft } from '../../api/convApi'
import { t } from '../../i18n'
import { copyText } from '../../util/clipboard'
import { listStoredAttachments } from '../../util/attachmentIdb'

const props = defineProps<{
  sessionId: string
  /** 记录栏现查的结果：true 能继续 / false 接不上 / null 还没查完（先不写说明）。 */
  canContinue: boolean | null
}>()

const text = ref('')
const files = ref<string[]>([])
const copied = ref(false)
const pre = ref<HTMLElement | null>(null)
// 正文超过 6 行才渐隐（没超出的不遮最后一行）。
const cut = ref(false)
let seq = 0
let copiedTimer: ReturnType<typeof setTimeout> | null = null

async function load(id: string) {
  const mine = ++seq
  text.value = ''
  files.value = []
  try {
    const d = await getDraft(id)
    if (mine === seq) {
      text.value = d.text
      await nextTick()
      cut.value = !!pre.value && pre.value.scrollHeight > pre.value.clientHeight + 1
    }
  } catch {
    // 读不到服务端草稿：不画这一块（不猜有没有）。
    return
  }
  // 附件只在当初那台浏览器里（IndexedDB）；读不到就只显示文字。
  const stored = await listStoredAttachments(id).catch(() => [])
  if (mine === seq) files.value = stored.map((a) => a.file?.name ?? a.remote?.name ?? '').filter(Boolean)
}
watch(() => props.sessionId, (id) => void load(id), { immediate: true })

async function onCopy() {
  if (!(await copyText(text.value))) return
  copied.value = true
  if (copiedTimer) clearTimeout(copiedTimer)
  copiedTimer = setTimeout(() => (copied.value = false), 1500)
}
onBeforeUnmount(() => {
  seq++
  if (copiedTimer) clearTimeout(copiedTimer)
})
</script>

<template>
  <section v-if="text.trim() || files.length" class="rdn" data-testid="record-draft-note" :aria-label="t('history.draft.title')">
    <header class="rdn-head">
      <h3 class="rdn-title" data-testid="record-draft-title">{{ t('history.draft.title') }}</h3>
      <button v-if="text.trim()" type="button" class="wb-btn rdn-copy" data-testid="record-draft-copy" @click="onCopy">{{ copied ? t('history.draft.copied') : t('history.draft.copy') }}</button>
    </header>
    <pre v-if="text.trim()" ref="pre" class="rdn-text" :class="{ cut }" data-testid="record-draft-text">{{ text }}</pre>
    <ul v-if="files.length" class="rdn-files" data-testid="record-draft-files">
      <li v-for="(name, i) in files" :key="`${i}:${name}`">{{ name }}</li>
    </ul>
    <p v-if="canContinue !== null" class="rdn-hint" data-testid="record-draft-hint" :data-can-continue="canContinue">{{ canContinue ? t('history.draft.hintContinue') : t('history.draft.hintEnded') }}</p>
  </section>
</template>

<style scoped>
.rdn { margin: 8px 0 0; padding: 10px 14px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2); color: var(--ink-2); }
.rdn-head { display: flex; align-items: center; justify-content: space-between; gap: 8px 12px; }
.rdn-title { margin: 0; font-size: 13px; font-weight: 600; color: var(--ink-2); }
.rdn-copy { flex: none; }
/* 正文预览：等宽、保留换行，最多 6 行，超出渐隐。 */
.rdn-text { position: relative; margin: 6px 0 0; max-height: calc(6 * 1.5em); overflow: hidden; font: 12.5px/1.5 var(--mono, ui-monospace, monospace); white-space: pre-wrap; overflow-wrap: anywhere; color: var(--ink-2); }
.rdn-text.cut { -webkit-mask-image: linear-gradient(to bottom, #000 calc(100% - 1.5em), transparent); mask-image: linear-gradient(to bottom, #000 calc(100% - 1.5em), transparent); }
.rdn-files { margin: 6px 0 0; padding: 0; list-style: none; display: flex; flex-wrap: wrap; gap: 4px 12px; font-size: 12.5px; }
.rdn-files li { min-width: 0; overflow-wrap: anywhere; }
.rdn-hint { margin: 6px 0 0; font-size: 12.5px; color: var(--ink-faint); text-wrap: pretty; line-break: strict; }
</style>
