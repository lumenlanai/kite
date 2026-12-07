import type { MemoryGuideEntry, MemoryGuideNode } from './memory'

// 记忆星图的纯模型：只由导览索引派生，不含正文、不参与检索与读取统计。
// 坐标只是呈现；定位与读取仍以目录路径和条目 id 为准。

export type GraphNodeKind = 'root' | 'region' | 'memory'
export type GraphLinkKind = 'tree' | 'keyword'

export interface GraphNode {
  id: string
  kind: GraphNodeKind
  /** 所在区域路径；root 为空串，memory 为其所属区域。 */
  folder: string
  name: string
  /** 顶层区域序号，决定色相；root 为 -1。 */
  tone: number
  depth: number
  radius: number
  /** 远近：1 最近、越小越远。决定大小、亮度与光晕，营造景深；只是呈现。 */
  z: number
  /** 记忆离所属区域的松散程度（0–1），让星点散开而不是排成一圈。 */
  spread: number
  /** 记忆绕所属区域的方位（弧度）与轨道半径：分层随机，四面散开又不互相压住。 */
  angle: number
  orbit: number
  /** 区域连同它那团记忆所占的半径；区域之间按它避让。 */
  halo: number
  /** 所属区域在 nodes 里的下标（记忆用；其余为 -1）。 */
  parent: number
  count: number
  reviewCount: number
  entry?: MemoryGuideEntry
  guide?: MemoryGuideNode
  x: number
  y: number
  vx: number
  vy: number
  /** 被拖动时钉住的位置。 */
  fx?: number
  fy?: number
}

export interface GraphLink {
  source: number
  target: number
  kind: GraphLinkKind
}

export interface MemoryGraph {
  nodes: GraphNode[]
  links: GraphLink[]
  /** 因上限未画出的记忆条数。 */
  hiddenMemories: number
  alpha: number
}

const GRAPH_MEMORY_LIMIT = 360
/** alpha 低于它，stepMemoryGraph 就不再动任何节点：布局已经停稳。 */
export const LAYOUT_REST_ALPHA = 0.002

const KEYWORD_LINK_LIMIT = 220
const KEYWORD_CHAIN_LIMIT = 6

/** 稳定的伪随机：同一份索引每次铺出同一张图（截图与回归可复现）。 */
function hash(value: string): number {
  let h = 2166136261
  for (let i = 0; i < value.length; i++) {
    h ^= value.charCodeAt(i)
    h = Math.imul(h, 16777619)
  }
  return (h >>> 0) / 4294967295
}

function regionRadius(count: number, depth: number): number {
  const base = depth <= 1 ? 11 : 8
  return base + Math.min(depth <= 1 ? 13 : 8, Math.sqrt(count) * 1.6)
}

