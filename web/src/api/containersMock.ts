// P2 contract fixtures; imported only by development mocks.
import type { ContainerFeatures, ContainerState, DecisionApproval } from '../wire/events'

export const mockContainerFeatures: ContainerFeatures = {
  cloudServers: true, dshContainers: true, containerPlatform: true, containerPower: true,
  platformModelFiling: null,
  containerPrice: { pointsPerBlock: 2, blockMinutes: 30, priceVersion: 1 },
  containerAgents: [
    { agent: 'deepseek-harness', sessionAgent: 'deepseek', channels: ['platform', 'byok'], hostedRun: true },
    { agent: 'opencode', sessionAgent: 'opencode', persistsAgentAccounts: true, channels: ['byok'], hostedRun: false },
  ],
}

export const mockContainerFeatureScenarios = {
  default: mockContainerFeatures,
  platformOff: { ...mockContainerFeatures, containerPlatform: false },
  containersOff: { ...mockContainerFeatures, dshContainers: false },
  priceChanged: { ...mockContainerFeatures, containerPrice: { pointsPerBlock: 3, blockMinutes: 30, priceVersion: 2 } },
  filing: { ...mockContainerFeatures, platformModelFiling: { model: 'DeepSeek', filingNo: 'mock-filing' } },
  powerOff: { ...mockContainerFeatures, containerPower: false },
} satisfies Record<string, ContainerFeatures>

export const mockContainerStates: ContainerState[] = [
  'starting', 'running', 'idle', 'saving', 'stopped', 'start_failed',
  'out_of_stock', 'usage_limited', 'archived', 'released',
].map((state, i) => ({
  containerId: `dc_mock_${i}`, name: `Container ${i}`, agent: 'deepseek-harness',
  channel: 'platform', purpose: 'interactive', state, blocksCharged: ['running', 'idle', 'saving', 'stopped', 'archived'].includes(state) ? 1 : 0,
  ...(state === 'idle' ? { idleDeadline: 1893459600000 } : {}),
  ...(state === 'archived' ? { archiveDeadline: 1896048000000 } : {}),
  ...(state === 'stopped' ? { savedAt: 1893456000000, savedBytes: 1024 } : {}),
}))

export const mockContainerChannelScenarios = [
  { agent: 'deepseek-harness', channel: 'platform', allowed: true },
  { agent: 'deepseek-harness', channel: 'byok', allowed: true },
  { agent: 'opencode', channel: 'platform', allowed: false, code: 'container_channel_unsupported' },
  { agent: 'opencode', channel: 'byok', allowed: true },
] as const

export const mockContainerStartApproval: DecisionApproval = {
  kind: 'start_member', actionId: 'tk_mock', actionTitle: 'Container task',
  containerName: 'DSH 1', agent: 'deepseek', running: 0, max: 2,
}
