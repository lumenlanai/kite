<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { useDirStore } from '../stores/dir'
import { useFleetStore } from '../stores/fleet'
import { kite } from '../api/ws'
import { locale, t, type MessageKey } from '../i18n'
import { folderErrMessages } from '../i18n/folderErr'
import { naturalCompare } from '../util/naturalCompare'
import { workspaceWithinPrefixes } from '../util/workspacePaths'
import FolderIcon from './icons/FolderIcon.vue'
import CopyButton from './CopyButton.vue'
import { fetchMemoryFacts, forgetMemoryWorkspace } from '../api/memory'

// 工作区目录浏览器：浏览目标机器真实目录树、选中一个目录当工作区。
// prefixes：该机「机器设置」里配的安全工作区前缀。非空时把浏览器**锁定在这些根目录内**——
// 从首个前缀起列、不能往上翻出前缀根、隐藏整机盘符切换（与 relay 侧 scope.AllowsWorkspace 同口径，
// 后端本就会拒前缀外的 dir.list；这里把 UI 也收口，不再露点了没用的「上级 / 盘符」按钮）。
// modal：把选择器渲染成聚焦浮层——自带半透明蒙版盖住父弹窗其余内容，
// 让用户专注选目录、无法绕过去点「起会话/保存」（点蒙版 / Esc / × 关闭）。默认 false=原内联形态（保留既有用法与单测）。
const props = defineProps<{ machineId: string | null; prefixes?: string[]; modal?: boolean; /** 窗口标题；不传用「选择目录」。 */ title?: string }>()

// 是否处于安全工作区约束态（配了前缀）。
const constrained = computed(() => (props.prefixes?.length ?? 0) > 0)
// 某路径是否仍落在某个前缀内（含等于前缀根本身）。
function withinPrefixes(path: string): boolean {
  return workspaceWithinPrefixes(path, props.prefixes ?? [])
}
// 能否「上级」：未约束时有 parent 即可；约束态下 parent 必须仍在某前缀内（到前缀根即止，不许翻出）。
const canGoUp = computed(() => {
  const parent = current.value?.parent
  if (!parent) return false
  return withinPrefixes(parent)
})
// 约束态下当前所在的安全工作区根（命中的前缀），用于根切换器高亮。
function isCurrentRoot(prefix: string): boolean {
  return workspaceWithinPrefixes(current.value?.path ?? '', [prefix])
}
function gotoRoot(prefix: string) {
  load(prefix)
}
// select 是唯一的显式提交（点「用此目录」）：浏览过程不回写父表单，避免「取消浏览却残留最后位置」
// 的意外（用户决定，2026-06-26）。父表单据 select 落工作区；close 仅收起、不改值。
const emit = defineEmits<{ select: [path: string]; close: [] }>()

// ── 就地可见────────────────────────────────────────────
//
// 🔴 凡是记忆提供了默认值的地方，都要**标得出来、点得开、改得掉**——不是只在记忆页里能看。
// 一条记忆如果从没在任何决定里露过面，它多半也不该存在。
//
// 放在 DirPicker 里而不是各个调用点，是因为「选目录」这件事本身就集中在这一个控件上：
// 起会话选工作目录、领队问工作区、设置里改路径，走的都是它。
interface RememberedPath {
  project: string
  lastUsedAt?: string
}
const remembered = ref<Map<string, RememberedPath>>(new Map())
const rememberOpen = ref<string | null>(null)

async function loadRemembered() {
  remembered.value = new Map()
  if (!props.machineId) return
  try {
    const projects = await fetchMemoryFacts()
    const next = new Map<string, RememberedPath>()
    for (const project of projects) {
      for (const ws of project.workspaces) {
        if (ws.machineId !== props.machineId) continue
        next.set(ws.path, { project: project.displayName, lastUsedAt: ws.lastUsedAt })
      }
    }
    remembered.value = next
  } catch {
    // 读不到记忆不影响选目录：记忆是简化，不是前提。什么都不标就是了。
    remembered.value = new Map()
  }
}

function rememberedFor(path: string): RememberedPath | undefined {
  return remembered.value.get(path)
}

function toggleRemembered(path: string) {
  rememberOpen.value = rememberOpen.value === path ? null : path
}

/** 「别再记这个」= 把这条路径从记忆里去掉。它不动目录本身，只是云鸢不再拿它当默认。 */
async function stopRemembering(path: string) {
  if (!props.machineId) return
  rememberOpen.value = null
  await forgetMemoryWorkspace(props.machineId, path)
  await loadRemembered()
}

const dir = useDirStore()
const { current, loading, error, errorCode, timedOut } = storeToRefs(dir)

