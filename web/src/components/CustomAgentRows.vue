<script setup lang="ts">
// 这台电脑上用户自己添加的智能体：每项一行（名称 + 「自定义」标签 + 命令 + 更多），列表末尾是「添加其它智能体」。
// 数据只读电脑上报的 AgentInfo（tier=custom），增删都发请求、结果随机群快照回来，不本地乐观改。
//   · 被分享的人：自定义项照常列出，没有「更多」，也没有添加入口。
//   · 电脑离线、或没放行终端：入口置灰，悬停与点按都说原因（点按走角落浮层，不在列表里插任何东西）。
//   · 命令在这台电脑上找不到：原位副行换成「找不到这个命令」，没有安装入口。
import { computed, ref } from 'vue'
import AnchoredPopover from './AnchoredPopover.vue'
import ConfirmDialog from './ConfirmDialog.vue'
import CustomAgentDialog from './CustomAgentDialog.vue'
import { useMachineActions } from '../composables/useMachineActions'
import { toast, toastError, toastSuccess } from '../composables/useToast'
import { customAgentsOf, joinCommand } from '../util/agentCaps'
import { t } from '../i18n'
import type { AgentInfo } from '../wire/view'
import type { Machine } from '../wire/view'

const props = defineProps<{ machine: Machine }>()
const actions = useMachineActions()

const customs = computed(() => customAgentsOf(props.machine.agents))
// 模板里直接用的几个值先取出来（customAgentsOf 已保证 custom 一定在）。
const rows = computed(() =>
  customs.value.map((agent) => {
    const c = agent.custom!
    return { agent, id: c.id, display: c.display, command: joinCommand(c.argv), missing: agent.installed === false }
  }),
)
const owner = computed(() => props.machine.owned !== false)
// 只有这台电脑支持自定义智能体时服务端才会带上 customAgentsRev（0 也算）；没有就不开放入口。
const supported = computed(() => props.machine.customAgentsRev != null)
const addBlock = computed(() => {
  if (!props.machine.online) return t('agentCustom.offline')
  if (props.machine.shellEnabled === false) return t('agentCustom.noShell')
  return ''
})

const editing = ref<AgentInfo | null>(null)
const adding = ref(false)
function onAdd() {
  if (addBlock.value) return void toast(addBlock.value)
  adding.value = true
}

const menuFor = ref<string>('')
const menuAnchor = ref<HTMLElement | null>(null)
function openMenu(a: AgentInfo, e: Event) {
  const el = e.currentTarget as HTMLElement
  const id = a.custom?.id ?? ''
  if (menuFor.value === id) return void (menuFor.value = '')
  menuAnchor.value = el
  menuFor.value = id
}
const menuAgent = computed(() => customs.value.find((a) => a.custom?.id === menuFor.value) ?? null)
function startEdit() {
  editing.value = menuAgent.value
  menuFor.value = ''
}

const removing = ref<AgentInfo | null>(null)
const removeBusy = ref(false)
function startRemove() {
  removing.value = menuAgent.value
  menuFor.value = ''
}
async function confirmRemove() {
  const a = removing.value
  if (!a?.custom || removeBusy.value) return
  removeBusy.value = true
  try {
    await actions.removeCustom(props.machine, a.custom.id)
    toastSuccess(t('agentCustom.removed'))
    removing.value = null
  } catch (e) {
    toastError((e as Error).message || t('agentCustom.err.fallback'))
  } finally {
    removeBusy.value = false
  }
}
</script>

