import { NotifyFailure } from './notifyFailure'
import { authIssuer, onSessionChange } from '@lumenlanai/kite-web/auth'
import { clearNotifyAuthority, ensureNotifyToken, invalidateNotifyToken, notifyAccountEpoch, notifyTransport, refreshNotifyCapabilities } from './notifyAuthority'
import { notifyList, type NativeCounts, type NativeList, type NativeNotification } from './notifyNative'

export interface NotifyLiveSink {
 snapshot(data: NativeList): void
 notification(data: NativeNotification): void
 counts(data: NativeCounts): void
 error(error: Error): void
 authorityChanged?(): void
}
function ordinal(value: unknown): bigint {
 if (typeof value !== 'string' || !/^\d{1,20}$/.test(value)) throw new NotifyFailure('notify.unavailable')
 const result = BigInt(value)
 if (result > 18446744073709551615n) throw new NotifyFailure('notify.unavailable')
 return result
}
// 每次启动先快照替换再续流；调用方在 authorityChanged 时重新选入口，不能并开旧 WS 数据源。
export function startNotifyStream(sink: NotifyLiveSink): () => void {
 const controller = new AbortController()
 const { signal } = controller
 const offAuth = onSessionChange(() => { clearNotifyAuthority(); controller.abort(); sink.authorityChanged?.() })
 let sequence = -1n
 const versions = new Map<string, bigint>()
 let cursor = ''
 let epoch = notifyAccountEpoch()
 let needsSnapshot = true
 let capabilityFailures = 0
 let attempt = 0
 const sleep = (ms: number) => new Promise<void>(resolve => {
  const timer = setTimeout(done, ms)
  function done() { clearTimeout(timer); signal.removeEventListener('abort', done); resolve() }
  signal.addEventListener('abort', done, {once: true})
  if (signal.aborted) done()
 })
 const capabilityTimer = setInterval(() => {
  void refreshNotifyCapabilities(true).then(c => {
   capabilityFailures = 0
   if (c.mode !== 'notify' || !c.enabled || !c.directEnabled || !c.rolloutEligible) { controller.abort(); sink.authorityChanged?.() }
  }).catch(error => {
   sink.error(error instanceof Error ? error : new NotifyFailure('notify.unavailable'))
   // A failed capability check may stop the stream. Rebuild it through the
   // same authority callback after repeated failures, preserving account guards.
   if (++capabilityFailures >= 3) { controller.abort(); sink.authorityChanged?.() }
  })
 }, 60_000)
 void (async () => {
  try {
   while (!signal.aborted) {
    try {
     if (await notifyTransport() !== 'notify') { sink.authorityChanged?.(); return }
     if (needsSnapshot) {
      const snapshot = await notifyList()
      if (signal.aborted) return
      epoch = notifyAccountEpoch()
      versions.clear()
      for (const n of snapshot.items) versions.set(n.id, ordinal(n.version))
      sequence = ordinal(snapshot.counts.accountSeq)
      cursor = snapshot.snapshotCursor
      if (!cursor) throw new NotifyFailure('notify.unavailable')
      sink.snapshot(snapshot)
      needsSnapshot = false
     }
     const bearer = await ensureNotifyToken()
     if (signal.aborted || epoch !== notifyAccountEpoch()) return
     const response = await fetch(`${authIssuer().baseURL.replace(/\/+$/, '')}/v1/notify/notifications/stream`, { signal, redirect: 'error', headers: { Authorization: `Bearer ${bearer}`, 'Last-Event-ID': cursor } })
     if (response.status === 410) { needsSnapshot = true; continue }
     if (!response.ok || !response.body || !response.headers.get('Content-Type')?.includes('text/event-stream')) {
      if (response.status === 401 || response.status === 403) invalidateNotifyToken()
      throw new NotifyFailure('notify.unavailable')
     }
     const reader = response.body.getReader()
     const decoder = new TextDecoder()
     let buffer = ''
     let event = ''
     let id = ''
     let data = ''
     try {
      while (!signal.aborted) {
       const chunk = await reader.read()
       if (chunk.done) break
       if (epoch !== notifyAccountEpoch()) return
       buffer += decoder.decode(chunk.value, {stream: true})
       if (buffer.length > 1_048_576) throw new NotifyFailure('notify.unavailable')
       let newline: number
       while ((newline = buffer.indexOf('\n')) >= 0) {
        const line = buffer.slice(0, newline).replace(/\r$/, '')
        buffer = buffer.slice(newline + 1)
        if (!line) {
         if (event === 'stream.reset') { needsSnapshot = true; throw new NotifyFailure('notify.cursor_expired') }
         if (data) {
          const decoded = JSON.parse(data)
          const counts: NativeCounts = event === 'notification.counts' ? decoded : decoded.counts
          if (event === 'notification.new' || event === 'notification.state') {
           const n: NativeNotification = decoded.notification
           if (!n || typeof n.id !== 'string') throw new NotifyFailure('notify.unavailable')
           const version = ordinal(n.version)
           if (version > (versions.get(n.id) ?? -1n)) { versions.set(n.id, version); sink.notification(n) }
           if (versions.size > 50000) { needsSnapshot = true; throw new NotifyFailure('notify.cursor_expired') }
          }
          if (counts && ordinal(counts.accountSeq) >= sequence) { sequence = ordinal(counts.accountSeq); sink.counts(counts) }
          if (id) cursor = id
         }
         event = ''; id = ''; data = ''
         continue
        }
        if (line.startsWith(':')) continue
        const colon = line.indexOf(':')
        if (colon < 0) continue
        const key = line.slice(0, colon)
        const value = line.slice(colon + 1).replace(/^ /, '')
        if (key === 'event') event = value
        if (key === 'id') id = value
        if (key === 'data') data += (data ? '\n' : '') + value
       }
      }
     } finally { await reader.cancel().catch(() => undefined); reader.releaseLock() }
     attempt = 0
    } catch (error) {
     if (signal.aborted) return
     sink.error(error instanceof Error ? error : new NotifyFailure('notify.unavailable'))
    }
    await sleep(Math.min(30_000, 1000 * 2 ** Math.min(attempt++, 5)))
   }
  } finally { clearInterval(capabilityTimer); offAuth() }
 })()
 return () => controller.abort()
}
