<script setup lang="ts">
// 设备页「服务器」：卡片网格 + 详情 + 添加 / 编辑 / 填凭据 / 确认身份四个弹框。
//   · 与电脑页同一套版面：右侧详情栏默认打开（没点选时落在第一台），宽度与间距同电脑页的右栏，所以卡片列宽与电脑卡片一致。
//   · 「添加服务器」默认在列表上方；设备页把它放进页头右端（hideAdd + 暴露 add），与「添加电脑」同一位置。
//   · 卡片与设备页「电脑」是同一个 .dv-card（样式文件同一份 deviceHub.css）：左上角图标、标题行右端打开终端、状态行、底部归属标签；服务器没有的指标不放、不占位。
//   · 列表游标分页，滚到表格体底部再取下一页；只有表格体自己滚动（页面与详情不再多出一条滚动条）。
//   · 打开终端沿用会话启动那一套（操作密码、转圈不可重复点）；服务器身份没确认、缺凭据时直接带到对应弹框，不弹错误提示。
//   · 窄屏列表与详情上下堆叠：详情是全屏弹层。空态替换列表内容；所有提示都是顶部浮层，提示前后列表行的位置不变。
//   · 「共享」入口只在团队版提供了弹框、且本人有管理权的团队 / 组织服务器上出现。
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { serverShareHook } from '@lumenlanai/kite-web/hooks'
import { t } from '../../i18n'
import { toast } from '../../composables/useToast'
import { useCursorPager } from '../../composables/useCursorPager'
import { useLandOnNewSession } from '../../composables/useLandOnNewSession'
import { useSessionStarter } from '../../composables/useSessionStarter'
import { listSSHServers, listSSHUsage, removeSSHServer, setSSHServerState, sshErrorText, SSHServerError } from '../../api/sshServers'
import { sharedStartText } from '../../util/startFailureShared'
import { humanAgo } from '../../util/format'
import type { SessionError, SSHHostKeyFacts } from '../../wire/events'
import type { SSHServerList, SSHServerUsageRecord, SSHServerView } from '../../wire/sshServers'
import serverMark from '../../assets/team-icons/server.svg'
import ConfirmDialog from '../ConfirmDialog.vue'
import PagerFooter from '../PagerFooter.vue'
import HostKeyDialog from './HostKeyDialog.vue'
import OpenShellButton from './OpenShellButton.vue'
import ServerCredentialDialog from './ServerCredentialDialog.vue'
import ServerEditDialog, { type ServerScopeChoice } from './ServerEditDialog.vue'

const props = defineProps<{
  /** 设备页探测时已经取到的第一页：直接用，不再请求一次。 */
  initial?: SSHServerList
  /** 添加时能选的范围（团队版管理者才会传多于一项）；不传只能添加个人服务器。 */
  scopes?: ServerScopeChoice[]
  /** 宿主页头已有「添加服务器」入口（调用 add）：不在列表上方再放一个。 */
  hideAdd?: boolean
}>()

const land = useLandOnNewSession()
const share = serverShareHook()

// ── 列表 ──
let initialUsed = false
const pager = useCursorPager<SSHServerView>(async (after) => {
  if (!after && props.initial && !initialUsed) {
    initialUsed = true
    return { items: props.initial.servers, next: props.initial.next }
  }
  const page = await listSSHServers(after)
  return { items: page.servers, next: page.next }
})
const servers = pager.items
onMounted(() => void pager.reset())

type Status = 'ready' | 'needKey' | 'needTrust' | 'disabled'
function statusOf(s: SSHServerView): Status {
  if (s.state === 'disabled') return 'disabled'
  if (!s.credential) return 'needKey'
  if (s.hostKey.state !== 'trusted') return 'needTrust'
  return 'ready'
}
const scopeText = (s: SSHServerView) => (s.scope.kind === 'personal' ? t('sshsrv.scope.personal') : s.scope.kind === 'org' ? t('sshsrv.scope.allTeams') : t('sshsrv.scope.team', { team: s.scope.label }))
const subLine = (s: SSHServerView) => `${s.username}@${s.host}:${s.port}`
// 状态点与电脑同一套：可用 = 默认色；缺凭据 / 待确认身份 = 等你处理（金色）；停用 = 空心。
const dotOf = (s: SSHServerView) => ({ ready: undefined, needKey: 'waiting', needTrust: 'waiting', disabled: 'off' })[statusOf(s)]
const markStyle = { '--src': `url("${serverMark}")` }

