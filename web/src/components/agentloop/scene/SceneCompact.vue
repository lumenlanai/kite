<script setup lang="ts">
// 窄屏的紧凑列表：容器宽放不下舞台时换成它。与场景读同一份快照，信息等级一样：
// 先是「等你决定」整行按钮，再是目标、成员、主持、交付、已下班、提醒。行首是 avatars.webp 里该角色的 48×48 头像，
// CSS 32px 平滑缩放（离线的人灰度）。左右内边距 16px 由它自己给。
import { computed, nextTick, onMounted, watch } from 'vue'
import { agentDisplayOf, officialAgentIconOf } from '../../../util/agentDisplay'
import { agentModelLabel } from '../../../util/modelLabel'
import type { TaskWaiting } from '../../../composables/useWaitingCount'
import { t, type MessageKey } from '../../../i18n'
import type { OfficeScene, SceneMember } from './sceneModel'
import type { MemberPose } from './sceneDirector'
import { avatarRects, type Sprites } from './sceneSprites'

const props = defineProps<{
  scene: OfficeScene
  poses: MemberPose[]
  sprites: Sprites | null
  dpr: number
  waiting: TaskWaiting
  stopped: number
  hostVendor: string
}>()
const emit = defineEmits<{ activate: [kind: 'member' | 'host' | 'goal' | 'deliveries' | 'left' | 'alerts' | 'overflow', ev: Event, m?: SceneMember]; decide: [] }>()

const k = (key: string, p?: Record<string, string | number>) => t(`actionCodename.scene.${key}` as MessageKey, p)
const rows = computed(() => {
  const by = new Map(props.scene.members.map((m) => [m.key, m]))
  const keys = [...props.scene.seats.filter((x): x is string => !!x), ...props.scene.overflow]
  return keys.map((key) => ({ m: by.get(key)!, pose: props.poses.find((p) => p.key === key), look: props.scene.looks.get(key) ?? 0 })).filter((x) => !!x.m)
})
const whoOf = (m: SceneMember) => [agentDisplayOf(m.agent) ?? m.agent, agentModelLabel(m.model, m.effort)].filter(Boolean).join(' · ')
const AVATAR_CSS = 32

const avatars = new Map<string, HTMLCanvasElement>()
function setAvatar(key: string, el: unknown) {
  if (el instanceof HTMLCanvasElement) avatars.set(key, el)
  else avatars.delete(key)
}
function paint() {
  const sp = props.sprites
  if (!sp) return
  for (const { m, pose } of rows.value) {
    const el = avatars.get(m.key)
    const ctx = el?.getContext('2d')
    if (!el || !ctx || !pose) continue
    const r = avatarRects[pose.persona.species]
    if (!r) continue
    const n = Math.max(1, Math.round(AVATAR_CSS * props.dpr))
    el.width = n
    el.height = n
    ctx.imageSmoothingEnabled = true
    ctx.clearRect(0, 0, n, n)
    ctx.drawImage(sp.avatars as CanvasImageSource, r.x, r.y, r.w, r.h, 0, 0, n, n)
    el.style.filter = pose.pose.gray ? 'grayscale(1)' : ''
  }
}
onMounted(paint)
watch([() => props.sprites, rows, () => props.dpr], () => void nextTick(paint))
</script>

<template>
  <div class="scene-compact" data-testid="scene-compact">
    <button type="button" class="scene-row scene-row-desk" :data-gold="waiting.gold ? '1' : undefined" data-testid="scene-compact-desk" :disabled="!waiting.count" @click="emit('decide')">
      <b>{{ waiting.count ? k('desk.count', { n: waiting.count }) : k('desk.none') }}</b>
      <small v-if="!waiting.gold && waiting.views.length">{{ k('desk.pages', { n: waiting.views.length }) }}</small>
    </button>

    <button type="button" class="scene-row" data-testid="scene-compact-goal" @click="emit('activate', 'goal', $event)">
      <b>{{ k('goal.label') }}</b>
      <span class="scene-row-main">{{ scene.goal.brief || k('goal.none') }}</span>
      <small>{{ k('goal.met', { met: scene.goal.met, total: scene.goal.total }) }}</small>
      <i class="scene-board-bar" :style="{ '--p': scene.goal.total ? scene.goal.met / scene.goal.total : 0 }"></i>
    </button>

    <p v-if="!rows.length" class="scene-faint scene-compact-empty">{{ k('empty') }}</p>
    <ul class="scene-compact-list">
      <li v-for="x in rows" :key="x.m.key">
        <button
          type="button"
          class="scene-row scene-row-member"
          :aria-label="`${x.m.name} · ${k(`status.${x.m.status}`)}`"
          :data-key="x.m.key"
          :data-lane="x.m.laneKey"
          :data-status="x.m.status"
          :data-pose="x.pose?.pose.row"
          :data-look="x.look"
          :data-idle="x.pose?.idle ?? ''"
          data-testid="scene-member"
          @click="emit('activate', 'member', $event, x.m)"
        >
          <canvas :ref="(el) => setAvatar(x.m.key, el)" class="scene-avatar" :style="{ width: `${AVATAR_CSS}px`, height: `${AVATAR_CSS}px` }" aria-hidden="true"></canvas>
          <span class="scene-row-main"><b>{{ x.m.name }}</b><small>{{ whoOf(x.m) }}</small></span>
          <span class="scene-row-state" :data-status="x.m.status">{{ k(`status.${x.m.status}`) }}</span>
          <span v-if="officialAgentIconOf(x.m.vendor)" class="scene-badge scene-badge-inline"><img :src="officialAgentIconOf(x.m.vendor)" alt="" width="16" height="20" /></span>
        </button>
      </li>
    </ul>

    <button type="button" class="scene-row" data-testid="scene-compact-host" @click="emit('activate', 'host', $event)">
      <b>{{ k('host.title') }}</b>
      <span class="scene-row-main">{{ scene.host.present ? '' : k('host.none') }}</span>
      <small v-if="scene.host.todos">{{ k('host.todos', { n: scene.host.todos }) }}</small>
      <span v-if="scene.host.present && officialAgentIconOf(hostVendor)" class="scene-badge scene-badge-inline"><img :src="officialAgentIconOf(hostVendor)" alt="" width="16" height="20" /></span>
    </button>
    <button type="button" class="scene-row" data-testid="scene-compact-deliveries" @click="emit('activate', 'deliveries', $event)"><b>{{ k('deliveries.count', { n: scene.deliveries.length }) }}</b></button>
    <button type="button" class="scene-row" data-testid="scene-compact-left" @click="emit('activate', 'left', $event)"><b>{{ k('left.count', { n: scene.left.length }) }}</b></button>
    <button type="button" class="scene-row" data-testid="scene-compact-alerts" @click="emit('activate', 'alerts', $event)">
      <b>{{ k('alerts.title') }}</b><small v-if="stopped">{{ stopped }}</small>
    </button>
  </div>
</template>