// macOS 授权待办：daemon TCC 预检上报的「受保护目录待授权」集合（fleet 快照下发）。
// 非空时在两种视图顶部显示待办 + 指引——扫描/浏览这些目录会等待授权，提前告知而不是让用户撞超时。
const fleet = useFleetStore()
const fsAuthTodo = computed<string[]>(() => {
  if (!props.machineId) return []
  return fleet.machines.find((m) => m.id === props.machineId)?.fsAuthPending ?? []
})

// 超时诚实降级：两条超时路都要接住——① web 侧 8s 无响应（dir store 计时，旧
// daemon 响应黑洞）；② 新 daemon 硬顶回的「读取目录超时」错误响应（resp.error，最常见路）。两者
// 同一套降级 UI：错误文案 + （超时类）macOS 修复指引 + 重试 +（git 视图）可切浏览。
const degraded = computed(() => timedOut.value || !!error.value || !!errorCode.value)
// 界面按码查自己语言的文案；认不出的码（旧 daemon）回落显示 daemon 给的原文。
const DIR_ERROR_KEYS: Record<string, MessageKey> = {
  dir_timeout: 'dir.err.timeout',
  bad_path: 'dir.err.badPath',
  not_authorized: 'dir.err.notAuthorized',
  read_failed: 'dir.err.readFailed',
}
// 码 → 原文 → 通用说法；只有码、码又不认识时不把码原样上屏。
const errorText = computed(() => {
  const key = DIR_ERROR_KEYS[errorCode.value]
  if (key) return t(key)
  const words = folderErrMessages[locale.value]
  if (errorCode.value === 'machine_unavailable') return words.dirMachineUnavailable
  if (timedOut.value) return t('dir.timeout')
  if (error.value && error.value !== errorCode.value) return error.value
  return words.dirUnknown
})
// 🔴 按**码**判断，不按文案里的字：`error.includes('超时')` 这种写法
// 在英文界面上必然失效，daemon 那边改一次措辞也会失效。旧 daemon 不带码时回落原来的子串判断，
// 好过把它们一律当成非超时。
const isTimeoutErr = computed(
  () => timedOut.value || errorCode.value === 'dir_timeout' ||
    (!errorCode.value && error.value.includes('超时')), // i18n-allow: 旧 daemon 不带码时的过渡回落，不是界面文案
)
// 浏览视图最后一次真正请求的路径：重试要重发**超时的那次导航**（如点进 ~/Documents 挂了），
// 而不是最后一次成功列出的目录（current 还停在父目录，重试父目录=假恢复）。null=本视图还没发过请求。
const lastBrowsePath = ref<string | null>(null)
function retry() {
  if (view.value === 'git') loadGit()
  else load(lastBrowsePath.value ?? current.value?.path ?? initialPath())
}

// 头部把当前路径拆「父路径(灰) / 当前目录名(强调)」——比裸路径更易看清「我在哪」。
const dpTail = computed(() => {
  const raw = current.value?.path ?? ''
  const p = raw.replace(/[\\/]+$/, '')
  if (!p) return raw // 根（"/"）回原样
  const idx = Math.max(p.lastIndexOf('/'), p.lastIndexOf('\\'))
  return idx >= 0 ? p.slice(idx + 1) || p : p
})
const dpHead = computed(() => {
  const full = current.value?.path ?? ''
  const stripped = full.replace(/[\\/]+$/, '')
  const t = dpTail.value
  return t && stripped.length > t.length ? stripped.slice(0, stripped.length - t.length) : ''
})

function load(path = '') {
  if (constrained.value && !withinPrefixes(path)) return
  lastBrowsePath.value = path
  if (props.machineId) kite.requestDirList(props.machineId, path)
}

