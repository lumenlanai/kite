import type { MemoryDirectory, MemoryEntry, MemoryFactProject, MemoryGuideNode, MemoryLibrary } from './memory'
export function memoryLocation(entry: MemoryEntry): MemoryLibrary {
  return entry.library ?? { folder: 'inbox', scene: ['alias', 'portrait'].includes(entry.category) ? 'general' : 'unclassified', kind: 'note' }
}
function memoryNeedsReview(entry: MemoryEntry) {
  const lib = memoryLocation(entry)
  return lib.scene === 'unclassified' || Boolean(lib.expiresAt && Date.parse(lib.expiresAt) <= Date.now()) || Boolean(lib.reviewAfter && Date.parse(lib.reviewAfter) <= Date.now())
}
// Compatibility for older relay versions. Current relays supply the same guide used by MCP.
export function buildMemoryGuide(entries: MemoryEntry[], projects: MemoryFactProject[] = [], directories: MemoryDirectory[] = []): MemoryGuideNode[] {
  const observed = new Set(projects.map(project => project.id))
  entries = [...entries, ...projects.map(project => ({ id: project.id, state: 'active', category: 'habit', source: 'kite', content: '', evidence: [], createdAt: '', updatedAt: '', library: { title: project.displayName, folder: 'projects', scene: 'general', kind: 'project', tags: project.aliases ?? [] } } as MemoryEntry))]
  const nodes = new Map<string, MemoryGuideNode>()
  for (const entry of entries) {
    const lib = memoryLocation(entry); const parts = lib.folder.split('/')
    parts.forEach((name, index) => {
      const folder = parts.slice(0, index + 1).join('/'); let node = nodes.get(folder)
      if (!node) { node = { folder, parent: parts.slice(0, index).join('/'), name, count: 0, reviewCount: 0, scenes: [], keywords: [], purposes: [], entries: [], truncated: false, readWith: { folder } }; nodes.set(folder, node) }
      node.count++; if (memoryNeedsReview(entry)) node.reviewCount++
      node.scenes = [...new Set([...node.scenes, lib.scene])].sort().slice(0, 16)
      node.keywords = [...new Set([...node.keywords, ...(lib.tags ?? [])])].sort().slice(0, 32)
      node.purposes = [...new Set([...node.purposes, ...(lib.purpose ? [lib.purpose] : [])])].sort().slice(0, 8)
      if (index === parts.length - 1) node.entries.push({ source: observed.has(entry.id) ? 'recorded_workspaces' : entry.source, readWith: observed.has(entry.id) ? { folder: 'projects', projectId: entry.id } : { ids: [entry.id] }, id: entry.id, title: lib.title ?? '', purpose: lib.purpose ?? '', scene: lib.scene, keywords: lib.tags ?? [], kind: lib.kind, state: entry.state, libraryVersion: entry.libraryVersion ?? 0, reviewRequired: memoryNeedsReview(entry) })
    })
  }
  for (const directory of directories) {
    const parts = directory.folder.split('/')
    parts.forEach((name, index) => {
      const folder = parts.slice(0, index + 1).join('/')
      if (!nodes.has(folder)) nodes.set(folder, { folder, parent: parts.slice(0, index).join('/'), name, count: 0, reviewCount: 0, scenes: [], keywords: [], purposes: [], entries: [], truncated: false, readWith: { folder } })
    })
    const node = nodes.get(directory.folder)!
    node.name = directory.name; node.directory = directory
    parts.forEach((_, index) => {
      const ancestor = nodes.get(parts.slice(0, index + 1).join('/'))!
      ancestor.scenes = [...new Set([...ancestor.scenes, ...directory.scenes])]
      ancestor.keywords = [...new Set([...ancestor.keywords, ...directory.keywords])]
      ancestor.purposes = [...new Set([...ancestor.purposes, ...(directory.purpose ? [directory.purpose] : [])])]
    })
  }
  for (const node of nodes.values()) { node.scenes=node.scenes.sort().slice(0,16);node.keywords=node.keywords.sort().slice(0,32);node.purposes=node.purposes.sort().slice(0,8);node.entries.sort((a,b) => a.id.localeCompare(b.id)); node.truncated = node.entries.length > 30; node.entries = node.entries.slice(0, 30) }
  return [...nodes.values()].sort((a,b) => a.folder.localeCompare(b.folder))
}