<template>
  <section v-if="rows.length || (owner && supported)" class="car" data-testid="custom-agent-rows">
    <ul v-if="rows.length" class="car-list">
      <li v-for="r in rows" :key="r.id" class="car-row" :data-testid="`car-row-${r.id}`">
        <span class="car-name" :title="r.display">{{ r.display }}</span>
        <span class="car-tag" data-testid="car-tag">{{ t('agentCustom.tag') }}</span>
        <span class="car-sub" :class="{ bad: r.missing }" :title="r.missing ? undefined : r.command" :data-testid="`car-sub-${r.id}`">{{ r.missing ? t('agentCustom.notFound') : r.command }}</span>
        <button v-if="owner" type="button" class="car-more" :aria-label="t('agentCustom.more')" aria-haspopup="menu" :aria-expanded="menuFor === r.id" :data-testid="`car-more-${r.id}`" @click="openMenu(r.agent, $event)">
          <i class="wb-ico" style="--src: url(/icons/wb/more.svg)" aria-hidden="true"></i>
        </button>
      </li>
    </ul>
    <button v-if="owner && supported" type="button" class="car-add" :class="{ off: !!addBlock }" :aria-disabled="!!addBlock || undefined" :title="addBlock || undefined" data-testid="car-add" @click="onAdd">
      <span aria-hidden="true">＋</span> {{ t('agentCustom.add') }}
    </button>
    <AnchoredPopover :open="!!menuAgent" :anchor="menuAnchor" placement="bottom-end" :width="140" role="menu" :label="t('agentCustom.more')" testid="car-menu" @close="menuFor = ''">
      <button type="button" role="menuitem" class="car-item" data-testid="car-edit" @click="startEdit">{{ t('agentCustom.edit') }}</button>
      <button type="button" role="menuitem" class="car-item" data-testid="car-remove" @click="startRemove">{{ t('agentCustom.remove') }}</button>
    </AnchoredPopover>
    <Teleport to="body">
      <CustomAgentDialog v-if="adding" :machine="machine" @close="adding = false" />
      <CustomAgentDialog v-if="editing" :machine="machine" :agent="editing" @close="editing = null" />
      <ConfirmDialog
        :open="!!removing"
        :title="removing ? t('agentCustom.removeTitle', { name: removing.custom?.display ?? '' }) : ''"
        :message="t('agentCustom.removeBody')"
        :confirm-label="t('agentCustom.removeConfirm')"
        :cancel-label="t('agentCustom.cancel')"
        :busy="removeBusy"
        danger
        @confirm="confirmRemove"
        @cancel="removing = null"
      />
    </Teleport>
  </section>
</template>

<style scoped>
.car { margin: 8px 0 0; container-type: inline-size; }
.car-list { list-style: none; margin: 0; padding: 0; }
.car-row { display: grid; grid-template-columns: auto auto minmax(0, 1fr) auto; align-items: center; column-gap: 8px; padding: 9px 0; border-top: 1px solid var(--line-2); min-width: 0; }
.car-name { min-width: 0; max-width: 9.5rem; font-size: 13.5px; font-weight: 600; color: var(--ink); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.car-tag { padding: 0 7px; font-size: 11.5px; line-height: 18px; color: var(--ink-2); background: var(--paper-3, rgba(127, 127, 127, .12)); border-radius: 999px; white-space: nowrap; }
.car-sub { min-width: 0; font-family: var(--mono); font-size: 12px; color: var(--ink-2); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.car-sub.bad { font-family: inherit; font-size: 12.5px; color: var(--warn-ink, #b7791f); }
.car-more { width: 28px; height: 28px; display: inline-flex; align-items: center; justify-content: center; color: var(--ink-2); background: transparent; border: 0; border-radius: 8px; cursor: pointer; }
.car-more:hover { background: var(--paper-3); }
.car-more:focus-visible, .car-add:focus-visible, .car-item:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.car-add { margin: 6px 0 0; padding: 6px 0; font: inherit; font-size: 13px; color: var(--azure-ink); background: transparent; border: 0; cursor: pointer; }
.car-add.off { color: var(--ink-faint); cursor: default; }
.car-item { display: block; width: 100%; padding: 8px 10px; font: inherit; font-size: 13px; color: var(--ink); text-align: left; background: transparent; border: 0; border-radius: 6px; cursor: pointer; }
.car-item:hover { background: var(--paper-3); }
@container (max-width: 360px) {
  .car-row { grid-template-columns: minmax(0, 1fr) auto auto; row-gap: 2px; }
  .car-sub { grid-column: 1 / -1; grid-row: 2; }
}
</style>
