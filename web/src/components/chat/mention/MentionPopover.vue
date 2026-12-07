<script setup lang="ts">
// 输入框里「@ 提到电脑」的清单浮层：锚在整个输入框上沿（输入框长高时跟着上移），焦点始终留在输入框里。
// 只管画：列谁、谁高亮、空态说什么由输入框（ChatComposer）算好传进来；选中与收起也只是往上报。
// 离线的电脑只显示、不能选：不在 listbox 里，键盘走不到，点了也没反应。
import { computed } from 'vue'
import AnchoredPopover from '../../AnchoredPopover.vue'
import { interpolate, locale, tn } from '../../../i18n'
import { chatMentionMessages } from '../../../i18n/chatMention'
import { humanSince } from '../../../util/format'
import { MENTION_LIST_ID, mentionOptionId, type MentionGroups, type MentionMachine } from './mentionText'

const props = defineProps<{
  open: boolean
  anchor: HTMLElement | null
  groups: MentionGroups
  /** 已经写在 @ 后面的字：名字里命中的那一段加粗。 */
  query: string
  active: number
  /** 空态：还没有连入的电脑 / 现在没有在线的；有可选的就是空串。 */
  empty: '' | 'fleet' | 'allOffline'
}>()
const emit = defineEmits<{ pick: [MentionMachine]; hover: [number]; close: [] }>()
const words = computed(() => chatMentionMessages[locale.value])

function osIcon(os?: string): string {
  return os === 'windows' ? 'os-windows' : os === 'darwin' ? 'os-macos' : os === 'linux' ? 'os-linux' : 'os-generic'
}
function nameParts(name: string): { t: string; hit: boolean }[] {
  const q = props.query.trim()
  const i = q ? name.toLowerCase().indexOf(q.toLowerCase()) : -1
  if (i < 0) return [{ t: name, hit: false }]
  return [
    { t: name.slice(0, i), hit: false },
    { t: name.slice(i, i + q.length), hit: true },
    { t: name.slice(i + q.length), hit: false },
  ].filter((p) => p.t)
}
// 名字后面那行小字：同名的电脑不止一台时显示提到名里那段区分（主机名 / 系统 / 序号），否则显示与名字不同的主机名。
// 区分段是提到名里「名字（……）」括号里的那一段；提到名不是这个形态（比名字短、或不以名字开头）时不切，退回主机名。
function subText(m: MentionMachine): string {
  if (m.label !== m.name) {
    const tag = /^（(.+)）$/.exec(m.label.startsWith(m.name) ? m.label.slice(m.name.length) : '')?.[1] ?? ''
    if (tag) return /^\d+$/.test(tag) ? `#${tag}` : tag
  }
  return m.hostname && m.hostname !== m.name ? m.hostname : ''
}
function offlineText(m: MentionMachine): string {
  const since = humanSince(m.offlineSince)
  return since ? interpolate(words.value.offlineFor, { t: since }) : words.value.offlineShort
}
const runningText = (n: number) => (n ? `${n}${tn('dev.running', n)}`.trim() : words.value.idle)
</script>

<template>
  <AnchoredPopover
    :open="open"
    :anchor="anchor"
    placement="top-start"
    match-width
    role="presentation"
    :label="words.popLabel"
    initial-focus="none"
    :restore-focus="false"
    :gap="8"
    testid="mention-pop"
    @close="emit('close')"
  >
    <div class="mpop">
      <div class="mpop-head">
        <span>{{ words.popLabel }}</span>
        <span v-if="groups.online.length" class="mpop-keys">{{ words.keys }}</span>
      </div>
      <div v-if="empty" class="mpop-empty" :data-empty="empty" data-testid="mention-empty">
        <i class="wb-ico" style="--src: url(/icons/wb/monitor.svg)" aria-hidden="true"></i>
        <div>
          <p class="mpop-empty-t">{{ empty === 'fleet' ? words.emptyFleet : words.allOffline }}</p>
          <p class="mpop-empty-s">{{ empty === 'fleet' ? words.emptyFleetHint : words.allOfflineHint }}</p>
        </div>
      </div>
      <ul v-if="groups.online.length" :id="MENTION_LIST_ID" class="mpop-list" role="listbox" :aria-label="words.popLabel" data-testid="mention-list">
        <li
          v-for="(m, i) in groups.online"
          :id="mentionOptionId(i)"
          :key="m.id"
          class="mpop-opt"
          :class="{ on: i === active }"
          role="option"
          :aria-selected="i === active"
          :data-machine="m.id"
          data-testid="mention-opt"
          @mousedown.prevent
          @mousemove="emit('hover', i)"
          @click="emit('pick', m)"
        >
          <span class="mpop-os"><i class="wb-ico" :style="{ '--src': `url(/icons/wb/${osIcon(m.os)}.svg)` }" aria-hidden="true"></i><span class="mpop-dot live" aria-hidden="true"></span></span>
          <span class="mpop-main">
            <span class="mpop-name"><template v-for="(p, k) in nameParts(m.name)" :key="k"><b v-if="p.hit">{{ p.t }}</b><template v-else>{{ p.t }}</template></template></span>
            <span v-if="subText(m)" class="mpop-host">{{ subText(m) }}</span>
          </span>
          <span v-if="m.here" class="mpop-tag here">{{ words.here }}</span>
          <span v-for="p in m.purposes.slice(0, 2)" :key="p" class="mpop-tag">{{ p }}</span>
          <span class="mpop-state">{{ runningText(m.running) }}</span>
        </li>
      </ul>
      <div v-if="groups.offline.length" class="mpop-offline" data-testid="mention-offline">
        <p class="mpop-sep">{{ words.offlineGroup }}</p>
        <div v-for="m in groups.offline" :key="m.id" class="mpop-opt off" aria-disabled="true" :data-machine="m.id" data-testid="mention-opt-offline" @mousedown.prevent>
          <span class="mpop-os"><i class="wb-ico" :style="{ '--src': `url(/icons/wb/${osIcon(m.os)}.svg)` }" aria-hidden="true"></i><span class="mpop-dot" aria-hidden="true"></span></span>
          <span class="mpop-main">
            <span class="mpop-name"><template v-for="(p, k) in nameParts(m.name)" :key="k"><b v-if="p.hit">{{ p.t }}</b><template v-else>{{ p.t }}</template></template></span>
            <span v-if="subText(m)" class="mpop-host">{{ subText(m) }}</span>
          </span>
          <span class="mpop-state">{{ offlineText(m) }}</span>
        </div>
      </div>
    </div>
  </AnchoredPopover>
