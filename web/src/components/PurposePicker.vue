<script setup lang="ts">
// 给一台电脑设用途的浮层，卡片上的用途标签和右栏「用途」一行点开的都是它。标签选择：
//   · 顶上一格既能搜也能新建；下面每个用途是一枚标签，点一下选上（变色）、再点去掉，一台可以有多个；
//   · 每枚标签旁是这个用途的「不派活」开关，管理就在这里做完，不另开「管理用途」；
//   · 自建的用途标签上有 ×：先列出会受影响的电脑，确认后连同所有电脑上的引用一起删；
//     预置的开发机 / 环境机 / 生产机既不能删也不能改名（没有 ×、没有改名入口），只能开关「不派活」；
//   · 底部一句话说清这台电脑此刻能不能派活。
// 数据全在服务端（stores/purposes 读写）；外层是全站唯一的锚点浮层，点空白处、按 Esc 收起。
import { computed, nextTick, onMounted, ref, watch } from 'vue'
import { t, tn } from '../i18n'
import AnchoredPopover from './AnchoredPopover.vue'
import { PurposeApiError, type DeletePreview } from '../api/machinePurposes'
import { usePurposesStore } from '../stores/purposes'
import { purposeLabel, purposeTone, purposesOf } from '../util/machinePurpose'
import type { Machine, MachinePurpose } from '../wire/view'

const props = defineProps<{ machine: Machine; anchor: HTMLElement | null }>()
const emit = defineEmits<{ close: [] }>()
const store = usePurposesStore()

onMounted(() => void store.load())

// 这台电脑选中的用途：点一下先本地换掉，服务端确认后机群快照再把真值推回来；失败就退回去并说一句。
const picked = ref<string[]>(purposesOf(props.machine).map((p) => p.id))
watch(
  () => purposesOf(props.machine).map((p) => p.id).join(','),
  (ids) => { picked.value = ids ? ids.split(',') : [] },
)
const err = ref('')
const busy = ref(false)
async function guard(run: () => Promise<unknown>) {
  err.value = ''
  busy.value = true
  try {
    await run()
  } catch (e) {
    err.value = e instanceof PurposeApiError ? e.message : t('pur.err.generic')
  } finally {
    busy.value = false
  }
}

const q = ref('')
const rows = computed(() => {
  const k = q.value.trim().toLowerCase()
  return store.purposes.filter((p) => !k || purposeLabel(p).toLowerCase().includes(k))
})
const isOn = (id: string) => picked.value.includes(id)
const canCreate = computed(() => {
  const k = q.value.trim().toLowerCase()
  return !!k && !store.purposes.some((p) => purposeLabel(p).toLowerCase() === k)
})

async function pick(id: string) {
  const before = picked.value
  const next = before.includes(id) ? before.filter((x) => x !== id) : [...before, id]
  picked.value = next
  await guard(async () => {
    try {
      await store.setForMachine(props.machine.id, next)
    } catch (e) {
      picked.value = before
      throw e
    }
  })
}
async function create() {
  const name = q.value.trim()
  if (!name) return
  await guard(async () => {
    const p = await store.create(name)
    q.value = ''
    await pick(p.id)
  })
}
function onEnter() {
  if (canCreate.value) void create()
  else if (rows.value[0]) void pick(rows.value[0].id)
}
const toggleNoDispatch = (p: MachinePurpose, on: boolean) => guard(() => store.setNoDispatch(p.id, on))

// 改名（只限自建的用途）：点铅笔或双击标签，标签原地变成输入框，回车 / 失焦保存，Esc 放弃。
const editing = ref('')
const draft = ref('')
const root = ref<HTMLElement | null>(null)
function startRename(p: MachinePurpose) {
  if (p.preset) return
  editing.value = p.id
  draft.value = purposeLabel(p)
  void nextTick(() => root.value?.querySelector<HTMLInputElement>('.pp-rename')?.select())
}
async function saveRename() {
  const id = editing.value
  editing.value = ''
  const p = store.byId.get(id)
  const name = draft.value.trim()
  if (!p || !name || name === purposeLabel(p)) return
  await guard(() => store.rename(id, name))
}
function onRenameKey(e: KeyboardEvent) {
  if (e.key === 'Enter') void saveRename()
  else if (e.key === 'Escape') {
    e.stopPropagation()
    editing.value = ''
  }
}