export function buildMemoryGraph(guide: MemoryGuideNode[], limit = GRAPH_MEMORY_LIMIT): MemoryGraph {
  const nodes: GraphNode[] = []
  const links: GraphLink[] = []
  const index = new Map<string, number>()
  const tops = guide.filter(node => !node.parent).sort((a, b) => a.folder.localeCompare(b.folder))
  const toneOf = new Map(tops.map((node, i) => [node.folder, i]))
  const total = tops.reduce((sum, node) => sum + node.count, 0)

  nodes.push({ id: 'root', kind: 'root', folder: '', name: '', tone: -1, depth: 0, z: 1, spread: 0, angle: 0, orbit: 0, halo: 0, parent: -1, radius: 7 + Math.min(9, Math.sqrt(total)), count: total, reviewCount: tops.reduce((sum, node) => sum + node.reviewCount, 0), x: 0, y: 0, vx: 0, vy: 0 })

  // 区域：父在前、子在后，初始位置从父节点向外扩散，避免一开始就缠成一团。
  const regions = [...guide].sort((a, b) => a.folder.split('/').length - b.folder.split('/').length || a.folder.localeCompare(b.folder))
  for (const node of regions) {
    const depth = node.folder.split('/').length
    const top = node.folder.split('/')[0]!
    const parent = node.parent ? index.get('region:' + node.parent) ?? 0 : 0
    const origin = nodes[parent]!
    const angle = depth === 1 ? (toneOf.get(node.folder)! / Math.max(1, tops.length)) * Math.PI * 2 - Math.PI / 2 : hash(node.folder) * Math.PI * 2
    const distance = depth === 1 ? 220 : 100 + hash(node.folder + '#d') * 50
    const id = 'region:' + node.folder
    index.set(id, nodes.length)
    nodes.push({ id, kind: 'region', folder: node.folder, name: node.name, tone: toneOf.get(top) ?? 0, depth, z: depth === 1 ? 1 : depth === 2 ? 0.86 : 0.74, spread: 0, angle: 0, orbit: 0, halo: 0, parent, radius: regionRadius(node.count, depth), count: node.count, reviewCount: node.reviewCount, guide: node, x: origin.x + Math.cos(angle) * distance, y: origin.y + Math.sin(angle) * distance, vx: 0, vy: 0 })
    links.push({ source: parent, target: nodes.length - 1, kind: 'tree' })
  }

  // 记忆：像卫星一样环绕自己的区域。方位按条数均分后再随机偏一点、半径按面积均匀随机，
  // 整团星四面散开、疏密自然，不会被上一级推成扇形。超过上限的只计数，进入区域后在侧栏里看。
  let hiddenMemories = 0
  const byKeyword = new Map<string, number[]>()
  for (const node of regions) {
    const parent = index.get('region:' + node.folder)!
    const origin = nodes[parent]!
    const room = Math.max(0, limit - (nodes.length - 1 - regions.length))
    const drawn = node.entries.slice(0, room)
    hiddenMemories += node.entries.length - drawn.length
    const n = drawn.length
    const range = 30 + 14 * Math.sqrt(n)
    const offset = hash(node.folder + '#o') * Math.PI * 2
    origin.halo = origin.radius + (n ? 14 + range + 6 : 12)
    drawn.forEach((entry, i) => {
      const angle = offset + ((i + 0.15 + hash(entry.id) * 0.7) / n) * Math.PI * 2
      const spread = hash(entry.id + '#s')
      const orbit = origin.radius + 14 + (0.22 + 0.78 * Math.sqrt(spread)) * range
      const z = 0.4 + hash(entry.id + '#z') * 0.6
      nodes.push({ id: 'memory:' + entry.id, kind: 'memory', folder: node.folder, name: entry.title, tone: origin.tone, depth: origin.depth + 1, z, spread, angle, orbit, halo: 0, parent, radius: (entry.reviewRequired ? 1.4 : 0) + 1.8 + z * 3.4, count: 1, reviewCount: entry.reviewRequired ? 1 : 0, entry, x: origin.x + Math.cos(angle) * orbit, y: origin.y + Math.sin(angle) * orbit, vx: 0, vy: 0 })
      links.push({ source: parent, target: nodes.length - 1, kind: 'tree' })
      for (const keyword of new Set(entry.keywords.map(word => word.trim().toLocaleLowerCase()).filter(Boolean))) {
        const list = byKeyword.get(keyword) ?? []
        list.push(nodes.length - 1)
        byKeyword.set(keyword, list)
      }
    })
  }
  nodes[0]!.halo = nodes[0]!.radius + 20

  // 共享关键词：跨区域的显式关键词才连线（同一区域本来就聚在一起）。连成短链而非全连接，免得糊成一片。
  const seen = new Set<string>()
  let keywordLinks = 0
  for (const [, members] of [...byKeyword.entries()].sort((a, b) => a[0].localeCompare(b[0]))) {
    const chain = members.slice(0, KEYWORD_CHAIN_LIMIT)
    for (let i = 1; i < chain.length && keywordLinks < KEYWORD_LINK_LIMIT; i++) {
      const a = chain[i - 1]!, b = chain[i]!
      if (nodes[a]!.folder === nodes[b]!.folder) continue
      const key = a < b ? `${a}-${b}` : `${b}-${a}`
      if (seen.has(key)) continue
      seen.add(key)
      links.push({ source: a, target: b, kind: 'keyword' })
      keywordLinks++
    }
  }
  return { nodes, links, hiddenMemories, alpha: 1 }
}

/**
 * 一步力导：只在根与区域之间做（连线弹簧 + 按星团范围的斥力与碰撞 + 向心），
 * 记忆随后按各自的方位与轨道贴回所属区域。alpha 随步数衰减，冷却后停。
 */
