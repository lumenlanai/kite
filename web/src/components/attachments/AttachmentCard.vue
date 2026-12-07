<script setup lang="ts">
// 一个附件的卡片：输入框上方与对话气泡里用同一张卡。
// 图片 → 缩略图；视频 → 首帧；文本 / 代码 → 头几行；其它 → 类型图标 + 文件名 + 大小。
// removable 时右上角一个「×」；上传中的转圈、没传上去的提示只占缩略区，文件名照常显示。
import { computed } from 'vue'
import { t } from '../../i18n'
import { formatSize, iconFor, previewKind } from '../../util/attachmentKind'

const props = defineProps<{
  name: string
  url?: string
  mime?: string
  size?: number
  /** 文本 / 代码的头几行（由调用方读好）。 */
  head?: string
  state?: 'ready' | 'uploading' | 'failed'
  removable?: boolean
  /** 对话气泡里：整张卡可点，点开看大图 / 文件预览（上传中、没传上去的卡不可点）。 */
  viewable?: boolean
}>()
const emit = defineEmits<{ remove: []; retry: []; view: [e: MouseEvent] }>()
const kind = computed(() => {
  const k = previewKind(props.name, props.mime)
  if ((k === 'image' || k === 'video') && !props.url) return 'icon'
  if (k === 'text' && !props.head) return 'icon'
  return k
})
// 视频只取首帧：#t=0.1 让浏览器停在第一帧，不自动播放。
const videoSrc = computed(() => (props.url ? `${props.url}#t=0.1` : ''))
</script>

<template>
  <div class="cac" :class="[`k-${kind}`, { removable, failed: state === 'failed', busy: state === 'uploading' }]" :title="name" data-testid="attachment-card" :data-kind="kind" :data-state="state ?? 'ready'">
    <span v-if="kind === 'image'" class="cac-thumb cac-slot" data-testid="attachment-thumb">
      <img :src="url" :alt="name" loading="lazy" />
      <span v-if="state === 'uploading'" class="cac-veil" role="status"><i class="cac-spin" aria-hidden="true"></i><span class="sr">{{ t('att.uploading') }}</span></span>
      <button v-else-if="state === 'failed'" type="button" class="cac-veil cac-fail" @click="emit('retry')">{{ t('att.failed') }}</button>
    </span>
    <span v-else-if="kind === 'video'" class="cac-thumb cac-slot cac-video" data-testid="attachment-thumb">
      <video :src="videoSrc" preload="metadata" muted playsinline aria-hidden="true"></video>
      <i v-if="state !== 'uploading'" class="wb-ico cac-play" style="--src: url(/icons/chat/video.svg)" aria-hidden="true"></i>
      <span v-if="state === 'uploading'" class="cac-veil" role="status"><i class="cac-spin" aria-hidden="true"></i><span class="sr">{{ t('att.uploading') }}</span></span>
      <button v-else-if="state === 'failed'" type="button" class="cac-veil cac-fail" @click="emit('retry')">{{ t('att.failed') }}</button>
    </span>
    <span v-else-if="kind === 'text'" class="cac-text">
      <span class="cac-slot cac-head" data-testid="attachment-thumb">
        <pre>{{ head }}</pre>
        <span v-if="state === 'uploading'" class="cac-veil" role="status"><i class="cac-spin" aria-hidden="true"></i><span class="sr">{{ t('att.uploading') }}</span></span>
        <button v-else-if="state === 'failed'" type="button" class="cac-veil cac-fail" @click="emit('retry')">{{ t('att.failed') }}</button>
      </span>
      <span class="cac-name" data-testid="attachment-name">{{ name }}</span>
    </span>
    <span v-else class="cac-file">
      <span class="cac-slot cac-ic-slot" data-testid="attachment-thumb">
        <i v-if="state === 'uploading'" class="cac-spin" role="status" :aria-label="t('att.uploading')"></i>
        <i v-else class="wb-ico cac-ic" :style="{ '--src': `url(${iconFor(name)})` }" aria-hidden="true"></i>
      </span>
      <span class="cac-meta">
        <span class="cac-name" data-testid="attachment-name">{{ name }}</span>
        <button v-if="state === 'failed'" type="button" class="cac-retry" @click="emit('retry')">{{ t('att.failed') }}</button>
        <span v-else class="cac-size">{{ formatSize(size) }}</span>
      </span>
    </span>
    <button
      v-if="viewable && state !== 'uploading' && state !== 'failed'"
      type="button"
      class="cac-view"
      :aria-label="`${t('att.view')} ${name}`"
      :title="t('att.view')"
      data-testid="attachment-view"
      @click="emit('view', $event)"
    ></button>
    <button v-if="removable" type="button" class="cac-x" :aria-label="`${t('att.remove')} ${name}`" :title="t('att.remove')" data-testid="attachment-remove" @click="emit('remove')">
      <i class="wb-ico" style="--src: url(/icons/wb/close.svg)" aria-hidden="true"></i>
    </button>
  </div>
