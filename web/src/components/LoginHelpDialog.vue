<script setup lang="ts">
// agent「未登录」详情弹框（[真机反馈：中转站用户开不了终端]）。
// 横幅只一句话说明「未登录」，点「查看详情」升起本弹框，给完整信息 + 结构化引导：
//   ① 订阅登录（OAuth）  ② API key / 第三方网关（中转站）settings.json 配法 + JSON 示例
//   ③ 常见坑：环境变量只配在 shell profile 后台 daemon 读不到。
// 复用 .ovl/.dlg 浮层范式；prop 注入 daemon 上报的原始 message（含「该机 <agent> 未登录…」具体上下文）。
import { t } from '../i18n'

defineProps<{ open: boolean; message?: string }>()
const emit = defineEmits<{ close: [] }>()

// 中转站 settings.json 配置示例（代码块直出，不进 i18n）。
const settingsExample = `{
  "env": {
    "ANTHROPIC_BASE_URL": "{{ t('loginHelp.baseUrlPlaceholder') }}",
    "ANTHROPIC_AUTH_TOKEN": "{{ t('loginHelp.tokenPlaceholder') }}"
  }
}`

function onBackdrop(e: MouseEvent) {
  if (e.target === e.currentTarget) emit('close')
}
</script>

<template>
  <div class="ovl" :class="{ open }" @click="onBackdrop">
    <div class="dlg" role="dialog" aria-modal="true">
      <h3>{{ t('session.notLoggedIn.title') }}</h3>
      <!-- daemon 原始上报（哪台机 / 哪个 agent 未登录）。 -->
      <p v-if="message" class="ld-msg">{{ message }}</p>

      <!-- 方式一：订阅登录。 -->
      <section class="ld-sec">
        <div class="ld-sec-ttl">{{ t('session.notLoggedIn.way1.title') }}</div>
        <p class="ld-sec-body">{{ t('session.notLoggedIn.way1.body') }}</p>
      </section>

      <!-- 方式二：API key / 中转站（settings.json）。 -->
      <section class="ld-sec">
        <div class="ld-sec-ttl">{{ t('session.notLoggedIn.way2.title') }}</div>
        <p class="ld-sec-body">{{ t('session.notLoggedIn.way2.body') }}</p>
        <pre class="ld-code mono">{{ settingsExample }}</pre>
        <p class="ld-sec-note">{{ t('session.notLoggedIn.way2.note') }}</p>
      </section>

      <!-- 常见坑：shell profile 后台读不到。 -->
      <section class="ld-sec caveat">
        <div class="ld-sec-ttl">{{ t('session.notLoggedIn.caveat.title') }}</div>
        <p class="ld-sec-body">{{ t('session.notLoggedIn.caveat.body') }}</p>
      </section>

      <div class="ld-foot">
        <button class="ld-close" @click="emit('close')">{{ t('common.close') }}</button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.ovl {
  display: none;
  position: fixed;
  inset: 0;
  background: rgba(var(--mask-rgb), 0.4);
  z-index: var(--z-confirm);
  align-items: center;
  justify-content: center;
  padding: 20px;
  overflow: auto;
}
.ovl.open {
  display: flex;
}
.dlg {
  background: var(--paper-2);
  border-radius: 14px;
  max-width: 540px;
  width: 100%;
  padding: 22px 24px;
  box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), 0.4);
  max-height: calc(100vh - 40px);
  overflow-y: auto;
}
.dlg h3 {
  font-size: 17px;
  font-weight: 600;
  margin-bottom: 10px;
}
.ld-msg {
  font-size: 12.5px;
  color: var(--ink-2);
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 9px 11px;
  margin-bottom: 14px;
  line-height: 1.55;
}
.ld-sec {
  margin-bottom: 14px;
}
.ld-sec-ttl {
  font-size: 13px;
  font-weight: 600;
  color: var(--ink);
  margin-bottom: 4px;
}
.ld-sec-body {
  font-size: 12.5px;
  color: var(--ink-2);
  line-height: 1.6;
  margin: 0;
}
.ld-sec-note {
  font-size: 11.5px;
  color: var(--ink-faint);
  line-height: 1.5;
  margin: 6px 0 0;
}
.ld-code {
  font-size: 12px;
  color: var(--cmd-ink);
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 10px 12px;
  margin: 8px 0 0;
  overflow-x: auto;
  white-space: pre;
  line-height: 1.5;
}
/* 常见坑：金 wash「注意」语义。 */
.ld-sec.caveat {
  border: 1px solid var(--gold-line);
  background: var(--gold-wash);
  border-radius: 8px;
  padding: 11px 13px;
}
.ld-sec.caveat .ld-sec-ttl {
  color: var(--gold-ink);
}
.ld-sec.caveat .ld-sec-body {
  color: var(--gold-ink);
}
.ld-foot {
  margin-top: 6px;
  display: flex;
  justify-content: flex-end;
}
.ld-close {
  font-size: 13px;
  color: var(--ink-2);
  border: 1px solid var(--line);
  background: var(--paper-2);
  border-radius: 8px;
  padding: 8px 18px;
  cursor: pointer;
  font-family: inherit;
}
.ld-close:hover {
  background: var(--paper);
}
</style>