// ── Git 仓库视图：默认视图——daemon 扫常用根下的 git 仓一键选，免翻多层目录。──
// 旧 daemon 不认 mode=git（回普通浏览列表、无 repos 字段）→ 自动回落浏览视图（诚实降级，零打扰）。
const view = ref<'git' | 'browse'>('git')
const repoFilter = ref('')
const repos = computed(() => current.value?.repos?.filter(repo => withinPrefixes(repo.path)))
const filteredRepos = computed(() => {
  const q = repoFilter.value.trim().toLowerCase()
  const list = repos.value ?? []
  if (!q) return list
  return list.filter((r) => (r.name + '\n' + r.path).toLowerCase().includes(q))
})
// ── 树状层级：repos 扁平列表按路径段建 trie，折叠「单孩子非仓」链（compact folders
// 风格），让「家目录自身是仓 + 其下众多子仓」能逐层展开定位。有筛选词时回落扁平搜索（快、直达）；无词显示树。──
interface RepoTreeNode {
  key: string // 归一路径（唯一）
  label: string // 折叠后的段标签（可能是 a/b/c）
  displayPath: string // 展示用完整路径
  selectPath: string | null // 该节点是仓则为其原始 path（可选中），否则 null（纯分组节点）
  children: RepoTreeNode[]
}
function normTreePath(p: string): string {
  return p.replace(/\\/g, '/').replace(/\/+$/, '')
}
// 展示分隔符跟随目标机的原生写法：建树按 '/' 归一，**显示时换回去**。
// 多盘扫描之前这一屏几乎只出现 Unix 路径，问题不显；现在树标签（C:/Users/me/Projects）
// 与它同一行右侧的仓路径（C:\Users\me\Projects\kite）并排，两种分隔符一眼就看出来了。
const treeSep = computed(() =>
  (repos.value ?? []).some((r) => /^[A-Za-z]:[\\/]/.test(r.path) || r.path.includes('\\')) ? '\\' : '/',
)
const repoTree = computed<RepoTreeNode[]>(() => {
  interface N { seg: string; key: string; selectPath: string | null; kids: Map<string, N> }
  const roots = new Map<string, N>()
  for (const r of repos.value ?? []) {
    const segs = normTreePath(r.path).split('/').filter(Boolean)
    if (!segs.length) continue
    let level = roots
    let acc = ''
    let node: N | null = null
    for (const s of segs) {
      acc += '/' + s
      let n = level.get(s)
      if (!n) {
        n = { seg: s, key: acc, selectPath: null, kids: new Map() }
        level.set(s, n)
      }
      node = n
      level = n.kids
    }
    if (node) node.selectPath = r.path // 终端节点 = 仓
  }
  const conv = (n: N): RepoTreeNode => {
    // 折叠「非仓 + 恰一个孩子」链：把 a→b→c 压成一个标签 a/b/c，减少无谓展开层。
    let label = n.seg
    let cur = n
    while (!cur.selectPath && cur.kids.size === 1) {
      const only = [...cur.kids.values()][0]
      label += treeSep.value + only.seg
      cur = only
    }
    const children = [...cur.kids.values()].map(conv).sort((a, b) => naturalCompare(a.label, b.label))
    return { key: n.key, label, displayPath: cur.key, selectPath: cur.selectPath, children }
  }
  return [...roots.values()].map(conv).sort((a, b) => naturalCompare(a.label, b.label))
})
// 展开态：默认**全展开**（缩进显示层级 + 可折叠）——保证子仓不被隐藏（正是用户反馈的痛点：根仓遮蔽子仓
// 列表只剩一项），同时给出层级关系与折叠噪声分支的能力。新扫描（repoTree 变）重置为全展开。
const expandedTree = ref<Set<string>>(new Set())
watch(
  repoTree,
  (tree) => {
    const next = new Set<string>()
    const collect = (nodes: RepoTreeNode[]) => {
      for (const n of nodes) {
        if (n.children.length) {
          next.add(n.key)
          collect(n.children)
        }
      }
    }
    collect(tree)
    expandedTree.value = next
  },
  { immediate: true },
)
function toggleTree(key: string) {
  const next = new Set(expandedTree.value)
  if (next.has(key)) next.delete(key)
  else next.add(key)
  expandedTree.value = next
}
interface RepoTreeRow {
  key: string
  label: string
  path: string
  depth: number
  selectable: boolean
  hasKids: boolean
  open: boolean
}
const flatTree = computed<RepoTreeRow[]>(() => {
  const rows: RepoTreeRow[] = []
  const walk = (nodes: RepoTreeNode[], depth: number) => {
    for (const n of nodes) {
      const hasKids = n.children.length > 0
      const open = expandedTree.value.has(n.key)
      rows.push({
        key: n.key,
        label: n.label,
        path: n.selectPath ?? n.displayPath,
        depth,
        selectable: !!n.selectPath,
        hasKids,
        open,
      })
      if (hasKids && open) walk(n.children, depth + 1)
    }
  }
  walk(repoTree.value, 0)
  return rows
})
// 行点击：可选中仓 → 提交；纯分组节点 → 展开/折叠。
function onRepoRowClick(row: RepoTreeRow) {
  if (row.selectable) chooseRepo(row.path)
  else if (row.hasKids) toggleTree(row.key)
}
function loadGit() {
  if (props.machineId) kite.requestDirList(props.machineId, '', 'git')
}
function setView(v: 'git' | 'browse') {
  if (view.value === v) return
  view.value = v
  repoFilter.value = ''
  dir.reset()
  if (v === 'git') loadGit()
  else load(initialPath())
}
// 旧 daemon 回落：git 视图下响应到位却无 repos 字段（普通浏览列表）→ 自动切浏览视图（数据已就位，零重拉）。
watch(current, (c) => {
  if (view.value === 'git' && c && !c.error && c.repos === undefined) view.value = 'browse'
})
// git 视图下的盘符逃生路：扫描是**尽力而为**的——预算用完就截断，
// 某个盘的仓可能没被扫全，而扫不到的东西在树里是看不见的。点一个盘符 = 切到浏览视图、
// 直接列它的根，手动往下翻。此前这一屏只有「切浏览」，落点是家目录所在的那个盘。
function browseVolume(vol: string) {
  view.value = 'browse'
  repoFilter.value = ''
  dir.reset()
  load(vol)
}
// 一键选仓：点击即提交（这正是 git 视图的价值——单击完成工作区选择）。
function chooseRepo(path: string) {
  if (!withinPrefixes(path)) return
  emit('select', path)
  emit('close')
}

