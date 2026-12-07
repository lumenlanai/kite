<script setup lang="ts">
// 文件改动预览。两种范围共用一个弹框，表头下一行标出当前范围：
//   · session：点变更卡里的文件打开，对比会话开始时的基线，与卡上的数同一份来源——「自这次对话开始，这个目录里的改动」；
//   · edit：点动作行里的文件名打开，是智能体编辑记录里的这一次编辑本身——「这一次编辑」（同一行里改了几次时标第几次）。
// 红绿对比、左右两列旧 / 新行号，正文在框里滚动；关的方式与看大图一致（点蒙版、关闭按钮、Esc）。
import { computed, ref, watch } from 'vue'
import ViewerOverlay from '../ViewerOverlay.vue'
import { interpolate, locale } from '../../i18n'
import { chatMessages } from '../../i18n/chat'
import type { DialogAnchor } from '../../lib/dialogMotion'
import { parseUnifiedDiff, type ParsedDiff } from './chatDiff'
import type { EditNth } from './chatEdits'
import { baseName, lineCounts, type WorkdirFile } from './chatTypes'

const MAX_LINES = 2000
const props = withDefaults(
  defineProps<{ file: WorkdirFile | null; load: (path: string) => Promise<string>; anchor?: DialogAnchor | null; scope?: 'session' | 'edit'; nth?: EditNth | null }>(),
  { anchor: null, scope: 'session', nth: null },
)
const emit = defineEmits<{ close: [] }>()
const words = computed(() => chatMessages[locale.value])

// 关掉之后先留着上一份内容，等收回动画播完；open 只看有没有选中的文件。
const shown = ref<WorkdirFile | null>(null)
const state = ref<'loading' | 'ready' | 'failed'>('loading')
const diff = ref<ParsedDiff | null>(null)
let seq = 0
watch(
  () => props.file,
  async (f) => {
    if (!f) return
    shown.value = f
    diff.value = null
    if (f.binary) {
      diff.value = { kind: 'binary' }
      state.value = 'ready'
      return
    }
    state.value = 'loading'
    const my = ++seq
    try {
      const raw = await props.load(f.path)
      if (my !== seq) return
      diff.value = parseUnifiedDiff(raw, MAX_LINES)
      state.value = 'ready'
    } catch (err) {
      if (my !== seq) return
      console.warn('[chat-diff]', f.path, err)
      state.value = 'failed'
    }
  },
  { immediate: true },
)
// 关掉时内容留着播收回，范围那一行也跟着留：打开那一刻记下。
const shownScope = ref<{ scope: 'session' | 'edit'; nth: EditNth | null }>({ scope: 'session', nth: null })
watch(
  () => props.file,
  (f) => {
    if (f) shownScope.value = { scope: props.scope, nth: props.nth }
  },
  { immediate: true },
)
const scopeText = computed(() => {
  const s = shownScope.value
  if (s.scope === 'session') return words.value.changesScope
  return s.nth ? interpolate(words.value.editScopeNth, { i: s.nth.i }) : words.value.editScope
})
const statusWord = computed(() => (shown.value?.status === 'added' ? words.value.fileNew : shown.value?.status === 'deleted' ? words.value.fileDeleted : ''))
</script>

<template>
  <ViewerOverlay :open="!!file" :anchor="anchor" :label="shown ? baseName(shown.path) : ''" testid="diff-viewer" @close="emit('close')">
    <section v-if="shown" class="cdv" data-testid="diff-viewer-panel">
      <header class="cdv-head">
        <span class="cdv-name">{{ baseName(shown.path) }}</span>
        <span v-if="statusWord" class="cdv-tag" :class="shown.status">{{ statusWord }}</span>
        <span v-if="lineCounts(shown)" class="cdv-num"><b class="add">+{{ lineCounts(shown)!.added }}</b><b class="rem">−{{ lineCounts(shown)!.removed }}</b></span>
        <span class="cdv-path" :title="shown.path">{{ shown.path }}</span>
        <span class="cdv-scope" :class="shownScope.scope" data-testid="diff-viewer-scope" :data-scope="shownScope.scope">{{ scopeText }}</span>
      </header>
      <div class="cdv-body" data-testid="diff-viewer-body" tabindex="0">
        <p v-if="state === 'loading'" class="cdv-note" role="status">{{ words.diffLoading }}</p>
        <p v-else-if="state === 'failed'" class="cdv-note warn" role="alert">{{ words.diffFailed }}</p>
        <p v-else-if="diff?.kind === 'binary'" class="cdv-note" data-testid="diff-viewer-binary">{{ words.diffBinary }}</p>
        <template v-else-if="diff?.kind === 'text'">
          <table class="cdv-table">
            <tbody>
              <tr v-for="(l, i) in diff.lines" :key="i" :class="l.type" :data-line="l.type">
                <template v-if="l.type === 'hunk'">
                  <td class="cdv-hunk" colspan="3">{{ l.text || '⋯' }}</td>
                </template>
                <template v-else>
                  <td class="cdv-ln">{{ l.type === 'add' ? '' : l.old }}</td>
                  <td class="cdv-ln">{{ l.type === 'del' ? '' : l.new }}</td>
                  <td class="cdv-code"><span class="cdv-sign" aria-hidden="true">{{ l.type === 'add' ? '+' : l.type === 'del' ? '−' : ' ' }}</span>{{ l.text }}</td>
                </template>
              </tr>
            </tbody>
          </table>
          <p v-if="diff.truncated" class="cdv-note">{{ interpolate(words.diffTruncated, { n: MAX_LINES }) }}</p>
        </template>
      </div>
    </section>
  </ViewerOverlay>
