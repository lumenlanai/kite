import { mount } from '@vue/test-utils'
import { mockReadiness, type MockReadinessScene } from '../../api/mockReadiness'
import ReadinessPanel from './ReadinessPanel.vue'

export const mountPanel = (scene: MockReadinessScene | null, extra: Record<string, unknown> = {}) =>
  mount(ReadinessPanel, { props: { readiness: scene ? mockReadiness('m1', 'deepseek', scene) : null, checking: false, ...extra } })
export const rows = (w: ReturnType<typeof mountPanel>) => w.findAll('[data-testid="nwc-readiness-gap"]')
