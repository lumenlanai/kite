<script setup lang="ts">
// 授权卡原文的可见转义展示（[汇流 DC-5c]，设计 6.4）：真实换行照常换行并带行号，看不见或不常见的字符换成虚线框里的
// 码位标记（写成 ASCII 的「U+202E」，标记本身不是原文里的字符），行首 / 行尾 / 连续 3 个以上的空格连同个数标出。
// 整块放在 <bdi dir="ltr"> 里隔离，原文里的双向字符已被换成标记，不会再改变显示顺序。
import { computed } from 'vue'
import { codePointLabel, type RevealLine, type RevealMark } from '../../util/revealText'

const props = defineProps<{ lines: RevealLine[]; spacesLabel: (n: number) => string; markTitle: (m: RevealMark) => string }>()
const numbered = computed(() => props.lines.length > 1)
</script>

<template>
  <bdi dir="ltr" class="art" :class="{ numbered }">
    <span v-for="l in lines" :key="l.no" class="art-line"
      ><span v-if="numbered" class="art-no" aria-hidden="true">{{ l.no }}</span
      ><span class="art-text"
        ><template v-for="(s, i) in l.segments" :key="i"
          ><template v-if="'text' in s">{{ s.text }}</template
          ><span v-else class="art-mark" :data-cp="codePointLabel(s.mark.cp)" :title="markTitle(s.mark)" data-testid="access-mark">{{
            s.mark.kind === 'spaces' ? spacesLabel(s.mark.count) : codePointLabel(s.mark.cp)
          }}</span></template
        ></span
      ></span
    >
  </bdi>
</template>

<style scoped>
.art {
  display: block;
  unicode-bidi: isolate;
  font-family: var(--mono, ui-monospace, SFMono-Regular, Menlo, Consolas, monospace);
  font-size: 12px;
  line-height: 1.6;
  color: var(--ink);
}
.art-line { display: grid; grid-template-columns: minmax(0, 1fr); }
.art.numbered .art-line { grid-template-columns: 2.6em minmax(0, 1fr); }
.art-no {
  padding-right: 8px;
  text-align: right;
  color: var(--ink-faint);
  font-variant-numeric: tabular-nums;
  user-select: none;
}
.art-text { white-space: pre-wrap; overflow-wrap: anywhere; min-width: 0; }
.art-mark {
  display: inline-block;
  margin: 0 1px;
  padding: 0 3px;
  border: 1px dashed var(--verm-ink, var(--gold-ink));
  border-radius: 3px;
  font-size: 10px;
  line-height: 1.45;
  color: var(--verm-ink, var(--gold-ink));
  background: var(--verm-wash, var(--gold-wash));
  white-space: nowrap;
  vertical-align: 1px;
}
</style>
