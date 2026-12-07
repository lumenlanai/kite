<script setup lang="ts">
// 会话临时文件面板：会话作用域临时 OSS 空间的一扇窗，挂在会话页右栏（aside）
// 会话 ID 下、用量上。实时列出本会话的上/下行临时文件（用户拖图 / agent 跨机传输）——数据源是
// session.file.event（daemon→relay→web），随 session.history 回灌可重建终态。只读为主，单项可本地移除。
// 诚实边界（红线 G1）：Go 侧 wire 无「单文件删除」下行帧——删除按钮仅本地隐藏该条，真正的 OSS 清理随
// 会话归档 purge / 周期 sweep（WS-B）；空态如实显「本会话暂无临时文件」，不显假条目。
import { computed, ref } from 'vue'
import { useSessionStore } from '../stores/session'
import type { SessionFileRow } from '../stores/session'
import { humanBytes } from '../util/format'
import { locale, t } from '../i18n'
import InlineConfirm from './ui/InlineConfirm.vue'
import SessionAsideSection from './SessionAsideSection.vue'
import FilePreviewModal from './FilePreviewModal.vue'
import { downloadSessionFile } from '../api/sessionFiles'

const props = withDefaults(
  defineProps<{ sessionId: string | null | undefined; open?: boolean }>(),
  { open: true },
)
const emit = defineEmits<{ (e: 'update:open', open: boolean): void }>()
const session = useSessionStore()
const files = computed(() => session.sessionFilesOf(props.sessionId))

// 类型图标（按 kind）：image 用图片图标，其余（pdf/html/text/空）回落统一文件图标。标准 mask + currentColor。
function kindClass(kind?: string): string {
  return kind === 'image' ? 'k-image' : 'k-file'
}

// 一次传输一行：两端各发一条事件，合起来就是「来回都传了」。
function dirTitle(direction: 'up' | 'down' | 'both'): string {
  if (direction === 'both') return t('session.files.dir.both')
  return direction === 'up' ? t('session.files.dir.up') : t('session.files.dir.down')
}

function dirGlyph(direction: 'up' | 'down' | 'both'): string {
  if (direction === 'both') return '⇅'
  return direction === 'up' ? '↑' : '↓'
}

function statusLabel(status: 'transferring' | 'done'): string {
  return status === 'done' ? t('session.files.status.done') : t('session.files.status.transferring')
}

function formatAt(at: number): string {
  if (!at) return ''
  return new Date(at).toLocaleString(locale.value === 'zh' ? 'zh-CN' : 'en-US', {
    month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false,
  })
}

// 悬停说清这一行的全部：完整名称（列宽放不下时它就是唯一的出路）、什么时候传的、多大、
// 哪个方向、与谁之间、传完了没有。全部是用户视角的说法，不出现任何内部字段名。
function detailTitle(f: SessionFileRow): string {
  const lines = [f.name, `${formatAt(f.at)} · ${humanBytes(f.size)}`]
  const where = [dirTitle(f.direction)]
  if (f.peer) where.push(t('session.files.peer', { name: f.peer }))
  where.push(statusLabel(f.status))
  lines.push(where.join(' · '))
  if (f.kind === 'image' && f.ref) lines.push(t('session.files.preview.hint'))
  return lines.join('\n')
}

// 移除要两步：这一列很窄、`×` 挨着名字，点错一下条目就没了。
// 点 × 原位换成「移除 / 取消」（行内确认），确认态时这一行让出方向、大小、状态给按钮。
const confirming = ref('')

function confirmRemove(f: SessionFileRow) {
  confirming.value = ''
  session.dismissSessionFile(props.sessionId, f.name)
}

// 双击看一眼它本身。给不出中转位（老 daemon / relay 回退模式）时预览层会如实说打不开，
// 这里不提前把交互藏起来——藏起来用户只会以为又是没做。
const previewing = ref<SessionFileRow | null>(null)
// 关掉弹框的那一下点击不能漏成下一次双击（与 FileDrawer 同款冷却）。
let previewClosedAt = 0
function openPreview(f: SessionFileRow) {
  if (Date.now() - previewClosedAt < 400) return
  previewing.value = f
}
function closePreview() {
  previewing.value = null
  previewClosedAt = Date.now()
}
// 预览打不开时文件卡上的「下载」。取不到就静默（文件卡本身已说明打不开），不弹原生对话框。
function downloadPreviewed() {
  const f = previewing.value
  if (f && props.sessionId) void downloadSessionFile(props.sessionId, f.ref ?? '', f.name).catch((e) => console.warn('[session-file] download', e))
}
</script>

