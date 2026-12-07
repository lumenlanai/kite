import { vi } from 'vitest'
import * as uiPrefs from '../../api/uiPrefs'
import * as modeTransition from '../../util/modeTransition'

export * from '../composables'
export { openUiModeGate } from '../../composables/uiModeGate.fixture'
export { puts } from '../../composables/uiModeGate.fixture'

// Some callers only need a few fields from the relay response.
export function mockUiPrefs(mocks: {
  getUiPrefs?: () => Promise<Partial<uiPrefs.UiPrefsView>>
  setUiPrefs?: (change: uiPrefs.UiPrefsChange) => Promise<Partial<uiPrefs.UiPrefsView>>
}) {
  if (mocks.getUiPrefs) vi.spyOn(uiPrefs, 'getUiPrefs').mockImplementation(mocks.getUiPrefs as typeof uiPrefs.getUiPrefs)
  if (mocks.setUiPrefs) vi.spyOn(uiPrefs, 'setUiPrefs').mockImplementation(mocks.setUiPrefs as typeof uiPrefs.setUiPrefs)
}

export function mockModeTransition(mocks: Partial<typeof modeTransition>) {
  if (mocks.beginModeTransition) vi.spyOn(modeTransition, 'beginModeTransition').mockImplementation(mocks.beginModeTransition)
  if (mocks.finishModeTransition) vi.spyOn(modeTransition, 'finishModeTransition').mockImplementation(mocks.finishModeTransition)
  if (mocks.markCreateReady) vi.spyOn(modeTransition, 'markCreateReady').mockImplementation(mocks.markCreateReady)
  if (mocks.whenCrModeAllowed) vi.spyOn(modeTransition, 'whenCrModeAllowed').mockImplementation(mocks.whenCrModeAllowed)
}
