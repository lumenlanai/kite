<script setup lang="ts">
// 用户气泡附件和智能体正文视频块共用这张卡。
// 外框恒定 = 宽 min(248px, 100%) × (16:9 画面 + 48px 信息行)：首帧到没到、横屏竖屏、哪个状态、副行写什么，外框都不变。
// 点画面：可播时打开播放浮层；放不了 / 太大时是下载。状态与取址由父层经 chatVideos 算好交进来，卡片自己不发请求。
import { computed, watch } from 'vue'
import { t } from '../../i18n'
import type { DownloadPhase } from './chatDownload'
import type { FileCardState } from './useFileProbe'
import { videoDurationText, type VideoEvent, type VideoView } from './chatVideos'

const props = defineProps<{
  name: string
  size?: number
  format: string
  /** 第二行文字：父层按文件卡同一套规则（fileCardText）算好。 */
  subline: string
  state: FileCardState
  view: VideoView
  /** 点画面能不能直接播放（父层按文件状态与暂存地址算）。 */
  playable: boolean
  downloadPhase?: DownloadPhase
}>()
const emit = defineEmits<{ play: [e: MouseEvent]; download: []; media: [ev: VideoEvent] }>()

const downloadable = computed(() => props.state === 'ok' || props.state === 'unknown')
const downloadOnly = computed(() => props.view.frame === 'unsupported' || props.view.frame === 'too_large')
const canPlay = computed(() => !downloadOnly.value && props.playable)
const clickable = computed(() => (downloadOnly.value ? downloadable.value : canPlay.value))
const durText = computed(() => (props.view.frame === 'ready' || props.view.frame === 'none' ? videoDurationText(props.view.durationMs) : ''))
const frameLabel = computed(() => {
  if (downloadOnly.value) return t('file.downloadName', { name: props.name })
  return durText.value ? t('file.playDuration', { name: props.name, duration: durText.value }) : t('file.play', { name: props.name })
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
const placeholder = computed(() => `url(/icons/chat/${props.view.frame === 'unsupported' ? 'video-off' : 'video'}.svg)`)

// 元数据到之前报错 = 这个浏览器放不了；到了之后才报错（地址过期）首帧已经出来，不动。
let metaSeen = false
watch(() => props.view.url, () => (metaSeen = false))
function onMeta() {
  metaSeen = true
}
function onLoaded(e: Event) {
  const v = e.target as HTMLVideoElement
  emit('media', { type: 'loadeddata', durationMs: Number.isFinite(v.duration) ? v.duration * 1000 : undefined, width: v.videoWidth })
}
function onError() {
  emit('media', { type: 'error', beforeMeta: !metaSeen })
}

function onFrame(e: MouseEvent) {
  if (!clickable.value) return
  if (downloadOnly.value) emit('download')
  else emit('play', e)
}
</script>

<template>
  <span class="cvc" :data-frame="view.frame" :data-state="state" :data-format="format" data-testid="chat-video-card">
    <component
      :is="clickable ? 'button' : 'span'"
      :type="clickable ? 'button' : undefined"
      class="cvc-frame"
      :aria-label="frameLabel"
      :title="frameLabel"
      :aria-disabled="clickable ? undefined : 'true'"
      data-testid="chat-video-frame"
      @click="onFrame"
    >
      <video
        v-if="view.url"
        :src="`${view.url}#t=0.1`"
        muted
        playsinline
        preload="metadata"
        aria-hidden="true"
        tabindex="-1"
        data-testid="chat-video-el"
        @loadedmetadata="onMeta"
        @loadeddata="onLoaded"
        @error="onError"
      ></video>
      <i class="wb-ico cvc-ph" :style="{ '--src': placeholder }" aria-hidden="true"></i>
      <span class="cvc-shim" aria-hidden="true"></span>
      <span v-if="canPlay" class="cvc-play" aria-hidden="true"><i class="wb-ico" style="--src: url(/icons/chat/play.svg)"></i></span>
      <span v-if="durText" class="cvc-dur" data-testid="chat-video-duration">{{ durText }}</span>
    </component>
    <span class="cvc-meta">
      <span class="cvc-text">
        <span class="cvc-name" :title="name">{{ name }}</span>
        <span class="cvc-sub" data-testid="chat-video-sub">{{ subline }}</span>
      </span>
      <button
        v-if="downloadable"
        type="button"
        class="cvc-dl"
        :class="{ warn: downloadPhase === 'failed' }"
        :disabled="downloadPhase === 'busy'"
        :title="downloadLabel"
        :aria-label="downloadLabel"
        data-testid="chat-video-download"
        @click.stop="emit('download')"
      >
        <i class="wb-ico" style="--src: url(/icons/wb/download.svg)" aria-hidden="true"></i>
      </button>
    </span>
  </span>
</template>

<style scoped>
.cvc {
  /* 定宽写死、上限交给 max-width：放在收缩容器（气泡附件列、正文块）里，width 里的百分比取不到确定宽度会让卡缩到文件名宽（设计 I1）。 */
  --w: 248px; --frame: #0e151d;
  position: relative; display: inline-flex; flex-direction: column; flex: none; width: var(--w); max-width: 100%;
  border: 1px solid var(--line); border-radius: 10px; background: var(--paper-2); overflow: hidden; vertical-align: top;
}
:root[data-theme='dark'] .cvc { --frame: #0a1017; }
.cvc-frame {
  position: relative; display: block; width: 100%; aspect-ratio: 16 / 9; margin: 0; padding: 0; border: 0; border-radius: 0;
  background: var(--frame); overflow: hidden; color: #fff; font: inherit; cursor: pointer;
}
span.cvc-frame { cursor: default; }
.cvc-frame video { position: absolute; inset: 0; width: 100%; height: 100%; object-fit: contain; display: block; opacity: 0; transition: opacity 0.18s ease; pointer-events: none; }
.cvc[data-frame='ready'] .cvc-frame video { opacity: 1; }
.cvc-ph { position: absolute; left: 50%; top: 50%; width: 26px; height: 26px; margin: -13px 0 0 -13px; color: rgba(255, 255, 255, 0.38); }
.cvc[data-frame='ready'] .cvc-ph { display: none; }
.cvc-shim {
  position: absolute; inset: 0; display: none;
  background: linear-gradient(100deg, transparent 20%, rgba(255, 255, 255, 0.07) 45%, transparent 70%) 0 0 / 220% 100%;
  animation: cvc-shim 1.3s linear infinite;
}
.cvc[data-frame='loading'] .cvc-shim { display: block; }
@keyframes cvc-shim { from { background-position: 120% 0; } to { background-position: -120% 0; } }
.cvc-play {
  position: absolute; left: 50%; top: 50%; width: 42px; height: 42px; margin: -21px 0 0 -21px; border-radius: 50%;
  background: rgba(8, 12, 18, 0.58); display: flex; align-items: center; justify-content: center; transition: transform 0.15s ease, background 0.15s ease;
}
.cvc-play .wb-ico { width: 18px; height: 18px; margin-left: 2px; color: #fff; }
.cvc[data-frame='none'] .cvc-play, .cvc[data-frame='loading'] .cvc-play { background: rgba(8, 12, 18, 0.35); }
button.cvc-frame:hover .cvc-play { transform: scale(1.06); background: rgba(8, 12, 18, 0.72); }
button.cvc-frame:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }
.cvc-dur {
  position: absolute; right: 6px; bottom: 6px; padding: 1px 5px; border-radius: 4px; background: rgba(8, 12, 18, 0.66); color: #fff;
  font-size: 11px; line-height: 16px; font-variant-numeric: tabular-nums;
}
.cvc-meta { display: flex; align-items: center; height: 48px; padding: 0 6px 0 11px; gap: 6px; border-top: 1px solid var(--line-2); }
.cvc-text { display: flex; flex-direction: column; min-width: 0; flex: 1; line-height: 1.35; }
.cvc-name { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 13px; color: var(--ink); }
.cvc-sub { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 11.5px; color: var(--ink-faint); }
.cvc-dl { flex: none; width: 28px; height: 28px; display: inline-flex; align-items: center; justify-content: center; border: 0; border-radius: 6px; background: none; color: var(--ink-2); cursor: pointer; }
.cvc-dl .wb-ico { width: 17px; height: 17px; }
.cvc-dl:hover { background: var(--paper-3); color: var(--azure-ink); }
.cvc-dl:focus-visible { outline: 2px solid var(--azure); }
.cvc-dl.warn { color: var(--verm-ink); }
.cvc-dl:disabled { opacity: 0.6; cursor: default; }
/* 已删除：虚线框、透明底，没有下载钮；不在文件夹里 / 电脑离线：整卡淡下去、不可点（已有首帧保留）。 */
.cvc[data-state='missing'] { border: 1px dashed var(--ink-faint); background: transparent; }
.cvc[data-state='offline'], .cvc[data-state='outside'] { opacity: 0.6; }
@media (max-width: 480px) { .cvc { --w: 260px; } }
@media (prefers-reduced-motion: reduce) { .cvc-shim { animation: none; } .cvc-frame video { transition: none; } }
</style>
