<script setup lang="ts">
// 设置 · 通知渠道：已安装的通知插件、订阅开关 / 事件与测试。渠道清单与能力由插件清单决定，这里不列任何提供方。
// 安全红线：群消息只说明发生了什么并附深链，授权操作仍要回云鸢过操作密码门，不能在群里直接批准。
import { onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { t, type MessageKey } from '../../i18n'
import { lt } from '../../util/opsFormat'
import { toastError, toastSuccess } from '../../composables/useToast'
import { pluginsLink } from '../plugins/pluginsLink'
import NotifyChannelDialog from './NotifyChannelDialog.vue'
import {
  confirmNotifyDuplicates,
  listNotifyChannels,
  notifyChannelErrorText,
  testNotifyChannel,
  type NotifyChannel,
  type NotifyEvent,
} from '../../api/notifyChannels'

// 左导航摘要（「群机器人 N 个」）由父弹框渲染，故渠道数经 emit 上报；拉取失败上报 'error'，不谎报 0。
const emit = defineEmits<{ count: [number | 'error'] }>()

const router = useRouter()
const route = useRoute()
const channels = ref<NotifyChannel[]>([])
const skippedDuplicates = ref(0)
const loading = ref(true)
const error = ref('')
const testing = ref('')
const confirming = ref(false)
const editing = ref<NotifyChannel | null>(null)

async function load() {
  loading.value = true
  error.value = ''
  try {
    const res = await listNotifyChannels()
    channels.value = res.channels
    skippedDuplicates.value = res.skippedDuplicates
    emit('count', res.channels.length)
  } catch (e) {
    error.value = notifyChannelErrorText(e, t('notify.channels.err.load'))
    emit('count', 'error')
  } finally {
    loading.value = false
  }
}
onMounted(load)

type ChannelState = 'needsConnect' | 'error' | 'active' | 'off'
function stateOf(ch: NotifyChannel): ChannelState {
  if (!ch.connected) return 'needsConnect'
  if (!ch.enabled) return 'off'
  if (ch.lastErrorCode) return 'error'
  return 'active'
}
function stateLabel(ch: NotifyChannel): string {
  return t(`notify.channels.state.${stateOf(ch)}` as MessageKey)
}
function eventLabel(ev: NotifyEvent): string {
  return t(`notify.channels.event.${ev}` as MessageKey)
}
function goPlugins(extra: Record<string, string> = {}) {
  void router.push(pluginsLink(extra, { path: route.path, query: route.query }))
}
function connect(ch: NotifyChannel) {
  goPlugins({ plugin: ch.installId, open: 'connect' })
}
function onSaved(saved: NotifyChannel) {
  channels.value = channels.value.map((c) => (c.installId === saved.installId ? saved : c))
  editing.value = null
  toastSuccess(t('notify.channels.saved'))
}
async function confirmDuplicates() {
  if (confirming.value) return
  confirming.value = true
  try {
    const n = await confirmNotifyDuplicates()
    skippedDuplicates.value = Math.max(0, skippedDuplicates.value - n)
    if (skippedDuplicates.value === 0) toastSuccess(t('notify.channels.confirmedDuplicates'))
  } catch (e) {
    toastError(notifyChannelErrorText(e, t('notify.channels.err.save')))
  } finally {
    confirming.value = false
  }
}
async function testChannel(ch: NotifyChannel) {
  if (testing.value) return
  testing.value = ch.installId
  try {
    const res = await testNotifyChannel(ch.installId)
    if (res.ok) {
      const current = channels.value.find((item) => item.installId === ch.installId)
      if (current) {
        current.lastErrorCode = undefined
        current.lastErrorAt = undefined
      }
      toastSuccess(t('notify.channels.testOk'))
    } else toastError(notifyChannelErrorText(res.errorCode, t('notify.channels.err.test')))
  } catch (e) {
    toastError(notifyChannelErrorText(e, t('notify.channels.err.test')))
  } finally {
    testing.value = ''
  }
}
</script>

<template>
  <div class="sn" data-testid="notify-settings">
    <div class="sn-top">
      <div class="sn-top-text">
        <p class="sn-note">{{ t('notify.channels.redline') }}</p>
        <p v-if="skippedDuplicates > 0" class="sn-skip" role="status" data-testid="notify-skipped">
          {{ t('notify.channels.skippedDuplicates', { n: skippedDuplicates }) }}
          <button type="button" class="sn-link" :disabled="confirming" data-testid="notify-confirm-duplicates" @click="confirmDuplicates">
            {{ confirming ? t('notify.channels.confirmingDuplicates') : t('notify.channels.confirmDuplicates') }}
          </button>
        </p>
      </div>
      <button
        v-if="!loading && !error && channels.length"
        type="button"
        class="sn-btn"
        data-testid="notify-add"
        @click="goPlugins()"
      >
        {{ t('notify.channels.add') }}
      </button>
    </div>

    <div v-if="loading" class="sn-msg" aria-busy="true">{{ t('common.loading') }}</div>
    <div v-else-if="error" class="sn-msg err" role="alert" data-testid="notify-error">{{ error }}</div>
    <div v-else-if="!channels.length" class="sn-empty" data-testid="notify-empty">
      <p>{{ t('notify.channels.empty') }}</p>
      <button type="button" class="sn-btn primary" data-testid="notify-install-plugin" @click="goPlugins()">
        {{ t('notify.channels.installPlugin') }}
      </button>
    </div>
    <div v-else class="sn-table" role="table" :aria-label="t('notify.channels.title')">
      <div class="sn-row sn-head" role="row">
        <span role="columnheader">{{ t('notify.channels.col.name') }}</span>
        <span role="columnheader">{{ t('notify.channels.col.state') }}</span>
        <span role="columnheader">{{ t('notify.channels.col.events') }}</span>
        <span role="columnheader">{{ t('notify.channels.col.actions') }}</span>
      </div>
      <div class="sn-body" role="rowgroup" data-testid="notify-body">
        <div v-for="ch in channels" :key="ch.installId" class="sn-row" role="row" data-testid="notify-channel-row">
          <span class="sn-name" role="cell">
            {{ lt(ch.title) }}
            <span v-if="ch.skippedTotal" class="sn-count" data-testid="notify-skipped-total">
              {{ t('notify.channels.skippedTotal', { n: ch.skippedTotal }) }}
            </span>
            <span v-if="ch.pendingMigration" class="sn-pending" data-testid="notify-pending-migration">
              {{ ch.pendingMigrationReason === 'connect_method_unavailable' ? t('notify.channels.pendingUnsupported') : t('notify.channels.pendingReconnect') }}
            </span>
          </span>
          <span class="sn-state" role="cell" :data-state="stateOf(ch)">{{ stateLabel(ch) }}</span>
          <span class="sn-events" role="cell">
            <span v-for="ev in ch.events" :key="ev" class="sn-ev">{{ eventLabel(ev) }}</span>
            <span v-if="!ch.events.length" class="sn-dash">—</span>
          </span>
          <span class="sn-acts" role="cell">
            <button v-if="ch.connected" type="button" class="sn-link" data-testid="notify-configure" @click="editing = ch">
              {{ t('notify.channels.configure') }}
            </button>
            <button v-else type="button" class="sn-link" data-testid="notify-connect" @click="connect(ch)">
              {{ t('notify.channels.connect') }}
            </button>
            <button
              v-if="ch.connected"
              type="button"
              class="sn-link"
              data-testid="notify-test"
              :disabled="testing === ch.installId"
              @click="testChannel(ch)"
            >
              {{ testing === ch.installId ? t('notify.channels.testing') : t('notify.channels.test') }}
            </button>
          </span>
        </div>
      </div>
    </div>

    <NotifyChannelDialog :open="!!editing" :channel="editing" @close="editing = null" @saved="onSaved" />
  </div>
</template>

<style scoped>
.sn-count {
  display: block;
  font-size: 12px;
  color: var(--ink-faint);
}
.sn {
  display: flex;
  flex-direction: column;
  gap: 12px;
  box-sizing: border-box;
  height: 100%;
  min-height: 0;
  padding: 16px 22px 18px;
  container-type: inline-size;
}
.sn-top {
  flex: none;
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 14px;
}
.sn-top-text {
  min-width: 0;
}
.sn-note {
  margin: 0;
  padding: 8px 12px;
  border-radius: 8px;
  background: var(--paper-3);
  color: var(--ink-faint);
  font-size: 12.5px;
  line-height: 1.6;
}
.sn-skip {
  margin: 8px 0 0;
  color: var(--ink-2);
  font-size: 12.5px;
  line-height: 1.5;
}
.sn-msg {
  padding: 20px 0;
  color: var(--ink-faint);
  font-size: 13px;
}
.sn-msg.err {
  color: var(--vermilion);
}
.sn-empty {
  flex: 1 1 auto;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 12px;
  padding: 24px 0;
  text-align: center;
  color: var(--ink-2);
  font-size: 13px;
}
.sn-empty p {
  margin: 0;
  max-width: 34em;
  line-height: 1.65;
}
.sn-table {
  flex: 1 1 auto;
  min-height: 0;
  display: flex;
  flex-direction: column;
  overflow: hidden;
  border: 1px solid var(--line);
  border-radius: 10px;
  background: var(--paper-2);
}
.sn-row {
  display: grid;
  grid-template-columns: minmax(0, 1.2fr) 96px minmax(0, 1.4fr) 148px;
  align-items: center;
  gap: 12px;
  min-height: 52px;
  padding: 0 14px;
  border-top: 1px solid var(--line-2);
  font-size: 13px;
  color: var(--ink);
}
.sn-head {
  flex: none;
  min-height: 36px;
  border-top: 0;
  background: var(--paper-3);
  font-size: 12px;
  color: var(--ink-2);
}
.sn-body {
  flex: 1 1 auto;
  min-height: 0;
  overflow-y: auto;
  scrollbar-gutter: stable;
}
.sn-body .sn-row:first-child {
  border-top: 0;
}
.sn-name {
  min-width: 0;
  font-weight: 600;
  overflow-wrap: anywhere;
}
.sn-state {
  color: var(--ink-2);
  font-size: 12.5px;
}
.sn-state[data-state='active'] {
  color: var(--azure-strong);
}
.sn-state[data-state='needsConnect'] {
  color: var(--gold-ink);
}
.sn-state[data-state='error'] {
  color: var(--vermilion);
}
.sn-state[data-state='off'] {
  color: var(--ink-faint);
}
.sn-events {
  display: flex;
  flex-wrap: wrap;
  gap: 5px;
  min-width: 0;
}
.sn-ev {
  padding: 2px 7px;
  border: 1px solid var(--azure-soft);
  border-radius: 5px;
  background: var(--azure-wash);
  color: var(--azure);
  font-size: 11.5px;
  line-height: 1.45;
}
.sn-dash {
  color: var(--ink-faint);
}
.sn-acts {
  display: flex;
  justify-content: flex-end;
  gap: 12px;
}
.sn-link {
  padding: 4px 0;
  border: 0;
  background: none;
  color: var(--azure);
  font: inherit;
  font-size: 12.5px;
  white-space: nowrap;
  cursor: pointer;
}
.sn-link:hover:not(:disabled) {
  text-decoration: underline;
}
.sn-link:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
.sn-btn {
  flex: none;
  font-family: inherit;
  font-size: 12.5px;
  min-height: 32px;
  padding: 6px 14px;
  border: 1px solid var(--line);
  border-radius: 7px;
  background: var(--paper-2);
  color: var(--ink-2);
  white-space: nowrap;
  cursor: pointer;
}
.sn-btn:hover:not(:disabled) {
  border-color: var(--azure-soft);
  color: var(--azure);
}
.sn-btn.primary {
  background: var(--azure);
  border-color: var(--azure);
  color: var(--on-accent);
}
.sn-btn.primary:hover:not(:disabled) {
  background: var(--azure-strong);
  color: var(--on-accent);
}
@container (max-width: 620px) {
  .sn-head {
    display: none;
  }
  .sn-row {
    grid-template-columns: minmax(0, 1fr) auto;
    grid-template-rows: auto auto;
    row-gap: 4px;
    padding-top: 10px;
    padding-bottom: 10px;
  }
  .sn-name {
    grid-column: 1;
    grid-row: 1;
  }
  .sn-state {
    grid-column: 2;
    grid-row: 1;
    text-align: right;
  }
  .sn-events {
    grid-column: 1 / 2;
    grid-row: 2;
  }
  .sn-acts {
    grid-column: 2;
    grid-row: 2;
  }
  .sn-top {
    flex-wrap: wrap;
  }
}
@media (max-width: 720px) {
  .sn {
    padding: 14px 16px 16px;
  }
}
</style>
