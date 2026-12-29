import { METHODS, type JsonRpcMessage, type Transport } from './protocol'

/**
 * 握手后宿主交来的专属端口上的传输：所有消息只经这个端口收发，窗口上不发任何数据。
 * 用 ext-apps 的 App 类写界面时，一行接入：`await app.connect(new PortTransport(await acceptHostPort()))`。
 */
export class PortTransport implements Transport {
  onclose?: () => void
  onerror?: (error: Error) => void
  onmessage?: (message: JsonRpcMessage, extra?: unknown) => void
  private closed = false

  constructor(private readonly port: MessagePort) {}

  async start(): Promise<void> {
    if (this.closed) return
    this.port.onmessage = (event: MessageEvent) => {
      if (this.closed) return
      this.onmessage?.(event.data as JsonRpcMessage)
    }
    this.port.onmessageerror = () => {
      if (!this.closed) this.onerror?.(new Error('port message error'))
    }
    this.port.start()
  }

  async send(message: JsonRpcMessage, options?: { transfer?: Transferable[] }): Promise<void> {
    if (this.closed) throw new Error('port closed')
    this.port.postMessage(message, options?.transfer ?? [])
  }

  async close(): Promise<void> {
    if (this.closed) return
    this.closed = true
    this.port.onmessage = null
    this.port.onmessageerror = null
    this.port.close()
    this.onclose?.()
  }
}

/**
 * 等宿主交端口：只认来自父窗口、方法为 kite/port、且带一个端口的第一条窗口消息，之后不再监听。
 * 要在发出 ui/initialize 之前调用，免得错过。
 */
export function acceptHostPort(win: Window = window, parent: Window = window.parent): Promise<MessagePort> {
  return new Promise((resolve) => {
    const onMessage = (event: MessageEvent) => {
      const data = event.data as JsonRpcMessage | undefined
      if (event.source !== parent || data?.method !== METHODS.port || event.ports.length !== 1) return
      win.removeEventListener('message', onMessage)
      resolve(event.ports[0])
    }
    win.addEventListener('message', onMessage)
  })
}
