<script setup lang="ts">
// 「我分享出去的」管理面（仿 TrafficPanel）：分享给谁 / scope / 状态（含 pending 未承接）/
// 活跃会话 / 本月 relay 流量；可撤销 / 改目录 / 复制·重发链接 / 撤回邀请。诚实标注 LLM 用量去 provider 账户查。
import { ref, onMounted } from 'vue'
import { locale, t } from '../i18n'
import { messages } from '../i18n/messages'
import ConfirmDialog from './ConfirmDialog.vue'
import ContextMenu, { type MenuItem } from './ContextMenu.vue'
import { useViewport } from '../composables/useViewport'
import { useLongPress } from '../composables/useLongPress'
import {
  fetchOutgoingShares,
  revokeShare,
  regenInvite,
  type OutgoingShare,
} from '../api/shares'
// 移动壳化：narrow 渲卡片 + 省略号 / 长按菜单（复制链接 / 撤销），复用既有 copyOrRegen/askRevoke；桌面 table 零改。
const { narrow } = useViewport()
const shares = ref<OutgoingShare[]>([])
const loading = ref(true)
const err = ref('')
const copiedId = ref('')
// 撤销二次确认（[真机反馈附带]）：原用 window.confirm 原生框——样式脱节、且冻结页面阻塞浏览器自动化，
// 改用全站 ConfirmDialog 范式（与机器移除 / 轮换同款）。
const revokeTarget = ref<OutgoingShare | null>(null)
const revoking = ref(false)

async function load() {
  loading.value = true
  err.value = ''
  try {
    shares.value = await fetchOutgoingShares()
  } catch (e) {
    err.value = (e as Error).message || t('shares.panel.loadFailed')
  } finally {
    loading.value = false
  }
}
onMounted(load)

function dirsLabel(s: OutgoingShare): string {
  const ws = s.scope?.workspaces ?? []
  return ws.length ? ws.join('、') : t('shares.panel.dirsAll')
}
function statusLabel(s: OutgoingShare): string {
  if (s.status === 'pending') return t('shares.panel.status.pending')
  if (s.status === 'suspended') return messages[locale.value]['shares.panel.status.suspended'] ?? t('audit.status.paused')
  return t('shares.panel.status.active')
}

async function copyOrRegen(s: OutgoingShare) {
  try {
    const link = await regenInvite(s.id)
    if (navigator.clipboard) await navigator.clipboard.writeText(link.inviteUrl)
    copiedId.value = s.id
    setTimeout(() => (copiedId.value = ''), 1400)
  } catch (e) {
    err.value = (e as Error).message
  }
}

function askRevoke(s: OutgoingShare) {
  revokeTarget.value = s
}
async function confirmRevoke() {
  const s = revokeTarget.value
  if (!s || revoking.value) return
  revoking.value = true
  try {
    await revokeShare(s.id)
    revokeTarget.value = null
    await load()
  } catch (e) {
    err.value = (e as Error).message
    revokeTarget.value = null
  } finally {
    revoking.value = false
  }
}

// 移动卡片：省略号 / 长按 → ContextMenu（复制链接[pending] / 撤销[danger]）。复用 copyOrRegen / askRevoke。
const ctxOpen = ref(false)
const ctxX = ref(0)
const ctxY = ref(0)
const ctxItems = ref<MenuItem[]>([])
function openCardMenu(s: OutgoingShare, x: number, y: number) {
  ctxX.value = x
  ctxY.value = y
  const items: MenuItem[] = []
  if (s.status === 'pending') items.push({ label: t('shares.panel.copyLink'), onClick: () => copyOrRegen(s) })
  items.push({
    label: s.status === 'pending' ? t('shares.panel.revokeInvite') : t('shares.panel.revoke'),
    danger: true,
    onClick: () => askRevoke(s),
  })
  ctxItems.value = items
  ctxOpen.value = true
}
function onCardMenuBtn(e: MouseEvent, s: OutgoingShare) {
  openCardMenu(s, e.clientX, e.clientY)
}
const longPressShare = ref<OutgoingShare | null>(null)
const lp = useLongPress((x, y) => {
  if (longPressShare.value) openCardMenu(longPressShare.value, x, y)
})
function onCardTouchStart(e: TouchEvent, s: OutgoingShare) {
  longPressShare.value = s
  lp.onTouchStart(e)
}

defineExpose({ load })
</script>

