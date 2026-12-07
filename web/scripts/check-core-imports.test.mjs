import assert from 'node:assert/strict'
import test from 'node:test'
import { coreAliasReferences } from './check-core-imports.mjs'

test('core web modules use relative imports', () => {
  const file = 'src/components/Panel.vue'
  const source = [
    "import type { Model } from '@/api/model'",
    "export { Other } from '../api/other'",
    "const panel = () => import('@/components/Other.vue')",
    "import './plugin'",
    "import { createKiteApp } from 'public-package'",
  ].join('\n')
  assert.deepEqual(coreAliasReferences(file, source), [
    'web/' + file + '::@/api/model:1:29',
    'web/' + file + '::@/components/Other.vue:3:29',
  ])
  assert.deepEqual(coreAliasReferences('scripts/panel.mjs', source), [])
})
