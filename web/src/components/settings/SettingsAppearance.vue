<script setup lang="ts">
// 设置·外观：主题（已点亮）+ 终端外观六项。
// 内容承自 TermAppearanceDialog（该弹窗曾由顶栏齿轮直开——即「设置入口被一个具体功能占用」的根源）。
// 迁入后行为逐字等价：改即热更新（termPrefs watch → applyVars），**不引入「保存」按钮**——
// 改字号终端当场变是既有的好体验，退化成「点保存才生效」是倒退（见 「借骨架不借事务模型」）。
import { computed, onMounted, ref, watch } from 'vue'
import {
  useTermPrefsStore,
  FONT_PRESETS,
  FONT_SIZE_MIN,
  FONT_SIZE_MAX,
  LINE_HEIGHT_MIN,
  LINE_HEIGHT_MAX,
  BG_IMG_MAX_FILE_BYTES,
  fileToBackgroundDataUrl,
} from '../../stores/termPrefs'
import { useThemeStore, THEME_MODES, type ThemeMode } from '../../stores/theme'
import { t, locale, localeOptions, setLocale } from '../../i18n'
import { uiModeMessages } from '../../i18n/uiMode'
import { useUiModeStore } from '../../stores/uiMode'
import { useModeSwitch } from '../../composables/useModeSwitch'
import type { UiMode } from '../../api/uiPrefs'
import UiModeThumb from '../uimode/UiModeThumb.vue'
import KSelect from '../ui/KSelect.vue'
import TimeZoneDialog from '../TimeZoneDialog.vue'
import { zoneText } from '../bots/botTime'
import { useBotsStore } from '../../stores/bots'
import { useWebCapsStore } from '../../stores/webCaps'
import { useFocusStore, type Focus } from '../../stores/focus'
import type { MessageKey } from '../../i18n/messages'
import { SURFACE, surfaceVisible } from '@lumenlanai/kite-web/surface'

const store = useTermPrefsStore()
const prefs = store.prefs

// 主题：三态分段控件。沿用本 tab 既有 .sa-row 行式范式，不另造一套。
// 与终端外观同款「改即生效」语义——不引入保存按钮（见本文件顶部注释）。
const theme = useThemeStore()
const THEME_LABEL: Record<ThemeMode, MessageKey> = {
  light: 'settings.appearance.themeLight',
  dark: 'settings.appearance.themeDark',
  system: 'settings.appearance.themeSystem',
}

// 使用方式（极客 / 对话）：账号级、服务端权威，改即生效；两张缩略图就是首次登录选择框里两张卡的定格帧。
const uiMode = useUiModeStore()
const uiWords = computed(() => uiModeMessages[locale.value])
const focusStore = useFocusStore()
const FOCUSES: readonly Focus[] = ['creator', 'developer']
const UI_MODES: readonly UiMode[] = ['geek', 'easy']
// 切换统一走 useModeSwitch（与对话页、极客模式页头同一个函数）；这里只在失败 / 冲突时出提示。
const modeSwitch = useModeSwitch()
const uiError = computed(() => (modeSwitch.state.value === 'failed' || modeSwitch.state.value === 'conflict' ? modeSwitch.note.value : ''))
// 语言：账号级，写回账号由 uiMode store 监听 locale 完成（顶栏的语言切换同样会写回）；这里只管显示与切换。
const localeError = computed(() => (uiMode.localeError === 'invalid' ? t('settings.language.err.invalid') : ''))
// 时区：账号级，自动里填的时间都按它算；与自动弹框里的「更改」开同一个弹框。没开自动化的部署用不上它：不显示、也不请求。
const bots = useBotsStore()
const webCaps = useWebCapsStore()
const zoneOpen = ref(false)
// 时区这一项没读到时，手上的值只是占位：按读取失败说。
const zoneOptions = computed(() => (bots.options?.unavailable?.includes('timezone') ? null : bots.options))
watch(() => webCaps.bots, (on) => { if (on) void bots.loadOptions() }, { immediate: true })
onMounted(() => {
  // 打开设置时跟服务端对一次：在别处（比如让智能体替你切换）改过的会跟过来。
  void uiMode.refresh()
})