<template>
  <div class="sbml">
    <div class="sbml-head">
      <div class="sbml-title">{{ t('shares.panel.title') }}</div>
    </div>
    <div v-if="err" class="sbml-err">{{ err }}</div>
    <div v-if="loading" class="sbml-empty">…</div>
    <div v-else-if="shares.length === 0" class="sbml-empty">{{ t('shares.panel.empty') }}</div>
    <!-- 移动卡片列表：替桌面 table，省略号 / 长按 → 复制链接 / 撤销菜单（撤销走应用内 ConfirmDialog）。 -->
    <div v-else-if="narrow" class="sbml-cards">
      <div
        v-for="s in shares"
        :key="s.id"
        class="mcard"
        data-testid="share-card"
        @touchstart="onCardTouchStart($event, s)"
        @touchmove="lp.onTouchMove"
        @touchend="lp.onTouchEnd"
        @touchcancel="lp.onTouchCancel"
      >
        <span class="mcard-main">
          <span class="mcard-ttl">{{ s.machineLabel }}</span>
          <span class="mcard-meta">
            <span>{{ s.phoneMasked }}</span>
            <span class="sbml-status" :class="'st-' + s.status">{{ statusLabel(s) }}</span>
            <span>{{ s.activeSession > 0 ? t('shares.panel.activeN', { n: s.activeSession }) : '—' }}</span>
          </span>
          <span class="mcard-meta sbml-card-dirs">{{ dirsLabel(s) }}</span>
        </span>
        <button type="button" class="mcard-more" :aria-label="t('shares.panel.colActions')" @click.stop="onCardMenuBtn($event, s)">
          ⋯
        </button>
      </div>
    </div>
    <table v-else class="sbml-table">
      <thead>
        <tr>
          <th>{{ t('shares.panel.colMachine') }}</th>
          <th>{{ t('shares.panel.colGrantee') }}</th>
          <th>{{ t('shares.panel.colDirs') }}</th>
          <th>{{ t('shares.panel.colStatus') }}</th>
          <th>{{ t('shares.panel.colActive') }}</th>
          <th>{{ t('shares.panel.colActions') }}</th>
        </tr>
      </thead>
      <tbody>
        <tr v-for="s in shares" :key="s.id">
          <td>{{ s.machineLabel }}</td>
          <td>{{ s.phoneMasked }}</td>
          <td class="sbml-dirs">{{ dirsLabel(s) }}</td>
          <td>
            <span class="sbml-status" :class="'st-' + s.status">{{ statusLabel(s) }}</span>
          </td>
          <td>{{ s.activeSession > 0 ? t('shares.panel.activeN', { n: s.activeSession }) : '—' }}</td>
          <td class="sbml-acts">
            <button v-if="s.status === 'pending'" class="lk" @click="copyOrRegen(s)">
              {{ copiedId === s.id ? t('share.dialog.copied') : t('shares.panel.copyLink') }}
            </button>
            <button class="lk danger" @click="askRevoke(s)">
              {{ s.status === 'pending' ? t('shares.panel.revokeInvite') : t('shares.panel.revoke') }}
            </button>
          </td>
        </tr>
      </tbody>
    </table>
    <div class="sbml-note">{{ t('shares.panel.llmNote') }}</div>

    <ContextMenu :open="ctxOpen" :x="ctxX" :y="ctxY" :items="ctxItems" @close="ctxOpen = false" />

    <!-- 撤销二次确认（替换原 window.confirm）：危险样式，文案讲清「立即断开活跃会话」。 -->
    <ConfirmDialog
      :open="revokeTarget !== null"
      danger
      :title="t('shares.panel.revokeTitle')"
      :message="t('shares.panel.revokeConfirm', { phone: revokeTarget?.phoneMasked ?? '' })"
      :confirm-label="revoking
        ? t('shares.panel.revoking')
        : (revokeTarget?.status === 'pending' ? t('shares.panel.revokeInvite') : t('shares.panel.revoke'))"
      :cancel-label="t('common.cancel')"
      @confirm="confirmRevoke"
      @cancel="revokeTarget = null"
    />
  </div>
</template>

<style scoped>
.sbml {
  padding: 4px 2px;
}
.sbml-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 10px;
}
.sbml-title {
  font-size: 15px;
  font-weight: 600;
}
.sbml-err {
  color: var(--vermilion);
  font-size: 12.5px;
  margin-bottom: 8px;
}
.sbml-empty {
  color: var(--ink-faint);
  font-size: 13px;
  padding: 18px 4px;
}
.sbml-table {
  width: 100%;
  border-collapse: collapse;
  font-size: 12.8px;
}
.sbml-table th {
  text-align: left;
  color: var(--ink-faint);
  font-weight: 500;
  padding: 6px 8px;
  border-bottom: 1px solid var(--line);
}
.sbml-table td {
  padding: 7px 8px;
  border-bottom: 1px solid var(--line-2);
  vertical-align: middle;
  color: var(--ink);
}
.sbml-dirs {
  font-family: var(--mono, monospace);
  font-size: 12px;
  max-width: 220px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.sbml-status {
  font-size: 11.5px;
  padding: 2px 8px;
  border-radius: 999px;
}
.st-pending {
  background: var(--gold-wash);
  color: var(--gold-ink);
}
.st-active {
  background: var(--teal-wash);
  color: var(--teal-ink);
}
.st-suspended {
  background: var(--verm-wash);
  color: var(--verm-ink);
}
.sbml-acts {
  display: flex;
  gap: 10px;
}
.lk {
  border: none;
  background: transparent;
  color: var(--azure-ink);
  cursor: pointer;
  font-size: 12.5px;
  padding: 0;
}
.lk.danger {
  color: var(--verm-ink);
}
.sbml-card-dirs {
  font-family: var(--mono, monospace);
  font-size: 11.5px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.sbml-note {
  margin-top: 12px;
  font-size: 11.8px;
  color: var(--ink-faint);
  line-height: 1.5;
}
</style>
