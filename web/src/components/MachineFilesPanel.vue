<script setup lang="ts">
// 右栏机器文件面板（推翻全屏独立页）：选中机器即可在会话页右栏对该机文件增删改查，
// **不必先有会话**——有会话以其 workspace（会话目录）为默认根，无会话取机器默认工作目录。
// 根怎么切：配了允许目录的机器只能在其内用下拉切换；没配的（不限目录）打开「选择文件夹」弹框，能切到任意盘，
// 浏览别处时给一个「回到这个对话的文件夹」。Windows 形态的路径整段不分大小写、`\` 与 `/` 等价（与 relay 同口径）。
// 复用 FileDrawer 数据/交互全套；越权/离线诚实提示，不白屏。
import { computed, ref, watch } from 'vue'
import { useFleetStore } from '../stores/fleet'
import FileDrawer from './FileDrawer.vue'
import DirPicker from './DirPicker.vue'
import KSelect, { type KOption } from './ui/KSelect.vue'
import { t } from '../i18n'

const props = defineProps<{
  machineId: string
  /** 当前会话的 workspace（有会话时作默认根，行为与旧「以会话 workspace 为根」一致）；无会话传 null。 */
  sessionRoot: string | null
  active: boolean
  /** 设备页「文件管理」宽弹框（评审稿 v5 A）：左列表右预览，工作区下拉并进面包屑那一行，工具挪到 toolsTo。 */
  wide?: boolean
  toolsTo?: string
}>()

const fleet = useFleetStore()
const machine = computed(() => fleet.machines.find((m) => m.id === props.machineId) ?? null)
const online = computed(() => !!machine.value?.online)

// 机群快照未到（刷新首屏）时 machines 尚空 → 视为加载中，不误报「机器不存在」。
const loading = computed(() => !machine.value && fleet.machines.length === 0)
// 快照已到但查无此机 → 诚实不可达。判据只有「这台机器在不在你的快照里」：**别人分享给你的机器同样算数**
// ——快照本身已按身份过滤，它能出现在这里就说明服务端认这条分享；能看到哪些目录由 roots
// 决定（服务端已把可访问目录收窄成分享范围内的那几个），越界的路径仍由服务端拒。
// 旧实现把不可达判成 owned!==false：分享来的机器一个请求都发不出去，而分享出去的恰恰就是那几个目录。
// owned 只用来收起改名 / 改目录范围 / 删除 / 再分享这些**管理类**动作，不该管到浏览文件。
const inaccessible = computed(() => !loading.value && !machine.value)

// 该机 scope 允许的工作区前缀（空/缺 = 不限目录）。只看 scope 配的前缀：机器默认工作目录不是「限定」，不能拿它当唯一的根——
// 否则会话在别的盘（D:\…）时对不上这个根，面板就停在默认工作目录那一盘，而且没有任何入口能切走。
const roots = computed<string[]>(() => {
  const m = machine.value
  if (!m) return []
  return m.workspaces && m.workspaces.length ? [...m.workspaces] : []
})
const restricted = computed(() => roots.value.length > 0)
const rootOptions = computed<KOption[]>(() => roots.value.map((r) => ({ value: r, label: r })))

const selectedRoot = ref('')
const customApplied = ref('')
// 会话联动子路径：会话 workspace 落在某授权前缀的**子目录**时，选中该前缀为根、
// 并把「workspace 相对前缀的子路径」喂给 FileDrawer 作初始定位。仅会话切换/换机时更新（scalar watch），
// fleet 快照不动、用户手动改根时清空——不带上一会话的子目录。
const sessionSubpath = ref('')

// 路径比较用的写法：反斜杠当正斜杠、去尾斜杠；Windows 形态（盘符开头或 \\ 开头）整段转小写。POSIX 路径仍分大小写。
function cmpForm(p: string): string {
  const n = p.trim().replace(/\\/g, '/').replace(/\/+$/, '')
  return /^[A-Za-z]:/.test(n) || n.startsWith('//') ? n.toLowerCase() : n
}
const samePath = (a: string, b: string) => cmpForm(a) === cmpForm(b)

