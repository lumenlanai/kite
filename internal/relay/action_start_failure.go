package relay

import (
	"context"
	"fmt"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// action_start_failure.go —— 行动的主会话「起不来」时如实说清楚（合流 · 段一 S1-2）。
//
// 此前的样子：那台电脑开不了新进程（句柄耗尽之类），daemon 刚报「已启动」就报「终态」，两帧只隔零点几秒；
// 终态比会话登记先到，relay 把它挂起等登记；行动一路显示「进行中」，十几秒后清扫才转「没人主持」，
// 中间主会话那一栏先闪成「已结束」。用户从头到尾没被告知：是哪台电脑、为什么没能启动。
//
// 现在三处各管一段：
//   1. 终态先于登记到达：登记表里有这次派发就当场标上「起不来」（FailDispatch），等就绪的一方立刻得到答复；
//   2. 起主会话时等就绪的那几秒里发现它已经结束 / 已被标起不来：这次启动如实报错（带机器与原因码），
//      不把行动转给一个已经死掉的主持；
//   3. 已经落下的失败（主会话结束码是明说「起不来」的，或起来不久就自己退出）在行动详情里带上事实，
//      界面据此写「在 <电脑> 上没能启动：<原因>」并给换电脑重试。

// sessionStartFailureCodes 是 daemon 明说「起不来」的结束码。
var sessionStartFailureCodes = map[string]bool{
	"pty_spawn_failed":             true, // 本机开不了新进程 / 没装好所选智能体
	"spawn_failed":                 true,
	"session_start_not_durable":    true, // 启动通道不可用
	"session_state_persist_failed": true,
	"upgrade_draining":             true, // 接入程序正在升级，不接新对话
}

// sessionQuickExitWindow：起来后这么久之内自己退出的，按「没能启动」算（智能体一启动就退，比如登录失效）。
const sessionQuickExitWindow = 20 * time.Second

// sessionFailedToStart 判断一个已结束的会话是不是「没能启动」，并给出结束码。
// 用户自己关掉的（killed）、云鸢对账合成的结束码、正常完成的都不算。
func sessionFailedToStart(s Session) (string, bool) {
	if s.EndedAt == nil {
		return "", false
	}
	if sessionStartFailureCodes[s.Code] {
		return s.Code, true
	}
	switch s.Code {
	case "", "exited", "exit":
		if !s.StartedAt.IsZero() && s.EndedAt.Sub(s.StartedAt) <= sessionQuickExitWindow {
			return orDefault(s.Code, "exited"), true
		}
	}
	return "", false
}

// actionStartFailure 是行动详情里带的「上一次没能启动」的事实；relay 只回码，界面按码给自己语言的话。
type actionStartFailure struct {
	MachineID string    `json:"machineId"`
	Machine   string    `json:"machine,omitempty"`
	Agent     string    `json:"agent,omitempty"`
	Code      string    `json:"code"`
	At        time.Time `json:"at"`
}

// startFailureOf：行动此刻的主会话是「没能启动」的，就把事实交出来；别的情形返回 nil。
func (a *App) startFailureOf(t AgentTask) *actionStartFailure {
	if !t.hasCodename() || t.MainSessionID == "" {
		return nil
	}
	if st := t.codenameState(); st != actionStateActive && st != actionStateUnhosted {
		return nil
	}
	s, ok := a.sessions.Get(t.MainSessionID)
	if !ok {
		return nil
	}
	code, failed := sessionFailedToStart(s)
	if !failed {
		return nil
	}
	return &actionStartFailure{MachineID: s.MachineID, Machine: a.machineNameOnly(s.MachineID), Agent: s.Agent, Code: code, At: *s.EndedAt}
}

// startExitedError：新主会话在等就绪的那几秒里就结束了（或终态已先到）。启动没有成立，行动没有换到它名下。
type startExitedError = ext.StartExitedError

// sessionStartOutcome 是等一个刚派出的会话的结果：起来了 / 起不来 / 超时还没动静。
type sessionStartOutcome struct {
	Ready      bool
	Failed     bool
	FailedCode string
}

// waitSessionStartOutcome 在 waitSessionReady 的基础上多看两件事：会话已登记却已结束；
// 会话还没登记、终态就先到了（登记表里有标记）。两种都立刻返回，不等满超时。
func (a *App) waitSessionStartOutcome(sessionID string, timeout time.Duration) sessionStartOutcome {
	var result sessionStartOutcome
	inspect := func(context.Context) bool {
		if sess, ok := a.sessions.Get(sessionID); ok {
			if sess.Running {
				result = sessionStartOutcome{Ready: true}
				return true
			}
			if sess.EndedAt != nil {
				result = sessionStartOutcome{Failed: true, FailedCode: orDefault(sess.Code, "exited")}
				return true
			}
		} else if code, failed := a.sessions.DispatchFailure(sessionID); failed {
			result = sessionStartOutcome{Failed: true, FailedCode: code}
			return true
		}
		return false
	}
	if timeout <= 0 {
		inspect(context.Background())
		return result
	}
	_ = retryConditionSB(context.Background(), "sb.session.start", timeout, 150*time.Millisecond, inspect)
	return result
}

// noteTerminalBeforeRegistration：可靠终态到了，而 relay 里还没有这个会话。
// 若是 relay 自己派发、还在等 session.started 的会话，就是「终态先于登记」：标上起不来，并让行动当场收口，
// 不等清扫。终态本身照旧在 inbox 里挂着，会话随后登记时会挂回去。
func (a *App) noteTerminalBeforeRegistration(event TerminalInboxEvent) {
	if event.Type != wire.TypeSessionDone {
		return
	}
	var done wire.SessionDone
	if event.Frame.Decode(&done) != nil {
		return
	}
	dispatch, ok := a.sessions.FailDispatch(event.SessionID, done.Code)
	if !ok || dispatch.TaskID == "" {
		return
	}
	t, found := a.taskOf(dispatch.TaskID)
	if !found {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a.reconcileCodenameTask(ctx, t)
}

// startFailureReasonText 只给运行记录用（relay 没有账号语言，界面按码另查文案）。
func startFailureReasonText(code string) string {
	switch code {
	case "pty_spawn_failed", "spawn_failed":
		return "这台电脑没能打开新的对话"
	case "session_start_not_durable", "session_state_persist_failed":
		return "这台电脑的接入程序暂时不能接新对话"
	case "upgrade_draining":
		return "这台电脑的接入程序正在升级"
	default:
		return "对话刚启动就结束了"
	}
}

func startFailureLogBody(machine, code string) string {
	if machine == "" {
		machine = "所选电脑"
	}
	return fmt.Sprintf("在 %s 上没能启动：%s", machine, startFailureReasonText(code))
}