// 进入子目录：拼当前路径 + 名字（用 / 拼，daemon 侧 filepath.Clean 规整）。
function enter(name: string) {
  const base = current.value?.path ?? ''
  load(base.endsWith('/') ? base + name : base + '/' + name)
}
function goParent() {
  if (!canGoUp.value) return // 约束态下不许翻出安全工作区根
  if (current.value?.parent) {
    load(current.value.parent)
  }
}
// 起点：约束态从首个安全工作区根列起（不靠后端把空 Path 重定向，UI 即时显示根、零闪）。
function initialPath(): string {
  return constrained.value ? (props.prefixes![0] ?? '') : ''
}
// 切盘符（Windows 多盘符横向切换）：盘符根之间无公共父目录，靠「上级」走不过去，
// 故 daemon 每次响应附带全部盘符（current.volumes），点一下直接列该盘符根。
function gotoVolume(vol: string) {
  load(vol)
}
// 当前所在盘符高亮：按盘符字母（path 前两字符 "C:"）大小写不敏感比对。
function isCurrentVol(vol: string) {
  const p = current.value?.path ?? ''
  return p.slice(0, 2).toUpperCase() === vol.slice(0, 2).toUpperCase()
}
function choose() {
  if (current.value?.path && withinPrefixes(current.value.path)) {
    emit('select', current.value.path)
    emit('close')
  }
}

// 蒙版点击 / Esc 关闭（仅 modal 浮层态生效）：内联态不挂这些行为，保持原样。
function onBackdrop() {
  emit('close')
}
function onEsc(e: KeyboardEvent) {
  if (props.modal && e.key === 'Escape') emit('close')
}

onMounted(() => {
  dir.reset()
  loadGit() // 默认 Git 仓库视图；旧 daemon 无 repos → watch 自动回落浏览
  void loadRemembered() // 记忆标记：与目录列表并行，读不到也不影响选目录
  if (props.modal) window.addEventListener('keydown', onEsc)
})
onUnmounted(() => {
  if (props.modal) window.removeEventListener('keydown', onEsc)
})
// 切机器重新列起（初始 load 不回写工作区）。
watch(
  () => props.machineId,
  () => {
    dir.reset()
    void loadRemembered()
    if (view.value === 'git') loadGit()
    else load(initialPath())
  },
)
</script>