// matchSessionRoot：在授权前缀集 rs 中为会话 workspace sr 找「最长匹配根」+ 相对子路径。
// 精确命中前缀 → {root: 前缀, sub: ''}；sr 在某前缀之下 → {root: 该前缀, sub: 相对子路径}；都不命中 → null。
// 比较走 cmpForm（Windows 形态不分大小写）；root 返回 rs 中原串（供下拉选中匹配），
// sub 取自会话原串、为正斜杠、无前导斜杠（喂 FileDrawer 的 relPath 语义）。
function matchSessionRoot(sr: string, rs: string[]): { root: string; sub: string } | null {
  if (!sr) return null
  const srN = cmpForm(sr)
  let bestRoot: string | null = null
  let bestLen = -1
  for (const r of rs) {
    const rN = cmpForm(r)
    if (srN === rN || srN.startsWith(rN + '/')) {
      if (rN.length > bestLen) {
        bestRoot = r
        bestLen = rN.length
      }
    }
  }
  if (bestRoot === null) return null
  const sub = sr.trim().replace(/\\/g, '/').replace(/\/+$/, '').slice(cmpForm(bestRoot).length).replace(/^\/+/, '')
  return { root: bestRoot, sub }
}

// followSession：依会话 workspace 定位根 + 子路径。受限机命中前缀/子目录才切；越权/对不上不动（诚实停当前，
// 并说一句「这个对话的文件夹不在允许的范围内」，不静默落别处）。不限目录机：会话目录直接作根（没有会话取机器默认工作目录）。
// 仅 scalar watch（换机/换会话）调用。
function followSession(sr: string | null) {
  if (restricted.value) {
    const m = sr ? matchSessionRoot(sr, roots.value) : null
    if (m) {
      selectedRoot.value = m.root
      sessionSubpath.value = m.sub
    } else if (sr) {
      sessionSubpath.value = '' // 越权/机器目录结构对不上：不切根，子路径清空。
    }
  } else {
    customApplied.value = sr || machine.value?.workspace || ''
    sessionSubpath.value = ''
  }
}

// 受限机根有效性守护：roots 每次 fleet 快照都换数组身份、watch 会频繁重跑——**只在当前选中已失效时**
// 校正（快照晚到补选 / scope 改动收敛），绝不覆盖用户仍有效的手选。失效补选优先走会话联动（含子目录）。
watch(
  roots,
  (r) => {
    if (restricted.value && (!selectedRoot.value || !r.includes(selectedRoot.value))) {
      const m = props.sessionRoot ? matchSessionRoot(props.sessionRoot, r) : null
      if (m) {
        selectedRoot.value = m.root
        sessionSubpath.value = m.sub
      } else {
        selectedRoot.value = r[0] ?? ''
        sessionSubpath.value = ''
      }
    }
  },
  { immediate: true },
)
// 默认根重算**只跟标量 props**（换机/换会话），fleet 快照重推不触发——防止不限目录机上用户手选的
// 浏览路径被周期快照重置回会话 workspace（review 抓的 FileDrawer 重挂闪跳）。会话切换会改 sessionRoot
// （不同会话不同 workspace）→ 正常跳到该会话根/子目录；同会话快照重推 sessionRoot 不变 → 不跳。
watch([() => props.machineId, () => props.sessionRoot, () => machine.value?.workspace], () => followSession(props.sessionRoot), { immediate: true })

// 实际浏览的根：受限机走下拉选中；不限目录机走用户「浏览」确认过的绝对路径。
const activeRoot = computed(() => (restricted.value ? selectedRoot.value : customApplied.value))
const hasRoot = computed(() => !!activeRoot.value)

