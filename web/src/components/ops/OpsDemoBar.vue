<script setup lang="ts">
// 示例页右下角的小面板（只在开发环境、地址带 opsDemo=1 时出现）：切「云版（凭据保管）/ 个人版（直接填写）」与凭据保管里 0 份 / 2 份凭据。
// 浮在页面上，不占位。
// i18n-allow-block: 示例页的开关文字，不会出现在生产界面
import { demoCreds, demoMode, setDemoCreds, setDemoMode } from '../../api/opsMock'

const mode = demoMode()
const creds = demoCreds()
</script>

<template>
  <div class="odb" data-testid="ops-demo-bar">
    <div class="odb-g"><span>连接方式</span>
      <button type="button" class="odb-b" :class="{ on: mode === 'cloud' }" @click="setDemoMode('cloud')">云版（凭据保管）</button>
      <button type="button" class="odb-b" :class="{ on: mode === 'personal' }" @click="setDemoMode('personal')">个人版（直接填写）</button>
    </div>
    <div v-if="mode === 'cloud'" class="odb-g"><span>凭据保管里的凭据</span>
      <button type="button" class="odb-b" :class="{ on: creds === 0 }" @click="setDemoCreds(0)">0 份</button>
      <button type="button" class="odb-b" :class="{ on: creds === 2 }" @click="setDemoCreds(2)">2 份</button>
    </div>
  </div>
</template>
<!-- i18n-allow-block-end -->

<style scoped>
.odb { position: fixed; right: 12px; bottom: 12px; z-index: 900; display: grid; gap: 6px; padding: 8px 10px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper-2); color: var(--ink-2); font-size: 12px; box-shadow: 0 8px 24px -12px rgba(0, 0, 0, .4); }
.odb-g { display: flex; align-items: center; gap: 6px; }
.odb-g > span { color: var(--ink-faint); margin-right: 2px; }
.odb-b { padding: 3px 9px; border: 1px solid var(--line); border-radius: 999px; background: transparent; color: inherit; font: inherit; cursor: pointer; }
.odb-b.on { border-color: var(--choice-accent-border); background: var(--choice-accent-bg); color: var(--ink); }
</style>