export function stepMemoryGraph(graph: MemoryGraph, options: { keywordLinks?: boolean; aspect?: number } = {}): number {
  const { nodes, links } = graph
  const alpha = graph.alpha
  if (alpha < LAYOUT_REST_ALPHA) return alpha
  const bodies: GraphNode[] = []
  for (const node of nodes) if (node.kind !== 'memory') bodies.push(node)

  for (const link of links) {
    const a = nodes[link.source]!, b = nodes[link.target]!
    if (link.kind !== 'tree' || b.kind === 'memory') continue
    let dx = b.x - a.x, dy = b.y - a.y
    const distance = Math.hypot(dx, dy) || 0.01
    const rest = (a.kind === 'root' ? 50 : 24) + a.halo * 0.35 + b.halo
    const shift = ((distance - rest) / distance) * alpha * 0.3
    dx *= shift; dy *= shift
    b.vx -= dx * 0.5; b.vy -= dy * 0.5
    a.vx += dx * 0.5; a.vy += dy * 0.5
  }

  for (let i = 0; i < bodies.length; i++) {
    const a = bodies[i]!
    for (let j = i + 1; j < bodies.length; j++) {
      const b = bodies[j]!
      let dx = b.x - a.x, dy = b.y - a.y
      let d2 = dx * dx + dy * dy
      if (d2 < 0.01) { dx = hash(a.id + b.id) - 0.5; dy = hash(b.id + a.id) - 0.5; d2 = dx * dx + dy * dy + 0.01 }
      const charge = (a.halo + 30) * (b.halo + 30) * 0.12
      const force = (charge * alpha) / d2
      a.vx -= dx * force; a.vy -= dy * force
      b.vx += dx * force; b.vy += dy * force
      // 两团星的范围不相交：区域之间至少隔开各自那团记忆的半径。
      const minimum = a.halo + b.halo + 8
      if (d2 < minimum * minimum) {
        const d = Math.sqrt(d2)
        const push = ((minimum - d) / d) * 0.25
        a.x -= dx * push; a.y -= dy * push
        b.x += dx * push; b.y += dy * push
      }
    }
  }

  // 向心力按画布宽高比分配：横向放得更松，整张图铺成画布的形状。
  const aspect = Math.min(2.4, Math.max(0.6, options.aspect ?? 1))
  for (const node of bodies) {
    node.vx -= node.x * (0.005 / aspect) * alpha
    node.vy -= node.y * 0.005 * alpha
    if (node.fx !== undefined && node.fy !== undefined) {
      node.x = node.fx; node.y = node.fy; node.vx = 0; node.vy = 0
      continue
    }
    node.vx *= 0.6; node.vy *= 0.6
    node.x += node.vx; node.y += node.vy
  }
  placeMemories(graph)
  graph.alpha = alpha * 0.985
  return graph.alpha
}

/** 记忆贴回所属区域的轨道上；被拖着的那颗跟手。 */
function placeMemories(graph: MemoryGraph) {
  for (const node of graph.nodes) {
    if (node.kind !== 'memory') continue
    if (node.fx !== undefined && node.fy !== undefined) { node.x = node.fx; node.y = node.fy; continue }
    const parent = graph.nodes[node.parent]!
    node.x = parent.x + Math.cos(node.angle) * node.orbit
    node.y = parent.y + Math.sin(node.angle) * node.orbit
  }
}

/**
 * 首屏布局：在给定的时间预算里一口气算到停稳，首帧画出来的就是最终那张图。
 *
 * 此前首屏只预算 160 步（alpha≈0.09），剩下两百多步交给动画慢慢舒展，中途还要两次重新看全图：
 * 星团先挤在画面中间，舒展时被推出画布边缘，过一两秒再被拉回来——用户看到的是
 * 「先只有星尘、星星迟迟才到位」。几十个区域算到停稳只要几毫秒；预算只防极端大的库
 * 卡住首帧，超了就停在那一步，剩下的照旧交给动画。
 */
export function layoutMemoryGraph(graph: MemoryGraph, options: { budgetMs: number; aspect?: number; keywordLinks?: boolean; now?: () => number }): { settled: boolean; steps: number } {
  const now = options.now ?? (() => performance.now())
  const deadline = now() + options.budgetMs
  let steps = 0
  while (graph.alpha >= LAYOUT_REST_ALPHA) {
    stepMemoryGraph(graph, options)
    steps++
    // 每 8 步看一次表：读时钟本身也有开销。
    if (steps % 8 === 0 && now() >= deadline) break
  }
  return { settled: graph.alpha < LAYOUT_REST_ALPHA, steps }
}

export function graphBounds(nodes: GraphNode[]) {
  if (!nodes.length) return { minX: -1, minY: -1, maxX: 1, maxY: 1 }
  let minX = Infinity, minY = Infinity, maxX = -Infinity, maxY = -Infinity
  for (const node of nodes) {
    minX = Math.min(minX, node.x - node.radius); minY = Math.min(minY, node.y - node.radius)
    maxX = Math.max(maxX, node.x + node.radius); maxY = Math.max(maxY, node.y + node.radius)
  }
  return { minX, minY, maxX, maxY }
}

/** 选中/悬停节点及其直接相连的节点；区域还要带上它的整棵子树。 */
export function graphNeighborhood(graph: MemoryGraph, focus: number): Set<number> {
  const out = new Set<number>([focus])
  const node = graph.nodes[focus]
  if (!node) return out
  for (const link of graph.links) {
    if (link.source === focus) out.add(link.target)
    if (link.target === focus) out.add(link.source)
  }
  if (node.kind === 'region') {
    graph.nodes.forEach((other, i) => { if (other.folder === node.folder || other.folder.startsWith(node.folder + '/')) out.add(i) })
  }
  return out
}
