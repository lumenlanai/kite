<script setup lang="ts">
// 行动页头里的「同时 N 路 · 在跑 M」：这条行动里同时在跑的成员最多几路，与旁边的「审批方式」是两个互不相干的设置。
// 在跑数 M 由页面按实时会话传进来（与左栏卡片、成员列表同一个口径），上限 N 读服务端；满了显示「已满」。
// 点开可以改上限（1–20），调高调低都立即生效，只有你本人能改；成员结束或被收起后名额自动空出来。
import { computed, ref, watch } from 'vue'
import { actionConcurrencyErrorText } from '../../api/actionConcurrency'
import { useActionConcurrency } from '../../composables/useActionConcurrency'
import { actionGrantMessages, CONCURRENCY_CHOICES, CONCURRENCY_DEFAULT } from '../../i18n/actionGrant'
import { locale } from '../../i18n'
import AnchoredPopover from '../AnchoredPopover.vue'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import ActionDefaultsSave from './ActionDefaultsSave.vue'

// running：页面按实时会话数的在跑成员；starting：服务端占位里正在启动 / 恢复、还没有会话的成员。两者之和就是占着的名额 M。
const props = defineProps<{ taskId: string; running: number; starting?: number; memberCount?: number }>()

const words = computed(() => actionGrantMessages[locale.value])
// 上限与概览办公室读同一份（同一个轮询）；还没读到时按默认显示。
const shared = useActionConcurrency(() => props.taskId)
const max = computed(() => shared.value.value ?? CONCURRENCY_DEFAULT)
const draft = ref<number>(CONCURRENCY_DEFAULT)
const busy = ref(false)
const error = ref('')
const saved = ref(false)

// 用户在「等你决定」里同意了调高、或在别处改了：共享轮询隔一会儿读一次；成员数变化时立刻读一次。
watch(() => [props.memberCount, props.running, props.starting], () => void shared.reload())

// 三个名字各管各的：在跑（running，对应成员行）、启动中（starting）、占用（used = 两者之和，判上限用它）。
// 满了仍显示真实的在跑 / 启动中数；用户把上限调到比现有成员还小时占用会大于上限，如实写出来。
const startingCount = computed(() => props.starting ?? 0)
const used = computed(() => props.running + startingCount.value)
const full = computed(() => used.value >= max.value)
const chipText = computed(
  () =>
    (full.value ? words.value.ccHeadFull : words.value.ccHead).replace('{n}', String(max.value)) +
    words.value.ccRunning.replace('{r}', String(props.running)) +
    (startingCount.value > 0 ? words.value.ccStarting.replace('{k}', String(startingCount.value)) : ''),
)

// 浮层由 AnchoredPopover 承载：点外面 / Esc / 滚动即收，收起后焦点回到胶囊。
const popOpen = ref(false)
const pill = ref<HTMLButtonElement | null>(null)
const choices = computed<KOption[]>(() => CONCURRENCY_CHOICES.map((n) => ({ value: String(n), label: String(n) })))
function closePop() {
  popOpen.value = false
}
function onPill() {
  if (popOpen.value) return closePop()
  error.value = ''
  saved.value = false
  draft.value = max.value
  popOpen.value = true
}

async function save() {
  if (busy.value || draft.value === max.value) return closePop()
  busy.value = true
  error.value = ''
  try {
    await shared.set(draft.value)
    saved.value = true
    closePop()
  } catch (e) {
    error.value = actionConcurrencyErrorText(e)
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <div class="acc" data-testid="action-concurrency">
    <button
      ref="pill"
      type="button"
      class="acc-pill"
      :class="{ full }"
      :title="words.ccTitle"
      :aria-expanded="popOpen"
      aria-haspopup="dialog"
      data-testid="action-concurrency-chip"
      :data-state="full ? 'full' : 'open'"
      @click="onPill"
    >
      <i class="wb-ico" style="--src: url(/icons/wb/lanes.svg)" aria-hidden="true"></i>
      <span class="acc-pill-t">{{ chipText }}</span>
    </button>
    <AnchoredPopover :open="popOpen" :anchor="pill" :width="300" :label="words.ccPopTitle" testid="action-concurrency-pop" @close="closePop">
      <div class="acc-pop">
        <p>{{ words.ccPopBody }}</p>
        <p v-if="full" class="acc-full" data-testid="action-concurrency-full">{{ words.ccPopFull.replace('{m}', String(used)) }}</p>
        <p v-if="startingCount > 0" data-testid="action-concurrency-starting">{{ words.ccPopStarting.replace('{k}', String(startingCount)) }}</p>
        <label class="acc-row">
          <span>{{ words.ccLabel }}</span>
          <KSelect class="acc-sel" :model-value="String(draft)" :options="choices" :searchable="false" :disabled="busy" testid="action-concurrency-select" @update:model-value="(v) => (draft = Number(v))" />
          <span v-if="words.ccUnit">{{ words.ccUnit }}</span>
        </label>
        <p v-if="error" class="acc-err" role="alert" data-testid="action-concurrency-error">{{ error }}</p>
        <div class="acc-pop-r">
          <button type="button" class="acc-link" @click="closePop()">{{ words.close }}</button>
          <button type="button" class="acc-link primary" :disabled="busy || draft === max" data-testid="action-concurrency-save" @click="save">
            {{ busy ? words.ccSaving : words.ccSave }}
          </button>
        </div>
        <ActionDefaultsSave :task-id="taskId" :max="max" />
      </div>
    </AnchoredPopover>
  </div>
</template>

<style scoped>
.acc { position: relative; flex: none; display: inline-flex; min-width: 0; }
.acc-pill {
  display: inline-flex; align-items: center; gap: 4px; height: 20px; box-sizing: border-box; padding: 0 7px 0 5px;
  font: inherit; font-size: 11.5px; line-height: 1; white-space: nowrap; color: var(--ink-faint);
  border: 1px solid var(--line); border-radius: 10px; background: none; cursor: pointer;
}
.acc-pill .wb-ico { width: 12px; height: 12px; }
.acc-pill:hover { color: var(--azure); border-color: var(--azure-soft); }
.acc-pill.full { color: var(--gold-ink, var(--gold)); border-color: var(--gold-line, var(--gold)); background: color-mix(in srgb, var(--gold) 10%, transparent); }
.acc-pill:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
/* 外壳（圆角 / 描边 / 阴影 / 落位 / 层级）由 AnchoredPopover 给；这里只管里面的排版。 */
.acc-pop { padding: 4px 6px; font-size: 12.5px; color: var(--ink-2); white-space: normal; }
.acc-pop p { margin: 0 0 6px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.acc-full { color: var(--gold-ink, var(--ink)); }
.acc-row { display: flex; align-items: center; gap: 8px; margin: 8px 0 8px; font-size: 13px; color: var(--ink-2); }
.acc-row .acc-sel { flex: none; width: 76px; }
.acc-pop-r { display: flex; justify-content: flex-end; gap: 14px; }
.acc-link { font: inherit; font-size: 12px; color: var(--ink-faint); background: none; border: 0; padding: 2px 0; cursor: pointer; }
.acc-link.primary { color: var(--azure); }
.acc-link:hover:not(:disabled) { text-decoration: underline; }
.acc-link:disabled { cursor: default; opacity: 0.5; }
.acc-link:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; border-radius: 6px; }
.acc-err { color: var(--danger, #d24); margin: 0 0 6px; }
</style>