// 不限目录机：「换个文件夹」打开选目录弹框，选中即换根；「回到这个对话的文件夹」回到会话目录。
// 弹框挂到 body（右栏窄屏是带位移的抽屉，固定定位的弹框会被它框住）；开在 <dialog> 里时（设备页宽弹框）挂进那个 dialog，
// 否则盖不过模态 dialog。
const rootEl = ref<HTMLElement | null>(null)
const picking = ref(false)
const pickerHost = ref<HTMLElement | 'body'>('body')
function openPicker() {
  pickerHost.value = rootEl.value?.closest<HTMLElement>('dialog[open]') ?? 'body'
  picking.value = true
}
function onPickFolder(path: string) {
  if (!path) return
  customApplied.value = path
  sessionSubpath.value = '' // 用户换根 → 起该根树根，不带会话子路径。
}
const browsingElsewhere = computed(() => !restricted.value && !!props.sessionRoot && !!customApplied.value && !samePath(customApplied.value, props.sessionRoot))
function backToSession() {
  followSession(props.sessionRoot)
}
// 路径太长时留盘符 / 根和最后一级，中间用省略号（完整路径放悬停提示）。
function shortPath(p: string): string {
  if (p.length <= 32) return p
  const sep = p.includes('\\') && !p.includes('/') ? '\\' : '/'
  const parts = p.split(/[\\/]/).filter(Boolean)
  if (parts.length < 3) return p
  const head = /^[A-Za-z]:$/.test(parts[0]!) ? `${parts[0]}${sep}` : p.startsWith('//') || p.startsWith('\\\\') ? `${sep}${sep}${parts[0]}${sep}` : `${sep}${parts[0]}${sep}`
  return `${head}…${sep}${parts[parts.length - 1]}`
}
// 会话目录在允许的范围外（受限机）：不切根，说一句。
const sessionOutside = computed(() => restricted.value && !!props.sessionRoot && !matchSessionRoot(props.sessionRoot, roots.value))
// 用户从下拉手选根 → 清会话子路径（起该根树根）。@change 仅用户交互触发，程序化改 selectedRoot 不触发 → 会话联动子路径得以保留。
function onManualRoot() {
  sessionSubpath.value = ''
}
</script>

