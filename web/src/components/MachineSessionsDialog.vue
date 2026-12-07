<script setup lang="ts">
// 一台电脑上还没结束的会话，单独一个弹框。从设备卡片上「n 个会话进行中」的数字、或右栏「会话」一行的「查看」打开。
// 数字和列表只读服务端的同一份清单（GET /machines/:id/unfinished，与机群帧里的 upgradeBlockers 同源）：
// 这台电脑的接入程序还没报清单（blockersKnown 不为真）时不写数字，更不写 0，列出服务端认得的未结束会话。
// 有更新在等时，那句话放在弹框顶上，下面列的正是在等的这几个。每行点了跳到那个会话；行尾「结束」先行内确认一次。
// 清单变了（机群帧带来新的 upgradeBlockers、或这里有会话结束了）就重读一遍，结束了的那一行随之消失。
// Esc、点遮罩都关；Esc 先收行内确认（util/layerStack 只收最上面一层）。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { listUnfinished, type UnfinishedList } from '../api/machinePurposes'
import MachineSessionList from './MachineSessionList.vue'
import { t, tn } from '../i18n'
import { machineUpdateNote } from '../util/machineUpgrade'
import { useFleetStore } from '../stores/fleet'
import { useSessionStore } from '../stores/session'
import { pushLayer } from '../util/layerStack'
import { lineOfBlocker, lineOfUnfinished, type SessionLine } from '../util/sessionLine'
import type { Machine } from '../wire/view'

const props = defineProps<{ machine: Machine; name: string; pending?: string }>()
const emit = defineEmits<{ close: [] }>()
const fleet = useFleetStore()
const { killStates } = storeToRefs(useSessionStore())
const card = ref<HTMLElement | null>(null)

const list = ref<UnfinishedList | null>(null)
const phase = ref<'loading' | 'ready' | 'failed'>('loading')
let seq = 0
async function load() {
  const mine = ++seq
  try {
    const out = await listUnfinished(props.machine.id)
    if (mine !== seq) return
    list.value = out
    phase.value = 'ready'
  } catch {
    if (mine !== seq) return
    phase.value = list.value ? 'ready' : 'failed'
  }
}

const known = computed(() => !!list.value?.blockersKnown || !!props.machine.updateState)
const lines = computed<SessionLine[]>(() => {
  const l = list.value
  if (!l) return []
  const local = (id: string) => fleet.sessions.find((s) => s.id === id)
  // 服务端按「正在工作 / 空闲」分好了就把开着的都列出来（空闲的对话也会在更新时断开）；旧版只列拦住更新的那几个。
  if (props.machine.updateState) {
    return [...l.sessions.map((s) => lineOfUnfinished(s, local(s.sessionId))), ...l.updateBlockers.filter((b) => b.jobId && !b.sessionId).map(lineOfBlocker)]
  }
  if (l.blockersKnown) return l.updateBlockers.map((b) => (b.session ? lineOfUnfinished(b.session, local(b.session.sessionId)) : lineOfBlocker(b)))
  return l.sessions.map((s) => lineOfUnfinished(s, local(s.sessionId)))
})

// 机群帧里这台电脑的清单变了，或这里发起的关闭有了结果，都重读。
const blockerSig = computed(() => `${props.machine.upgradeBlockersKnown ? 1 : 0}:${(props.machine.upgradeBlockers ?? []).map((b) => b.sessionId ?? b.jobId).join(',')}`)
const doneSig = computed(() => Object.values(killStates.value).filter((k) => k?.phase === 'completed').length)
watch([blockerSig, doneSig], () => void load())

// 新版服务端有更新状态时，顶上那句直接说它的处境（忙 / 空闲），与设备页「更新」块是同一句话。
const updateNote = computed(() => {
  const note = machineUpdateNote(props.machine)
  if (!note || !['busy', 'idle'].includes(props.machine.updateState ?? '')) return ''
  const n = note.params.n
  return typeof n === 'number' ? tn(note.key, n) : t(note.key, note.params)
})

let pop: (() => void) | null = null
onMounted(() => {
  void load()
  pop = pushLayer({ inside: () => [card.value], close: () => emit('close'), modal: true })
  card.value?.focus({ preventScroll: true })
})
onBeforeUnmount(() => pop?.())
</script>

<template>
  <Teleport to="body">
    <div class="msd-mask" data-testid="machine-sessions-dialog" @click.self="emit('close')">
      <section ref="card" class="msd" role="dialog" aria-modal="true" :aria-label="t('dev.sess.dialogTitle', { name })" tabindex="-1">
        <header class="msd-head">
          <h2>{{ t('dev.sess.dialogTitle', { name }) }}<b v-if="known && lines.length" data-testid="msd-count">{{ lines.length }}</b></h2>
          <button type="button" class="msd-x" :aria-label="t('dev.sess.close')" @click="emit('close')"><i class="wb-ico" style="--src: url(/icons/wb/close.svg)" aria-hidden="true"></i></button>
        </header>
        <p v-if="updateNote" class="msd-up" data-testid="dev-update-wait">{{ updateNote }}</p>
        <p v-else-if="pending && known && lines.length" class="msd-up" data-testid="dev-update-wait">{{ t('dev.sess.updateWait', { v: pending, n: lines.length }) }}</p>
        <div class="msd-body">
          <p v-if="phase === 'loading'" class="msd-none" role="status">{{ t('dev.sess.loading') }}</p>
          <p v-else-if="phase === 'failed'" class="msd-none" role="alert" data-testid="msd-failed">
            {{ t('dev.sess.loadFailed') }} <button type="button" class="msd-retry" @click="load">{{ t('dev.sess.retry') }}</button>
          </p>
          <MachineSessionList v-else-if="lines.length" :lines="lines" endable @open="emit('close')" />
          <p v-else class="msd-none" data-testid="msd-none">{{ t('dev.sess.none') }}</p>
        </div>
      </section>
    </div>
  </Teleport>
</template>

<style scoped>
.msd-mask { position: fixed; inset: 0; z-index: var(--z-dialog); display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(var(--mask-rgb), .4); }
.msd {
  display: flex; flex-direction: column; width: min(560px, 100%); max-height: min(640px, calc(100dvh - 40px)); box-sizing: border-box;
  padding: 18px 18px 12px; color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 16px;
  box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); outline: 0;
}
.msd-head { display: flex; align-items: center; gap: 8px; margin-bottom: 10px; }
.msd-head h2 { flex: 1; display: flex; align-items: center; gap: 8px; min-width: 0; margin: 0; font-size: 16px; font-weight: 600; }
.msd-head h2 b { padding: 0 8px; font-size: 12px; font-weight: 600; line-height: 20px; border-radius: 999px; background: var(--paper-3); color: var(--ink-2); }
.msd-x { display: grid; place-items: center; width: 28px; height: 28px; padding: 0; color: var(--ink-2); background: none; border: 0; border-radius: 8px; cursor: pointer; }
.msd-x:hover { background: var(--paper-3); }
.msd-x .wb-ico { width: 13px; height: 13px; }
.msd-up { margin: 0 0 10px; padding: 8px 10px; font-size: 12.5px; line-height: 1.6; color: var(--ink-2); background: var(--paper-3); border-radius: 8px; }
.msd-body { min-height: 0; overflow-y: auto; margin: 0 -8px; padding: 0 8px; }
.msd-retry { padding: 0; font: inherit; color: var(--azure-ink); background: none; border: 0; cursor: pointer; text-decoration: underline; }
.msd-none { margin: 8px 0; font-size: 13px; color: var(--ink-faint); }
</style>
