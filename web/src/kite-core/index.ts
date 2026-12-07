/// <reference path="../vite-env.d.ts" />

import '../lib/devEdition'

export type { AuthIssuer, AuthLinks, AuthProvider, DeviceFlow, DeviceInfo, KiteUser, Session } from './auth'
export type { KiteAppContext, KiteCap, MemoryGovernHook, MockData, MockHooks, ShareMember, ShareRosterHook, StartFailureHook, TerminalObserver, TopNavHook, TopNavItem, OperationLimit, UsageGate } from './hooks'
export type { KitePlugin, RouteRow } from './plugin'
export type { PluginHidden, SettingsTab, SurfaceRegistration, SurfaceSlot } from './surface'
export { createKiteApp, kiteRouterOf } from './createKiteApp'
export { startKite } from './start'

export const loadKiteRouter = () => import('../router/index')
export { createKiteRouter } from '../router/index'
export { registryFor } from '../router/routeRegistry'