<template>
  <!-- modal 态：外层 .dp-overlay 是聚焦蒙版（盖住父弹窗）；内联态 .dp-wrap=display:contents 不生成盒子，
       .dirpick 等同直挂父级、布局与既有一致（单测照旧 find 内部 .dp-* 类）。 -->
  <div :class="modal ? 'dp-overlay' : 'dp-wrap'" @click.self="modal && onBackdrop()">
  <div class="dirpick" :class="{ 'dirpick-modal': modal }">
    <!-- 头：标题 + 关闭 -->
    <div class="dp-head">
      <span class="dp-title">{{ title || t('dir.title') }}</span>
      <button class="dp-x" :title="t('common.close')" :aria-label="t('common.close')" @click="emit('close')">×</button>
    </div>
    <!-- 视图切换：Git 仓库（默认，一键选）| 浏览目录（原树状浏览）。 -->
    <div class="dp-views">
      <button type="button" class="dp-view" :class="{ on: view === 'git' }" data-testid="dp-view-git" @click="setView('git')">
        {{ t('dir.viewGit') }}
      </button>
      <button type="button" class="dp-view" :class="{ on: view === 'browse' }" data-testid="dp-view-browse" @click="setView('browse')">
        {{ t('dir.viewBrowse') }}
      </button>
    </div>
    <!-- macOS 授权待办：daemon TCC 预检上报，提前告知而非让用户撞超时。 -->
    <div v-if="fsAuthTodo.length" class="dp-authwarn" data-testid="dp-fsauth">
      {{ t('dir.fsAuthPending', { n: fsAuthTodo.length, dirs: fsAuthTodo.join('、') }) }}
    </div>

    <!-- Git 仓库视图主体。 -->
    <template v-if="view === 'git'">
      <div class="dp-repo-tools">
        <input
          v-model="repoFilter"
          type="search"
          class="dp-repo-filter"
          :placeholder="t('dir.repoFilter')"
          data-testid="dp-repo-filter"
        />
        <span v-if="current?.truncated" class="dp-repo-trunc">{{ t('dir.repoTruncated') }}</span>
      </div>
      <!-- 盘符逃生路：Windows 多盘才非空（Unix 恒空、整条不渲染）；
           约束态隐藏（安全工作区之外不该露出可点的整机入口，与浏览视图同一口径）。 -->
      <div v-if="!constrained && (current?.volumes?.length ?? 0) > 0" class="dp-vols dp-vols-git">
        <span class="dp-vols-lbl">{{ t('dir.volumes') }}</span>
        <button
          v-for="v in current?.volumes ?? []"
          :key="v"
          type="button"
          class="dp-vol"
          data-testid="dp-git-vol"
          :title="v"
          @click="browseVolume(v)"
        >
          {{ v.replace(/\\$/, '') }}
        </button>
      </div>
      <div class="dp-body">
        <!-- 错误/超时诚实降级：daemon 错误响应与 web 8s 兜底同一套 UI——
             不再永久转圈/死错误：根因方向 + 重试 + 可切浏览。 -->
        <div v-if="degraded" class="dp-timeout" data-testid="dp-timeout">
          <div class="dp-err">{{ errorText }}</div>
          <div v-if="isTimeoutErr" class="dp-timeout-hint">{{ t('dir.timeoutHint') }}</div>
          <div class="dp-timeout-acts">
            <button type="button" class="dp-retry" data-testid="dp-retry" @click="retry">{{ t('dir.retry') }}</button>
            <button type="button" class="dp-repo-browse" @click="setView('browse')">{{ t('dir.viewBrowse') }}</button>
          </div>
        </div>
        <div v-else-if="loading" class="dp-empty">{{ t('dir.scanning') }}</div>
        <div v-else-if="!(repos?.length)" class="dp-empty">
          {{ t('dir.repoEmpty') }}
          <button type="button" class="dp-repo-browse" @click="setView('browse')">{{ t('dir.viewBrowse') }}</button>
        </div>
        <!-- 筛选态：扁平匹配结果，跨层级直达。 -->
        <template v-else-if="repoFilter.trim()">
          <div v-if="!filteredRepos.length" class="dp-empty">{{ t('dir.repoNoMatch') }}</div>
          <template v-for="r in filteredRepos" :key="r.path">
          <div
            class="dp-row dp-repo"
            data-testid="dp-repo-row"
            @click="chooseRepo(r.path)"
          >
            <span class="dp-row-ico"><FolderIcon :size="15" /></span>
            <span class="dp-row-name">{{ r.name }}</span>
            <span class="dp-repo-path mono" :title="r.path">{{ r.path }}</span>
            <button
              v-if="rememberedFor(r.path)"
              type="button"
              class="dp-remembered"
              data-testid="dp-remembered"
              @click.stop="toggleRemembered(r.path)"
            >
              {{ t('memory.inline.lastTimeHere') }}
            </button>
          </div>
          <div
            v-if="rememberOpen === r.path"
            class="dp-remember-pop"
            data-testid="dp-remember-pop"
            @click.stop
          >
            <p>{{ t('memory.inline.explain') }}</p>
            <p class="dp-remember-who">{{ rememberedFor(r.path)?.project }}</p>
            <button type="button" class="dp-remember-stop" @click="stopRemembering(r.path)">
              {{ t('memory.inline.stopRemembering') }}
            </button>
          </div>
          </template>
        </template>
        <!-- 无筛选：树状层级，默认全展开、可折叠；子仓不再被根仓遮蔽。 -->
        <template v-else>
          <template v-for="row in flatTree" :key="row.key">
          <div
            class="dp-row dp-repo dp-tree-row"
            :class="{ 'dp-tree-group': !row.selectable }"
            data-testid="dp-repo-row"
            :style="{ paddingLeft: 16 + row.depth * 16 + 'px' }"
            @click="onRepoRowClick(row)"
          >
            <button
              v-if="row.hasKids"
              type="button"
              class="dp-tree-toggle"
              :aria-label="row.open ? t('dir.treeCollapse') : t('dir.treeExpand')"
              data-testid="dp-tree-toggle"
              @click.stop="toggleTree(row.key)"
            >
              {{ row.open ? '▾' : '▸' }}
            </button>
            <span v-else class="dp-tree-spacer" aria-hidden="true"></span>
            <span class="dp-row-ico"><FolderIcon :size="15" /></span>
            <span class="dp-row-name">{{ row.label }}</span>
            <span v-if="row.selectable" class="dp-repo-path mono" :title="row.path">{{ row.path }}</span>
            <button
              v-if="row.selectable && rememberedFor(row.path)"
              type="button"
              class="dp-remembered"
              data-testid="dp-remembered"
              @click.stop="toggleRemembered(row.path)"
            >
              {{ t('memory.inline.lastTimeHere') }}
            </button>
          </div>
          <!-- 点开是：这条记忆说了什么、它属于哪个项目、以及「别再记这个」（停用，不删目录）。 -->
          <div
            v-if="row.selectable && rememberOpen === row.path"
            class="dp-remember-pop"
            data-testid="dp-remember-pop"
            @click.stop
          >
            <p>{{ t('memory.inline.explain') }}</p>
            <p class="dp-remember-who">{{ rememberedFor(row.path)?.project }}</p>
            <button type="button" class="dp-remember-stop" @click="stopRemembering(row.path)">
              {{ t('memory.inline.stopRemembering') }}
            </button>
          </div>
          </template>
        </template>
      </div>
    </template>

    <template v-else>
    <!-- 当前位置：父路径(灰) / 当前目录名(强调) + 一行操作提示（无大色块，克制） -->
    <div class="dp-loc">
      <div class="dp-path-row">
        <div class="dp-path mono" :title="current?.path">
          <span class="dp-path-head">{{ dpHead }}</span><span class="dp-path-tail">{{ dpTail || t('dir.loading') }}</span>
        </div>
        <!-- 复制当前目录绝对路径（current.path 已是原生绝对路径；无路径时不渲染）。 -->
        <CopyButton v-if="current?.path" class="dp-path-copy" :text="current.path" :label="t('dir.copyPath')" />
      </div>
      <div class="dp-hint">{{ constrained ? t('dir.scopedHint') : t('dir.hint') }}</div>
    </div>
    <!-- 安全工作区根切换器：配了前缀时列出这些允许根目录，点一下直达；替代整机盘符切换。 -->
    <div v-if="constrained" class="dp-vols dp-roots">
      <span class="dp-vols-lbl">{{ t('dir.scopedRoots') }}</span>
      <button
        v-for="p in props.prefixes ?? []"
        :key="p"
        type="button"
        class="dp-vol mono"
        :class="{ active: isCurrentRoot(p) }"
        :title="p"
        @click="gotoRoot(p)"
      >
        {{ p }}
      </button>
    </div>
    <!-- 整机盘符切换：仅未约束时显示（约束态会翻出安全工作区，故隐藏）。 -->
    <div v-else-if="(current?.volumes?.length ?? 0) > 0" class="dp-vols">
      <span class="dp-vols-lbl">{{ t('dir.volumes') }}</span>
      <button
        v-for="v in current?.volumes ?? []"
        :key="v"
        type="button"
        class="dp-vol"
        :class="{ active: isCurrentVol(v) }"
        @click="gotoVolume(v)"
      >
        {{ v.replace(/\\$/, '') }}
      </button>
    </div>
    <div class="dp-body">
      <!-- 浏览视图同款错误/超时降级。 -->
      <div v-if="degraded" class="dp-timeout" data-testid="dp-timeout">
        <div class="dp-err">{{ errorText }}</div>
        <div v-if="isTimeoutErr" class="dp-timeout-hint">{{ t('dir.timeoutHint') }}</div>
        <div class="dp-timeout-acts">
          <button type="button" class="dp-retry" data-testid="dp-retry" @click="retry">{{ t('dir.retry') }}</button>
        </div>
      </div>
      <template v-else>
        <div v-if="canGoUp" class="dp-row up" @click="goParent">
          <span class="dp-row-ico up-ico">↑</span><span class="dp-row-name">{{ t('dir.parent') }}</span>
        </div>
        <div v-if="loading" class="dp-empty">{{ t('dir.loading') }}</div>
        <div v-else-if="!current?.entries.length" class="dp-empty">{{ t('dir.empty') }}</div>
        <div
          v-for="e in current?.entries ?? []"
          :key="e.name"
          class="dp-row"
          @click="enter(e.name)"
        >
          <span class="dp-row-ico"><FolderIcon :size="15" /></span>
          <span class="dp-row-name">{{ e.name }}</span>
          <span class="dp-row-go" aria-hidden="true">›</span>
        </div>
      </template>
    </div>
    <!-- 脚：将选用的目录名 + 确认按钮（填满页脚、给确认对象）。git 视图一键选、无需确认脚。 -->
    <div class="dp-foot">
      <span class="dp-foot-sel mono" :title="current?.path">{{ dpTail }}</span>
      <button class="dp-choose" :disabled="!current?.path" @click="choose">
        {{ t('dir.choose') }}
      </button>
    </div>
    </template>
  </div>
  </div>
