<script setup lang="ts">
// 「授予 shell · 完整开启步骤」共享呈现组件。
// 机器设置（MachineTree）与新建（NewWorkComposer）两处撞「shell 未开放」时都用它，
// 单一真相源、杜绝两处模板重复漂移（本组件缘起：重复导致「把配置文件路径当命令执行」的坑存在两处）。
//
// 呈现契约（防用户把路径当命令跑）：
//   · 两条**真命令**（enableCmd / restartCmd）→ 编号步骤 + 可复制命令框（要执行的东西）。
//   · confPath（配置文件位置）→ 末尾**弱化引用行**、非命令框、明标「不是要运行的命令」。
import { shellRestartFallback, type ShellEnableSteps, type MachineOS } from '../util/osCommands'
import { t } from '../i18n'

withDefaults(
  defineProps<{
    steps: ShellEnableSteps[]
    // 是否渲染「任意平台兜底重启」行（MachineTree 开；NewWorkComposer 不开）。
    withFallback?: boolean
    // 兜底重启命令按此 OS 取；未知（undefined）时 shellRestartFallback 回落类 Unix 形式。
    fallbackOs?: MachineOS
  }>(),
  { withFallback: false, fallbackOs: undefined },
)
</script>

<template>
  <div class="shell-steps">
    <p class="shell-steps-lead">
      {{ steps.length > 1 ? t('fleet.scope.shellSteps.unknownOS') : t('fleet.scope.shellSteps.lead') }}
    </p>
    <div v-for="s in steps" :key="s.os" class="shell-step-os">
      <div v-if="steps.length > 1" class="shell-step-platform">{{ s.label }}</div>
      <!-- 真命令①②：可复制命令框（要执行的东西）。 -->
      <div class="shell-step-row">
        <span class="shell-step-label">{{ t('fleet.scope.shellSteps.enableLabel') }}</span>
        <code>{{ s.enableCmd }}</code>
      </div>
      <div class="shell-step-row">
        <span class="shell-step-label">{{ t('fleet.scope.shellSteps.restartLabel') }}</span>
        <code>{{ s.restartCmd }}</code>
      </div>
      <!-- 配置文件位置：参考信息、非命令。弱化等宽引用 + 明标「不是要运行的命令」，堵住误运行。 -->
      <p class="shell-step-conf">
        <span class="conf-label">{{ t('fleet.scope.shellSteps.confLabel') }}</span>
        <span class="conf-path">{{ s.confPath }}</span>
        <span class="conf-hint">{{ t('fleet.scope.shellSteps.confHint') }}</span>
      </p>
    </div>
    <p v-if="withFallback" class="shell-steps-fallback">
      {{ t('fleet.scope.shellSteps.restartFallback') }}
      <code>{{ shellRestartFallback(fallbackOs) }}</code>
    </p>
  </div>
</template>

<style scoped>
/* 复用机群/新建终端面板 shell-steps 同款样式与 token（原两处重复 CSS 收敛到此单一真相源）。 */
.shell-steps {
  margin-bottom: 10px;
  padding: 10px 12px;
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 8px;
}
.shell-steps-lead {
  margin: 0 0 8px;
  font-size: 12px;
  color: var(--ink-faint);
}
.shell-step-os + .shell-step-os {
  margin-top: 10px;
  padding-top: 10px;
  border-top: 1px dashed var(--line);
}
.shell-step-platform {
  font-size: 12px;
  font-weight: 600;
  color: var(--ink);
  margin-bottom: 4px;
}
.shell-step-row {
  display: flex;
  flex-direction: column;
  gap: 2px;
  margin-bottom: 6px;
}
.shell-step-label {
  font-size: 11px;
  color: var(--ink-faint);
}
/* 真命令框（要执行）：等宽、可整体全选复制。 */
.shell-steps code {
  display: block;
  width: fit-content;
  max-width: 100%;
  padding: 3px 7px;
  font-family: var(--mono);
  font-size: 11.5px;
  background: var(--paper-3);
  border: 1px solid var(--line);
  border-radius: 5px;
  user-select: all;
  overflow-x: auto;
  white-space: pre;
}
/* 配置文件位置引用行：与命令框显著区分（无框、弱化），明确「不是命令」。 */
.shell-step-conf {
  margin: 8px 0 0;
  font-size: 11px;
  line-height: 1.55;
  color: var(--ink-faint);
}
.conf-label {
  color: var(--ink-faint);
}
.conf-path {
  margin: 0 5px;
  font-family: var(--mono);
  font-size: 11.5px;
  color: var(--ink-2);
  user-select: all;
  /* 窄屏放不下时先在斜杠、空格处换行，实在放不下才拆词（break-all 会把 Kite 拆成 Ki / te）。 */
  overflow-wrap: anywhere;
}
.conf-hint {
  color: var(--ink-faint);
}
.shell-steps-fallback {
  margin: 6px 0 0;
  font-size: 11px;
  color: var(--ink-faint);
}
.shell-steps-fallback code {
  display: block;
  width: fit-content;
  max-width: 100%;
  padding: 3px 7px;
  font-family: var(--mono);
  font-size: 11.5px;
  background: var(--paper-3);
  border: 1px solid var(--line);
  border-radius: 5px;
  user-select: all;
  overflow-x: auto;
  white-space: pre;
}
</style>
