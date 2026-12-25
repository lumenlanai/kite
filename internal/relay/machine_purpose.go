package relay

import (
	"errors"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// machine_purpose.go —— 设备用途标签（· C12）。
//
// 用途是账号级的标签：一台电脑可以有多个（开发机、偶尔兼做 CI 机……），用户可以自建。预置三条
// （开发机 / 环境机 / 生产机）不能删、不能改名，只能开关「不派活」。任一用途打开了「不派活」，
// 这台电脑就不用来开新会话 / 派活；没有任何用途的电脑照常可派活。远程命令（run_remote_shell 等）、
// 调试页、文件通道都不看用途。

const (
	purposePresetDev  = "dev"
	purposePresetEnv  = "env"
	purposePresetProd = "prod"
)

// purposeNameMaxRunes 是用途名的长度上限（按字符）。
const purposeNameMaxRunes = 32

// MachinePurpose 是一条用途。Preset 非空即预置（dev / env / prod）。
type MachinePurpose = ext.MachinePurpose

// presetPurposes 是每个账号懒建的三条预置：开发机放行，环境机、生产机默认不派活。
var presetPurposes = []struct {
	Preset     string
	Name       string
	NoDispatch bool
}{
	{purposePresetDev, "开发机", false},
	{purposePresetEnv, "环境机", true},
	{purposePresetProd, "生产机", true},
}

// 用途操作的错误码（HTTP 与 MCP 共用，界面按码查文案）。
var (
	errPurposeNotFound     = errors.New("purpose_not_found")
	errPurposePresetLocked = errors.New("purpose_preset_locked")
	errPurposeNameTaken    = errors.New("purpose_name_taken")
	errPurposeInvalidName  = errors.New("invalid_name")
	errPurposePreviewStale = errors.New("preview_stale")
)

// machinePurposeStartDenied 是对设了「不派活」的电脑起会话 / 派活时的拒绝码（session.error、工具错误码共用）。
// 码的取值沿用旧名：网页、守护进程和已落库的等待原因都按它认，改了值界面就会漏出裸码。
const machinePurposeStartDenied = "machine_kind_not_dispatchable"

// machinePurposeUnavailable 是「暂时确认不了这台电脑的用途」的拒绝码：和被设了不派活是两回事，
// 用户的处置也不同（稍后再试，而不是去改用途）。
const machinePurposeUnavailable = "machine_kind_unavailable"

// 筛选里的两个保留字：all = 不筛（含不派活的），none = 没指定用途的电脑。用途不能取这两个名字。
const (
	purposeFilterAll  = "all"
	purposeFilterNone = "none"
)

// normalizePurposeName 规整用户给的用途名：去首尾空白、内部连续空白折成一个空格；
// 空名、过长、含控制字符或保留字一律无效。key 是判重用的小写形态。
func normalizePurposeName(raw string) (name, key string, err error) {
	name = strings.Join(strings.Fields(raw), " ")
	if name == "" || utf8.RuneCountInString(name) > purposeNameMaxRunes {
		return "", "", errPurposeInvalidName
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", "", errPurposeInvalidName
		}
	}
	key = strings.ToLower(name)
	if key == purposeFilterAll || key == purposeFilterNone {
		return "", "", errPurposeInvalidName
	}
	return name, key, nil
}

// purposesDispatchable 报告一组用途是否允许在这台电脑上派活：没有任何一条打开了「不派活」。
func purposesDispatchable(ps []MachinePurpose) bool {
	return firstNoDispatch(ps) == nil
}

func firstNoDispatch(ps []MachinePurpose) *MachinePurpose {
	for i := range ps {
		if ps[i].NoDispatch {
			return &ps[i]
		}
	}
	return nil
}

// sortPurposes 把用途排成稳定顺序：预置在前（开发机、环境机、生产机），自建的按名字。
func sortPurposes(ps []MachinePurpose) {
	rank := func(p MachinePurpose) int {
		for i, pre := range presetPurposes {
			if pre.Preset == p.Preset {
				return i
			}
		}
		return len(presetPurposes)
	}
	sort.SliceStable(ps, func(i, j int) bool {
		ri, rj := rank(ps[i]), rank(ps[j])
		if ri != rj {
			return ri < rj
		}
		return ps[i].Name < ps[j].Name
	})
}