// ── 选中与详情 ──
// 与电脑页一致：没点选（或点选的那台没了）时落在第一台，详情栏常开。窄屏的全屏详情仍要点卡片才打开。
const selectedId = ref('')
const detailOpen = ref(false)
const selected = computed(() => servers.value.find((s) => s.serverId === selectedId.value) ?? servers.value[0])
const curId = computed(() => selected.value?.serverId ?? '')
function pick(s: SSHServerView) {
  selectedId.value = s.serverId
  detailOpen.value = true
}
watch(servers, (list) => {
  if (selectedId.value && !list.some((s) => s.serverId === selectedId.value)) {
    selectedId.value = ''
    detailOpen.value = false
  }
})

// 使用记录：游标分页，由详情面板自己滚动（详情里没有第二条滚动条）。
const detailEl = ref<HTMLElement | null>(null)
const usage = useCursorPager<SSHServerUsageRecord>(async (after) => {
  const page = await listSSHUsage(curId.value, after)
  return { items: page.records, next: page.next }
})
watch(detailEl, (el) => usage.setScroller(el))
watch(curId, (id) => { if (id) void usage.reset() })
const usageTime = (ms: number) => new Date(ms).toLocaleString()

// 卡片上的「最近使用」：每台取使用记录第一页里最晚的开始时间（终端与智能体取较新者），0 = 还没用过；没取到前 / 取失败显示「—」。
// 最多四路并发取，列表翻页新增的服务器也进同一个队列，只取一次。
const lastUsed = reactive<Record<string, number>>({})
const usageAsked = new Set<string>()
let usageRunning = 0
async function pumpLastUsed(queue: string[]) {
  while (usageRunning < 4 && queue.length) {
    const id = queue.shift() as string
    usageRunning++
    void listSSHUsage(id)
      .then((page) => { lastUsed[id] = page.records.reduce((m, r) => Math.max(m, r.startedAt), 0) })
      .catch(() => { usageAsked.delete(id) })
      .finally(() => { usageRunning--; void pumpLastUsed(queue) })
  }
}
watch(servers, (list) => {
  const queue = list.map((x) => x.serverId).filter((id) => !usageAsked.has(id))
  queue.forEach((id) => usageAsked.add(id))
  void pumpLastUsed(queue)
}, { immediate: true })
const lastUsedText = (id: string) => (id in lastUsed ? (lastUsed[id] ? humanAgo(new Date(lastUsed[id]).toISOString()) : t('sshsrv.card.neverUsed')) : '—')
const authText = (s: SSHServerView) => (s.authMethod === 'key' ? t('sshsrv.f.privateKey') : t('sshsrv.f.password'))

