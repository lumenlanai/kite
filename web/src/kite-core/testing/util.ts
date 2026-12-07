import { vi } from 'vitest'
import * as decisionApi from '../../api/decisions'
export * from '../util'
export const loadTeamBackend = () => import('../../test/teamBackend')
export type { BackendCall } from '../../test/teamBackend'
export { default as Computers } from '../../test/fixtures/creator/computers.json'
export { default as ImagePhaseFrames } from '../../test/fixtures/creator/image-phase-frames.json'
export { default as LyricTimingSetOut } from '../../test/fixtures/creator/lyric-timing-set-out.json'
export { fakeTeamBackend } from '../../test/teamBackend'

export function mockCoreRouteViews(blank: { default: { render: () => null } }) {
  vi.doMock('../../views/ActionCenterView.vue', () => blank)
  vi.doMock('../../views/DebugHubView.vue', () => blank)
}

export function mockMediaQuoteApi(mocks: Pick<typeof decisionApi, 'answerMediaQuoteDecision' | 'listInbox'>) {
  vi.spyOn(decisionApi, 'answerMediaQuoteDecision').mockImplementation(mocks.answerMediaQuoteDecision)
  vi.spyOn(decisionApi, 'listInbox').mockImplementation(mocks.listInbox)
}