</template>

<style scoped>
/* ── Git 仓库视图── */
.dp-views {
  display: flex;
  gap: 6px;
  padding: 8px 12px 0;
}
.dp-view {
  font: inherit;
  font-size: 12px;
  color: var(--ink-2);
  background: var(--paper-3);
  border: 1px solid var(--line);
  border-radius: 999px;
  padding: 3px 12px;
  cursor: pointer;
}
.dp-view.on {
  color: var(--azure);
  border-color: var(--azure);
  background: var(--azure-wash);
  font-weight: 600;
}
.dp-repo-tools {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 12px 6px;
}
.dp-repo-filter {
  flex: 1;
  min-width: 0;
  font: inherit;
  font-size: 12.5px;
  color: var(--ink);
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 7px;
  padding: 5px 10px;
}
.dp-repo-filter:focus {
  outline: none;
  border-color: var(--azure);
}
.dp-repo-trunc {
  flex: none;
  font-size: 11px;
  color: var(--gold-ink);
}
.dp-repo .dp-repo-path {
  margin-left: auto;
  font-size: 11px;
  color: var(--ink-faint);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  max-width: 55%;
}
/* 树状层级：折叠按钮 / 占位 / 分组节点。 */
.dp-tree-toggle {
  flex: none;
  width: 16px;
  height: 16px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  padding: 0;
  border: none;
  background: none;
  color: var(--ink-faint);
  font-size: 10px;
  line-height: 1;
  cursor: pointer;
  border-radius: 4px;
  transition: color 0.12s, background 0.12s;
}
.dp-tree-toggle:hover {
  color: var(--azure);
  background: var(--paper-3);
}
.dp-tree-spacer {
  flex: none;
  width: 16px;
}
/* 分组节点（非仓）：弱化，点击=展开/折叠而非选中。 */
.dp-tree-group .dp-row-name {
  color: var(--ink-2);
}
/* 就地可见：记忆给了默认值的地方标一句话，点开能改能停。
   克制到底——它是一枚标记，不是一个色块，不能盖过目录本身。 */
