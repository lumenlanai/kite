import { watch } from 'vue'
import { useRouter } from 'vue-router'
import { useFleetStore } from '../stores/fleet'

// 新建会话成功之后落到新行动的对话页：/actions?task=<行动>&session=<会话>。
// 会话刚起来，所属行动随机群快照稍后才到；等一小会儿，等不到就用会话直达地址（行动页按会话找到它所属的行动）。
const WAIT_MS = 2500
// 工作空间的会话从启动到挂上所属行动要经过就绪检查和握手，常超过 2.5 秒：多等一会儿，别急着用会话直达地址。
const WORKSPACE_WAIT_MS = 20000

export function useLandOnNewSession() {
  const router = useRouter()
  const fleet = useFleetStore()

  function actionKeyOf(sessionId: string): string {
    const id = fleet.sessions.find((s) => s.id === sessionId)?.action?.id
    return id ? `task:${id}` : ''
  }

  const waitFor = (sessionId: string) => {
    const machineId = fleet.sessions.find((s) => s.id === sessionId)?.machineId
    return fleet.machines.find((m) => m.id === machineId)?.deviceKind === 'team_workspace' ? WORKSPACE_WAIT_MS : WAIT_MS
  }

  return async function land(sessionId: string): Promise<void> {
    let key = actionKeyOf(sessionId)
    if (!key) {
      key = await new Promise<string>((resolve) => {
        let stop = () => {}
        const timer = window.setTimeout(() => {
          stop()
          resolve('')
        }, waitFor(sessionId))
        stop = watch(
          () => actionKeyOf(sessionId),
          (next) => {
            if (!next) return
            window.clearTimeout(timer)
            stop()
            resolve(next)
          },
        )
      })
    }
    await router.push({ path: '/actions', query: key ? { task: key, session: sessionId } : { session: sessionId } })
  }
}