// 当前字体不在预设里（手动 localStorage 设过）→ 额外给一个「自定义」选项托住，避免下拉无选中项。
const fontInPresets = computed(() => FONT_PRESETS.some((f) => f.value === prefs.fontFamily))
// 字体下拉项：预设之外的当前值照实多列一条「自定义」。
const fontOptions = computed(() => [
  ...FONT_PRESETS.map((f) => ({ value: f.value, label: f.label })),
  ...(fontInPresets.value ? [] : [{ value: prefs.fontFamily, label: t('appearance.fontCustom') }]),
])

// 背景图：用户直接上传本地图片（不填 URL）。选图 → 压缩成 data URL → 落 termPrefs。
const fileInput = ref<HTMLInputElement | null>(null)
const bgErr = ref('')
function pickBgImage() {
  bgErr.value = ''
  fileInput.value?.click()
}
async function onBgFile(e: Event) {
  const input = e.target as HTMLInputElement
  const file = input.files?.[0]
  input.value = '' // 清空以便重选同一文件也触发 change
  if (!file) return
  if (!file.type.startsWith('image/')) {
    bgErr.value = t('appearance.bgImageBad')
    return
  }
  if (file.size > BG_IMG_MAX_FILE_BYTES) {
    bgErr.value = t('appearance.bgImageTooLarge')
    return
  }
  try {
    store.set('bgImage', await fileToBackgroundDataUrl(file))
  } catch {
    bgErr.value = t('appearance.bgImageBad')
  }
}
</script>

