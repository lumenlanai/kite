<script setup lang="ts">
// 设置·安全：操作密码（二级密码）主动管理。
// 内容承自 SecurityView（原路由 /security，从头像下拉进——用户反馈「安全设置还藏在头像下面」）。
// 迁入后逻辑逐字等价：未设 → 设置；已设 → 修改（验旧 PIN）。设/改仍走全局 OpPasswordDialog（store 驱动），
// 该弹层挂在 App.vue 顶层、z-index 高于本设置弹框，故能正常盖在其上（风险2，须 E2E 实测非读码推断）。
// 短信重置（忘记 PIN）属增量 3（跨仓依赖 account），本页暂不含。
import { onMounted, ref } from 'vue'
import { getOpPwStatus } from '../../api/opPassword'
import { useOpPasswordStore } from '../../stores/opPassword'
import { t } from '../../i18n'

const op = useOpPasswordStore()

// 左导航摘要（「操作密码 已设/未设」）由父弹框渲染，故状态经 emit 上报——比 defineExpose 后父组件
// 反向读子组件内部 ref 更明确，也不依赖 exposed proxy 的 unwrap 行为。
// 三态而非布尔：失败也必须上报（'error'）。只在成功时 emit 的话，请求一挂父组件就永远收不到值 →
// 摘要恒显「加载中」，对着一个已经失败的请求撒谎（E2E 自验实测到，见验收 #15）。
const emit = defineEmits<{ status: [boolean | 'error'] }>()

const hasPin = ref<boolean | null>(null) // null=加载中
const loadError = ref('')
const doneMsg = ref('')

async function refresh() {
  try {
    const st = await getOpPwStatus()
    hasPin.value = st.hasPin
    emit('status', st.hasPin)
  } catch (e) {
    loadError.value = (e as Error).message || t('common.loadFailed')
    emit('status', 'error')
  }
}
onMounted(refresh)

async function onSet() {
  doneMsg.value = ''
  const ok = await op.runChallenge(false) // 无 PIN → 设置流
  if (ok) {
    doneMsg.value = t('security.opPw.setDone')
    await refresh()
  }
}
async function onChange() {
  doneMsg.value = ''
  const ok = await op.runChange()
  if (ok) doneMsg.value = t('security.opPw.changeDone')
}
</script>

<template>
  <div class="ss" data-testid="settings-security">
    <section class="ss-card">
      <div class="ss-card-h">{{ t('security.opPw.section') }}</div>
      <p class="ss-card-d">{{ t('security.opPw.desc') }}</p>

      <div v-if="hasPin !== null" class="ss-row">
        <span class="ss-state" :class="{ on: hasPin }">
          {{ hasPin ? t('security.opPw.on') : t('security.opPw.set') }}
        </span>
        <button
          type="button"
          class="ss-btn"
          data-testid="oppw-action"
          @click="hasPin ? onChange() : onSet()"
        >
          {{ hasPin ? t('security.opPw.changeBtn') : t('security.opPw.setBtn') }}
        </button>
      </div>

      <p v-if="doneMsg" class="ss-done">{{ doneMsg }}</p>
      <p v-if="loadError" class="ss-err">{{ loadError }}</p>
    </section>
  </div>
</template>

<style scoped>
.ss-card {
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 12px;
  padding: 16px 18px;
}
.ss-card-h {
  font-size: 14px;
  font-weight: 600;
  color: var(--ink);
  margin-bottom: 6px;
}
.ss-card-d {
  font-size: 12.5px;
  color: var(--ink-2);
  line-height: 1.6;
  margin: 0 0 16px;
}
.ss-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}
.ss-state {
  font-size: 13px;
  color: var(--ink-faint);
}
.ss-state.on {
  color: var(--teal);
}
.ss-btn {
  font: inherit;
  font-size: 13px;
  padding: 7px 16px;
  border-radius: 8px;
  border: 1px solid var(--azure);
  background: var(--azure);
  /* 主色块上的反白文字（非表面白）——暗色下仍应为白， 引入 --on-accent 后替换。 */
  color: var(--on-accent);
  cursor: pointer;
}
.ss-btn:hover {
  opacity: 0.92;
}
.ss-done {
  font-size: 13px;
  color: var(--teal);
  margin: 14px 0 0;
}
.ss-err {
  font-size: 13px;
  color: var(--vermilion);
  margin: 14px 0 0;
}
</style>