<template>
  <SessionAsideSection
    v-if="sessionId"
    class="sfiles"
    section="files"
    :title="t('session.files.title')"
    :open="open"
    @update:open="emit('update:open', $event)"
  >
    <template #meta>
      <span v-if="files.length" class="sf-count mono tnum">{{ files.length }}</span>
    </template>
    <p v-if="!files.length" class="sf-empty">{{ t('session.files.empty') }}</p>
    <ul v-else class="sf-list">
      <li
        v-for="f in files" :key="f.name" class="sf" :class="[f.status, { asking: confirming === f.name }]"
        :title="detailTitle(f)" data-testid="session-file-row" @dblclick="openPreview(f)"
      >
        <span class="sf-kind" :class="kindClass(f.kind)" aria-hidden="true"></span>
        <span class="sf-name mono">{{ f.name }}</span>
        <template v-if="confirming !== f.name">
          <span class="sf-dir" :class="f.direction" aria-hidden="true">{{ dirGlyph(f.direction) }}</span>
          <span class="sf-size mono tnum">{{ humanBytes(f.size) }}</span>
          <span class="sf-status" :class="f.status">{{ statusLabel(f.status) }}</span>
        </template>
        <InlineConfirm
          compact :label="t('session.files.remove')" :aria-label="t('session.files.remove')" :title="t('session.files.remove')"
          :confirm-label="t('session.files.remove.yes')" :cancel-label="t('session.files.remove.no')"
          testid="session-file-remove" @open="confirming = f.name" @cancel="confirming = ''" @confirm="confirmRemove(f)"
          @click.stop
        >×</InlineConfirm>
      </li>
    </ul>
    <!-- 临时文件也走机器文件那一份预览器。
         🔴 此前这里挂的是一个 143 行的简版：只认图片，一份纯文本的 .py 都打不开，
         而旁边那份早就会渲 markdown、代码高亮、pdf 与媒体——同一个产品里两套预览，
         用户看到的是「样式、弹框、背景都不一样，能力还更弱」。 -->
    <FilePreviewModal
      v-if="previewing && sessionId"
      :name="previewing.name"
      :session-file="{ sessionId, fileRef: previewing.ref ?? '', size: previewing.size }"
      :download="downloadPreviewed"
      @close="closePreview"
    />
  </SessionAsideSection>
</template>

<style scoped>
.sf-count {
  font-size: 11px;
  color: var(--ink-faint);
}
.sf-empty {
  margin: 0;
  font-size: 12.5px;
  line-height: 1.45;
  color: var(--ink-faint);
}
.sf-list {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.sf {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 12.5px;
  line-height: 1.45;
  color: var(--ink-2);
  min-width: 0;
}
.sf-kind {
  flex: none;
  display: inline-block;
  width: 15px;
  height: 15px;
  color: var(--ink-faint);
  background-color: currentColor;
  -webkit-mask-repeat: no-repeat;
  mask-repeat: no-repeat;
  -webkit-mask-position: center;
  mask-position: center;
  -webkit-mask-size: contain;
  mask-size: contain;
}
.sf-kind.k-file {
  -webkit-mask-image: url(/icons/file-generic.svg);
  mask-image: url(/icons/file-generic.svg);
}
.sf-kind.k-image {
  -webkit-mask-image: url(/icons/file-image.svg);
  mask-image: url(/icons/file-image.svg);
}
.sf-name {
  flex: 1 1 auto;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-size: 12px;
  color: var(--ink);
}
.sf-dir {
  flex: none;
  font-size: 12px;
  color: var(--ink-faint);
}
.sf-dir.up {
  color: var(--azure);
}
.sf-dir.down {
  color: var(--teal);
}
.sf-size {
  flex: none;
  font-size: 11px;
  color: var(--ink-faint);
}
.sf-status {
  flex: none;
  font-size: 11px;
  color: var(--ink-faint);
}
/* 传输中：轻微脉动提示在途；尊重 prefers-reduced-motion。 */
.sf-status.transferring {
  color: var(--ink-2);
  animation: sf-pulse 1.4s ease-in-out infinite;
}
@media (prefers-reduced-motion: reduce) {
  .sf-status.transferring {
    animation: none;
  }
}
@keyframes sf-pulse {
  0%,
  100% {
    opacity: 1;
  }
  50% {
    opacity: 0.45;
  }
}
.sf-dir.both {
  color: var(--azure);
}
/* 双击可以看一眼：给一点手势提示，但不做成按钮——这一列很窄，多一个按钮就挤没了名字。 */
.sf {
  cursor: default;
}
.sf.asking {
  color: var(--ink);
}
</style>
