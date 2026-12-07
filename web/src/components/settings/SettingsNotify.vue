<script setup lang="ts">
// 设置·通知：控制台管理群机器人 webhook——把跨机待授权等事件出站推到
// 飞书 / 企业微信 / 钉钉群。内容承自 NotifySettingsView（原路由 /notify-settings，从通知抽屉右上角
// 齿轮整页跳进——即用户反馈的「右上角还隐藏了设置」）。迁入后逻辑逐字等价，不动 relay 契约。
// 安全红线（design §Q3）：群消息只带上下文 + 深链回控制台过操作密码门批，**不在群内一键批准**——
// 本页只是渠道配置，批准动作仍在授权中心。
import { computed, onMounted, ref, watch } from 'vue'
import { t } from '../../i18n'
import ConfirmDialog from '../ConfirmDialog.vue'
import {
  listOutboundChannels,
  createOutboundChannel,
  patchOutboundChannel,
  deleteOutboundChannel,
  testOutboundChannel,
  type OutboundChannel,
  type OutboundProvider,
  type OutboundEvent,
  outboundErrorText,
} from '../../api/notifyOutbound'

// 左导航摘要（「群机器人 N 个」）由父弹框渲染，故渠道数经 emit 上报。
// 三态而非纯数字：拉取失败必须上报 'error'，不能让摘要停在「0 个」——那是**谎报**（用户会以为自己
// 没配渠道，实际是没读出来）。首版 watch(immediate:true) 正是这个坑：挂载即 emit(0)，失败也是 0。
const emit = defineEmits<{ count: [number | 'error'] }>()

const PROVIDERS: OutboundProvider[] = ['feishu', 'wecom', 'dingtalk']
const EVENTS: OutboundEvent[] = ['authz_pending', 'delegation_done', 'delegation_failed', 'machine_offline']

const channels = ref<OutboundChannel[]>([])
const loading = ref(true)
const error = ref('')
const busy = ref(false)

// 非 immediate：挂载时还没拉到数据，此刻 emit 0 就是谎报。首次上报由 load() 成功/失败分支显式发出
// （load 成功且返回空数组时 length 恒 0、watch 不触发，故必须显式 emit）；此后 CRUD 改动由本 watch 跟进。
watch(() => channels.value.length, (n) => {
  if (!error.value) emit('count', n)
})

// 轻提示（成功 / 失败诚实可见）。
const notice = ref('')
const noticeErr = ref(false)
let noticeTimer: ReturnType<typeof setTimeout> | null = null
function notify(msg: string, isErr = false) {
  notice.value = msg
  noticeErr.value = isErr
  if (noticeTimer) clearTimeout(noticeTimer)
  noticeTimer = setTimeout(() => (notice.value = ''), 4000)
}

function providerLabel(p: OutboundProvider): string {
  return t(`notifyOut.provider.${p}`)
}
function eventLabel(e: OutboundEvent): string {
  return t(`notifyOut.event.${e}`)
}

async function load() {
  loading.value = true
  error.value = ''
  try {
    channels.value = await listOutboundChannels()
    emit('count', channels.value.length) // 显式：空数组时 watch 不触发，靠它摘要才不卡「加载中」
  } catch (e) {
    error.value = outboundErrorText(e, t('err.outbound.list'))
    emit('count', 'error') // 失败诚实上报，摘要不得停在「0 个」谎报
  } finally {
    loading.value = false
  }
}
onMounted(load)

// ── 新增渠道表单 ──
const adding = ref(false)
const form = ref<{ provider: OutboundProvider; webhookUrl: string; secret: string; events: OutboundEvent[] }>({
  provider: 'feishu',
  webhookUrl: '',
  secret: '',
  events: ['authz_pending'],
})
function startAdd() {
  form.value = { provider: 'feishu', webhookUrl: '', secret: '', events: ['authz_pending'] }
  adding.value = true
}
function cancelAdd() {
  adding.value = false
}
function toggleFormEvent(e: OutboundEvent) {
  const i = form.value.events.indexOf(e)
  if (i >= 0) form.value.events.splice(i, 1)
  else form.value.events.push(e)
}
const canSave = computed(
  () => form.value.webhookUrl.trim().startsWith('https://') && form.value.events.length > 0 && !busy.value,
)
async function submitAdd() {
  if (!canSave.value) return
  busy.value = true
  try {
    const ch = await createOutboundChannel({
      provider: form.value.provider,
      webhookUrl: form.value.webhookUrl.trim(),
      secret: form.value.secret.trim() || undefined,
      events: form.value.events.slice(),
      enabled: true,
    })
    channels.value.push(ch)
    adding.value = false
    notify(t('notifyOut.added'))
  } catch (e) {
    notify(outboundErrorText(e, t('err.outbound.create')), true)
  } finally {
    busy.value = false
  }
}