// ── 打开终端 ──
const startingId = ref('')
const hostKey = ref<{ server: SSHServerView; facts: SSHHostKeyFacts; changed: boolean } | null>(null)
// thenOpen：这次填凭据是为了打开终端，填完直接接着连。
const credFor = ref<{ server: SSHServerView; thenOpen: boolean } | null>(null)
let handledByDialog = false
function failureText(outcome: SessionError): string {
  const server = servers.value.find((s) => s.serverId === startingId.value)
  if ((outcome.code === 'ssh_host_key_unverified' || outcome.code === 'ssh_host_key_changed') && outcome.hostKey && server) {
    handledByDialog = true
    hostKey.value = { server, facts: outcome.hostKey, changed: outcome.code === 'ssh_host_key_changed' }
    return ''
  }
  if (outcome.code === 'ssh_credential_missing' && server) {
    handledByDialog = true
    credFor.value = { server, thenOpen: true }
    return ''
  }
  if (outcome.code === 'ssh_server_disabled') {
    void pager.refresh()
    return t('sshsrv.st.disabled')
  }
  return sharedStartText(outcome.code) || sshErrorText(outcome.code, outcome.message)
}
const starter = useSessionStarter({
  onStarted: (sessionId) => {
    startingId.value = ''
    void land(sessionId)
  },
  failureText,
})
watch(() => starter.error.value, (message) => {
  if (!message) return
  startingId.value = ''
  if (handledByDialog) {
    handledByDialog = false
    return
  }
  toast(message, 6000, 'error')
})
function openTerminal(s: SSHServerView) {
  if (starter.busy.value || s.state === 'disabled' || !s.access.terminal) return
  if (!s.credential) {
    credFor.value = { server: s, thenOpen: true }
    return
  }
  startingId.value = s.serverId
  void starter.start({ machineId: '', serverId: s.serverId, ssh: true, workspace: '', shell: true })
}

// ── 弹框与动作 ──
const editFor = ref<{ server?: SSHServerView } | null>(null)
const removeFor = ref<SSHServerView | null>(null)
const shareFor = ref<SSHServerView | null>(null)
const busy = ref(false)
defineExpose({ add: () => { editFor.value = {} } })

async function afterChange(select?: SSHServerView) {
  await pager.refresh()
  if (select) selectedId.value = select.serverId
}
async function onSaved(s: SSHServerView, created: boolean) {
  editFor.value = null
  await afterChange(s)
  if (created) detailOpen.value = true
  // 添加后还缺凭据（或改了目标把凭据清掉）：接着弹填写框。
  const fresh = servers.value.find((x) => x.serverId === s.serverId) ?? s
  if (!fresh.credential) credFor.value = { server: fresh, thenOpen: false }
}
// 填凭据弹框里的「修改」用户名：关掉本框，打开编辑弹框（用户名只在编辑里改）。
function editUsername() {
  const server = credFor.value?.server
  credFor.value = null
  if (server) editFor.value = { server }
}
async function onCredSaved() {
  const asked = credFor.value
  credFor.value = null
  await afterChange()
  const fresh = asked?.thenOpen ? servers.value.find((x) => x.serverId === asked.server.serverId) : undefined
  if (fresh) openTerminal(fresh)
}
async function onTrusted(updated: SSHServerView) {
  hostKey.value = null
  await afterChange()
  openTerminal(servers.value.find((x) => x.serverId === updated.serverId) ?? updated)
}
async function toggleState(s: SSHServerView) {
  if (busy.value) return
  busy.value = true
  try {
    await setSSHServerState(s.serverId, { expectedVersion: s.version, state: s.state === 'disabled' ? 'active' : 'disabled' })
    await afterChange()
  } catch (e) {
    toast(sshErrorText(e instanceof SSHServerError ? e.code : ''), 6000, 'error')
    void pager.refresh()
  } finally {
    busy.value = false
  }
}
async function confirmRemove() {
  const s = removeFor.value
  if (!s || busy.value) return
  busy.value = true
  try {
    await removeSSHServer(s.serverId, s.version)
    removeFor.value = null
    await afterChange()
  } catch (e) {
    removeFor.value = null
    toast(sshErrorText(e instanceof SSHServerError ? e.code : ''), 6000, 'error')
    void pager.refresh()
  } finally {
    busy.value = false
  }
}
onBeforeUnmount(() => usage.setScroller(null))
</script>