.dp-remembered {
  flex: none;
  margin-left: 6px;
  padding: 1px 7px;
  border: 1px solid var(--azure-soft);
  border-radius: 999px;
  background: var(--azure-wash);
  color: var(--azure-ink);
  font: inherit;
  font-size: 11px;
  cursor: pointer;
}
.dp-remember-pop {
  margin: 2px 16px 6px;
  padding: 9px 11px;
  border: 1px solid var(--line);
  border-radius: 9px;
  background: var(--paper-2);
  color: var(--ink-2);
  font-size: 12px;
  line-height: 1.6;
}
.dp-remember-pop p { margin: 0 0 6px; }
.dp-remember-who { color: var(--ink); font-weight: 600; }
.dp-remember-stop {
  border: 1px solid var(--line);
  border-radius: 7px;
  padding: 3px 10px;
  background: var(--paper);
  color: var(--ink-2);
  font: inherit;
  font-size: 12px;
  cursor: pointer;
}
.dp-remember-stop:hover { border-color: var(--vermilion); color: var(--vermilion); }

.dp-repo-browse {
  margin-left: 8px;
  font: inherit;
  font-size: 12px;
  color: var(--azure);
  background: none;
  border: none;
  cursor: pointer;
  text-decoration: underline;
}

/* ── macOS 授权待办 + 超时降级── */
.dp-authwarn {
  margin: 8px 12px 0;
  padding: 7px 10px;
  font-size: 11.5px;
  line-height: 1.5;
  color: var(--gold-ink);
  background: var(--gold-wash);
  border: 1px solid var(--gold-line);
  border-radius: 7px;
}
.dp-timeout {
  padding: 14px 16px;
  text-align: center;
}
.dp-timeout .dp-err {
  padding: 0 0 6px;
}
.dp-timeout-hint {
  font-size: 11.5px;
  line-height: 1.6;
  color: var(--ink-faint);
}
.dp-timeout-acts {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 4px;
  margin-top: 10px;
}
.dp-retry {
  font: inherit;
  font-size: 12px;
  padding: 4px 14px;
  border-radius: 7px;
  border: 1px solid var(--azure);
  background: none;
  color: var(--azure);
  cursor: pointer;
  transition: background 0.12s, color 0.12s;
}
.dp-retry:hover {
  background: var(--azure);
  color: var(--on-accent);
}

/* 内联态包裹：不生成盒子，.dirpick 直挂父级，布局与改造前一致。 */
.dp-wrap {
  display: contents;
}
/* modal 聚焦蒙版：盖住父弹窗（z-index 高于新建输入框的浮层 与 MachineTree .ctx-mask=90）。 */
.dp-overlay {
  position: fixed;
  inset: 0;
  z-index: var(--z-top);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 24px;
  background: rgba(var(--mask-rgb), 0.46);
  backdrop-filter: blur(2px);
}
.dirpick {
  border: 1px solid var(--line);
  border-radius: 10px;
  background: var(--paper);
  margin-top: 8px;
  overflow: hidden;
}
/* modal 浮层：无边框、大圆角 + 柔阴影，正文 flex 占满可滚。 */
.dirpick-modal {
  margin-top: 0;
  width: min(480px, 94vw);
  max-height: 82vh;
  display: flex;
  flex-direction: column;
  border: none;
  border-radius: 14px;
  background: var(--paper-2);
  box-shadow: 0 30px 70px -20px rgba(var(--shadow-rgb), 0.5);
}
.dirpick-modal .dp-body {
  flex: 1;
  min-height: 0;
  max-height: none;
}

