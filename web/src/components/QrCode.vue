<script setup lang="ts">
// 把调用方提供的字符串渲成二维码，替代文本由使用场景提供。
// 在浏览器中生成二维码。
import { ref, watch, onMounted } from 'vue'
import { t } from '../i18n'
import QRCode from 'qrcode'

const props = withDefaults(
  defineProps<{
    value: string
    alt?: string
    size?: number
  }>(),
  { size: 200 },
)

const dataUrl = ref('')
const error = ref(false)

async function render() {
  error.value = false
  if (!props.value) {
    dataUrl.value = ''
    return
  }
  try {
    dataUrl.value = await QRCode.toDataURL(props.value, {
      width: props.size,
      margin: 1,
      errorCorrectionLevel: 'M',
      color: { dark: '#18222e', light: '#ffffff' },
    })
  } catch {
    error.value = true
    dataUrl.value = ''
  }
}

onMounted(render)
watch(() => [props.value, props.size], render)
</script>

<template>
  <div class="qr" :style="{ width: `${size}px`, height: `${size}px` }">
    <img v-if="dataUrl" :src="dataUrl" :width="size" :height="size" :alt="alt ?? ''" />
    <div v-else-if="error" class="qr-fallback">{{ t('qr.failed') }}</div>
    <div v-else class="qr-fallback">{{ t('qr.generating') }}</div>
  </div>
</template>

<style scoped>
.qr {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  border-radius: 8px;
  /* 二维码静默区必须浅色才能被扫，故恒白、不随主题翻 */
  background: #fff;
  border: 1px solid var(--line);
  overflow: hidden;
}
.qr img {
  display: block;
}
.qr-fallback {
  font-size: 12px;
  color: var(--ink-faint);
}
</style>