// ── 行操作 ──
async function toggleEnabled(ch: OutboundChannel) {
  const next = !ch.enabled
  try {
    await patchOutboundChannel(ch.id, { enabled: next })
    ch.enabled = next
  } catch (e) {
    notify(outboundErrorText(e, t('err.outbound.update')), true)
  }
}
// 删除二次确认：原为浏览器原生 confirm——在弹框语境里会被浏览器置顶弹窗打断，
// 且样式不受控、无法双语。改用仓内既有 ConfirmDialog（danger 语义），与其它破坏性动作一致。
const askDelete = ref<OutboundChannel | null>(null)
async function confirmDelete() {
  const ch = askDelete.value
  askDelete.value = null
  if (!ch) return
  try {
    await deleteOutboundChannel(ch.id)
    channels.value = channels.value.filter((c) => c.id !== ch.id)
    notify(t('notifyOut.deleted'))
  } catch (e) {
    notify(outboundErrorText(e, t('err.outbound.delete')), true)
  }
}
// ── 编辑已存渠道的订阅事件（BUG-13：原先只能删了重建）──
const editingId = ref('')
const editEvents = ref<OutboundEvent[]>([])
function startEditEvents(ch: OutboundChannel) {
  editingId.value = ch.id
  editEvents.value = [...ch.events]
}
function cancelEditEvents() {
  editingId.value = ''
}
function toggleEditEvent(e: OutboundEvent) {
  const i = editEvents.value.indexOf(e)
  if (i >= 0) editEvents.value.splice(i, 1)
  else editEvents.value.push(e)
}
async function saveEvents(ch: OutboundChannel) {
  if (editEvents.value.length === 0) return // 至少订阅一个事件
  const next = [...editEvents.value]
  try {
    await patchOutboundChannel(ch.id, { events: next })
    ch.events = next
    editingId.value = ''
    notify(t('notifyOut.added'))
  } catch (e) {
    notify(outboundErrorText(e, t('err.outbound.update')), true)
  }
}

const testing = ref('')
async function test(ch: OutboundChannel) {
  testing.value = ch.id
  try {
    await testOutboundChannel(ch.id)
    notify(t('notifyOut.testOk'))
  } catch (e) {
    notify(outboundErrorText(e, t('err.outbound.test')), true)
  } finally {
    testing.value = ''
  }
}
</script>