/* 头：标题 + 关闭 */
.dp-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 13px 16px 11px;
}
.dp-title {
  font-size: 14px;
  font-weight: 600;
  color: var(--ink);
}
.dp-x {
  flex: none;
  width: 26px;
  height: 26px;
  border: none;
  background: none;
  color: var(--ink-faint);
  font-size: 19px;
  line-height: 1;
  cursor: pointer;
  border-radius: 7px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  transition: background 0.12s, color 0.12s;
}
.dp-x:hover {
  background: var(--paper-3);
  color: var(--ink-2);
}

/* 当前位置：父路径(灰) / 当前目录名(强调) + 提示 */
.dp-loc {
  padding: 0 16px 11px;
  border-bottom: 1px solid var(--line-2);
}
/* 路径与复制按钮同排，复制按钮靠右。 */
.dp-path-row {
  display: flex;
  align-items: center;
  gap: 8px;
}
.dp-path-copy {
  flex: none;
  margin-left: auto;
}
.dp-path {
  display: flex;
  align-items: baseline;
  font-size: 12.5px;
}
.dp-path-head {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--ink-faint);
}
.dp-path-tail {
  flex: none;
  color: var(--ink);
  font-weight: 600;
  white-space: nowrap;
}
.dp-hint {
  margin-top: 5px;
  font-size: 11.5px;
  color: var(--ink-faint);
  line-height: 1.5;
}

/* 盘符 / 安全工作区根切换器 */
.dp-vols {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
  padding: 9px 16px;
  border-bottom: 1px solid var(--line-2);
}
.dp-vols-lbl {
  font-size: 11.5px;
  color: var(--ink-faint);
}
.dp-vol {
  font-family: inherit;
  font-size: 12px;
  padding: 3px 10px;
  border-radius: 7px;
  border: 1px solid var(--line);
  background: var(--paper-2);
  color: var(--ink-2);
  cursor: pointer;
  transition: border-color 0.12s, color 0.12s;
}
.dp-vol:hover {
  border-color: var(--azure-soft);
  color: var(--ink);
}
.dp-vol.active {
  border-color: var(--azure);
  background: var(--azure);
  color: var(--on-accent);
}
/* 安全工作区根：路径可能较长，等宽 + 截断不撑破，hover 看全（title）。 */
.dp-roots .dp-vol {
  font-size: 11.5px;
  max-width: 220px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

/* 列表 */
.dp-body {
  padding: 5px 0;
  max-height: 240px;
  overflow-y: auto;
}
.dp-row {
  display: flex;
  align-items: center;
  gap: 9px;
  padding: 7px 16px;
  font-size: 13px;
  color: var(--ink);
  cursor: pointer;
}
.dp-row:hover {
  background: var(--azure-wash);
}
.dp-row-ico {
  flex: none;
  display: inline-flex;
  color: var(--azure-soft);
}
.dp-row:hover .dp-row-ico {
  color: var(--azure);
}
.dp-row-name {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.dp-row-go {
  flex: none;
  color: var(--ink-faint);
  font-size: 15px;
  opacity: 0;
  transition: opacity 0.12s;
}
.dp-row:hover .dp-row-go {
  opacity: 1;
}
.dp-row.up {
  color: var(--ink-faint);
}
.dp-row.up:hover {
  color: var(--ink-2);
}
.dp-row.up .up-ico {
  width: 15px;
  text-align: center;
  font-size: 13px;
}
.dp-empty,
.dp-err {
  padding: 18px 12px;
  font-size: 12.5px;
  color: var(--ink-faint);
  text-align: center;
}
.dp-err {
  color: var(--vermilion);
}

/* 脚：将选用目录名 + 确认 */
.dp-foot {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 11px 16px;
  border-top: 1px solid var(--line-2);
}
.dp-foot-sel {
  flex: 1;
  min-width: 0;
  font-size: 12px;
  color: var(--ink-faint);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.dp-choose {
  flex: none;
  font-size: 12.5px;
  font-weight: 500;
  padding: 7px 16px;
  border-radius: 8px;
  border: 1px solid var(--azure);
  background: var(--azure);
  color: var(--on-accent);
  cursor: pointer;
  font-family: inherit;
  transition: background 0.12s;
}
.dp-choose:hover:not(:disabled) {
  background: var(--azure-strong);
}
.dp-choose:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
</style>