<template>
  <div class="sh" :class="{ 'has-detail': !!selected }" data-testid="ssh-hub">
    <section class="sh-list">
      <div v-if="!hideAdd" class="sh-bar">
        <button type="button" class="wb-btn primary dv-add-btn" aria-haspopup="dialog" data-testid="ssh-add" @click="editFor = {}">{{ t('sshsrv.add') }}</button>
      </div>
      <div :ref="pager.setScroller" class="sh-body" data-testid="ssh-list" @scroll.passive="pager.onScroll">
        <p v-if="!servers.length && pager.done.value" class="sh-empty" data-testid="ssh-empty">{{ t('sshsrv.empty') }}</p>
        <div class="dv-grid">
          <div
            v-for="s in servers" :key="s.serverId" role="button" tabindex="0" class="dv-card srv" :class="{ on: s.serverId === curId, off: s.state === 'disabled' }" data-testid="ssh-card"
            :data-status="statusOf(s)" @click="pick(s)" @keydown.enter.self.prevent="pick(s)" @keydown.space.self.prevent="pick(s)"
          >
            <span class="dv-h">
              <span class="dv-ic" data-mark="cloud_server"><i class="wb-ico" :style="markStyle"></i></span>
              <span class="dv-id" :title="s.name"><b>{{ s.name }}</b></span>
              <OpenShellButton
                v-if="s.access.terminal" :target="{ kind: 'ssh' }" :disabled="s.state === 'disabled' || starter.busy.value" :working="startingId === s.serverId" @open="openTerminal(s)"
              />
            </span>
            <span class="dv-id sh-addr" :title="subLine(s)"><small data-testid="ssh-card-addr">{{ subLine(s) }}</small></span>
            <span class="dv-state" data-testid="ssh-status" :data-status="statusOf(s)">
              <span class="wb-dot" :data-state="dotOf(s)"></span>
              <span class="st-t">{{ t(`sshsrv.st.${statusOf(s)}`) }}</span>
            </span>
            <span class="dv-res sh-res">
              <span class="dv-r"><em>{{ t('sshsrv.card.auth') }}</em><i></i><u data-testid="ssh-card-auth">{{ authText(s) }}</u></span>
              <span class="dv-r"><em>{{ t('sshsrv.card.lastUsed') }}</em><i></i><u data-testid="ssh-card-used">{{ lastUsedText(s.serverId) }}</u></span>
            </span>
            <span class="dv-foot"><span class="dv-kind" data-testid="ssh-scope">{{ scopeText(s) }}</span></span>
          </div>
        </div>
        <PagerFooter :loading="pager.loading.value" :failed="pager.failed.value" :done="pager.done.value" :count="servers.length" @retry="pager.retry" />
      </div>
    </section>

    <aside v-if="selected" ref="detailEl" class="sh-detail" :class="{ open: detailOpen }" data-testid="ssh-detail" @scroll.passive="usage.onScroll">
      <button type="button" class="wb-btn sh-back" data-testid="ssh-detail-back" @click="detailOpen = false">{{ t('sshsrv.act.back') }}</button>
      <p class="sh-name" data-testid="ssh-detail-name">{{ selected.name }}</p>
      <span class="sh-chip" :data-status="statusOf(selected)">{{ t(`sshsrv.st.${statusOf(selected)}`) }}</span>
      <dl class="sh-kv">
        <dt>{{ t('sshsrv.f.host') }}</dt><dd>{{ selected.host }}</dd>
        <dt>{{ t('sshsrv.f.port') }}</dt><dd>{{ selected.port }}</dd>
        <dt>{{ t('sshsrv.f.user') }}</dt><dd>{{ selected.username }}</dd>
        <dt>{{ t('sshsrv.f.auth') }}</dt><dd>{{ selected.authMethod === 'key' ? t('sshsrv.f.privateKey') : t('sshsrv.f.password') }}</dd>
        <dt>{{ t('sshsrv.f.identity') }}</dt>
        <dd class="mono" data-testid="ssh-detail-identity">{{ selected.hostKey.state === 'trusted' ? `${selected.hostKey.algorithm ?? ''} ${selected.hostKey.fingerprint ?? ''}`.trim() : t('sshsrv.st.needTrust') }}</dd>
        <template v-if="selected.credential"><dt>{{ t('sshsrv.f.credUpdated') }}</dt><dd>{{ usageTime(selected.credential.updatedAt) }}</dd></template>
        <dt>{{ t('sshsrv.f.who') }}</dt><dd>{{ selected.scope.kind === 'personal' ? t('sshsrv.who.none') : scopeText(selected) }}</dd>
      </dl>
      <div class="sh-acts">
        <button v-if="selected.access.terminal" type="button" class="wb-btn primary" :disabled="selected.state === 'disabled' || starter.busy.value" data-testid="ssh-detail-open" @click="openTerminal(selected)">{{ t('sshsrv.open') }}</button>
        <template v-if="selected.access.manage">
          <button type="button" class="wb-btn" aria-haspopup="dialog" data-testid="ssh-detail-edit" @click="editFor = { server: selected }">{{ t('sshsrv.act.edit') }}</button>
          <button type="button" class="wb-btn" aria-haspopup="dialog" data-testid="ssh-detail-cred" @click="credFor = { server: selected, thenOpen: false }">{{ t('sshsrv.act.changeCred') }}</button>
          <button v-if="share && selected.scope.kind !== 'personal'" type="button" class="wb-btn" aria-haspopup="dialog" data-testid="ssh-detail-share" @click="shareFor = selected">{{ t('sshsrv.act.share') }}</button>
          <button type="button" class="wb-btn" :disabled="busy" data-testid="ssh-detail-state" @click="toggleState(selected)">{{ selected.state === 'disabled' ? t('sshsrv.act.enable') : t('sshsrv.act.disable') }}</button>
          <button type="button" class="wb-btn danger" :disabled="busy" aria-haspopup="dialog" data-testid="ssh-detail-delete" @click="removeFor = selected">{{ t('sshsrv.act.delete') }}</button>
        </template>
      </div>
      <p class="sh-sub">{{ t('sshsrv.usage.title') }}</p>
      <ul class="sh-usage" data-testid="ssh-usage">
        <li v-for="r in usage.items.value" :key="r.sessionId"><span>{{ t(`sshsrv.usage.${r.via}`) }}</span><time>{{ usageTime(r.startedAt) }}</time></li>
      </ul>
      <p v-if="usage.done.value && !usage.items.value.length" class="sh-faint" data-testid="ssh-usage-empty">{{ t('sshsrv.usage.empty') }}</p>
      <PagerFooter :loading="usage.loading.value" :failed="usage.failed.value" :done="usage.done.value" :count="usage.items.value.length" @retry="usage.retry" />
    </aside>

    <ServerEditDialog v-if="editFor" :server="editFor.server" :scopes="scopes" @close="editFor = null; void pager.refresh()" @saved="onSaved" />
    <ServerCredentialDialog v-if="credFor" :server="credFor.server" @close="credFor = null" @saved="onCredSaved" @edit="editUsername" />
    <HostKeyDialog v-if="hostKey" :server="hostKey.server" :facts="hostKey.facts" :changed="hostKey.changed" @close="hostKey = null; void pager.refresh()" @trusted="onTrusted" />
    <ConfirmDialog
      :open="!!removeFor" danger :title="t('sshsrv.delete.title', { name: removeFor?.name ?? '' })" :message="t('sshsrv.delete.body')"
      :confirm-label="t('sshsrv.act.delete')" :busy="busy" @confirm="confirmRemove" @cancel="removeFor = null"
    />
    <component :is="share.Dialog" v-if="share && shareFor" :server="shareFor" @close="shareFor = null; void pager.refresh()" />
  </div>
