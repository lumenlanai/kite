<script setup lang="ts">
// 备案号页脚：ICP + 公安联网备案 + 等保等级标识展示位。号码运行时注入
// （window.__KITE_RUNTIME__，红线：禁 build 期写死）；全空 → 整体不渲（dev / 未备案不显假号）。
// 非 fixed（放页面流末尾，不抢终端区）；微信内必须可见（safe-area-inset-bottom 不被 home indicator 遮挡）。
import { computed } from 'vue'

const rt = (typeof window !== 'undefined' ? window.__KITE_RUNTIME__ : undefined) ?? {}

// 守卫未被替换的占位 token（形如 __X__）→ 当空。dev / 部署模板未注入 / nginx sub_filter 失败时，
// 字面占位（如 "__KITE_ICP_BEIAN__"）绝不渲成假备案号（红线：dev / 未备案不显假号）。
function clean(v: string | undefined): string {
  return v && !/^__.*__$/.test(v) ? v : ''
}
const icp = computed(() => clean(rt.icpBeian)) // 如 "京ICP备2026XXXXXX号-1"
const police = computed(() => clean(rt.policeBeian)) // 如 "京公网安备 11010802XXXXXX号"
const policeCode = computed(() => clean(rt.policeBeianCode)) // mps 链接用的备案编号（纯数字）
const mlps = computed(() => clean(rt.mlpsLevel)) // 如 "网络安全等级保护三级"

const hasAny = computed(() => !!(icp.value || police.value || mlps.value))
const policeHref = computed(() => `https://beian.mps.gov.cn/#/query/webSearch?code=${policeCode.value}`)
</script>

<template>
  <footer v-if="hasAny" class="site-foot">
    <a v-if="icp" class="sf-link" href="https://beian.miit.gov.cn/" target="_blank" rel="noopener">{{ icp }}</a>
    <a v-if="police" class="sf-link sf-police" :href="policeHref" target="_blank" rel="noopener">
      <img class="sf-badge" src="/police-badge.svg" alt="" />{{ police }}
    </a>
    <span v-if="mlps" class="sf-mlps">{{ mlps }}</span>
  </footer>
</template>

<style scoped>
.site-foot {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: center;
  gap: 6px 14px;
  padding: 14px 16px;
  padding-bottom: max(14px, env(safe-area-inset-bottom));
  font-size: 11.5px;
  line-height: 1.6;
  color: var(--ink-faint);
  text-align: center;
}
.sf-link {
  color: var(--ink-faint);
  text-decoration: none;
}
.sf-link:hover {
  color: var(--ink-2);
  text-decoration: underline;
}
.sf-police {
  display: inline-flex;
  align-items: center;
  gap: 4px;
}
.sf-badge {
  width: 13px;
  height: 13px;
  display: inline-block;
  vertical-align: middle;
}
.sf-mlps {
  color: var(--ink-faint);
}
</style>