</template>

<style scoped>
.cac { position: relative; flex: none; height: 64px; max-width: 220px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper-2); overflow: hidden; }
.cac.k-image, .cac.k-video { width: 64px; }
.cac-slot { position: relative; display: block; }
.cac-thumb { width: 100%; height: 100%; }
.cac-thumb img { display: block; width: 100%; height: 100%; object-fit: cover; }
.cac-video { position: relative; background: #000; }
.cac-video video { width: 100%; height: 100%; object-fit: cover; display: block; }
.cac-play { position: absolute; left: 50%; top: 50%; width: 18px; height: 18px; margin: -9px 0 0 -9px; color: #fff; filter: drop-shadow(0 1px 2px rgba(0, 0, 0, .5)); }
.cac.k-text { width: 168px; }
.cac-text { display: flex; flex-direction: column; height: 100%; }
.cac-head { flex: 1; min-height: 0; }
.cac-text pre { height: 100%; margin: 0; padding: 5px 8px 0; overflow: hidden; font: 9.5px/1.35 var(--mono); color: var(--ink-2); white-space: pre; background: var(--paper-3); }
.cac-text .cac-name { padding: 2px 8px 3px; font-size: 11px; border-top: 1px solid var(--line-2); }
.cac-file { display: flex; align-items: center; gap: 9px; height: 100%; padding: 0 14px 0 11px; min-width: 150px; }
/* 右上角的 × 占 3+20px：可移除的卡给文件名让出这一块，长名在 × 左边截断 */
.cac.removable .cac-file { padding-right: 28px; }
.cac-ic-slot { flex: none; display: flex; align-items: center; justify-content: center; width: 22px; height: 22px; }
.cac-ic { width: 22px; height: 22px; color: var(--azure-ink); }
.cac-meta { display: flex; flex-direction: column; min-width: 0; line-height: 1.35; }
.cac-name { display: block; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 12.5px; color: var(--ink); }
.cac-size { font-size: 11px; color: var(--ink-faint); }
.cac-retry { padding: 0; border: none; background: none; font: inherit; font-size: 11px; color: var(--verm-ink); text-align: left; cursor: pointer; }
.cac-veil { position: absolute; inset: 0; display: flex; align-items: center; justify-content: center; background: color-mix(in srgb, var(--paper-2) 62%, transparent); border: none; font: inherit; }
.cac-fail { padding: 4px; font-size: 11px; line-height: 1.3; color: var(--verm-ink); cursor: pointer; text-align: center; }
.cac.failed { border-color: var(--vermilion); }
.cac-spin { width: 18px; height: 18px; border-radius: 50%; border: 2px solid var(--azure-soft); border-top-color: var(--azure); animation: cac-spin .9s linear infinite; }
@keyframes cac-spin { to { transform: rotate(360deg); } }
.cac-view { position: absolute; inset: 0; padding: 0; border: none; border-radius: inherit; background: transparent; cursor: zoom-in; }
.cac-view:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }
.cac-x { position: absolute; top: 3px; right: 3px; width: 20px; height: 20px; padding: 0; display: flex; align-items: center; justify-content: center; border: none; border-radius: 50%; color: #fff; background: rgba(24, 34, 46, .72); cursor: pointer; opacity: 0; transition: opacity .15s ease; }
.cac:hover .cac-x, .cac-x:focus-visible { opacity: 1; }
@media (hover: none) { .cac-x { opacity: 1; } }
.cac-x .wb-ico { width: 11px; height: 11px; }
.cac-x:hover { background: rgba(24, 34, 46, .9); }
.sr { position: absolute; width: 1px; height: 1px; overflow: hidden; clip: rect(0 0 0 0); }
@media (prefers-reduced-motion: reduce) { .cac-spin { animation: none; } }
</style>
