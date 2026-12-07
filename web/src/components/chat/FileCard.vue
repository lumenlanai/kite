<script setup lang="ts">
// 对话里的一张文件卡：智能体引用的文件、你上传的附件共用这一个组件、一张格式图标表、一套状态。
// 两种版式：块卡（单独成行的引用 / 附件）与行内签（夹在句子里的引用）。状态由父层算好传进来，组件自己不发请求。
// 点卡片主体：能在网页里预览的打开预览，不能预览的（文档 / 表格 / 演示文稿 / 压缩包 / 其它）直接下载；块卡右侧另有常驻下载按钮。
import { computed } from 'vue'
import { t } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import { colorOfFormat, iconOfFormat, previewable } from '../../util/fileFormat'
import type { ConvEmbedLocator } from '../../wire/events'
import type { DownloadPhase } from './chatDownload'
import { fileSubline } from './fileCardText'
import type { FileCardState } from './useFileProbe'

export interface FileCardFile {
  name: string
  path?: string
  format: string
  purpose?: string
  locator?: ConvEmbedLocator
  kind: 'file' | 'link' | 'live'
}

const props = defineProps<{
  file: FileCardFile
  layout: 'block' | 'inline'
  state: FileCardState
  dirLabel?: string
  size?: number
  /** 离线提示里的电脑名；没有就说「那台电脑」。 */
  machineName?: string
  downloadPhase?: DownloadPhase
}>()
const emit = defineEmits<{ open: [e: MouseEvent]; download: [] }>()

// link / live 不看文件状态。
const shown = computed<FileCardState | 'link' | 'live'>(() => (props.file.kind === 'file' ? props.state : props.file.kind))
const clickable = computed(() => shown.value === 'ok' || shown.value === 'unknown' || shown.value === 'link')
const canPreview = computed(() => previewable(props.file.name, props.file.format))
const formatName = computed(() => t(`file.format.${props.file.format || 'file'}` as MessageKey))
const name = computed(() => props.file.name || formatName.value)

// 文件名太长：保留开头一段与「末 8 个字符 + 扩展名」，中间省略；完整名在悬停提示里。
const displayName = computed(() => {
  const n = name.value
  const chars = [...n]
  if (chars.length <= 36) return n
  const dot = n.lastIndexOf('.')
  const ext = dot > 0 ? n.slice(dot) : ''
  const stem = [...(dot > 0 ? n.slice(0, dot) : n)]
  return `${stem.slice(0, 20).join('')}…${stem.slice(-8).join('')}${ext}`
})

const locatorText = computed(() => {
  const l = props.file.locator
  if (!l) return ''
  if (l.sheet || l.range) return [l.sheet, l.range].filter(Boolean).join(' · ')
  return l.page ? t('file.page', { n: l.page }) : ''
})

// 第二行：与视频卡共用 fileCardText.ts。
const subline = computed(() =>
  fileSubline({ shown: shown.value, format: props.file.format, path: props.file.path, purpose: props.file.purpose, locatorText: locatorText.value, dirLabel: props.dirLabel, size: props.size }),
)

const tip = computed(() => {
  switch (shown.value) {
    case 'missing':
      return t('file.tip.deleted')
    case 'outside':
      return t('file.tip.outside')
    case 'offline':
      return props.machineName ? t('file.tip.offline', { machine: props.machineName }) : t('file.tip.offlineNoName')
    case 'live':
      return t('file.tip.live')
    case 'link':
      return props.file.path ?? name.value
  }
  return canPreview.value ? t('file.preview', { name: name.value }) : t('file.downloadName', { name: name.value })
})

const downloadLabel = computed(() => {
  switch (props.downloadPhase) {
    case 'busy':
      return t('file.downloading')
    case 'done':
      return t('file.downloaded')
    case 'failed':
      return t('file.downloadFailed')
  }
  return t('file.download')
})
const showDownload = computed(() => props.layout === 'block' && props.file.kind === 'file' && clickable.value)

const iconStyle = computed(() => {
  const color = shown.value === 'missing' ? 'var(--ink-faint)' : colorOfFormat(props.file.format)
  return { '--src': `url(${iconOfFormat(props.file.format)})`, color, background: color }
})

function onMain(e: MouseEvent) {
  if (!clickable.value) return
  if (props.file.kind === 'link' || canPreview.value) emit('open', e)
  else emit('download')
}
</script>