</template>

<style scoped>
.cdv {
  display: flex;
  flex-direction: column;
  width: min(980px, calc(100vw - 32px));
  max-height: calc(100dvh - 96px);
  border: 1px solid var(--line);
  border-radius: 14px;
  background: var(--paper-2);
  box-shadow: 0 24px 60px rgba(var(--shadow-rgb), 0.28);
  overflow: hidden;
}
.cdv-head {
  flex: none;
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: 4px 10px;
  padding: 14px 64px 12px 18px;
  border-bottom: 1px solid var(--line-2);
}
.cdv-name {
  font-size: 15px;
  font-weight: 600;
  color: var(--ink);
  overflow-wrap: anywhere;
}
.cdv-tag {
  padding: 1px 8px;
  border-radius: 999px;
  font-size: 11.5px;
  background: var(--paper-3);
  color: var(--ink-2);
}
.cdv-tag.added {
  background: var(--teal-wash);
  color: var(--teal-ink);
}
.cdv-tag.deleted {
  background: var(--verm-wash);
  color: var(--verm-ink);
}
.cdv-num {
  display: inline-flex;
  gap: 6px;
  font: 12.5px var(--mono);
}
.cdv-path {
  flex-basis: 100%;
  min-width: 0;
  font: 12px var(--mono);
  color: var(--ink-faint);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.cdv-scope {
  flex-basis: 100%;
  font-size: 12px;
  color: var(--ink-faint);
}
.cdv-scope.edit {
  flex-basis: auto;
  order: -1;
  margin-right: 2px;
  padding: 1px 8px;
  border-radius: 999px;
  background: var(--azure-wash);
  color: var(--azure-ink);
  font-size: 11.5px;
}
.add {
  color: var(--teal-ink);
  font-weight: 500;
}
.rem {
  color: var(--verm-ink);
  font-weight: 500;
}
.cdv-body {
  flex: 1;
  min-height: 0;
  overflow: auto;
  outline: none;
}
.cdv-table {
  width: 100%;
  border-collapse: collapse;
  font: 12.5px/1.6 var(--mono);
  color: var(--ink);
}
.cdv-ln {
  width: 1%;
  min-width: 40px;
  padding: 0 8px;
  text-align: right;
  color: var(--ink-faint);
  user-select: none;
  white-space: nowrap;
  vertical-align: top;
}
.cdv-code {
  padding: 0 14px 0 6px;
  white-space: pre-wrap;
  word-break: break-all;
}
.cdv-sign {
  display: inline-block;
  width: 1.4em;
  color: var(--ink-faint);
  user-select: none;
}
tr.add {
  background: var(--diff-add-bg);
}
tr.add .cdv-ln {
  background: var(--diff-add-gutter);
}
tr.add .cdv-sign {
  color: var(--teal-ink);
}
tr.del {
  background: var(--diff-del-bg);
}
tr.del .cdv-ln {
  background: var(--diff-del-gutter);
}
tr.del .cdv-sign {
  color: var(--verm-ink);
}
.cdv-hunk {
  padding: 4px 14px;
  background: var(--paper-3);
  color: var(--ink-faint);
  font-size: 12px;
}
.cdv-note {
  margin: 0;
  padding: 18px;
  font-size: 13px;
  color: var(--ink-2);
}
.cdv-note.warn {
  color: var(--verm-ink);
}
</style>
