<script setup lang="ts">
// 一台电脑上还没结束的会话，一行一个——第一行写这个会话在做的事（交给它的任务 / 会话标题），
// 第二行是所属行动、智能体（模型 · 深度用智能体自己的叫法）、开始时间；点一行就跳到那个会话。
// 设备页「还没结束的会话」弹框与行动「设备」页签共用这一份；行怎么整理见 util/sessionLine。
// endable（只在弹框里开）：行尾一颗「结束」，行内确认一次再关闭会话（公用的 InlineConfirm，行高不变、不展开说明）。
// 「正在结束…」读会话仓里这个会话的关闭进度，不另记一份：同一个会话不会被重复发起关闭。
import { nextTick, ref } from 'vue'
import { storeToRefs } from 'pinia'
import { useRouter } from 'vue-router'
import { kite } from '../api/ws'
import InlineConfirm from './ui/InlineConfirm.vue'
import { t } from '../i18n'
import { useSessionStore } from '../stores/session'
import { listTime } from '../views/actionCenter/timeText'
import type { SessionLine } from '../util/sessionLine'
import { updateAfterText } from '../util/machineUpgrade'

withDefaults(defineProps<{ lines: SessionLine[]; showAction?: boolean; endable?: boolean }>(), { showAction: true, endable: false })
const emit = defineEmits<{ open: [] }>()
const router = useRouter()
const { killStates } = storeToRefs(useSessionStore())

const ending = (id: string) => ['sending', 'waiting'].includes(killStates.value[id]?.phase ?? '')
const endFailed = (id: string) => ['failed', 'unconfirmed'].includes(killStates.value[id]?.phase ?? '')

// 行内确认浮在「结束」的位置、向左盖住一小段：确认态下这一行的标题在按钮前省略，不被浮层截断。
// 浮层有多宽、比「结束」多出多少，展开后量一次，写成这一行标题右侧要让出的宽度。
const lis = new Map<string, HTMLElement>()
const askingId = ref<string | null>(null)
const cover = ref(0)
async function onAsk(id: string) {
  askingId.value = id
  await nextTick()
  const li = lis.get(id)
  const pop = li?.querySelector<HTMLElement>('.ic-pop')
  const end = li?.querySelector<HTMLElement>('.msl-end')
  cover.value = pop && end ? Math.max(0, pop.offsetWidth - end.offsetWidth) + 6 : 0
}
function onAskDone(id: string) {
  if (askingId.value === id) askingId.value = null
}

function go(l: SessionLine) {
  if (!l.navigable) return
  emit('open')
  void router.push({ path: '/actions', query: { session: l.id } })
}
</script>

<template>
  <ul class="msl" data-testid="machine-session-list">
    <li v-for="l in lines" :key="l.id" :ref="(el) => { if (el) lis.set(l.id, el as HTMLElement); else lis.delete(l.id) }">
      <div class="msl-line">
        <button
          type="button" class="msl-row" :class="{ asking: askingId === l.id }" :style="askingId === l.id ? { '--msl-cover': `${cover}px` } : undefined"
          :disabled="!l.navigable" data-testid="msl-row" @click="go(l)"
        >
          <span class="msl-l1">
            <i class="msl-dot" :data-state="l.waiting ? 'wait' : 'run'" aria-hidden="true"></i>
            <b class="msl-name" :title="l.name">{{ l.name }}</b>
            <span v-if="l.waiting" class="msl-wait">{{ t('msl.waiting') }}</span>
            <span v-if="l.activity" class="msl-state" :class="l.activity" data-testid="msl-activity">{{ t(l.activity === 'working' ? 'dev.update.row.working' : 'dev.update.row.idle') }}</span>
            <span v-if="!endable && l.navigable" class="msl-go" aria-hidden="true">›</span>
          </span>
          <span v-if="(showAction && l.action) || l.agent || l.startedAt || l.afterUpdate" class="msl-l2">
            <span v-if="showAction && l.action" class="msl-act" :title="l.action">{{ l.action }}</span>
            <span v-if="l.agent" class="msl-agent">{{ l.agent }}</span>
            <span v-if="l.afterUpdate" class="msl-after" :class="l.afterUpdate" data-testid="msl-after">{{ updateAfterText(l.afterUpdate, l.notResumedReason) }}</span>
            <span v-if="l.startedAt" class="msl-at">{{ t('msl.started', { time: listTime(l.startedAt) }) }}</span>
          </span>
          <span v-if="endFailed(l.id)" class="msl-fail" role="status" data-testid="msl-end-failed">{{ t('dev.sess.endFailed') }}</span>
        </button>
        <InlineConfirm
          v-if="endable && l.endable" class="msl-end" testid="msl-end" float
          :label="t('dev.sess.end')" :confirm-label="t('dev.sess.endOk')" :cancel-label="t('dev.sess.endCancel')"
          :busy="ending(l.id)" :busy-label="t('dev.sess.ending')" :aria-label="t('dev.sess.endAria', { name: l.name })"
          @open="onAsk(l.id)" @cancel="onAskDone(l.id)" @confirm="onAskDone(l.id); kite.killSession(l.id)"
        />
      </div>
    </li>
  </ul>
</template>

<style scoped>
.msl { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 2px; min-width: 0; }
.msl-line { display: flex; align-items: center; gap: 6px; min-width: 0; }
.msl-row {
  flex: 1; display: flex; flex-direction: column; gap: 2px; width: 100%; min-width: 0; box-sizing: border-box;
  padding: 7px 10px; font: inherit; text-align: left; color: var(--ink-2);
  background: transparent; border: 0; border-radius: 8px; cursor: pointer;
}
.msl-row:hover:not(:disabled) { background: var(--paper-3); }
.msl-row:disabled { cursor: default; }
.msl-row:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }
.msl-l1 { display: flex; align-items: center; gap: 8px; min-width: 0; }
.msl-dot { flex: none; width: 7px; height: 7px; border-radius: 50%; background: var(--teal); }
.msl-dot[data-state='wait'] { background: var(--gold); }
.msl-name { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 13px; font-weight: 600; color: var(--ink); }
.msl-wait { flex: none; font-size: 11.5px; color: var(--gold); }
.msl-state { flex: none; font-size: 11.5px; color: var(--ink-faint); }
.msl-state.working { color: var(--gold-ink, var(--gold)); }
.msl-after.not_resumed { color: var(--ink-2); }
.msl-go { margin-left: auto; flex: none; color: var(--ink-faint); }
.msl-l2 { display: flex; flex-wrap: wrap; gap: 0 10px; padding-left: 15px; font-size: 12px; color: var(--ink-faint); min-width: 0; }
.msl-act { max-width: 100%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ink-2); }
.msl-fail { padding-left: 15px; font-size: 12px; color: var(--verm-ink, var(--vermilion)); }
.msl-at { font-variant-numeric: tabular-nums; }
.msl-row.asking .msl-l1 { padding-right: var(--msl-cover, 0px); }
/* 「结束」与浮出的确认对齐标题这一行（不论下面的第二行折成几行），浮层只压在标题行上。 */
.msl-end { flex: none; align-self: flex-start; margin-top: 3px; }
</style>