<template>
  <!-- 行内签：与正文路径小卡（workbench.css 的 .md-path）同一种样子 -->
  <component
    :is="clickable ? 'button' : 'span'"
    v-if="layout === 'inline'"
    :type="clickable ? 'button' : undefined"
    class="filecard filecard-inline md-path"
    :class="[`filecard-${shown}`, shown === 'missing' ? 'missing' : shown === 'outside' || shown === 'offline' ? 'ok dim' : 'ok']"
    :data-state="shown"
    :data-format="file.format"
    :title="tip"
    :aria-label="tip"
    :aria-disabled="clickable ? undefined : 'true'"
    data-testid="file-card"
    @click="onMain"
  >
    <span class="filecard-ic-wrap">
      <i class="md-path-ic" :style="iconStyle" aria-hidden="true"></i>
      <i v-if="shown === 'missing'" class="filecard-slash" aria-hidden="true" data-testid="file-card-slash"></i>
    </span>
    <span class="md-path-name" :title="name">{{ displayName }}</span>
    <span v-if="locatorText" class="md-path-dir">{{ locatorText }}</span>
    <span v-if="shown === 'missing'" class="md-path-dir filecard-gone">{{ t('file.deleted') }}</span>
  </component>
  <span v-else class="filecard filecard-block" :class="`filecard-${shown}`" :data-state="shown" :data-format="file.format" data-testid="file-card">
    <component
      :is="clickable ? 'button' : 'span'"
      :type="clickable ? 'button' : undefined"
      class="filecard-main"
      :title="tip"
      :aria-label="tip"
      :aria-disabled="clickable ? undefined : 'true'"
      data-testid="file-card-main"
      @click="onMain"
    >
      <span class="filecard-ic-wrap">
        <i class="filecard-ic" :style="iconStyle" aria-hidden="true"></i>
        <i v-if="shown === 'missing'" class="filecard-slash" aria-hidden="true" data-testid="file-card-slash"></i>
      </span>
      <span class="filecard-text">
        <span class="filecard-name" :title="name">{{ displayName }}</span>
        <span class="filecard-sub" data-testid="file-card-sub">{{ subline }}</span>
      </span>
    </component>
    <button
      v-if="showDownload"
      type="button"
      class="filecard-dl"
      :class="{ warn: downloadPhase === 'failed' }"
      :disabled="downloadPhase === 'busy'"
      :title="downloadLabel"
      :aria-label="downloadLabel"
      data-testid="file-card-download"
      @click.stop="emit('download')"
    >
      <i class="wb-ico" style="--src: url(/icons/wb/download.svg)" aria-hidden="true"></i>
    </button>
  </span>
</template>

<style scoped>
.filecard { position: relative; min-width: 0; max-width: 100%; }
.filecard-block { display: inline-flex; align-items: stretch; vertical-align: middle; }
.filecard-main {
  display: inline-flex; align-items: center; min-width: 0; flex: 1 1 auto; margin: 0; padding: 0; border: 0; background: none;
  font: inherit; color: inherit; text-align: left; cursor: pointer;
}
span.filecard-main { cursor: default; }
.filecard-ic-wrap { position: relative; display: inline-flex; flex: none; }
.filecard-ic { display: inline-block; flex: none; -webkit-mask: var(--src) center/contain no-repeat; mask: var(--src) center/contain no-repeat; }
.filecard-slash {
  position: absolute; right: -3px; bottom: -3px; width: 10px; height: 10px; border-radius: 50%;
  background: var(--paper); color: var(--ink-faint);
}
.filecard-slash::after {
  content: ''; position: absolute; inset: 0; background: currentColor;
  -webkit-mask: url(/icons/file/missing.svg) center/contain no-repeat; mask: url(/icons/file/missing.svg) center/contain no-repeat;
}
.filecard-text { display: flex; min-width: 0; }
.filecard-name { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ink); }

/* 块卡 */
.filecard-block {
  height: 56px; box-sizing: border-box; min-width: 220px; max-width: min(360px, 100%);
  border: 1px solid var(--line); border-radius: 10px; background: var(--paper-2);
}
.filecard-block .filecard-main { gap: 10px; padding: 0 12px; border-radius: 10px; }
.filecard-block .filecard-ic { width: 22px; height: 22px; }
.filecard-block .filecard-text { flex-direction: column; gap: 2px; }
.filecard-block .filecard-name { font-size: 13px; line-height: 1.35; }
.filecard-block .filecard-sub { font-size: 11.5px; line-height: 1.35; color: var(--ink-faint); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.filecard-block:has(button.filecard-main:hover) { background: var(--paper-3); border-color: var(--azure-soft); }
.filecard-block .filecard-main:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.filecard-dl {
  flex: none; align-self: center; width: 28px; height: 28px; margin-right: 10px; display: inline-flex; align-items: center; justify-content: center;
  border: 0; border-radius: 6px; background: none; color: var(--ink-2); cursor: pointer;
}
.filecard-dl:hover { background: var(--paper-3); color: var(--azure-ink); }
.filecard-dl:focus-visible { outline: 2px solid var(--azure); }
.filecard-dl.warn { color: var(--verm-ink); }
.filecard-dl:disabled { opacity: .6; cursor: default; }

/* 已删除（块卡）：虚线框、底色透明、图标转灰加斜杠角标；行内签的虚线态在 workbench.css 的 .md-path.missing */
.filecard-block.filecard-missing { border: 1px dashed var(--ink-faint); background: transparent; }
.filecard-block.filecard-missing .filecard-name { color: var(--ink-2); }
/* 不在文件夹里 / 电脑离线：整卡淡下去，不可点 */
.filecard-block.filecard-outside, .filecard-block.filecard-offline { opacity: .6; }
.filecard-inline .filecard-ic-wrap { align-items: center; }
.filecard-inline .filecard-slash { width: 8px; height: 8px; right: -3px; bottom: -3px; }

</style>