// machinePurposeDeniedMessage 是拒绝起会话时说给用户 / 智能体的话：说清是哪个用途、为什么、怎么办。
func machinePurposeDeniedMessage(machineName, purposeName string) string {
	return "「" + machineName + "」的用途「" + purposeName + "」设了不派活，不用来开新会话或派活。请换一台电脑；" +
		"确需在这台电脑上开，先到「设备」页去掉该用途的「不派活」。远程命令不受影响。"
}

// machinePurposeUnavailableMessage 是读不到电脑用途时说的话：说清是暂时的、该怎么办，不暴露内部原因。
func machinePurposeUnavailableMessage(name string) string {
	return "暂时确认不了「" + name + "」的用途，先不在它上面开新会话或派活，请稍后再试。远程命令不受影响。"
}

// purposeFilter 是 list_machines / list_action_options 的 purpose 筛选：
// 空 = 默认口径（只列能派活的）；其中任一项 all = 不筛；none = 没指定用途；其余按用途名（不分大小写）或 id 匹配，任一匹配即列出。
type purposeFilter []string

func (f purposeFilter) matches(ps []MachinePurpose, dispatchable bool) bool {
	if len(f) == 0 {
		return dispatchable
	}
	for _, want := range f {
		w := strings.ToLower(strings.TrimSpace(want))
		switch w {
		case "":
			continue
		case purposeFilterAll:
			return true
		case purposeFilterNone:
			if len(ps) == 0 {
				return true
			}
		default:
			for _, p := range ps {
				if p.ID == strings.TrimSpace(want) || strings.ToLower(p.Name) == w {
					return true
				}
			}
		}
	}
	return false
}

// validPurposeFilter 校验筛选取值的个数与长度。
func validPurposeFilter(f []string) bool {
	if len(f) > 20 {
		return false
	}
	for _, s := range f {
		if len(s) > 128 {
			return false
		}
	}
	return true
}