<template>
  <div class="sa">
    <!-- 打开云鸢时进入（CZ0 v2 原型）：创作台 / 控制台；账号级，与使用方式同一份偏好。 -->
    <div v-if="surfaceVisible(SURFACE.entryFocus)" class="sa-grp" data-testid="settings-focus">
      <div class="sa-row">
        <span class="sa-lbl">{{ t('create.settings.title') }}</span>
        <span class="sa-seg" role="radiogroup" :aria-label="t('create.settings.title')">
          <button
            v-for="f in FOCUSES"
            :key="f"
            type="button"
            class="sa-seg-btn"
            :class="{ on: focusStore.effective === f }"
            role="radio"
            :aria-checked="focusStore.effective === f"
            :data-testid="`settings-focus-${f}`"
            @click="focusStore.choose(f)"
          >
            {{ t(`create.settings.${f}`) }}
          </button>
        </span>
      </div>
      <p class="sa-desc">{{ t('create.settings.hint') }}</p>
    </div>

    <!-- 使用方式（段二 S2-5）：极客模式 / 对话模式二选一，账号级。 -->
    <div class="sa-grp" data-testid="settings-uimode">
      <div class="sa-grp-h">{{ uiWords.settingsTitle }}</div>
      <!-- 两张预览卡片本身就是选项，点哪张就切到哪种。 -->
      <div class="sa-uim-thumbs" role="radiogroup" :aria-label="uiWords.settingsTitle">
        <button
          v-for="m in UI_MODES"
          :key="m"
          type="button"
          class="sa-uim-thumb sa-uim-pick"
          :class="{ on: uiMode.mode === m }"
          role="radio"
          :aria-checked="uiMode.mode === m"
          :disabled="uiMode.saving"
          :data-testid="`settings-uimode-thumb-${m}`"
          @click="modeSwitch.switchTo(m)"
        >
          <UiModeThumb :kind="m" />
          <span class="sa-uim-name"><i class="sa-uim-radio" aria-hidden="true"></i>{{ m === 'geek' ? uiWords.geekName : uiWords.easyName }}</span>
        </button>
      </div>
      <p v-if="uiError" class="sa-uim-err" role="alert" data-testid="settings-uimode-error">{{ uiError }}</p>
      <p class="sa-desc">{{ uiWords.settingsHint }}</p>
    </div>

    <!-- 语言：账号级。智能体写给用户看的内容也跟它走，所以小字说清「从新开的对话开始生效」。 -->
    <div class="sa-grp" data-testid="settings-language">
      <div class="sa-row">
        <span class="sa-lbl">{{ t('settings.language.title') }}</span>
        <span class="sa-seg" role="radiogroup" :aria-label="t('settings.language.title')">
          <button
            v-for="o in localeOptions"
            :key="o.value"
            type="button"
            class="sa-seg-btn"
            :class="{ on: locale === o.value }"
            role="radio"
            :aria-checked="locale === o.value"
            :data-testid="`settings-language-${o.value}`"
            @click="setLocale(o.value)"
          >
            {{ o.nativeLabel }}
          </button>
        </span>
      </div>
      <p v-if="localeError" class="sa-uim-err" role="alert" data-testid="settings-language-error">{{ localeError }}</p>
      <p class="sa-desc" data-testid="settings-language-note">{{ t('settings.language.note') }}</p>
    </div>

    <div v-if="webCaps.bots" class="sa-grp" data-testid="settings-timezone">
      <div class="sa-row sa-tz">
        <span class="sa-lbl">{{ t('timezone.label') }}</span>
        <span v-if="zoneOptions" class="sa-tz-v">
          <span data-testid="settings-timezone-value">{{ zoneText() }}</span>
          <button v-if="zoneOptions.timezoneSet !== undefined" type="button" class="wb-btn" :aria-label="t('timezone.title')" data-testid="settings-timezone-change" @click="zoneOpen = true">{{ t('timezone.change') }}</button>
        </span>
        <span v-else-if="bots.optionsFailed || bots.options" class="sa-tz-v">
          <span>{{ t('timezone.loadFailed') }}</span>
          <button type="button" class="wb-btn" :disabled="bots.optionsLoading" data-testid="settings-timezone-retry" @click="bots.loadOptions()">{{ t('timezone.retry') }}</button>
        </span>
      </div>
      <p class="sa-desc">{{ t('timezone.note') }}</p>
      <TimeZoneDialog :open="zoneOpen" @close="zoneOpen = false" />
    </div>

    <!-- 主题： 备好的宿主位，此处点亮。三态分段控件，改即生效。 -->
    <div class="sa-grp">
      <div class="sa-grp-h">{{ t('settings.appearance.themeSection') }}</div>
      <div class="sa-row" data-testid="settings-theme">
        <span class="sa-lbl">{{ t('settings.appearance.theme') }}</span>
        <span class="sa-seg" role="radiogroup" :aria-label="t('settings.appearance.theme')">
          <button
            v-for="m in THEME_MODES"
            :key="m"
            type="button"
            class="sa-seg-btn"
            :class="{ on: theme.mode === m }"
            role="radio"
            :aria-checked="theme.mode === m"
            :data-testid="`settings-theme-${m}`"
            @click="theme.set(m)"
          >
            {{ t(THEME_LABEL[m]) }}
          </button>
        </span>
      </div>
      <p class="sa-desc">{{ t('settings.appearance.themeHint') }}</p>
    </div>

    <div class="sa-grp">
      <div class="sa-grp-h">{{ t('appearance.title') }}</div>

      <label class="sa-row">
        <span class="sa-lbl">{{ t('appearance.font') }}</span>
        <KSelect
          class="sa-font"
          :model-value="prefs.fontFamily"
          :options="fontOptions"
          :label="t('appearance.font')"
          testid="settings-font-family"
          @update:model-value="store.set('fontFamily', $event as string)"
        />
      </label>

      <label class="sa-row">
        <span class="sa-lbl">{{ t('appearance.fontSize') }}</span>
        <input
          class="sa-ctl"
          type="number"
          :min="FONT_SIZE_MIN"
          :max="FONT_SIZE_MAX"
          :value="prefs.fontSize"
          @input="store.set('fontSize', Number(($event.target as HTMLInputElement).value))"
          @change="($event.target as HTMLInputElement).value = String(prefs.fontSize)"
        />
      </label>

      <label class="sa-row">
        <span class="sa-lbl">{{ t('appearance.lineHeight') }}</span>
        <input
          class="sa-ctl"
          type="number"
          step="0.05"
          :min="LINE_HEIGHT_MIN"
          :max="LINE_HEIGHT_MAX"
          :value="prefs.lineHeight"
          @input="store.set('lineHeight', Number(($event.target as HTMLInputElement).value))"
          @change="($event.target as HTMLInputElement).value = String(prefs.lineHeight)"
        />
      </label>

      <label class="sa-row">
        <span class="sa-lbl">{{ t('appearance.bgColor') }}</span>
        <input
          class="sa-color"
          type="color"
          :value="prefs.bgColor"
          @input="store.set('bgColor', ($event.target as HTMLInputElement).value)"
        />
      </label>

      <label class="sa-row">
        <span class="sa-lbl">{{ t('appearance.bgImage') }}</span>
        <span class="sa-bgimg">
          <span
            v-if="prefs.bgImage"
            class="sa-thumb"
            :style="{ backgroundImage: `url('${prefs.bgImage}')` }"
          />
          <button type="button" class="sa-pick" @click="pickBgImage">
            {{ prefs.bgImage ? t('appearance.bgImageReplace') : t('appearance.bgImagePick') }}
          </button>
          <button
            v-if="prefs.bgImage"
            type="button"
            class="sa-pick ghost"
            @click="store.set('bgImage', '')"
          >
            {{ t('appearance.bgImageClear') }}
          </button>
          <input ref="fileInput" type="file" accept="image/*" hidden @change="onBgFile" />
        </span>
      </label>
      <div v-if="bgErr" class="sa-err">{{ bgErr }}</div>

      <label v-if="prefs.bgImage" class="sa-row">
        <span class="sa-lbl">{{ t('appearance.bgImageOpacity') }}</span>
        <input
          class="sa-ctl"
          type="range"
          min="0.05"
          max="1"
          step="0.01"
          :value="prefs.bgImageOpacity"
          @input="store.set('bgImageOpacity', Number(($event.target as HTMLInputElement).value))"
        />
      </label>

      <p class="sa-desc">{{ t('appearance.hint') }}</p>
      <div class="sa-acts">
        <button type="button" class="sa-reset" data-testid="settings-appearance-reset" @click="store.reset()">
          {{ t('appearance.reset') }}
        </button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.sa-grp {
  margin-bottom: 22px;
}
.sa-grp:last-child {
  margin-bottom: 0;
}
.sa-grp-h {
  font-size: 13px;
  font-weight: 600;
  color: var(--ink);
  margin-bottom: 10px;
}
.sa-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-bottom: 12px;
  font-size: 13px;
}
/* 值读到之前先留出按钮的高度，读到后下面不移位。 */
.sa-tz { min-height: 34px; }
.sa-tz-v { display: inline-flex; align-items: center; gap: 10px; color: var(--ink); }
.sa-row.disabled {
  opacity: 0.55;
}
.sa-lbl {
  color: var(--ink-2);
}
/* 「即将支持」标注：中性灰，不用牵丝金——金只给「需要你」的待办，未落地功能不是待办。 */
.sa-soon {
  font-size: 12px;
  color: var(--ink-faint);
  border: 1px dashed var(--line);
  border-radius: 6px;
  padding: 3px 9px;
}
/* 主题三态分段控件：形制沿用仓内既有分段范式（仓内既有分段范式），
   不另造一套。选中态用 --azure-ink（长空青**作文字**的角色色）而非 --azure——两者浅色同值，
   暗色下前者提亮至过 AA。 */