<template>
  <div class="nos" data-testid="notify-settings">
    <p class="nos-intro">{{ t('notifyOut.intro') }}</p>
    <p class="nos-note">{{ t('notifyOut.redline') }}</p>

    <!-- 轻提示 -->
    <div v-if="notice" class="nos-notice" :class="{ err: noticeErr }" role="status">{{ notice }}</div>

    <div v-if="loading" class="nos-msg">{{ t('common.loading') }}</div>
    <div v-else-if="error" class="nos-msg err">{{ error }}</div>
    <template v-else>
      <!-- 渠道列表 -->
      <section v-if="channels.length" class="nos-list">
        <div v-for="ch in channels" :key="ch.id" class="nos-card" :class="{ off: !ch.enabled }" data-testid="nos-channel">
          <div class="nos-card-top">
            <span class="nos-prov">{{ providerLabel(ch.provider) }}</span>
            <label class="nos-toggle">
              <input type="checkbox" :checked="ch.enabled" @change="toggleEnabled(ch)" />
              <span>{{ ch.enabled ? t('notifyOut.enabled') : t('notifyOut.disabled') }}</span>
            </label>
          </div>
          <div class="nos-url mono">{{ ch.webhookUrlMasked }}<span v-if="ch.hasSecret" class="nos-signed">· {{ t('notifyOut.signed') }}</span></div>
          <!-- 订阅事件：只读芯片 + 编辑入口（BUG-13）；编辑态展开勾选 + 保存/取消。 -->
          <template v-if="editingId === ch.id">
            <div class="nos-edit-events" data-testid="nos-edit-events">
              <label v-for="e in EVENTS" :key="e" class="nos-check">
                <input type="checkbox" :checked="editEvents.includes(e)" @change="toggleEditEvent(e)" />
                <span>{{ eventLabel(e) }}</span>
              </label>
            </div>
            <div class="nos-acts">
              <button type="button" class="nos-btn" @click="cancelEditEvents">{{ t('common.cancel') }}</button>
              <button type="button" class="nos-btn primary" :disabled="editEvents.length === 0" data-testid="nos-save-events" @click="saveEvents(ch)">
                {{ t('notifyOut.saveEvents') }}
              </button>
            </div>
          </template>
          <template v-else>
            <div class="nos-events">
              <span v-for="e in ch.events" :key="e" class="nos-ev">{{ eventLabel(e) }}</span>
              <button type="button" class="nos-ev-edit" data-testid="nos-edit-events-btn" @click="startEditEvents(ch)">{{ t('notifyOut.editEvents') }}</button>
            </div>
            <div class="nos-acts">
              <button type="button" class="nos-btn" :disabled="testing === ch.id" @click="test(ch)">
                {{ testing === ch.id ? t('notifyOut.testing') : t('notifyOut.test') }}
              </button>
              <button type="button" class="nos-btn danger" @click="askDelete = ch">{{ t('notifyOut.delete') }}</button>
            </div>
          </template>
        </div>
      </section>
      <div v-else-if="!adding" class="nos-empty">{{ t('notifyOut.empty') }}</div>

      <!-- 新增表单 -->
      <section v-if="adding" class="nos-form" data-testid="nos-form">
        <div class="nos-field">
          <label class="nos-label">{{ t('notifyOut.field.provider') }}</label>
          <div class="nos-seg">
            <button
              v-for="p in PROVIDERS"
              :key="p"
              type="button"
              class="nos-seg-btn"
              :class="{ on: form.provider === p }"
              @click="form.provider = p"
            >{{ providerLabel(p) }}</button>
          </div>
        </div>
        <div class="nos-field">
          <label class="nos-label">{{ t('notifyOut.field.url') }}</label>
          <input v-model="form.webhookUrl" class="nos-input mono" type="url" placeholder="https://…" data-testid="nos-url-input" />
        </div>
        <div class="nos-field">
          <label class="nos-label">{{ t('notifyOut.field.secret') }}</label>
          <input v-model="form.secret" class="nos-input mono" type="text" :placeholder="t('notifyOut.field.secretHint')" />
        </div>
        <div class="nos-field">
          <label class="nos-label">{{ t('notifyOut.field.events') }}</label>
          <label v-for="e in EVENTS" :key="e" class="nos-check">
            <input type="checkbox" :checked="form.events.includes(e)" @change="toggleFormEvent(e)" />
            <span>{{ eventLabel(e) }}</span>
          </label>
        </div>
        <div class="nos-form-acts">
          <button type="button" class="nos-btn" @click="cancelAdd">{{ t('common.cancel') }}</button>
          <button type="button" class="nos-btn primary" :disabled="!canSave" data-testid="nos-save" @click="submitAdd">{{ t('common.save') }}</button>
        </div>
      </section>

      <button v-if="!adding" type="button" class="nos-add" data-testid="nos-add" @click="startAdd">＋ {{ t('notifyOut.add') }}</button>
    </template>

    <ConfirmDialog
      :open="!!askDelete"
      danger
      :title="t('notifyOut.delete')"
      :message="t('notifyOut.confirmDelete')"
      :confirm-label="t('notifyOut.delete')"
      :cancel-label="t('common.cancel')"
      @confirm="confirmDelete"
      @cancel="askDelete = null"
    />
  </div>
</template>

