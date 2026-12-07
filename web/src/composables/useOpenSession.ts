import { useRouter } from 'vue-router'
import { useFleetStore } from '../stores/fleet'
import { useHiddenTabsStore } from '../stores/hiddenTabs'
import { sessionPath } from '../util/sessionRoute'
import type { Session } from '../wire/view'

// 「打开终端」：切到这个会话所属行动的对话页（行动页 /actions?session=），终端只在用户要看时才打开。
export function useOpenSession() {
  const router = useRouter()
  const fleet = useFleetStore()
  const hidden = useHiddenTabsStore()
  function open(s: Session) {
    hidden.unhide(s.id)
    fleet.selectSession(s.id)
    void router?.push(sessionPath(s.id))
  }
  return function openSession(sessionId: string) {
    const s = fleet.sessions.find((x) => x.id === sessionId)
    if (s) {
      open(s)
      return
    }
    // 不在已加载的列表里（很久以前结束的会话，快照只带最近几条）：按编号补取，取到再打开。
    void fleet.resolveSession(sessionId).then((found) => { if (found) open(found) }, () => {})
  }
}
