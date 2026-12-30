<script setup lang="ts">
// 设备页的电脑菜单：改名、目录范围、重新扫描、文件、重启、调试、委托、分享、撤销、合并到新电脑、移除，一共十一项；
// 有更新在等的电脑在重启后面多一项「更新云鸢」。
// 别人分享给你的电脑只有「文件」一项（分享出去的正是那几个目录，其余都是主人才能做的管理动作）。
// 每项各自的弹框都在这里，调用方只管给「哪台电脑、菜单放在哪」。
import { machineMenuRestricted, machineMenuVisible } from '@lumenlanai/kite-web/surface'
import { computed, ref } from 'vue'
import ContextMenu, { type MenuItem } from './ContextMenu.vue'
import ConfirmDialog from './ConfirmDialog.vue'
import ArchivePurgeToggle from './ArchivePurgeToggle.vue'
import MachineBasicsDialog from './MachineBasicsDialog.vue'
import MachineSettingsModal from './MachineSettingsModal.vue'
import MachineRemoveDialog from './MachineRemoveDialog.vue'
import MachineMergeDialog from './MachineMergeDialog.vue'
import MachineFilesDialog from './MachineFilesDialog.vue'
import MachineRestartDialog from './MachineRestartDialog.vue'
import DebugTunnelDialog from './DebugTunnelDialog.vue'
import ShareMachineDialog from './ShareMachineDialog.vue'
import DelegateMachineDialog from './authz/DelegateMachineDialog.vue'
import { useMachineActions } from '../composables/useMachineActions'
import { useFleetStore } from '../stores/fleet'
import { useWebCapsStore } from '../stores/webCaps'
import { isOpPwCancelled } from '../api/opPassword'
import type { RemovedMachine } from '../api/machine'
import { useRouteDialogsStore } from '../stores/routeDialogs'
import { formatDateTime } from '../util/datetime'
import { inlineCommands, uninstallCommands } from '../util/osCommands'
import { toast } from '../composables/useToast'
import { t } from '../i18n'
import type { MachineUpdateMode } from '../api/machineUpdate'
import { machineUpdateBadge } from '../util/machineUpgrade'
import type { Machine } from '../wire/view'

const props = withDefaults(defineProps<{
  open: boolean
  x: number
  y: number
  machine: Machine | null
  /** 这个部署开没开调试页；没开就不出「调试」。 */
  debugEnabled?: boolean
  /** 撤销凭据、移除电脑的确认框里多写的一条后果；空 = 不加。 */
  detachNote?: string
}>(), { debugEnabled: true, detachNote: '' })
const emit = defineEmits<{ close: []; upgrade: [Machine, MachineUpdateMode | undefined]; shared: [] }>()

const fleet = useFleetStore()
const actions = useMachineActions()
const routeDialogs = useRouteDialogsStore()

type Dialog = 'rename' | 'scope' | 'files' | 'restart' | 'debug' | 'delegate' | 'share' | 'revoke' | 'remove' | 'removeOffline' | 'merge' | 'removed'
const dialog = ref<Dialog | null>(null)
// 菜单关了之后弹框还要继续用这台电脑，所以在点选那一刻记下来。
const target = ref<Machine | null>(null)
const purgeArchives = ref(false)
const removedLines = ref<string[]>([])
// 勾选了清除时，删机响应里本账号这一组清除卡；弹框据此多一行和「去确认」。
const removedPurge = ref<RemovedMachine['archivePurge'] | null>(null)

const label = (m: Machine) => m.displayName || m.hostname || ''
function pick(kind: Dialog, m: Machine) {
  target.value = m
  dialog.value = kind
}

async function rescan(m: Machine) {
  try {
    await actions.rescan(m)
    toast(t('devMenu.rescanDone'))
  } catch (e) {
    toast((e as Error).message || t('fleet.rescan.failed'))
  }
}

