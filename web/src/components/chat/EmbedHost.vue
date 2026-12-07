<script setup lang="ts">
// 正文里一处被识别出来的指令：文件 / 网址 / 在线文稿画成文件卡；建议下一步是一枚小签，点了填进输入框、不发送；
// 其余认不出的画成兜底小签，显示标签或属性值，不露语法、不吞内容。由 MarkdownRenderer 挂到正文里的占位上。
import { computed, inject, onBeforeUnmount, ref, watch } from 'vue'
import { t } from '../../i18n'
import { useLinkGateStore } from '../../stores/linkGate'
import type { ConvEmbed } from '../../wire/events'
import FileCard, { type FileCardFile } from './FileCard.vue'
import { chatComposerKey } from './chatComposer'
import ChatVideoCard from './ChatVideoCard.vue'
import { chatVideoKey } from './chatVideos'
import { videoSubline } from './fileCardText'
import { useProbedFile } from './useFileProbe'

const props = defineProps<{ embed: ConvEmbed; layout: 'block' | 'inline' }>()

const el = ref<HTMLElement | null>(null)
const isFile = computed(() => props.embed.kind === 'file' || props.embed.kind === 'link' || props.embed.kind === 'live')
const filePath = () => (props.embed.kind === 'file' ? props.embed.path : undefined)
const { hub, view } = useProbedFile(filePath, el)

const file = computed<FileCardFile>(() => ({
  name: props.embed.name ?? '',
  path: props.embed.path,
  format: props.embed.format || 'file',
  purpose: props.embed.purpose,
  locator: props.embed.locator,
  kind: props.embed.kind === 'link' ? 'link' : props.embed.kind === 'live' ? 'live' : 'file',
}))

// 块状视频文件画成视频卡（大小来自 file.stat；旧电脑端不给 = 未知，不自动取首帧）。
const videos = inject(chatVideoKey, null)
const isVideo = computed(() => !!videos && props.layout === 'block' && props.embed.kind === 'file' && props.embed.format === 'video')
const videoView = computed(() => videos!.view(props.embed.path ?? ''))
const videoSub = computed(() => videoSubline({ state: view.value.state, frame: videoView.value.frame, purpose: props.embed.purpose, dirLabel: view.value.loc?.dirLabel, size: view.value.size }))
let stopVideo: (() => void) | null = null
watch(
  [el, filePath, isVideo, () => view.value.state, () => view.value.size] as const,
  ([node, p, on]) => {
    stopVideo?.()
    stopVideo = null
    if (!videos || !on || !node || !p) return
    const path: string = p
    stopVideo = videos.observe(node, path, () => ({ name: file.value.name, size: view.value.size, state: view.value.state, onMissing: () => hub?.markMissing(path) }))
  },
  { immediate: true, flush: 'post' },
)
onBeforeUnmount(() => stopVideo?.())

function onOpen(e: MouseEvent) {
  const p = props.embed.path
  if (!p) return
  if (props.embed.kind === 'link') {
    useLinkGateStore().open(p, e)
    return
  }
  hub?.open(p, e)
}
function onDownload() {
  if (props.embed.path) hub?.download(props.embed.path)
}

// 建议下一步：追加进输入框（有字时先换行）并聚焦；已结束的对话里只显示。
const composer = inject(chatComposerKey, null)
const followupLive = computed(() => !!composer && !(hub?.readonly() ?? false))
function onFollowup() {
  if (followupLive.value && props.embed.prompt) composer!.fill(props.embed.prompt)
}

// 兜底小签：点开列出属性值（纯文字，可选中复制）。
const expanded = ref(false)
const otherLabel = computed(() => props.embed.label || t('file.other'))
const hasValues = computed(() => (props.embed.values?.length ?? 0) > 0)
</script>

<template>
  <span ref="el" class="emb" :class="`emb-${layout}`" :data-kind="embed.kind" data-testid="chat-embed">
    <ChatVideoCard
      v-if="isVideo"
      :name="file.name"
      :size="view.size"
      format="video"
      :subline="videoSub"
      :state="view.state"
      :view="videoView"
      :playable="!!videoView.local || view.state === 'ok'"
      :download-phase="embed.path ? hub?.downloadPhase(embed.path) : ''"
      @play="(e) => videos?.open(embed.path ?? '', e)"
      @download="onDownload"
      @media="(ev) => videos?.report(embed.path ?? '', ev)"
    />
    <FileCard
      v-else-if="isFile"
      :file="file"
      :layout="layout"
      :state="view.state"
      :dir-label="view.loc?.dirLabel"
      :machine-name="hub?.machineName()"
      :download-phase="embed.path ? hub?.downloadPhase(embed.path) : ''"
      @open="onOpen"
      @download="onDownload"
    />
    <component
      :is="followupLive ? 'button' : 'span'"
      v-else-if="embed.kind === 'followup'"
      :type="followupLive ? 'button' : undefined"
      class="emb-chip emb-followup"
      :class="{ live: followupLive }"
      :title="followupLive ? t('file.followup.tip') : embed.prompt"
      data-testid="chat-embed-followup"
      @click="onFollowup"
    >
      <span class="emb-arrow" aria-hidden="true">↪</span>{{ embed.label }}
    </component>
    <span v-else class="emb-other-wrap">
      <component
        :is="hasValues ? 'button' : 'span'"
        :type="hasValues ? 'button' : undefined"
        class="emb-chip emb-other"
        :aria-expanded="hasValues ? expanded : undefined"
        :title="hasValues ? t('file.other.expand') : undefined"
        data-testid="chat-embed-other"
        @click="hasValues && (expanded = !expanded)"
      >
        {{ otherLabel }}<i v-if="hasValues" class="emb-chev" :class="{ open: expanded }" aria-hidden="true"></i>
      </component>
      <span v-if="expanded && hasValues" class="emb-values" data-testid="chat-embed-values">
        <span v-for="(v, i) in embed.values" :key="i" class="emb-value">{{ v }}</span>
      </span>
    </span>
  </span>
</template>

<style scoped>
.emb { display: inline; }
.emb-block { display: inline-flex; max-width: 100%; vertical-align: top; }
.emb-chip {
  display: inline-flex; align-items: center; gap: 4px; max-width: 100%; padding: 0 8px; margin: 0 1px; border-radius: 999px;
  font: inherit; font-size: 12.5px; line-height: 1.6; vertical-align: baseline; overflow-wrap: anywhere;
}
.emb-followup { color: var(--azure-ink); border: 1px solid var(--azure-soft); background: none; }
.emb-followup.live { cursor: pointer; }
.emb-followup.live:hover { background: var(--azure-wash); }
.emb-followup:focus-visible, .emb-other:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.emb-arrow { font-size: 12px; }
.emb-other { color: var(--ink-2); border: 1px solid var(--line); background: var(--paper-2); }
button.emb-other { cursor: pointer; }
.emb-chev {
  width: 10px; height: 10px; background: currentColor; transition: transform .15s;
  -webkit-mask: url(/icons/wb/chev-down.svg) center/contain no-repeat; mask: url(/icons/wb/chev-down.svg) center/contain no-repeat;
}
.emb-chev.open { transform: rotate(180deg); }
.emb-other-wrap { position: relative; display: inline; }
.emb-values {
  display: flex; flex-direction: column; gap: 2px; margin: 4px 0; padding: 6px 10px; border: 1px solid var(--line); border-radius: 8px;
  background: var(--paper-2); color: var(--ink-2); font-size: 12px; user-select: text; white-space: pre-wrap; overflow-wrap: anywhere;
}
@media (prefers-reduced-motion: reduce) { .emb-chev { transition: none; } }
</style>