// 删除：先在浮层里列出会受影响的电脑（服务端算的），确认后连引用一起删；确认是幂等的（已经删掉了再点什么也不做）。
// 预览之后受影响的电脑变了，服务端拒绝（preview_stale），这里重新预览让用户再看一遍。
const deleting = ref<DeletePreview | null>(null)
async function askDelete(p: MachinePurpose) {
  if (p.preset) return
  await guard(async () => { deleting.value = await store.previewDelete(p.id) })
}
async function confirmDelete() {
  const d = deleting.value
  if (!d) return
  await guard(async () => {
    try {
      await store.confirmDelete(d.purpose.id, d.ticket)
      deleting.value = null
    } catch (e) {
      if (e instanceof PurposeApiError && e.code === 'preview_stale') deleting.value = await store.previewDelete(d.purpose.id)
      throw e
    }
  })
}

const dispatchable = computed(() => !picked.value.some((id) => store.byId.get(id)?.noDispatch))
const unknown = computed(() => !!props.machine.purposesUnknown)
</script>

<template>
  <AnchoredPopover :open="true" :anchor="anchor" placement="bottom-end" :width="340" initial-focus="input" :label="t('pur.pick.title')" testid="purpose-picker" @close="emit('close')">
    <div ref="root" class="pp" :aria-busy="busy">
      <template v-if="!deleting">
        <p class="pp-h">{{ t('pur.pick.title') }}</p>
        <label class="pp-search">
          <i class="wb-ico" style="--src: url(/icons/wb/search.svg)" aria-hidden="true"></i>
          <input v-model="q" type="text" :placeholder="t('pur.pick.search')" :aria-label="t('pur.pick.search')" data-testid="purpose-search" @keydown.enter.prevent="onEnter" />
        </label>
        <p v-if="store.phase === 'unavailable'" class="pp-err" role="alert" data-testid="purpose-unavailable">{{ t('pur.err.unavailable') }}</p>
        <ul class="pp-list">
          <li v-for="p in rows" :key="p.id" class="pp-row" :data-testid="`purpose-row-${p.id}`">
            <span class="pp-tag" :class="{ on: isOn(p.id) }" :data-tone="purposeTone(p)">
              <input
                v-if="editing === p.id" v-model="draft" class="pp-rename" type="text" :aria-label="t('pur.pick.rename')" spellcheck="false"
                @keydown="onRenameKey" @blur="saveRename"
              />
              <button
                v-else type="button" class="pp-tag-main" role="checkbox" :aria-checked="isOn(p.id)" :title="p.preset ? t('pur.pick.presetLock') : undefined" :data-testid="`purpose-opt-${p.id}`"
                @click="pick(p.id)" @dblclick="startRename(p)"
              >{{ purposeLabel(p) }}</button>
              <button
                v-if="!p.preset && editing !== p.id" type="button" class="pp-tag-x" :aria-label="t('pur.pick.deleteAria', { name: purposeLabel(p) })"
                :title="t('pur.pick.deleteAria', { name: purposeLabel(p) })" :data-testid="`purpose-del-${p.id}`" @click="askDelete(p)"
              ><i class="wb-ico" style="--src: url(/icons/wb/close.svg)" aria-hidden="true"></i></button>
            </span>
            <button v-if="!p.preset && editing !== p.id" type="button" class="pp-ed" :title="t('pur.pick.rename')" :aria-label="`${t('pur.pick.rename')} ${purposeLabel(p)}`" @click="startRename(p)">
              <i class="wb-ico" style="--src: url(/icons/wb/edit.svg)" aria-hidden="true"></i>
            </button>
            <span class="pp-gap"></span>
            <label class="pp-sw" :title="t('pur.block.label')">
              <input type="checkbox" role="switch" :checked="p.noDispatch" :aria-label="t('pur.pick.blockAria', { name: purposeLabel(p) })" :data-testid="`purpose-block-${p.id}`" @change="toggleNoDispatch(p, ($event.target as HTMLInputElement).checked)" />
              <i aria-hidden="true"></i>
              <span>{{ t('pur.block.short') }}</span>
            </label>
          </li>
          <li v-if="canCreate" class="pp-row">
            <button type="button" class="pp-new" data-testid="purpose-create" @click="create">
              <span aria-hidden="true">+</span>{{ t('pur.pick.create', { name: q.trim() }) }}
            </button>
          </li>
        </ul>
        <p v-if="err" class="pp-err" role="alert" data-testid="purpose-error">{{ err }}</p>
        <p class="pp-note" :data-block="unknown || !dispatchable" data-testid="purpose-note">
          {{ unknown ? t('dev.kind.unknown.note') : dispatchable ? t('pur.pick.canWork') : t('pur.pick.noWork') }}
        </p>
      </template>

      <div v-else class="pp-del" role="alertdialog" :aria-label="t('pur.del.title', { name: purposeLabel(deleting.purpose) })" data-testid="purpose-delete-confirm">
        <p class="pp-del-h">{{ t('pur.del.title', { name: purposeLabel(deleting.purpose) }) }}</p>
        <template v-if="deleting.affectedMachines.length">
          <p class="pp-del-p">{{ tn('pur.del.affects', deleting.affectedMachines.length) }}</p>
          <ul class="pp-del-list" data-testid="purpose-delete-affected"><li v-for="m in deleting.affectedMachines" :key="m.id">{{ m.name }}</li></ul>
          <template v-if="deleting.becomesDispatchable.length">
            <p class="pp-del-warn" data-testid="purpose-delete-unblock">{{ t('pur.del.unblock') }}</p>
            <ul class="pp-del-list"><li v-for="m in deleting.becomesDispatchable" :key="m.id">{{ m.name }}</li></ul>
          </template>
        </template>
        <p v-else class="pp-del-p">{{ t('pur.del.unused') }}</p>
        <p v-if="err" class="pp-err" role="alert" data-testid="purpose-error">{{ err }}</p>
        <div class="pp-del-btns">
          <button type="button" class="wb-btn" :disabled="busy" @click="deleting = null; err = ''">{{ t('pur.del.cancel') }}</button>
          <button type="button" class="wb-btn danger" :disabled="busy" data-testid="purpose-delete-ok" @click="confirmDelete">{{ t('pur.del.ok') }}</button>
        </div>
      </div>
    </div>
  </AnchoredPopover>