</template>

<style scoped>
.mpop { padding: 4px; }
.mpop-head { display: flex; align-items: baseline; justify-content: space-between; gap: 12px; padding: 4px 8px 6px; font-size: 12px; font-weight: 600; color: var(--ink-2); }
.mpop-keys { font-weight: 400; color: var(--ink-faint); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.mpop-list { list-style: none; margin: 0; padding: 0; max-height: 276px; overflow: auto; }
.mpop-offline { max-height: 132px; overflow: auto; }
.mpop-sep { margin: 4px 0 0; padding: 8px 8px 4px; font-size: 11.5px; color: var(--ink-faint); border-top: 1px solid var(--line-2); }
.mpop-empty + .mpop-offline .mpop-sep { border-top: 0; }
.mpop-opt { display: flex; align-items: center; gap: 8px; min-height: 40px; padding: 5px 8px; border-radius: 8px; cursor: pointer; }
.mpop-opt.off { cursor: default; }
.mpop-opt.on { background: var(--paper-3); }
.mpop-opt.off .mpop-main, .mpop-opt.off .mpop-os { opacity: .55; }
.mpop-os { position: relative; flex: none; display: inline-flex; width: 22px; height: 22px; align-items: center; justify-content: center; border-radius: 6px; background: var(--paper-3); color: var(--ink-2); }
.mpop-opt.on .mpop-os { background: var(--paper-2); }
.mpop-os .wb-ico { width: 13px; height: 13px; }
.mpop-dot { position: absolute; right: -2px; bottom: -2px; width: 8px; height: 8px; border-radius: 50%; border: 2px solid var(--paper-2); background: var(--ink-faint); }
.mpop-dot.live { background: var(--teal); }
.mpop-main { min-width: 0; flex: 1; display: flex; align-items: baseline; gap: 8px; overflow: hidden; }
.mpop-name { flex: none; max-width: 100%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 13.5px; color: var(--ink); }
.mpop-name b { font-weight: 700; color: var(--azure-ink); }
.mpop-host { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 12px; color: var(--ink-faint); }
.mpop-tag { flex: none; max-width: 110px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; padding: 1px 7px; border-radius: 999px; font-size: 11.5px; color: var(--ink-2); background: var(--paper-3); }
.mpop-opt.on .mpop-tag { background: var(--paper-2); }
/* 「这个对话在这台上」是认人的关键信息，整句显示不省略；其余用途标签仍可省略。 */
.mpop-tag.here { max-width: none; overflow: visible; text-overflow: clip; color: var(--azure-ink); background: var(--azure-wash); }
.mpop-state { flex: none; min-width: 64px; text-align: right; font-size: 12px; color: var(--ink-faint); white-space: nowrap; }
.mpop-empty { display: flex; gap: 10px; align-items: flex-start; padding: 12px 10px 14px; }
.mpop-empty > .wb-ico { width: 18px; height: 18px; margin-top: 1px; color: var(--ink-faint); }
.mpop-empty-t { margin: 0; font-size: 13.5px; color: var(--ink); }
.mpop-empty-s { margin: 3px 0 0; font-size: 12.5px; color: var(--ink-2); }
@media (max-width: 720px) {
  /* 名字后面那行小字不藏：同名电脑靠它分得开（它本身会省略号截断）。 */
  .mpop-keys { display: none; }
  .mpop-tag:not(.here) { display: none; }
}
</style>