const items = computed<MenuItem[]>(() => {
  const m = props.machine
  if (!m) return []
  const files: MenuItem = { label: t('machineFiles.menuItem'), onClick: () => pick('files', m) }
  if (m.owned === false) return [files]
  // 插件让机器菜单只留几项（团队版：文件、分享；启动 / 停止在设备页右栏）。
  if (machineMenuRestricted()) {
    const keep: MenuItem[] = []
    if (machineMenuVisible('files')) keep.push(files)
    if (machineMenuVisible('share')) keep.push({ label: t('fleet.share'), onClick: () => pick('share', m) })
    return keep
  }
  // 需要电脑在线才能用的项：离线或已停用的电脑一律置灰。
  const live = m.online && !m.retired
  // 云电脑的去留走销毁（设备页详情栏），机器菜单里不给「合并」「移除」。
  const managed = !!m.containerId && useWebCapsStore().containerPower
  const all: MenuItem[] = [
    { label: t('fleet.rename'), onClick: () => pick('rename', m) },
    { label: t('fleet.scope.edit'), onClick: () => pick('scope', m) },
    { label: t('fleet.rescan'), disabled: !live, onClick: () => void rescan(m) },
    files,
    // 离线时也能点开：弹框里写明要在这台电脑上怎么重启。
    { label: t('fleet.restart'), onClick: () => pick('restart', m) },
    // 这台电脑现在有可做的更新（卡片上能点的那几种）时才有这一项：点开是预览 → 确认的更新对话框，初始模式与卡片一致。
    ...(live && machineUpdateBadge(m)?.open ? [{ label: t('dev.update.menu'), onClick: () => emit('upgrade', m, machineUpdateBadge(m)?.open ?? undefined) }] : []),
    ...(props.debugEnabled ? [{ label: t('debug.section'), disabled: !live, onClick: () => pick('debug', m) }] : []),
    { label: t('authz.delegate.menuItem'), onClick: () => pick('delegate', m) },
    { label: t('fleet.share'), onClick: () => pick('share', m) },
    { label: t('fleet.revoke'), onClick: () => pick('revoke', m) },
    // 合并只能从离线的旧电脑发起；在线时置灰并写明原因（与右栏同一句）。已停用的电脑不会出现在可选的新电脑里（见合并框）。
    { label: t('mi.act.merge'), disabled: m.online, hint: m.online ? t('mi.merge.needOffline') : undefined, onClick: () => pick('merge', m) },
    // 在线电脑保留原来的移除说法与流程；离线的先看预览再确认（对话、授权、凭据各多少条）。
    { label: t('fleet.remove'), danger: true, onClick: () => { purgeArchives.value = false; pick(m.online ? 'remove' : 'removeOffline', m) } },
  ]
  return managed ? all.filter((x) => x.label !== t('mi.act.merge') && x.label !== t('fleet.remove')) : all
})

const delegateControllers = computed(() => fleet.activeMachines.filter((x) => x.id !== target.value?.id && x.owned !== false))
const removeLines = computed(() => [
  t('fleet.remove.dialogLine1'),
  t('fleet.remove.dialogLine2'),
  t('fleet.remove.dialogLine3'),
  t('fleet.remove.dialogLine4', { cmd: inlineCommands(uninstallCommands(target.value?.os)) }),
  ...(props.detachNote ? [props.detachNote] : []),
])