// machinePurposesOf 读一台电脑当前的用途（权威取值）：读不到返回 err，调用方必须当「用途未知」处理，
// 不能当成没有用途放行。归属不明的电脑（没有接入凭证）没有用途。
func (a *App) machinePurposesOf(machineID string) ([]MachinePurpose, error) {
	owner, found, err := lookupMachineOwner(a.authn, machineID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	return a.purposes.machinePurposes(owner, machineID)
}

// machinePurposeGate 是起会话闸的用途判定：能起返回 ("", "")，否则返回拒绝码与说明。
//   - 读成功且没有「不派活」的用途：放行；
//   - 读不到（库不可用、归属查不到）：拒绝（fail closed），不能把「没读到」当成「没有设限」。
func (a *App) machinePurposeGate(machineID string) (code, message string) {
	if a == nil || a.purposes == nil || machineID == "" {
		return "", ""
	}
	name := machineID
	if m, ok := a.registry.Get(machineID); ok {
		name = machineName(m)
	}
	ps, err := a.machinePurposesOf(machineID)
	if err != nil {
		return machinePurposeUnavailable, machinePurposeUnavailableMessage(name)
	}
	if p := firstNoDispatch(ps); p != nil {
		return machinePurposeStartDenied, machinePurposeDeniedMessage(name, p.Name)
	}
	return "", ""
}

// admissionLockHook 是测试接缝：新进程的最终准入「即将取 machine lifecycle 锁」的那一刻（取锁之前）。
// 生产为空。交错用例靠它得到确定性的同步信号——请求已经走过前面所有的早闸、正要进最终准入——
// 而不是用固定睡眠去猜它走到了哪一步。
var admissionLockHook func(machineID string)

// lockMachineForAdmission 取 machine lifecycle 锁，用于「用途复核 + 下发」这一步（与改用途同一把锁）。
func (a *App) lockMachineForAdmission(machineID string) func() {
	if hook := admissionLockHook; hook != nil {
		hook(machineID)
	}
	return a.lockMachineLifecycle(machineID)
}

// sendHeadlessFrame 把无头调用的帧发给目标机。最终的用途复核与下发在同一把 machine lifecycle 锁里：
// 改用途（machine_purpose_api）持同一把锁，所以过闸之后、下发之前用途被收紧的交错不可能发生。
// 锁只围住「复核 + 入队」，不围住等回复。
// 返回值是收下这一帧的连接代号。
func (a *App) sendHeadlessFrame(owner, machineID string, frame wire.Frame) (uint64, error) {
	unlock := a.lockMachineForAdmission(machineID)
	defer unlock()
	if code, _ := a.denyMachinePurpose(owner, machineID); code != "" {
		if code == machinePurposeUnavailable {
			return 0, errHeadlessLeadUnavailable // 暂时确认不了用途：按目标暂不可用处理，稍后会重试
		}
		return 0, errHeadlessLeadMachinePurpose
	}
	return a.hub.SendToDaemonCheckedGen(machineID, frame)
}

// targetMissingError 是「固定目标不在候选清单里」的拒绝：先看是不是因为这台电脑设了不派活
// （候选清单会把它整台跳过）——是就如实说用途，不是才说「不在授权集」。两种处置完全不同，
// 说成没授权会把人引去查授权。
func (a *App) targetMissingError(machineID string) error {
	if code, msg := a.machinePurposeGate(machineID); code != "" {
		// 用途读不到（暂时）也如实说，别说成没有授权：处置是稍后再试，而不是去查授权。
		return actionError(code, msg)
	}
	return actionError("target_denied", "固定目标不在最新调度策略授权集")
}

// isMachinePurposeCode 报告 code 是不是设备用途闸给的拒绝码。
func isMachinePurposeCode(code string) bool {
	return code == machinePurposeStartDenied || code == machinePurposeUnavailable
}

// isMachinePurposeError 报告 err 是不是设备用途闸的拒绝（带码的 hintedError，或只有码的错误）。
func isMachinePurposeError(err error) bool {
	if err == nil {
		return false
	}
	var he hintedError
	if errors.As(err, &he) && isMachinePurposeCode(he.code) {
		return true
	}
	return isMachinePurposeCode(err.Error())
}

// evaluateAgentSessionStart 是「起智能体会话 / 派一路」的统一准入：先看设备用途，再走原有的操作门禁。
// 用途不放行时不再往下查账号策略——拒绝的原因是这台电脑本身，跟额度无关，话要说对。
//
// 用户直接开的 shell 终端不走这里（它和远程命令一样，不受用途限制）；网页起智能体会话的入口
// 在 handleWebCommand 里单独调 machinePurposeGate，因为它还要回 session.error。
func (a *App) evaluateAgentSessionStart(actor, machineID string) (bool, string, string) {
	if code, msg := a.denyMachinePurpose(actor, machineID); code != "" {
		return false, code, msg
	}
	return a.evaluateGate(ext.GateSessionStart, actor, machineID)
}

// denyMachinePurpose 是 machinePurposeGate 加一条审计：所有「在这台电脑上起智能体」的入口拒绝时共用，
// 审计口径一致（detail 记录拒绝码）。放行返回 ("", "")，不写审计。
func (a *App) denyMachinePurpose(actor, machineID string) (code, message string) {
	code, message = a.machinePurposeGate(machineID)
	if code != "" {
		a.audit.Log(AuditEntry{Kind: a.gateAuditText().DeniedKind, MachineID: machineID, Actor: actor, Detail: "denied: " + code})
	}
	return code, message
}

// purposeNames 把一组用途的名字串起来，用在审计与说明里。
func purposeNames(ps []MachinePurpose) string {
	names := make([]string, 0, len(ps))
	for _, p := range ps {
		names = append(names, p.Name)
	}
	return strings.Join(names, "、")
}

func purposeBoolPtr(v bool) *bool { return &v }

// machinePurposeView 是一台电脑的用途投影（机群快照、工具返回共用）：用途、能否派活、读不读得到。
// 读不到时 purposes 为空、dispatchable=false、unknown=true（fail closed）。
func (a *App) machinePurposeView(machineID string) (purposes []MachinePurpose, dispatchable, unknown bool) {
	ps, err := a.machinePurposesOf(machineID)
	if err != nil {
		return []MachinePurpose{}, false, true
	}
	if ps == nil {
		ps = []MachinePurpose{}
	}
	return ps, purposesDispatchable(ps), false
}

// remoteMachinePurposes 是 daemon 机群列表里一台电脑的用途投影；读不到时不下发（daemon 少写一项，不影响派活判定，
// 能不能派活由 relay 在派发时判定）。
func (a *App) remoteMachinePurposes(machineID string) ([]wire.RemoteMachinePurpose, *bool) {
	ps, dispatchable, unknown := a.machinePurposeView(machineID)
	if unknown {
		return nil, nil
	}
	out := make([]wire.RemoteMachinePurpose, 0, len(ps))
	for _, p := range ps {
		out = append(out, wire.RemoteMachinePurpose{Name: p.Name, NoDispatch: p.NoDispatch})
	}
	return out, purposeBoolPtr(dispatchable)
}