</template>

<style scoped>
.pp { display: flex; flex-direction: column; }
.pp-h { margin: 4px 6px 6px; font-size: 12px; color: var(--ink-faint); }
.pp-search { display: flex; align-items: center; gap: 6px; margin: 0 2px 6px; padding: 6px 8px; border: 1px solid var(--line); border-radius: 8px; color: var(--ink-faint); }
.pp-search:focus-within { border-color: var(--azure); }
.pp-search .wb-ico { width: 12px; height: 12px; }
.pp-search input { flex: 1; min-width: 0; font: inherit; font-size: 13px; color: var(--ink); background: transparent; border: 0; outline: 0; }
.pp-list { list-style: none; margin: 0; padding: 0; max-height: 280px; overflow-y: auto; }
.pp-row { display: flex; align-items: center; gap: 4px; min-width: 0; padding: 3px 4px; border-radius: 8px; }
.pp-row:hover { background: color-mix(in srgb, var(--paper-3) 60%, transparent); }
.pp-gap { flex: 1; }
/* 标签：没选是描边空心，选上就填色；只有这一种样子，悬停只改鼠标形状。 */
.pp-tag {
  display: inline-flex; align-items: center; min-width: 0; max-width: 180px; height: 24px; box-sizing: border-box;
  border: 1px solid var(--line); border-radius: 999px; background: transparent; color: var(--ink-2);
}
.pp-tag.on { border-color: color-mix(in srgb, var(--azure) 45%, transparent); background: var(--azure-wash); color: var(--azure-ink); font-weight: 600; }
.pp-tag.on[data-tone='env'] { border-color: color-mix(in srgb, var(--gold) 50%, transparent); background: var(--gold-wash); color: var(--gold-ink); }
.pp-tag.on[data-tone='prod'] { border-color: color-mix(in srgb, var(--vermilion) 45%, transparent); background: color-mix(in srgb, var(--vermilion) 12%, transparent); color: var(--verm-ink, var(--vermilion)); }
.pp-tag.on[data-tone='custom'] { border-color: color-mix(in srgb, var(--teal) 50%, transparent); background: color-mix(in srgb, var(--teal) 14%, transparent); color: var(--ink); }
.pp-tag-main {
  min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; padding: 0 10px; height: 100%;
  font: inherit; font-size: 12.5px; color: inherit; background: none; border: 0; border-radius: 999px; cursor: pointer;
}
.pp-tag-main:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.pp-tag-x { display: grid; place-items: center; flex: none; width: 18px; height: 18px; margin: 0 3px 0 -6px; padding: 0; color: inherit; background: none; border: 0; border-radius: 50%; cursor: pointer; opacity: .7; }
.pp-tag-x:hover, .pp-tag-x:focus-visible { opacity: 1; background: color-mix(in srgb, currentColor 18%, transparent); outline: 0; }
.pp-tag-x .wb-ico { width: 9px; height: 9px; }
.pp-rename { width: 120px; height: 100%; box-sizing: border-box; padding: 0 10px; font: inherit; font-size: 12.5px; color: var(--ink); background: var(--paper); border: 0; border-radius: 999px; outline: 2px solid var(--azure); }
.pp-ed { display: grid; place-items: center; flex: none; width: 22px; height: 22px; padding: 0; color: var(--ink-faint); background: none; border: 0; border-radius: 6px; cursor: pointer; opacity: 0; }
.pp-row:hover .pp-ed, .pp-ed:focus-visible { opacity: 1; }
@media (hover: none) { .pp-ed { opacity: 1; } }
.pp-ed:hover { color: var(--ink); background: var(--paper-3); }
.pp-ed .wb-ico { width: 11px; height: 11px; }
.pp-sw { flex: none; display: inline-flex; align-items: center; gap: 6px; font-size: 11.5px; color: var(--ink-faint); cursor: pointer; }
.pp-sw input { position: absolute; opacity: 0; width: 1px; height: 1px; }
.pp-sw i { position: relative; width: 26px; height: 15px; border-radius: 999px; background: var(--line); transition: background .15s; }
.pp-sw i::after { content: ''; position: absolute; top: 2px; left: 2px; width: 11px; height: 11px; border-radius: 50%; background: var(--paper-2); box-shadow: 0 1px 2px rgba(var(--shadow-rgb), .3); transition: transform .15s; }
.pp-sw input:checked + i { background: var(--gold); }
.pp-sw input:checked + i::after { transform: translateX(11px); }
.pp-sw input:checked ~ span { color: var(--gold-ink); }
.pp-sw input:focus-visible + i { outline: 2px solid var(--azure); outline-offset: 2px; }
.pp-new { display: flex; align-items: center; gap: 6px; width: 100%; padding: 4px 6px; font: inherit; font-size: 13px; text-align: left; color: var(--azure-ink); background: none; border: 0; border-radius: 7px; cursor: pointer; }
.pp-new:hover { background: var(--paper-3); }
.pp-err { margin: 6px 6px 0; font-size: 12px; line-height: 1.5; color: var(--verm-ink, var(--vermilion)); }
.pp-note { margin: 8px 6px 4px; padding-top: 8px; border-top: 1px solid var(--line-2); font-size: 11.5px; line-height: 1.5; color: var(--ink-faint); }
.pp-note[data-block='true'] { color: var(--gold-ink); }
.pp-del { padding: 6px 6px 4px; }
.pp-del-h { margin: 0 0 8px; font-size: 13.5px; font-weight: 600; color: var(--ink); }
.pp-del-p { margin: 0 0 6px; font-size: 12.5px; line-height: 1.6; color: var(--ink-2); }
.pp-del-list { margin: 0 0 8px; padding-left: 18px; font-size: 12.5px; line-height: 1.7; color: var(--ink); }
.pp-del-warn { margin: 0 0 8px; padding: 6px 8px; font-size: 12px; line-height: 1.6; color: var(--gold-ink); background: var(--gold-wash); border-radius: 7px; }
.pp-del-btns { display: flex; justify-content: flex-end; gap: 8px; margin-top: 4px; }
.pp-del-btns .danger { background: var(--vermilion); border-color: var(--vermilion); color: var(--on-accent); font-weight: 600; }
</style>
