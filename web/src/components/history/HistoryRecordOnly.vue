<script setup lang="ts">
// 没有会话的旧归档（或检索命中的旧对话）的只读页：用那段对话的记录渲染，没有「经过」页签，也不能继续。
import { ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import ChatPane from '../chat/ChatPane.vue'
import { locateArchive } from '../../api/history'
import { t } from '../../i18n'
import type { Session } from '../../wire/view'

const props = defineProps<{ archiveId: string }>()
const emit = defineEmits<{ deleted: [] }>()
const router = useRouter()

const state = ref<'loading' | 'ready' | 'gone' | 'failed'>('loading')
const session = ref<Session | null>(null)
let seq = 0
async function load() {
  const mine = ++seq
  state.value = 'loading'
  session.value = null
  try {
    const at = await locateArchive(props.archiveId)
    if (mine !== seq) return
    if (!at || !(at.sessionId || at.taskId)) {
      state.value = 'gone'
      return
    }
    if (at.taskId) {
      // 其实有会话：落到会话页。
      void router.replace({ path: '/actions', query: at.sessionId ? { task: `task:${at.taskId}`, session: at.sessionId } : { task: `task:${at.taskId}` } })
      return
    }
    const now = new Date().toISOString()
    session.value = { id: at.sessionId!, machineId: '', agent: '', vendor: '', workspace: '', running: false, startedAt: now, updatedAt: now, endedAt: now }
    state.value = 'ready'
  } catch {
    if (mine === seq) state.value = 'failed'
  }
}
watch(() => props.archiveId, load, { immediate: true })
</script>

<template>
  <section class="hro" data-testid="history-record-only">
    <ChatPane v-if="session" :key="session.id" class="hro-pane" :session="session" source="record" :record-main="false" :record-archive-id="archiveId" @deleted="emit('deleted')" />
    <div v-else class="hro-state" role="status" :data-state="state">
      <p v-if="state === 'loading'">{{ t('history.search.loading') }}</p>
      <p v-else-if="state === 'gone'">{{ t('history.record.gone') }}</p>
      <template v-else>
        <p>{{ t('history.record.failed') }}</p>
        <button type="button" class="wb-btn" @click="load">{{ t('history.record.retry') }}</button>
      </template>
    </div>
  </section>
</template>

<style scoped>
.hro { display: flex; flex-direction: column; flex: 1 1 auto; height: 100%; min-height: 0; min-width: 0; }
.hro-pane { flex: 1 1 auto; min-height: 0; }
.hro-state { display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 10px; flex: 1 1 auto; color: var(--ink-soft); font-size: 14px; }
.hro-state p { margin: 0; }
</style>