<template>
  <div class="mfp">
    <p v-if="!machineId" class="mfp-notice">{{ t('machineFiles.pickMachine') }}</p>
    <p v-else-if="loading" class="mfp-notice">{{ t('files.loading') }}</p>
    <p v-else-if="inaccessible" class="mfp-notice">{{ t('machineFiles.notFound') }}</p>
    <template v-else>
      <!-- 工作区根切换：受限机 = 下拉选前缀；不限目录机 = 当前文件夹 + 「换个文件夹」（打开选目录弹框，可切盘）。 -->
      <div v-if="restricted && !(wide && hasRoot)" class="mfp-root">
        <label class="mfp-root-lbl">{{ t('machineFiles.rootLabel') }}</label>
        <KSelect v-model="selectedRoot" class="mf-root-sel" :options="rootOptions" :label="t('machineFiles.rootLabel')" testid="mf-root" @change="onManualRoot" />
      </div>
      <div v-else-if="!restricted" ref="rootEl" class="mfp-root mfp-folder" data-testid="mf-folder">
        <i class="wb-ico mfp-folder-ico" style="--src: url(/icons/wb/folder.svg)" aria-hidden="true"></i>
        <span class="mfp-path" :title="activeRoot" data-testid="mf-folder-path">{{ activeRoot ? shortPath(activeRoot) : t('machineFiles.rootLabel') }}</span>
        <button class="mf-root-go" type="button" data-testid="mf-change-folder" :disabled="!online" @click="openPicker">{{ t('machineFiles.changeFolder') }}</button>
        <button v-if="browsingElsewhere" class="mfp-back" type="button" data-testid="mf-back-session" @click="backToSession">{{ t('machineFiles.backToSession') }}</button>
      </div>
      <p v-if="sessionOutside" class="mfp-notice" data-testid="mf-session-outside">{{ t('machineFiles.sessionOutside') }}</p>
      <p v-if="!online" class="mfp-notice warn">{{ t('machineFiles.offline') }}</p>
      <p v-if="!hasRoot" class="mfp-notice">{{ t('machineFiles.pickRoot') }}</p>
      <!-- 复用 FileDrawer 主体（树/上传/下载/删除/改名/移动/预览弹层全套）；:key 保证换机/换根重挂。 -->
      <FileDrawer
        v-if="hasRoot"
        :key="machineId + '::' + activeRoot"
        :machine-id="machineId"
        :root="activeRoot"
        :initial-rel-path="sessionSubpath"
        :active="active"
        :split="wide"
        :tools-to="toolsTo"
      >
        <template v-if="wide && restricted" #root>
          <KSelect
            v-model="selectedRoot"
            class="mfp-root-pill"
            :options="rootOptions"
            variant="pill"
            icon="folder"
            :prefix="`${t('machineFiles.rootLabel')}：`"
            :label="t('machineFiles.rootLabel')"
            testid="mf-root"
            @change="onManualRoot"
          />
        </template>
      </FileDrawer>
      <Teleport :to="pickerHost">
        <div v-if="picking" role="dialog" aria-modal="true" :aria-label="t('machineFiles.pickFolderTitle')" class="mfp-picker">
          <DirPicker :machine-id="machineId" modal :title="t('machineFiles.pickFolderTitle')" @select="onPickFolder" @close="picking = false" />
        </div>
      </Teleport>
    </template>
  </div>
</template>

<style scoped>
.mfp {
  display: flex;
  flex-direction: column;
  flex: 1;
  min-height: 0;
}
.mfp-root {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  padding: 8px 12px;
  border-bottom: 1px solid var(--line);
}
.mfp-root-lbl {
  font-size: 12px;
  color: var(--ink-2);
  flex: none;
}
.mf-root-sel {
  flex: 1;
  min-width: 0;
}
.mfp-root-pill {
  flex: 0 1 auto;
  min-width: 0;
  max-width: 46%;
}
/* 不限目录机的根：文件夹图标 + 路径（中间省略）+ 「换个文件夹」（不换行）；浏览别处时下面一行「回到这个对话的文件夹」。 */
.mfp-folder { flex-wrap: wrap; row-gap: 4px; }
.mfp-folder-ico { flex: none; width: 14px; height: 14px; color: var(--ink-2); }
.mfp-path { flex: 1 1 0; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 12.5px; color: var(--ink); }
.mfp-back { flex: none; flex-basis: 100%; padding: 2px 0; border: 0; background: transparent; text-align: left; font: inherit; font-size: 12px; color: var(--azure-ink); cursor: pointer; text-decoration: underline; text-underline-offset: 2px; }
.mfp-picker { display: contents; }
.mf-root-go {
  font: inherit;
  font-size: 12px;
  line-height: 1;
  color: var(--ink-2);
  background: transparent;
  border: 1px solid var(--line);
  border-radius: 6px;
  padding: 0 8px;
  height: 22px;
  box-sizing: border-box;
  cursor: pointer;
  flex: none;
  white-space: nowrap;
}
.mf-root-go:hover:not(:disabled) {
  color: var(--ink);
  border-color: var(--ink-faint);
}
.mf-root-go:focus-visible {
  outline: 2px solid var(--azure);
  outline-offset: 2px;
}
.mf-root-go:disabled {
  opacity: 0.5;
  cursor: default;
}
.mfp-notice {
  margin: 0;
  padding: 12px;
  font-size: 12px;
  color: var(--ink-2);
}
.mfp-notice.warn {
  color: var(--vermilion);
  background: var(--azure-wash);
}
</style>