</template>

<style scoped src="../../views/deviceHub.css"></style>
<style scoped>
.sh { display: grid; grid-template-columns: minmax(0, 1fr); gap: 12px; flex: 1 1 auto; min-height: 0; }
.sh.has-detail { grid-template-columns: minmax(0, 1fr) minmax(272px, 316px); }
.sh-list { display: flex; flex-direction: column; min-height: 0; min-width: 0; }
.sh-bar { display: flex; justify-content: flex-end; padding-bottom: 10px; }
/* 列表里唯一的滚动条：表格体。滚动条的位置固定留出，列宽不随台数多少跳动（与电脑页卡片多时同宽）。 */
.sh-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; overscroll-behavior: contain; scrollbar-gutter: stable; }
.sh-empty { margin: 40px 0; text-align: center; font-size: 13.5px; line-height: 1.7; color: var(--ink-faint); text-wrap: pretty; }
.sh-chip { flex: none; padding: 0 7px; border-radius: 5px; font-size: 11px; line-height: 18px; white-space: nowrap; color: var(--teal-ink); background: var(--teal-wash); }
.sh-chip[data-status='needKey'], .sh-chip[data-status='needTrust'] { color: var(--gold-ink); background: var(--gold-wash); }
.sh-chip[data-status='disabled'] { color: var(--ink-2); background: var(--paper-3); }
.sh-detail { min-height: 0; overflow-y: auto; overscroll-behavior: contain; box-sizing: border-box; padding: 16px; border: 1px solid var(--line); border-radius: 14px; background: var(--paper-2); }
.sh-back { display: none; margin-bottom: 12px; }
.sh-name { margin: 0 0 6px; font-size: 16px; font-weight: 600; overflow-wrap: anywhere; }
.sh-kv { display: grid; grid-template-columns: max-content minmax(0, 1fr); gap: 6px 12px; margin: 14px 0; font-size: 12.5px; }
.sh-kv dt { color: var(--ink-faint); }
.sh-kv dd { margin: 0; overflow-wrap: anywhere; }
.sh-kv dd.mono { font-family: var(--mono); font-size: 12px; }
.sh-acts { display: flex; flex-wrap: wrap; gap: 8px; }
.sh-acts .wb-btn { justify-content: center; min-height: 34px; }
.sh-sub { margin: 18px 0 6px; font-size: 12px; font-weight: 600; color: var(--ink-faint); }
.sh-usage { margin: 0; padding: 0; list-style: none; display: flex; flex-direction: column; gap: 4px; font-size: 12.5px; }
.sh-usage li { display: flex; justify-content: space-between; gap: 10px; color: var(--ink-2); }
.sh-usage time { color: var(--ink-faint); font-variant-numeric: tabular-nums; }
.sh-faint { margin: 0; font-size: 12.5px; color: var(--ink-faint); }
/* 卡片下半部分沿用电脑卡 CPU / 内存那几行的标签—值节奏（.dv-res / .dv-r），只有两行，高度不按三行固定。 */
.sh-res { height: auto; }
/* 标题区优先拿宽度：「用户@地址:端口」单独占标题行下方的整行，不与按钮挤同一列；名称占图标与按钮之间的剩余宽度，放不下时折成两行（超过两行才截断，悬停看全文）。
   「打开终端」与电脑卡同一形态；卡片窄到名称连约 84px 都拿不到时，按钮换到下一行靠右。 */
.dv-card.srv .dv-h { flex-wrap: wrap; height: auto; min-height: 36px; row-gap: 8px; }
.dv-card.srv .dv-h .dv-id { flex: 1 1 84px; }
.dv-card.srv .dv-h .dv-id b { display: -webkit-box; -webkit-box-orient: vertical; -webkit-line-clamp: 2; line-height: 1.25; white-space: normal; overflow-wrap: anywhere; }
.dv-card.srv .sh-addr { margin-top: -4px; }
/* 窄屏：列表在上、详情是全屏弹层。 */
@media (max-width: 860px) {
  .sh.has-detail { grid-template-columns: minmax(0, 1fr); }
  .sh-detail { display: none; }
  .sh-detail.open { display: block; position: fixed; inset: 0; z-index: var(--z-confirm); border: 0; border-radius: 0; padding: 18px 16px calc(18px + env(safe-area-inset-bottom, 0px)); }
  .sh-back { display: inline-flex; }
}
</style>
