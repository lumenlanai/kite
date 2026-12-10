<script setup lang="ts">
// 对话中途「换模型 / 思考深度」的小卡。深度用的就是新建会话弹框那一个 EffortSlider（同一个组件），
// 差别只在中途切换没有「默认」这一格（withDefault=false），当前那个模型标「当前」；
// 点一个模型 = 要换模型（随后由外面弹提醒）；深度定下来（松手 / 点圆点 / 键盘停手）= 只换深度（不弹提醒，直接排上）。
// 正在换（applying）时整张卡只读：选项与滑块置灰，顶上一行说明「正在换，换完再改」。
// 本组件不发请求、不改会话：只把用户的选择交给外面。
import { computed, ref, watch } from 'vue'
import AnchoredPopover from '../AnchoredPopover.vue'
import EffortSlider from '../EffortSlider.vue'
import ModelPickList from '../ModelPickList.vue'
import UnappliedRows from '../UnappliedRows.vue'
import AgentKeyNote from '../agentKey/AgentKeyNote.vue'
import AgentKeyStopNote from '../agentKey/AgentKeyStopNote.vue'
import { popKeyShown, type KeyView } from '../agentKey/agentKeyRows'
import type { RunOptionsState } from '../../util/runOptionsState'
import type { DshBlock } from '../../api/modelOptions'
import type { ModelGroup } from '../../api/workflows'
import type { MachineKeyActionName } from '../../wire/events'
import { locale, t } from '../../i18n'
import { chatSwitchMessages } from '../../i18n/chatSwitch'

const props = defineProps<{
  optionsState?: RunOptionsState
  failText?: string
  open: boolean
  anchor: HTMLElement | null
  model: string
  models: readonly string[]
  /** OpenCode 按厂商分好的清单（完整取值）；缺 = 平铺。 */
  groups?: readonly ModelGroup[]
  labels?: Readonly<Record<string, string>>
  effort: string
  efforts: readonly string[]
  /** 当前模型不能调深度（核实过的模型，如 Haiku 4.5）：不画轨道，只留一行字。 */
  effortFixed?: boolean
  /** 带 choices 的会话正在换模型：深度区置灰并只说「换好模型后可调」（新模型的档位换好才知道）。 */
  effortPendingModel?: boolean
  /** 有一个切换正在生效：这时不接新的。 */
  switching?: boolean
  /** 此刻换不了的原因码：清单与滑块换成一句原因；要更新云鸢才有按钮，没配密钥只说原因。 */
  blocked?: '' | DshBlock
  /** DeepSeek 在这台电脑上的密钥状态（projectKey 的结果）：不是「已就绪」也不是「离线」时，在小卡里说一句并给入口，清单非空也一样；不传就不画。 */
  keyView?: KeyView | null
  /** keyView 对着的智能体编号（密钥小卡里的名字取它的显示名）；传了 keyView 就要传它。 */
  keyAgent?: string
  /** 刚点过「停止使用」：'ok' 已停止 / 'failed' 暂时没能停止，请稍后再试。 */
  keyStopped?: '' | 'ok' | 'failed'
  /** 没生效的设置（已整理成句）：常驻在小卡末尾，没有就不出现。 */
  unapplied?: readonly string[]
}>()
const emit = defineEmits<{ close: []; reread: []; model: [value: string]; effort: [value: string]; resolve: [code: string]; keyAction: [kind: MachineKeyActionName] }>()
const words = computed(() => chatSwitchMessages[locale.value])
const keyShown = computed(() => !!props.keyView && popKeyShown(props.keyView))
// 拖动中滑块即时跟手；真正发请求只在 commit。外面的取值变了（排上 / 换好 / 撤销）就跟回去。
const draft = ref(props.effort)
watch(() => [props.effort, props.open], () => { draft.value = props.effort })
function onCommit(value: string) {
  if (value && value !== props.effort) emit('effort', value)
}
</script>

