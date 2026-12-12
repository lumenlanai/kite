<script setup lang="ts">
// 「等你决定」里机器人的确认卡（kind=bot_confirm，卡号前缀 bx_）：机器人在你不在时想做的一件改动 / 花钱 / 删除的事。
// 卡面结构与运维卡同一套：来源行（机器人 · 哪次运行）+ 风险标、问题、冻结的预览、底部有效期 + 按钮；结果用浮层说，不在卡下插提示。
// 信息架构预览：按钮只在本地结清，不接后端。
import { computed, ref } from 'vue'
import { useRouter } from 'vue-router'
import { locale, t, type TParams } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import { toast } from '../../composables/useToast'
import { useDecisionsStore } from '../../stores/decisions'
import { useRouteDialogsStore } from '../../stores/routeDialogs'
import type { DecisionView } from '../../wire/events'
import { markBotConfirmAnswered } from '../../api/mockFeed'

const b = (key: string, p?: TParams) => t(key as MessageKey, p)
const props = defineProps<{ decision: DecisionView }>()
const decisions = useDecisionsStore()
const routeDialogs = useRouteDialogsStore()
const router = useRouter()
const c = computed(() => props.decision.botConfirm!)
const busy = ref(false)
const fmt = (iso: string) => new Date(iso).toLocaleString(locale.value === 'zh' ? 'zh-CN' : 'en-GB', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hour12: false })
const from = computed(() => b('bots.decide.from', { name: c.value.botName, time: fmt(c.value.runAt) }))
function answer(yes: boolean) {
  if (busy.value) return
  busy.value = true
  markBotConfirmAnswered()
  toast(yes ? t('decision.ops.done.approve') : t('decision.ops.done.decline'))
  decisions.forget(props.decision.id)
}
function openRun() {
  routeDialogs.close()
  void router.push({ path: '/bots', query: { bot: c.value.botId, run: c.value.runId } })
}
</script>

<template>
  <article class="dc" data-testid="decision-card" data-kind="bot_confirm">
    <div class="dc-meta"><span class="dc-asker">{{ from }}</span><span class="risk-pill" :data-r="c.risk">{{ t(`ops.risk.${c.risk}`) }}</span></div>
    <p class="dc-question">{{ c.summary }}</p>
    <div class="oc-body">
      <p class="oc-txt">{{ b('bots.decide.preview') }}</p>
      <ul><li v-for="(l, i) in c.lines" :key="i" :class="{ del: c.risk === 'delete' }">{{ l }}</li></ul>
      <p class="oc-why">{{ b('bots.decide.note') }}</p>
    </div>
    <div class="oc-foot">
      <button type="button" class="oc-link" data-testid="bot-confirm-open" @click="openRun">{{ b('bots.decide.open') }}</button>
      <span class="oc-faint">{{ b('bots.decide.due', { time: fmt(c.expiresAt) }) }}</span>
      <div class="oc-btns">
        <button type="button" class="dc-opt" :disabled="busy" data-testid="bot-confirm-reject" @click="answer(false)">{{ b('bots.decide.reject') }}</button>
        <button type="button" class="dc-opt dc-yes" :class="{ danger: c.risk === 'delete' }" :disabled="busy" data-testid="bot-confirm-approve" @click="answer(true)">{{ b('bots.decide.approve') }}</button>
      </div>
    </div>
  </article>
</template>

<style scoped>
.dc { box-sizing: border-box; display: flex; flex-direction: column; gap: 8px; height: 100%; padding: 16px 18px; border: 1px solid var(--ask-frame); border-radius: 14px; background: var(--paper-2); min-width: 0; }
.dc-meta { display: flex; align-items: baseline; gap: 6px; min-width: 0; font-size: 11px; color: var(--ink-faint); }
.dc-asker { flex: 1 1 auto; min-width: 0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; color: var(--ask-accent); font-weight: 600; }
.dc-asker::before { content: ''; display: inline-block; width: 6px; height: 6px; margin-right: 6px; border-radius: 50%; background: var(--ask-dot); vertical-align: 1px; }
.dc-question { flex: none; margin: 0; font-size: 15px; font-weight: 600; line-height: 1.55; color: var(--ink); }
.oc-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; display: flex; flex-direction: column; gap: 6px; }
.oc-body ul { margin: 0; padding-left: 16px; font-size: 13px; color: var(--ink-2); line-height: 1.7; font-family: var(--mono, ui-monospace, monospace); }
.oc-body li.del { color: var(--verm-ink); }
.oc-txt { margin: 0; font-size: 12.5px; color: var(--ink-2); }
.oc-why { margin: 0; font-size: 12px; color: var(--ink-2); }
.oc-foot { flex: none; display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
.oc-faint { color: var(--ink-2); font-size: 12px; }
.oc-link { border: 0; background: none; padding: 0; font: inherit; font-size: 12px; color: var(--ink-2); text-decoration: underline; cursor: pointer; }
.oc-btns { display: flex; gap: 8px; margin-left: auto; }
.dc-opt { font: inherit; font-size: 12.5px; line-height: 1.4; color: var(--azure-strong); background: var(--azure-wash); border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent); border-radius: 6px; padding: 7px 14px; cursor: pointer; white-space: nowrap; }
.dc-opt:disabled { opacity: 0.5; cursor: not-allowed; }
.dc-yes { color: var(--on-accent); background: var(--azure); border-color: var(--azure); font-weight: 600; }
.dc-yes.danger { background: var(--vermilion); border-color: var(--vermilion); }
.risk-pill { flex: none; padding: 0 7px; border-radius: 999px; font-size: 11px; line-height: 18px; background: var(--paper-3); color: var(--ink-2); }
.risk-pill[data-r="delete"] { background: var(--verm-wash); color: var(--ink); }
.risk-pill[data-r="cost"] { background: var(--gold-wash); color: var(--ink); }
</style>
