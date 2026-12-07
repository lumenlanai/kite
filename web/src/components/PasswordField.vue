<script setup lang="ts">
// 口令 / 密钥输入框：密钥填写表单与个人版的设置、登录、改密码共用这一个。
// 值由父组件持有并负责用完即清；这里只管样子，出错只把已有的边框标成错误态，不在下面插提示条。
//   默认（密钥填写）：自带边框的一格，「显示 / 隐藏」两种叫法叠在同一格（切换时按钮不变宽）；
//   look="field"（登录类整页与改密码弹框）：输入框就是团队版那种 .t-input（styles/authSurface.css），右侧一个睁眼 / 闭眼图标按钮，
//   两种图标同一尺寸、按钮绝对定位在输入框里，切换不引起位移；showLabel / hideLabel 成为按钮的无障碍名称。
// 值用 v-model 交给输入框：:value 绑定会让 Vue 把值同时写成 HTML 的 value 属性，密码 / 密钥就出现在页面源码里。
import { computed, ref } from 'vue'

const props = defineProps<{
  modelValue: string
  showLabel: string
  hideLabel: string
  invalid?: boolean
  disabled?: boolean
  inputId?: string
  ariaLabel?: string
  autocomplete?: string
  /** 等宽字体（密钥这类一串字符的值）。 */
  mono?: boolean
  testid?: string
  showTestid?: string
  look?: 'field'
  placeholder?: string
}>()
const field = props.look === 'field'
const emit = defineEmits<{ 'update:modelValue': [string] }>()
const value = computed({ get: () => props.modelValue, set: (v: string) => emit('update:modelValue', v) })

const shown = ref(false)
const input = ref<HTMLInputElement>()

defineExpose({
  focus: () => input.value?.focus(),
  /** 连同输入框里已有的字一起清掉（父组件的值清空后，浏览器可能还留着没提交的那份）。 */
  clear: () => {
    if (input.value) input.value.value = ''
  },
})
</script>

<template>
  <div :class="field ? 'pwf-f' : ['pwf', { bad: props.invalid }]">
    <input
      :id="inputId"
      ref="input"
      :class="field ? ['t-input', { bad: props.invalid }] : ['pwf-in', { mono }]"
      :type="shown ? 'text' : 'password'"
      v-model="value"
      :aria-label="ariaLabel"
      :placeholder="placeholder"
      :aria-invalid="invalid || undefined"
      :disabled="disabled"
      :autocomplete="autocomplete ?? 'new-password'"
      autocapitalize="off"
      autocorrect="off"
      spellcheck="false"
      :data-testid="testid"
    />
    <button v-if="field" type="button" class="pwf-f-eye" :aria-pressed="shown" :aria-label="shown ? hideLabel : showLabel" :title="shown ? hideLabel : showLabel" :disabled="disabled" :data-testid="showTestid" @click="shown = !shown">
      <i class="wb-ico" :style="{ '--src': shown ? 'url(/icons/wb/eye-off.svg)' : 'url(/icons/wb/eye.svg)' }" aria-hidden="true"></i>
    </button>
    <button v-else type="button" class="pwf-eye" :aria-pressed="shown" :disabled="disabled" :data-testid="showTestid" @click="shown = !shown">
      <span :class="{ off: shown }">{{ showLabel }}</span>
      <span :class="{ off: !shown }" aria-hidden="true">{{ hideLabel }}</span>
    </button>
  </div>
</template>

<style scoped>
.pwf { position: relative; min-width: 0; display: flex; align-items: center; height: 38px; border: 1px solid var(--line); border-radius: 9px; background: var(--paper); transition: border-color .15s; }
.pwf:focus-within { border-color: var(--azure); }
.pwf.bad { border-color: var(--vermilion); }
.pwf-in { flex: 1 1 auto; min-width: 0; height: 100%; padding: 0 10px; border: 0; border-radius: 9px; background: transparent; color: var(--ink); font: inherit; font-size: 13px; outline: none; }
.pwf-in.mono { font-family: var(--mono); }
.pwf-in:disabled { opacity: .6; }
.pwf-eye { flex: none; display: grid; margin-right: 4px; padding: 4px 8px; border: 0; border-radius: 6px; background: none; color: var(--ink-faint); font: inherit; font-size: 12px; cursor: pointer; }
.pwf-eye:hover:not(:disabled) { background: var(--paper-3); color: var(--ink); }
.pwf-eye:disabled { opacity: .5; cursor: not-allowed; }
.pwf-eye > span { grid-area: 1 / 1; text-align: center; white-space: nowrap; }
.off { visibility: hidden; }
.pwf-f { position: relative; min-width: 0; }
.pwf-f > .t-input { padding-right: 40px; }
.pwf-f-eye { position: absolute; top: 50%; right: 4px; transform: translateY(-50%); display: grid; place-items: center; width: 32px; height: 32px; border: 0; border-radius: 6px; background: none; color: var(--ink-faint); cursor: pointer; }
.pwf-f-eye:hover:not(:disabled) { background: var(--paper-3); color: var(--ink); }
.pwf-f-eye:disabled { opacity: .5; cursor: not-allowed; }
.pwf-f-eye .wb-ico { width: 16px; height: 16px; }
</style>