.sa-seg {
  display: inline-flex;
  gap: 2px;
  background: var(--paper-3);
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 2px;
}
.sa-seg-btn {
  font-size: 12.5px;
  font-family: inherit;
  color: var(--ink-2);
  background: transparent;
  border: none;
  border-radius: 6px;
  padding: 5px 12px;
  cursor: pointer;
}
.sa-seg-btn:hover {
  color: var(--ink);
}
.sa-seg-btn.on {
  color: var(--azure-ink);
  background: var(--paper-2);
  font-weight: 600;
}
.sa-seg-btn:disabled {
  opacity: 0.6;
  cursor: default;
}
/* 使用方式的两张预览卡：整张卡就是选项，点哪张切到哪种；当前方式的那张描边。 */
.sa-uim-thumbs {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  margin-bottom: 10px;
}
.sa-uim-thumb {
  display: flex;
  flex-direction: column;
  gap: 6px;
  width: 180px;
  box-sizing: border-box;
  padding: 6px;
  color: var(--ink-2);
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 10px;
}
.sa-uim-thumb.on {
  border-color: var(--azure);
  color: var(--azure-ink);
}
.sa-uim-name {
  font-size: 12px;
  font-weight: 600;
}
.sa-uim-pick { font: inherit; text-align: left; cursor: pointer; }
.sa-uim-pick:hover:not(.on):not(:disabled) { border-color: var(--ink-faint); }
.sa-uim-pick:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.sa-uim-pick:disabled { opacity: 0.6; cursor: default; }
.sa-uim-radio { display: inline-block; width: 12px; height: 12px; margin-right: 6px; vertical-align: -1px; box-sizing: border-box; border: 1.5px solid var(--ink-faint); border-radius: 50%; }
.sa-uim-pick.on .sa-uim-radio { border: 4px solid var(--azure); }
.sa-uim-err {
  margin: 0 0 10px;
  padding: 7px 10px;
  font-size: 12.5px;
  color: var(--vermilion);
  background: var(--verm-wash);
  border-radius: 8px;
}
.sa-ctl {
  flex: 1;
  max-width: 200px;
  font: inherit;
  font-size: 13px;
  padding: 5px 8px;
  border: 1px solid var(--line);
  border-radius: 7px;
  background: var(--paper-2);
  color: var(--ink);
}
.sa-font {
  flex: 1;
  max-width: 200px;
}
.sa-ctl[type='range'] {
  padding: 0;
}
.sa-color {
  width: 40px;
  height: 28px;
  padding: 0;
  border: 1px solid var(--line);
  border-radius: 7px;
  background: var(--paper-2);
  cursor: pointer;
}
.sa-bgimg {
  flex: 1;
  max-width: 200px;
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 8px;
}
.sa-thumb {
  width: 34px;
  height: 24px;
  border-radius: 5px;
  border: 1px solid var(--line);
  background-size: cover;
  background-position: center;
  flex: none;
}
.sa-pick {
  font: inherit;
  font-size: 12px;
  padding: 5px 10px;
  border: 1px solid var(--azure);
  border-radius: 7px;
  background: var(--azure);
  /* 主色块上的反白文字（非表面白）——暗色下仍应为白， 引入 --on-accent 后替换。 */
  color: var(--on-accent);
  cursor: pointer;
}
.sa-pick.ghost {
  background: none;
  border-color: var(--line);
  color: var(--ink-2);
}
.sa-err {
  font-size: 12px;
  color: var(--vermilion);
  margin: -6px 0 12px;
  text-align: right;
}
.sa-desc {
  font-size: 12px;
  color: var(--ink-faint);
  margin: 4px 0 12px;
  line-height: 1.5;
}
.sa-acts {
  display: flex;
  justify-content: flex-end;
}
.sa-reset {
  font: inherit;
  font-size: 13px;
  padding: 6px 14px;
  border-radius: 8px;
  background: none;
  border: 1px solid var(--line);
  color: var(--ink-2);
  cursor: pointer;
}
.sa-reset:hover {
  border-color: var(--azure-soft);
  color: var(--azure);
}
</style>
