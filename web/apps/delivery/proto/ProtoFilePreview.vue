<script setup lang="ts">
// 文件预览：正式版由云鸢自己的预览弹框打开，这里照它的尺寸和样子画。
import { onBeforeUnmount, onMounted } from 'vue'
import { locale, t } from '../i18n'
import type { DeliveryFile } from '../types'
import shot from './shot.svg'

defineProps<{ file: DeliveryFile }>()
const emit = defineEmits<{ close: []; download: [] }>()
const key = (e: KeyboardEvent) => { if (e.key === 'Escape') emit('close') }
onMounted(() => addEventListener('keydown', key))
onBeforeUnmount(() => removeEventListener('keydown', key))
const TEXT = {
  zh: { h: '结论', p: '照着要求逐项做了一遍，结果符合预期。过程中发现一处与预期不同，已经改好并重新检查。', t: '做了什么', li: ['在书房电脑和办公室电脑上各装一次候选版本，用同一个账号打开。', '两边同时停在 v0.53.0，把规划、开发、验收、发布四段的数字抄下来逐项对照。', '在一边改了选中的版本，等另一边刷新后再对照一次。'], t2: '看到的结果', li2: ['规划与开发两段数字始终一致。', '验收那段最多晚 8 秒更新，之后一致。', '同时保存时，后保存的一边会先读到对方的改动再合并，没有内容被盖掉。'], t3: '还没做的', p3: '没有在手机与电脑之间对照，这一项留给验收时做。' },
  en: { h: 'Result', p: 'I went through each requirement and the outcome is as expected. One thing differed along the way. It’s corrected and checked again.', t: 'What I did', li: ['Installed the candidate on the study PC and the office PC, signed in with the same account.', 'Stayed on v0.53.0 on both, wrote down the figures for all four stages and compared them.', 'Changed the selected version on one side, waited for the other to refresh, and compared again.'], t2: 'What I saw', li2: ['Plan and Build matched throughout.', 'Accept caught up within 8 seconds, then matched.', 'When both saved at once, the later one read the other’s change first and merged it. Nothing was overwritten.'], t3: 'Not done yet', p3: 'I didn’t compare a phone with a computer. That’s left for acceptance.' },
}
</script>

<template>
  <div class="pf-mask" data-testid="file-preview" @click.self="emit('close')">
    <div class="pf-card" role="dialog" aria-modal="true" :aria-label="file.name">
      <header><b>{{ file.name }}</b><button v-if="file.kind !== 'other'" type="button" class="wb-btn" @click="emit('download')">{{ locale === 'en' ? 'Download' : '下载' }}</button><button type="button" class="wb-btn" data-testid="file-preview-close" @click="emit('close')">{{ t('common.close') }}</button></header>
      <div class="pf-body">
        <img v-if="file.kind === 'image'" :src="shot" :alt="file.name" />
        <div v-else-if="file.kind === 'other'" class="pf-none"><p>{{ locale === 'en' ? 'This file can’t be previewed' : '这个文件不能预览' }}</p><button type="button" class="wb-btn primary" @click="emit('download')">{{ locale === 'en' ? 'Download' : '下载' }}</button></div>
        <article v-else>
          <h2>{{ file.name.replace(/\.\w+$/, '') }}</h2>
          <h3>{{ TEXT[locale].h }}</h3><p>{{ TEXT[locale].p }}</p>
          <h3>{{ TEXT[locale].t }}</h3><ol><li v-for="x in TEXT[locale].li" :key="x">{{ x }}</li></ol>
          <h3>{{ TEXT[locale].t2 }}</h3><ul><li v-for="x in TEXT[locale].li2" :key="x">{{ x }}</li></ul>
          <h3>{{ TEXT[locale].t3 }}</h3><p>{{ TEXT[locale].p3 }}</p>
        </article>
      </div>
    </div>
  </div>
</template>

<style scoped>
.pf-mask { position: fixed; inset: 0; z-index: 95; display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(24, 34, 46, .4); color: var(--ink); }
.pf-card { display: flex; flex-direction: column; width: min(900px, 90vw); height: min(80vh, calc(100vh - 40px)); overflow: hidden; border-radius: 14px; background: var(--paper-2); box-shadow: 0 24px 60px -16px rgba(0, 0, 0, .4); }
.pf-card header { flex: none; display: flex; align-items: center; gap: 8px; padding: 10px 14px; border-bottom: 1px solid var(--line); }
.pf-card header b { flex: 1; min-width: 0; overflow: hidden; font-size: 14px; text-overflow: ellipsis; white-space: nowrap; }
.pf-body { flex: 1; min-height: 0; overflow-y: auto; }
.pf-body img { display: block; width: 100%; height: 100%; object-fit: contain; background: var(--paper); }
.pf-body article { max-width: 720px; margin: 0 auto; padding: 22px 24px 32px; font-size: 14px; line-height: 1.75; }
.pf-body h2 { margin: 0 0 14px; font-size: 20px; }
.pf-body h3 { margin: 18px 0 4px; font-size: 15px; }
.pf-body p, .pf-body ol, .pf-body ul { margin: 0; }
.pf-none { display: grid; place-content: center; justify-items: center; gap: 14px; height: 100%; color: var(--ink-2); font-size: 14px; }
.pf-none p { margin: 0; }
@media (max-width: 680px) { .pf-mask { padding: 0; } .pf-card { width: 100%; height: 100dvh; border-radius: 0; } .pf-body article { padding: 16px 16px 28px; } }
</style>