async function doRevoke() {
  const m = target.value
  dialog.value = null
  if (!m) return
  try {
    await actions.rotate(m)
    toast(t('fleet.revoke.done'))
  } catch (e) {
    toast((e as Error).message || t('fleet.revoke.failed'))
  }
}
async function doRemove() {
  const m = target.value
  dialog.value = null
  if (!m) return
  try {
    const res = await actions.remove(m, purgeArchives.value)
    removedPurge.value = res.archivePurge ?? null
    removedLines.value = [
      ...(res.archivePurge ? [t('fleet.remove.purgePending', { n: res.archivePurge.archives, time: formatDateTime(res.archivePurge.expiresAt) })] : []),
      ...(res.archivesOtherAccounts ? [t('fleet.remove.purgeOthers', { n: res.archivesOtherAccounts })] : []),
      t('fleet.remove.uninstallGuide'),
      ...uninstallCommands(m.os).map((c) => `${c.label}: ${c.cmd}`),
    ]
    dialog.value = 'removed'
  } catch (e) {
    if (isOpPwCancelled(e)) return
    toast((e as Error).message || t('fleet.remove.failed'))
  }
}
function closeDialog() {
  dialog.value = null
}
// 已移除弹框里的「去确认」：打开「等你决定」并定位到那张清除卡。
function reviewPurge() {
  const id = removedPurge.value?.decisionId
  closeDialog()
  if (id) routeDialogs.open('waiting', { decision: id })
}
// 机器设置里「去更新」：带上快照里这台电脑此刻的样子，不是打开菜单那一刻的。
function upgradeFromScope() {
  const m = target.value
  if (m) {
    const live = fleet.machines.find((x) => x.id === m.id) ?? m
    emit('upgrade', live, machineUpdateBadge(live)?.open ?? undefined)
  }
  closeDialog()
}
</script>

<template>
  <ContextMenu :open="open" :x="x" :y="y" :items="items" @close="emit('close')" />

  <template v-if="target">
    <MachineBasicsDialog v-if="dialog === 'rename'" :machine="target" field="name" :label="label(target)" @close="closeDialog" />
    <MachineSettingsModal v-if="dialog === 'scope'" :machine-id="target.id" @close="closeDialog" @upgrade="upgradeFromScope" />
    <MachineFilesDialog v-if="dialog === 'files'" :machine-id="target.id" :label="label(target)" @close="closeDialog" />
    <MachineRestartDialog v-if="dialog === 'restart'" :machine-id="target.id" :label="label(target)" @close="closeDialog" />
    <DebugTunnelDialog v-if="dialog === 'debug'" :open="true" :machine-id="target.id" :machine-label="label(target)" :online="target.online" @close="closeDialog" />
    <ShareMachineDialog v-if="dialog === 'share'" :machine="target" @close="closeDialog(); emit('shared')" />
    <DelegateMachineDialog :open="dialog === 'delegate'" :target="dialog === 'delegate' ? target : null" :controllers="delegateControllers" @close="closeDialog" />
    <ConfirmDialog
      :open="dialog === 'revoke'"
      :title="t('fleet.revoke.dialogTitle')"
      :message="t('fleet.revoke.dialogMessage')"
      :lines="detachNote ? [detachNote] : []"
      :confirm-label="t('fleet.revoke.dialogConfirm')"
      @confirm="doRevoke"
      @cancel="closeDialog"
    />
    <ConfirmDialog
      :open="dialog === 'remove'"
      danger
      :title="t('fleet.remove.dialogTitle')"
      :lines="removeLines"
      :confirm-label="t('fleet.remove.dialogConfirm')"
      @confirm="doRemove"
      @cancel="closeDialog"
    >
      <ArchivePurgeToggle v-model="purgeArchives" />
    </ConfirmDialog>
    <MachineMergeDialog v-if="dialog === 'merge'" :key="target.id" :machine="target" @close="closeDialog" @done="closeDialog" />
    <MachineRemoveDialog v-if="dialog === 'removeOffline'" :machine-id="target.id" :name="label(target) || target.id" :note="detachNote" @close="closeDialog" @done="closeDialog" />
    <ConfirmDialog
      :open="dialog === 'removed'"
      :acknowledge="!removedPurge"
      :title="t('fleet.remove.done')"
      :lines="removedLines"
      :confirm-label="removedPurge ? t('fleet.remove.purgeGo') : t('common.close')"
      :cancel-label="t('common.close')"
      @confirm="removedPurge ? reviewPurge() : closeDialog()"
      @cancel="closeDialog"
    />
  </template>
</template>
