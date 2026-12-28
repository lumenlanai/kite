import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { expect, it } from 'vitest'
import delivery from '../../../apps/delivery/plugin/plugin.json'
import ops from '../../../apps/ops/plugin/plugin.json'
import release from '../../../apps/release/plugin/plugin.json'

interface Manifest {
  name: string
  version: string
  description?: string
  extensions: Record<string, { displayName?: { zh?: string; en?: string }; description?: { zh?: string; en?: string } }>
}

it('内置应用的清单都有中英显示名和说明，中文界面不混英文说明', () => {
  const manifests: Record<string, Manifest> = { ops, release, delivery }
  for (const [name, manifest] of Object.entries(manifests)) {
    const ext = manifest.extensions['com.lumenlan.kite']
    expect(manifest.name, name).toBe(name)
    expect(manifest.description?.trim(), name).not.toBe('')
    expect(ext.displayName?.zh?.trim(), name).not.toBe('')
    expect(ext.displayName?.en?.trim(), name).not.toBe('')
    expect(ext.description?.zh?.trim(), name).toMatch(/[一-鿿]/)
    expect(ext.description?.zh?.trim(), name).not.toMatch(/[A-Za-z]{4,}/)
    expect(ext.description?.en?.trim(), name).not.toBe('')
    expect(ext.description?.en?.trim(), name).not.toMatch(/[一-鿿]/)
  }
  for (const name of ['delivery', 'ops', 'release']) {
    const root = readFileSync(resolve(__dirname, '../../../apps', name, 'index.html'), 'utf8').match(/<html\b[^>]*>/)?.[0] ?? ''
    expect(root, name).toMatch(/\bdata-kite-ui="[^"]+"/)
  }
})
