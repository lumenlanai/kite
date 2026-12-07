import { defineStore } from 'pinia'
import { ref } from 'vue'
import {
  listRules,
  listDelegations,
  listAttachLinks,
  getFleetUnlock,
  listAuthzAudit,
  AUTHZ_PAGE_SIZE,
  revokeRule as apiRevokeRule,
  setDelegation as apiSetDelegation,
  revokeDelegation as apiRevokeDelegation,
  promoteDelegation as apiPromoteDelegation,
  setFleetUnlock as apiSetFleetUnlock,
  clearFleetUnlock as apiClearFleetUnlock,
  type AuthzRule,
  type AuthzDelegation,
  type AuthzAttachLink,
  type AuthzFleetUnlock,
  type AuthzAuditEntry,
} from '../api/authz'

// 授权中心状态：命令规则、点对点委派、临时接入、全机群解锁与审计。
// 跨机授权和接入的待审批条目由「等你决定」以 kind=access 展示，
// 这里不再列、不再计数，顶栏也不再为它们单独挂红点。

export const useAuthzStore = defineStore('authz', () => {
  // ── 列表查询 + 分页态：query 三页签共用（切页签保留）；offset 各列表独立；
  //    total 来自 relay 权威响应。页大小统一 AUTHZ_PAGE_SIZE。──
  const query = ref('')
  const pageSize = AUTHZ_PAGE_SIZE
  const rulesOffset = ref(0)
  const rulesTotal = ref(0)
  const delegationsOffset = ref(0)
  const delegationsTotal = ref(0)
  const attachLinksOffset = ref(0)
  const attachLinksTotal = ref(0)
  const auditOffset = ref(0)
  const auditTotal = ref(0)
  function listParams(offset: number) {
    return { q: query.value || undefined, limit: pageSize, offset }
  }

  // setQuery：换关键字回各列表第一页（加载由视图按当前页签触发）。
  function setQuery(q: string) {
    query.value = q.trim()
    rulesOffset.value = 0
    delegationsOffset.value = 0
    attachLinksOffset.value = 0
    auditOffset.value = 0
  }

  // ── ② 命令规则 ──
  const rules = ref<AuthzRule[]>([])
  async function loadRules() {
    try {
      const res = await listRules(listParams(rulesOffset.value))
      rules.value = res.rules ?? []
      rulesTotal.value = res.total ?? rules.value.length
    } catch {
      /* 保留上次值 */
    }
  }
  async function revokeRule(rule: AuthzRule) {
    await apiRevokeRule(rule)
    await loadRules()
  }

  // ── ③ 点对点委派 ──
  const delegations = ref<AuthzDelegation[]>([])
  async function loadDelegations() {
    try {
      const res = await listDelegations(listParams(delegationsOffset.value))
      delegations.value = res.delegations ?? []
      delegationsTotal.value = res.total ?? delegations.value.length
    } catch {
      /* 保留上次值 */
    }
  }
  async function delegate(controllerMachine: string, targetMachine: string, ttlSeconds: number) {
    await apiSetDelegation(controllerMachine, targetMachine, ttlSeconds)
    await loadDelegations()
  }
  async function revokeDelegation(d: AuthzDelegation) {
    await apiRevokeDelegation(d.controllerMachine, d.targetMachine)
    await loadDelegations()
  }

  // ── ③′ 会话级临时接入：与「常设」委派互补，可见化 + 便捷转常设 ──
  const attachLinks = ref<AuthzAttachLink[]>([])
  async function loadAttachLinks() {
    try {
      const res = await listAttachLinks(listParams(attachLinksOffset.value))
      attachLinks.value = res.attachLinks ?? []
      attachLinksTotal.value = res.total ?? attachLinks.value.length
    } catch {
      /* 保留上次值 */
    }
  }
  // 转为常设（过操作密码门；guardedFetch 内部弹层，取消则抛出保留临时行）。成功后临时行消失、出现在常设区。
  async function promoteDelegation(a: AuthzAttachLink) {
    await apiPromoteDelegation(a.controllerMachine, a.targetMachine)
    await Promise.all([loadAttachLinks(), loadDelegations()])
  }

  // ── ④ 全机群解锁 ──
  const fleetUnlock = ref<AuthzFleetUnlock>({ unlocked: false })
  async function loadFleetUnlock() {
    try {
      fleetUnlock.value = await getFleetUnlock()
    } catch {
      /* 保留上次值 */
    }
  }
  async function unlockFleet(ttlSeconds: number) {
    await apiSetFleetUnlock(ttlSeconds)
    await loadFleetUnlock()
  }
  async function lockFleet() {
    await apiClearFleetUnlock()
    await loadFleetUnlock()
  }

  // ── 审计 ──
  const audit = ref<AuthzAuditEntry[]>([])
  const auditLoading = ref(false)
  async function loadAudit() {
    auditLoading.value = true
    try {
      const res = await listAuthzAudit(listParams(auditOffset.value))
      audit.value = res.entries ?? []
      auditTotal.value = res.total ?? audit.value.length
    } catch {
      /* 保留上次值 */
    } finally {
      auditLoading.value = false
    }
  }

  // loadManagement：授权管理页签一次拉齐 ②③③′④。
  async function loadManagement() {
    await Promise.all([loadRules(), loadDelegations(), loadAttachLinks(), loadFleetUnlock()])
  }

  return {
    query,
    pageSize,
    setQuery,
    rulesOffset,
    rulesTotal,
    delegationsOffset,
    delegationsTotal,
    attachLinksOffset,
    attachLinksTotal,
    auditOffset,
    auditTotal,
    rules,
    loadRules,
    revokeRule,
    delegations,
    loadDelegations,
    delegate,
    revokeDelegation,
    attachLinks,
    loadAttachLinks,
    promoteDelegation,
    fleetUnlock,
    loadFleetUnlock,
    unlockFleet,
    lockFleet,
    audit,
    auditLoading,
    loadAudit,
    loadManagement,
  }
})
