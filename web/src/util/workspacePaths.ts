// Browser-side mirror of relay cleanPortableWorkspacePath/portableWorkspaceContains.
// It exists to keep every workspace entry point on the same lexical boundary rules; relay and
// daemon remain authoritative and re-check all requests.

function cleanSegments(parts: string[]): string[] {
  const out: string[] = []
  for (const part of parts) {
    if (!part || part === '.') continue
    if (part === '..') {
      out.pop()
      continue
    }
    out.push(part)
  }
  return out
}

function cleanPortableWorkspacePath(raw: string): string | null {
  let value = raw.trim()
  if (!value || /[\0\r\n]/.test(value)) return null
  value = value.replace(/\\/g, '/')

  if (value.startsWith('//')) {
    const parts = cleanSegments(value.replace(/^\/+/, '').split('/'))
    if (parts.length < 2) return null
    return `//${parts.join('/')}`.toLowerCase()
  }
  if (/^[A-Za-z]:\//.test(value)) {
    const parts = cleanSegments(value.slice(3).split('/'))
    return `${value.slice(0, 2)}/${parts.join('/')}`.toLowerCase()
  }
  if (!value.startsWith('/')) return null
  const parts = cleanSegments(value.slice(1).split('/'))
  return `/${parts.join('/')}`
}

export function isPortableAbsoluteWorkspace(raw: string): boolean {
  return cleanPortableWorkspacePath(raw) !== null
}

export function workspaceWithinPrefixes(workspace: string, prefixes: string[]): boolean {
  if (!prefixes.length || !workspace.trim()) return true
  const candidate = cleanPortableWorkspacePath(workspace)
  if (!candidate) return false
  return prefixes.some((prefix) => {
    const root = cleanPortableWorkspacePath(prefix)
    if (!root) return false
    return candidate === root || candidate.startsWith(`${root.replace(/\/$/, '')}/`)
  })
}