<template>
  <AnchoredPopover :open="open" :anchor="anchor" placement="top-end" :width="300" :label="words.pop" testid="switch-pop" @close="emit('close')">
    <div class="smp">
      <p class="smp-title">{{ words.pop }}</p>
      <p v-if="switching" class="smp-note smp-busy" role="status" data-testid="switch-pop-busy">{{ words.switching }}</p>
      <div v-if="blocked" class="smp-blocked" data-testid="switch-pop-blocked" :data-code="blocked">
        <!-- 有密钥状态就用同一套说法与按钮；没有才回到下面原来的一句话。 -->
        <div v-if="keyShown" class="smp-key smp-key-blocked" data-testid="switch-pop-key">
          <AgentKeyStopNote v-if="keyStopped" :agent="keyAgent ?? ''" :failed="keyStopped === 'failed'" />
          <AgentKeyNote :agent="keyAgent ?? ''" :view="keyView!" variant="pop" @action="(k) => emit('keyAction', k)" />
        </div>
        <template v-else>
        <p class="smp-note">{{ blocked === 'dsh_key_missing' ? words.blockedKey : words.blockedUpdate }}</p>
        <button v-if="blocked === 'dsh_update_required'" type="button" class="smp-go" data-testid="switch-pop-resolve" @click="emit('resolve', blocked)">{{ words.blockedUpdateGo }}</button>
        </template>
      </div>
      <template v-else>
      <p v-if="optionsState === 'loading' || optionsState === 'updating'" class="smp-note" role="status" data-testid="switch-options-status">{{ optionsState === 'loading' ? words.optionsLoading : words.optionsUpdating }}</p>
      <div v-if="optionsState === 'failed'" class="smp-options-error" role="status" data-testid="switch-options-failed">
        <p class="smp-note">{{ failText || words.optionsFailed }}</p>
        <button type="button" class="smp-go" data-testid="switch-options-reread" @click="emit('reread')">{{ words.optionsRetry }}</button>
      </div>
      <div class="smp-list">
        <ModelPickList :model="model" :models="models" :groups="groups" :labels="labels" mark="tag" :disabled="switching" row-testid="switch-pop-model" @pick="(m) => (model === m ? emit('close') : emit('model', m))" />
      </div>
      <div v-if="keyShown" class="smp-key" data-testid="switch-pop-key">
        <AgentKeyStopNote v-if="keyStopped" :agent="keyAgent ?? ''" :failed="keyStopped === 'failed'" />
        <AgentKeyNote :agent="keyAgent ?? ''" :view="keyView!" variant="pop" @action="(k) => emit('keyAction', k)" />
      </div>
      <div v-if="!optionsState || optionsState === 'loading' || optionsState === 'ready' || efforts.length > 0" class="smp-effort">
        <EffortSlider
          v-model="draft"
          :options="effortFixed || effortPendingModel ? [] : efforts"
          :with-default="false"
          :disabled="switching"
          :pending="optionsState === 'loading'"
          :note="(effortPendingModel ? words.effortAfterModel : '') || (optionsState === 'ready' ? (effortFixed ? t('newSession.effort.modelFixed') : t('newSession.effort.none')) : '')"
          @commit="onCommit"
        />
      </div>
      </template>
      <UnappliedRows :lines="unapplied ?? []" />
    </div>
  </AnchoredPopover>
</template>

<style scoped>
.smp { padding: 4px 4px 6px; /* 站点的 azure-ink 在白底上只有 4.4:1、在浅蓝底的小标签上不到 4:1，这里掺深一些（与深度滑块的档名同一思路）。 */ --smp-azure: color-mix(in srgb, var(--azure-ink) 62%, var(--ink)); }
.smp-title { margin: 0; padding: 4px 6px 6px; font-size: 12px; font-weight: 600; color: var(--ink-2); }
.smp-list { padding-bottom: 4px; border-bottom: 1px solid var(--line-2); }
.smp-effort { padding: 10px 6px 2px; }
.smp-key { display: flex; flex-direction: column; gap: 2px; padding: 8px 6px; border-bottom: 1px solid var(--line-2); }
.smp-key-blocked { padding: 0 6px; border-bottom: 0; }
.smp-note { margin: 0; padding: 2px 6px 4px; font-size: 12.5px; color: var(--ink-2); }
.smp-note.smp-busy { padding-top: 0; color: var(--gold-ink); }
/* 换不了：一句提示色的原因（要更新云鸢时下面一个主按钮）；不留空清单。 */
.smp-blocked { display: flex; flex-direction: column; align-items: flex-start; gap: 8px; padding: 2px 0 6px; }
.smp-blocked .smp-note { color: var(--gold-ink); text-wrap: pretty; line-break: strict; }
.smp-go { margin: 0 6px; padding: 5px 12px; border: 1px solid var(--azure-ink); border-radius: 8px; background: var(--azure-ink); font: inherit; font-size: 12.5px; font-weight: 600; color: var(--on-accent); cursor: pointer; }
</style>