<style scoped>
.nos-intro {
  font-size: 13px;
  color: var(--ink-2);
  line-height: 1.6;
  margin: 0 0 6px;
}
.nos-note {
  font-size: 12.5px;
  color: var(--ink-faint);
  line-height: 1.6;
  margin: 0 0 16px;
  padding: 8px 12px;
  background: var(--paper-3);
  border-radius: 8px;
}
.nos-notice {
  font-size: 13px;
  padding: 8px 12px;
  border-radius: 8px;
  margin-bottom: 14px;
  background: var(--azure-wash);
  color: var(--azure-strong);
  border: 1px solid var(--azure-soft);
}
.nos-notice.err {
  background: var(--verm-wash);
  color: var(--vermilion);
  border-color: var(--vermilion);
}
.nos-msg {
  font-size: 13px;
  color: var(--ink-faint);
  padding: 20px 0;
}
.nos-msg.err {
  color: var(--vermilion);
}
.nos-empty {
  font-size: 13px;
  color: var(--ink-faint);
  padding: 24px 0;
  text-align: center;
}
.nos-list {
  display: flex;
  flex-direction: column;
  gap: 12px;
  margin-bottom: 16px;
}
.nos-card {
  border: 1px solid var(--line);
  border-radius: 10px;
  padding: 14px 16px;
  background: var(--paper-2);
}
.nos-card.off {
  opacity: 0.62;
}
.nos-card-top {
  display: flex;
  align-items: center;
  margin-bottom: 8px;
}
.nos-prov {
  font-size: 14px;
  font-weight: 600;
  color: var(--ink);
}
.nos-toggle {
  margin-left: auto;
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 12.5px;
  color: var(--ink-2);
  cursor: pointer;
}
.nos-url {
  font-size: 12px;
  color: var(--ink-2);
  word-break: break-all;
  margin-bottom: 8px;
}
.nos-signed {
  color: var(--teal);
  margin-left: 6px;
}
.nos-events {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin-bottom: 12px;
}
.nos-ev {
  font-size: 11.5px;
  color: var(--azure);
  background: var(--azure-wash);
  border: 1px solid var(--azure-soft);
  border-radius: 5px;
  padding: 2px 8px;
}
.nos-ev-edit {
  font-family: inherit;
  font-size: 11.5px;
  color: var(--ink-2);
  background: none;
  border: 1px dashed var(--line);
  border-radius: 5px;
  padding: 2px 8px;
  cursor: pointer;
}
.nos-ev-edit:hover {
  color: var(--azure);
  border-color: var(--azure-soft);
}
.nos-edit-events {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  margin-bottom: 12px;
}
.nos-acts,
.nos-form-acts {
  display: flex;
  gap: 8px;
}
.nos-form-acts {
  justify-content: flex-end;
  margin-top: 6px;
}
.nos-btn {
  font-family: inherit;
  font-size: 12.5px;
  border-radius: 7px;
  padding: 6px 14px;
  cursor: pointer;
  border: 1px solid var(--line);
  background: var(--paper-2);
  color: var(--ink-2);
}
.nos-btn:hover:not(:disabled) {
  border-color: var(--azure-soft);
  color: var(--azure);
}
.nos-btn:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
.nos-btn.primary {
  background: var(--azure);
  border-color: var(--azure);
  /* 主色块上的反白文字（非表面白）——暗色下仍应为白， 引入 --on-accent 后替换。 */
  color: var(--on-accent);
}
.nos-btn.primary:hover:not(:disabled) {
  background: var(--azure-strong);
  color: var(--on-accent);
}
.nos-btn.danger:hover:not(:disabled) {
  border-color: var(--vermilion);
  color: var(--vermilion);
}
.nos-add {
  font-family: inherit;
  font-size: 13px;
  color: var(--azure);
  background: var(--azure-wash);
  border: 1px dashed var(--azure-soft);
  border-radius: 9px;
  padding: 10px 16px;
  cursor: pointer;
  width: 100%;
}
.nos-add:hover {
  background: var(--azure-soft);
}
.nos-form {
  border: 1px solid var(--azure-soft);
  border-radius: 10px;
  padding: 16px;
  margin-bottom: 16px;
  background: var(--paper-2);
  display: flex;
  flex-direction: column;
  gap: 14px;
}
.nos-field {
  display: flex;
  flex-direction: column;
  gap: 7px;
}
.nos-label {
  font-size: 12px;
  font-weight: 600;
  color: var(--ink-2);
}
.nos-seg {
  display: inline-flex;
  gap: 2px;
  background: var(--paper-3);
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 2px;
  width: fit-content;
}
.nos-seg-btn {
  font-family: inherit;
  font-size: 12.5px;
  color: var(--ink-2);
  background: transparent;
  border: none;
  border-radius: 6px;
  padding: 5px 14px;
  cursor: pointer;
}
.nos-seg-btn.on {
  background: var(--paper-2);
  color: var(--azure);
  font-weight: 600;
}
.nos-input {
  font-size: 13px;
  padding: 8px 10px;
  border: 1px solid var(--line);
  border-radius: 8px;
  background: var(--paper);
}
.nos-input:focus {
  outline: none;
  border-color: var(--azure-soft);
}
.nos-check {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  font-size: 13px;
  color: var(--ink-2);
  cursor: pointer;
}
</style>
