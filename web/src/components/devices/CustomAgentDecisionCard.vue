<script setup lang="ts">
// 决策卡：智能体提议在某台电脑上添加 / 删除一个自定义智能体，等你本人确认。
// 名称与启动命令逐字显示（命令按参数拼回一行，含空格的参数加引号，与设置里看到的一致）；
// 两个按钮回给服务端的是它下发的选项本身，不在这里另起选项名。
import { computed } from 'vue'
import { t } from '../../i18n'
import { joinCommand } from '../../util/agentCaps'
import type { DecisionView } from '../../wire/events'

const props = defineProps<{ decision: DecisionView; busy?: boolean }>()
const emit = defineEmits<{ answer: [value: string] }>()

const ask = computed(() => props.decision.customAgent!)
const removing = computed(() => ask.value.op === 'remove')
const title = computed(() =>
  removing.value ? t('agentCustom.removeTitle', { name: ask.value.name }) : t('agentCustom.confirm.title', { computer: ask.value.machineName, name: ask.value.name }),
)
const body = computed(() => (removing.value ? t('agentCustom.removeBody') : t('agentCustom.confirm.body', { command: joinCommand(ask.value.command ?? []) })))

// 选项值取服务端下发的：有选项码回码，没有就回原文；按码认出「同意」那一项，认不出按顺序取。
function choice(code: 'approve' | 'reject'): string {
  const codes = props.decision.optionCodes ?? []
  const options = props.decision.options ?? []
  const at = codes.indexOf(code)
  const index = at >= 0 ? at : code === 'approve' ? 0 : 1
  return codes[index] ?? options[index] ?? ''
}
</script>

<template>
  <article class="cad-card" data-testid="custom-agent-card" :data-op="ask.op">
    <h4 class="cad-h" data-testid="custom-agent-card-title">{{ title }}</h4>
    <p class="cad-body" data-testid="custom-agent-card-body">{{ body }}</p>
    <div class="cad-acts">
      <button type="button" class="wb-btn" :disabled="busy" data-testid="custom-agent-reject" @click="emit('answer', choice('reject'))">
        {{ removing ? t('agentCustom.cancel') : t('agentCustom.confirm.decline') }}
      </button>
      <button type="button" class="wb-btn" :class="removing ? 'danger' : 'primary'" :disabled="busy" data-testid="custom-agent-approve" @click="emit('answer', choice('approve'))">
        {{ removing ? t('agentCustom.removeConfirm') : t('agentCustom.confirm.add') }}
      </button>
    </div>
  </article>
</template>

<style scoped>
.cad-card { display: flex; flex-direction: column; gap: 10px; min-width: 0; padding: 14px 16px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2); }
.cad-h { margin: 0; font-size: 14px; font-weight: 600; overflow-wrap: anywhere; }
.cad-body { margin: 0; font-size: 13px; line-height: 1.6; color: var(--ink); overflow-wrap: anywhere; white-space: pre-wrap; }
.cad-acts { display: flex; flex-wrap: wrap; gap: 8px; }
.cad-acts .wb-btn { min-height: 40px; justify-content: center; }
</style>
