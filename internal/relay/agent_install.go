package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/lib/agents"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 「请求安装」：用户（或代他办事的智能体）让云鸢在一台自己的电脑上把某家智能体装好。
//
// 安装表（deployments/agents）里的每一家都有这个动作；表里没有的家原样走「去那台电脑上自己装」。
// 网页按钮与智能体工具走同一个内部函数 requestAgentInstall：owner 校验、能力协商、幂等与审计只有一份。
//
// 安装本身可撤销（装错了或不想要，下次重新安装即可），不影响正在跑的对话，所以不像「现在更新」那样需要
// 打断确认；但它会在那台电脑上下载几百 MB 并占用磁盘，所以智能体路径仍然先预览、用户同意后凭确认票执行。

const wbInstallAgent = sessiontools.InstallAgent

// 请求结局的码。界面与智能体都按码说话，服务端不回文案。
const (
	installRequested          = "requested"            // 已下发
	installAlready            = "already_installed"    // 已经装好，没有下发
	installInProgress         = "already_installing"   // 正在装，没有再起第二份
	installCodeOffline        = "machine_offline"      // 电脑不在线
	installCodeOld            = "daemon_upgrade"       // 这台电脑的接入程序不会装这一家（或还不认 v2 帧）
	installCodeNotInstallable = "not_installable"      // 安装表里没有这一家
	installCodePlatform       = "platform_unsupported" // 这台电脑的系统在表里没有条目
	installCodeNotOwner       = "not_owner"
	installCodePreviewStale   = "preview_stale" // 确认时版本或预算已和预览不同：要重新预览、再问用户
)

// agentInstallResult 是一次「请求安装」的结局。Code 为空表示参数 / 归属问题，由 HTTP 状态码表达。
type agentInstallResult = ext.AgentInstallResult

func (a *App) machineOS(machineID string) string {
	m, ok := a.registry.Get(machineID)
	if !ok {
		return ""
	}
	return m.OS
}

// installableVendor 报告这个厂商串是否在安装表里（入参可以是实例名 / 别名）。
func installableVendor(name string) bool {
	_, ok := installableVendorOf(name)
	return ok
}

// installableVendorOf 把用户给的名字（实例名 / 厂商串 / 别名 / 展示名）解析成安装表里的厂商串。
func installableVendorOf(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false
	}
	if lock, ok := agents.Lookup(wire.VendorOf(strings.ToLower(name))); ok {
		return lock.Vendor, true
	}
	list, err := agents.Catalog()
	if err != nil {
		return "", false
	}
	for _, lock := range list {
		if strings.EqualFold(lock.Display, name) {
			return lock.Vendor, true
		}
	}
	return "", false
}

// vendorPlatformInstallable 判断这台电脑的系统在不在这一家的平台表里。
// OS 为空（旧 daemon 没报）时不做判断：让 daemon 自己回 platform_unsupported，
// 不拿「不知道」当「不支持」。
func vendorPlatformInstallable(vendor, goos string) bool {
	if goos == "" {
		return true
	}
	lock, ok := agents.Lookup(vendor)
	if !ok {
		return false
	}
	if lock.KindName() == agents.KindNPMTree {
		return true // 依赖树与平台无关
	}
	for _, platform := range lock.Platforms() {
		if strings.HasPrefix(platform, goos+"-") {
			return true
		}
	}
	return false
}

// agentInstallInflightTTL 是「请求已下发、daemon 还没来得及回报」这段空窗最长认多久。
// daemon 收到请求后很快就会报「正在安装」，空窗只有一两秒；留 3 分钟是为了容忍它刚好在重连。
const agentInstallInflightTTL = 3 * time.Minute

func agentInstallKey(machineID, vendor string) string { return machineID + "\x00" + vendor }

// agentInstallInflight 报告这台电脑上这一家是否有一个刚下发、还没被 daemon 回报接住的安装请求。
func (a *App) agentInstallInflight(machineID, vendor string) bool {
	v, ok := a.agentInstallPending.Load(agentInstallKey(machineID, vendor))
	if !ok {
		return false
	}
	if time.Since(v.(time.Time)) > agentInstallInflightTTL {
		if a.agentInstallPending.CompareAndDelete(agentInstallKey(machineID, vendor), v) {
			go a.broadcastFleet()
		}
		return false
	}
	return true
}

// The timestamp is a request generation: an old timer cannot expire a newer request.
func (a *App) expireAgentInstallRequest(key string, requestedAt time.Time) {
	if a.agentInstallPending.CompareAndDelete(key, requestedAt) {
		a.broadcastFleet()
	}
}

// noteAgentInstallReport 在收到 daemon 的能力集上报时调用：只要上报里这一家已经有了安装结局
// （正在装 / 装失败 / 已装好），空窗就结束了，之后以上报为准。别的原因触发的上报（比如重探）不算。
func (a *App) noteAgentInstallReport(machineID string, reported []AgentInfo) {
	previousFacts := map[string]AgentInfo{}
	previous := map[string]string{}
	if machine, ok := a.registry.Get(machineID); ok {
		for _, ag := range machine.ReportedAgents {
			previous[ag.Vendor] = ag.InstallState
			previousFacts[ag.Vendor] = ag
		}
	}
	for _, ag := range reported {
		if !installableVendor(ag.Vendor) {
			continue
		}
		if installReportAnswers(previousFacts[ag.Vendor], ag) {
			a.agentInstallPending.Delete(agentInstallKey(machineID, ag.Vendor))
		}
		if previous[ag.Vendor] != ag.InstallState {
			if owner, owned, err := lookupMachineOwner(a.authn, machineID); err == nil && owned {
				detail := map[string]any{"machineId": machineID, "agent": ag.Vendor, "state": ag.InstallState}
				if ag.InstallReason != "" {
					detail["reason"] = ag.InstallReason
				}
				a.emitLoopEvent(owner, sessiontools.EventAgentInstall, nil, "", "", detail, "")
			}
		}
	}
}

// installReportAnswers 报告这次上报是否接住了刚下发的安装请求（空窗由此结束）。
//
// 新 daemon 有 InstallState：只有「正在装 / 修 / 升级」或安装事实真的变了（状态、原因、退避时间、
// 待下载计划）才算接住。升级、改用云鸢维护的版本、失败重试这几种请求下发之前，这一家本来就
// Installed=true 或已有状态，中间夹着的一次无关重探不能把空窗提前结束——否则读模型会回到旧状态、
// 第二个请求再下发一帧。计划归零也说明补丁已装成（可能没来得及先报 updating）。
// 旧 daemon 没有 InstallState，沿用原判断（有安装进度或已装好）。
func installReportAnswers(before, now AgentInfo) bool {
	if now.InstallState == "" {
		return now.Install != "" || now.Installed
	}
	switch now.InstallState {
	case wire.AgentInstallStatePreparing, wire.AgentInstallStateRepairing, wire.AgentInstallStateUpdating:
		return true
	}
	samePlan := before.InstallPlan == nil && now.InstallPlan == nil ||
		before.InstallPlan != nil && now.InstallPlan != nil && *before.InstallPlan == *now.InstallPlan
	return now.InstallState != before.InstallState || now.InstallReason != before.InstallReason || now.InstallRetryAt != before.InstallRetryAt || !samePlan
}

// readModelsAfterInstall 在云鸢自管的智能体由「未装 / 安装中」变为「已装」时，替这台机器读一次可选模型。
//
// 为什么在 relay：可选模型只有网页点「重新读取」或工具 refresh_model_options 才会读，而读它要带 relay 下发的
// 密钥方案；一台全新的电脑装好后没有人去点，就会一直停在「正在读取可选模型」。
// 做法：与网页、MCP 走同一个 refreshAgentRunOptions（守门、审计、参数矩阵缓存只此一份），以系统身份调用一次。
//   - 已有可用的参数矩阵缓存：不请求；
//   - 同一台机器 × 智能体 × 上报版本只请求一次，重复上报同一次转变不重复；
//   - 失败按现有稳定码记审计，不重试：下一次转变或用户点「重新读取」再来。
func (a *App) readModelsAfterInstall(machineID string, reported []AgentInfo) {
	was := map[string]bool{}
	if machine, ok := a.registry.Get(machineID); ok {
		for _, ag := range machine.ReportedAgents {
			was[ag.Vendor] = ag.Installed
		}
	}
	for _, ag := range reported {
		if a.readinessOwnsModelRefresh(ag.Vendor) {
			continue
		}
		if !installableVendor(ag.Vendor) || !ag.Installed || was[ag.Vendor] {
			continue
		}
		if a.hasUsableRunOptions(machineID, ag.Name) {
			continue
		}
		key := agentRunOptionsKey(machineID, ag.Name)
		if prev, loaded := a.autoRunOptionsSeen.Swap(key, ag.Version); loaded && prev == ag.Version {
			continue
		}
		go a.autoReadRunOptions(machineID, ag.Name)
	}
}

func (a *App) hasUsableRunOptions(machineID, agent string) bool {
	if a.agentOptions == nil {
		return false
	}
	cached, err := a.agentOptions.ListAgentRunOptions(context.Background(), []string{machineID})
	if err != nil {
		return false
	}
	snapshot, found := cached[agentRunOptionsKey(machineID, agent)]
	return found && snapshot.usable()
}

func (a *App) autoReadRunOptions(machineID, agent string) {
	ctx, cancel := context.WithTimeout(context.Background(), agentRunOptionsWait+5*time.Second)
	defer cancel()
	response, code, _ := a.refreshAgentRunOptions(ctx, machineID, agent, "system")
	if code == "" && response.Status == wire.AgentRunOptionsOK {
		return
	}
	if code == "" {
		code = sanitizeReasonCode(response.Code)
	}
	a.log.Warn("relay: 装好后自动读取可选模型没有成功", zap.String("machine", machineID), zap.String("agent", agent), zap.String("code", code))
	a.audit.Log(AuditEntry{Kind: AuditAgentsRescan, MachineID: machineID, Actor: "system", Target: agent, Result: "error", Detail: code})
}

// buildSupportedAgents adds relay's short request window to the outbound view only.
// Daemon facts, including installState and dispatch eligibility, stay unchanged.
// Both the web snapshot and MCP settings use this projection.
func (a *App) buildSupportedAgents(r *snapshotReads, machineID string, reported []AgentInfo, runtimeV1 bool) []SupportedAgentView {
	if r == nil {
		r = a.newSnapshotReads()
	}
	agents := buildSupportedAgents(reported, runtimeV1)
	infoByName := make(map[string]AgentInfo, len(reported))
	for _, info := range reported {
		infoByName[info.Name] = info
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ctx = withSnapshotReads(ctx, r)
	for i := range agents {
		ag := &agents[i]
		if info, ok := infoByName[ag.Name]; ok {
			ag.applyModelCatalog(a.modelCatalogOf(ctx, machineID, info))
		}
		oneShot := a.vendorOneShotOn(machineID, ag.Vendor)
		ag.OneShot = &oneShot
		if ag.SelfInstall && installableVendor(ag.Vendor) && a.agentInstallInflight(machineID, ag.Vendor) {
			ag.Install = wire.AgentInstallRequested
		}
	}
	return agents
}

// agentInstallFacts 读 daemon 上报的这一家的安装事实；第二个返回值 = 这台电脑报过这一家。
func (a *App) agentInstallFacts(machineID, vendor string) (AgentInfo, bool) {
	m, ok := a.registry.Get(machineID)
	if !ok {
		return AgentInfo{}, false
	}
	for _, ag := range m.ReportedAgents {
		if ag.Vendor == vendor {
			return ag, true
		}
	}
	return AgentInfo{}, false
}

// agentInstallBusy 报告这一家是否正在装 / 修 / 升级（daemon 事实；旧 install.v1 daemon 再叠加请求空窗）。
func (a *App) agentInstallBusy(machineID, vendor string, facts AgentInfo, reported bool) bool {
	pendingLegacy := !a.hub.DaemonSupportsAgentRuntime(machineID) && a.agentInstallInflight(machineID, vendor)
	if !reported {
		return pendingLegacy
	}
	if facts.InstallState != "" {
		return pendingLegacy || facts.InstallState == wire.AgentInstallStatePreparing || facts.InstallState == wire.AgentInstallStateRepairing || facts.InstallState == wire.AgentInstallStateUpdating
	}
	return pendingLegacy || facts.Install == wire.AgentInstalling
}

// agentInstallTarget 是一次安装要装成的版本与预算。预览把它冻结进确认票，确认时按同一口径重算、不一致就要求重新预览。
//
// 版本取 daemon 上报的 InstallVersion（这台电脑上的接入程序真正会装的那一版）；只有旧 daemon 没报时才用
// relay 编译进的锁定版本——relay 与 daemon 滚动升级时两者可能不同，按 relay 的发过去必然 lock_mismatch。
// 下载量对 npm_tree 是未知的（由 npm 按平台挑依赖决定），未知就标 Known=false，绝不写成 0。
type agentInstallTarget = ext.AgentInstallTarget

func agentInstallTargetOf(vendor string, facts AgentInfo) agentInstallTarget {
	lock, _ := agents.Lookup(vendor)
	t := agentInstallTarget{Version: facts.InstallVersion}
	if t.Version == "" {
		t.Version = lock.Version
	}
	if p := facts.InstallPlan; p != nil {
		if lock.KindName() != agents.KindNPMTree && p.DownloadBytes > 0 {
			t.DownloadBytes, t.DownloadBytesKnown = p.DownloadBytes, true
		}
		if p.DiskBytes > 0 {
			t.DiskBytes, t.DiskBytesKnown = p.DiskBytes, true
		}
	}
	return t
}

// agentInstallSatisfied 报告「已经是要的那一份」：现在用的确实是云鸢装的那份，且已装版本不低于目标版本。
// 用户自己装的那份在不在、版本多新都不算——那时的请求是「改用云鸢维护的版本」，要正常下发。
func agentInstallSatisfied(vendor string, facts AgentInfo, target string) bool {
	if !agentRuntimeUsable(facts) || installSourceOf(facts, vendor == agents.SelfVendor) != wire.AgentInstallSourceManaged {
		return false
	}
	lock, _ := agents.Lookup(vendor)
	if installPatchPending(lock, facts) {
		return false
	}
	if behind, known := agentVersionBehind(lock, facts.Version, target); known {
		return !behind
	}
	// 版本解析不出来时只信 ready：daemon 装好锁定那一版才报 ready，updateFailed 说明还停在旧版。
	return facts.InstallState == wire.AgentInstallStateReady
}

// requestAgentInstall 是「请求安装」的唯一入口。重复请求是幂等的：已经是要的那一份回 already_installed，
// 正在装回 already_installing，已下发还没被接住回 requested，都不再下发——同一台电脑上不会因为连点或
// 智能体重试而起第二份安装。旧的受管版本需要升级、或从用户自己装的那份改用云鸢维护的版本时正常下发。
//
// want 是确认票冻结的目标（版本与预算）；网页按钮没有预览，传 nil。与当前不一致回 preview_stale，不下发。
func (a *App) requestAgentInstall(ctx context.Context, actor, machineID, agent string, origin auditOrigin, want *agentInstallTarget) agentInstallResult {
	vendor, ok := installableVendorOf(agent)
	if !ok {
		return agentInstallResult{HTTP: http.StatusBadRequest, Err: installCodeNotInstallable, Status: installCodeNotInstallable}
	}
	if code, _ := a.checkMachineOwner(machineID, actor); code != 0 {
		if code == http.StatusForbidden {
			return agentInstallResult{HTTP: code, Err: installCodeNotOwner, Status: installCodeNotOwner}
		}
		return agentInstallResult{HTTP: code, Err: "request_unavailable", Status: "request_unavailable"}
	}
	// 同一台电脑上的并发请求串行化：读状态与下发之间不让第二个请求插进来。
	unlock := a.lockMachineLifecycle(machineID)
	defer unlock()

	// 离线优先于请求空窗、已装与安装态。
	if !a.hub.DaemonOnline(machineID) {
		return agentInstallResult{HTTP: http.StatusConflict, Err: installCodeOffline, Status: installCodeOffline}
	}
	facts, reported := a.agentInstallFacts(machineID, vendor)
	target := agentInstallTargetOf(vendor, facts)
	if want != nil && *want != target {
		// 用户同意的是预览里那一版、那个大小；这之后 daemon 换了版本或预算，就要重新问一次。
		return agentInstallResult{HTTP: http.StatusConflict, Err: installCodePreviewStale, Status: installCodePreviewStale}
	}
	runtime := a.hub.DaemonSupportsAgentRuntime(machineID)
	retry := runtime && (facts.InstallState == wire.AgentInstallStateFailed || facts.InstallState == wire.AgentInstallStateUpdateFailed)
	satisfied := false
	if runtime {
		satisfied = agentInstallSatisfied(vendor, facts, target.Version)
	} else if vendor == agents.SelfVendor {
		// 旧 daemon（install.v1）没有安装状态与来源，只能装 DSH：沿用「能用就算装好」。
		satisfied = agentRuntimeUsable(facts)
	}
	switch {
	case a.agentInstallBusy(machineID, vendor, facts, reported):
		return agentInstallResult{Status: installInProgress}
	case satisfied && !retry:
		return agentInstallResult{Status: installAlready}
	}
	// 已下发但还没上报安装态：这是请求态，不能对新接收方宣称正在安装，也不重复下发。
	if runtime && a.agentInstallInflight(machineID, vendor) {
		return agentInstallResult{Status: installRequested}
	}
	if !a.hub.DaemonSupportsAgentInstall(machineID) {
		// 离线与「接入程序太旧」要分开说：下一步完全不同（拉起它 / 升级它）。
		if !a.hub.DaemonOnline(machineID) {
			return agentInstallResult{HTTP: http.StatusConflict, Err: installCodeOffline, Status: installCodeOffline}
		}
		return agentInstallResult{HTTP: http.StatusConflict, Err: installCodeOld, Status: installCodeOld}
	}
	if goos := a.machineOS(machineID); !vendorPlatformInstallable(vendor, goos) {
		return agentInstallResult{HTTP: http.StatusConflict, Err: installCodePlatform, Status: installCodePlatform}
	}
	// 非 DSH 需要声明 v2 的 daemon：旧 daemon 只认 DSH，帧发过去会被静默丢掉。
	if vendor != agents.SelfVendor && !a.hub.DaemonSupportsAgentInstallV2(machineID) {
		return agentInstallResult{HTTP: http.StatusConflict, Err: installCodeOld, Status: installCodeOld}
	}
	sent := wire.InstallAgent{Agent: vendor, RequestID: uuid.NewString(), Retry: retry}
	if a.hub.DaemonSupportsAgentInstallV2(machineID) {
		// 携带预览展示过的那一版（daemon 上报的锁定版本）；daemon 只装它自己那份，不同则回 lock_mismatch。
		sent.Version = target.Version
	}
	f, err := wire.NewFrame(wire.TypeInstallAgent, sent)
	if err != nil {
		return agentInstallResult{HTTP: http.StatusInternalServerError, Err: "request_unavailable", Status: "request_unavailable"}
	}
	f.MachineID = machineID
	if !a.hub.SendToDaemon(machineID, f) {
		return agentInstallResult{HTTP: http.StatusConflict, Err: installCodeOffline, Status: installCodeOffline}
	}
	// 记下「已请求、等 daemon 回报」：紧接着的第二个请求（连点、智能体重试）在 daemon 回报之前也能看到它。
	requestedAt := time.Now()
	a.agentInstallPending.Store(agentInstallKey(machineID, vendor), requestedAt)
	a.broadcastFleet()
	expire := func() { a.expireAgentInstallRequest(agentInstallKey(machineID, vendor), requestedAt) }
	if a.agentInstallSchedule != nil {
		a.agentInstallSchedule(agentInstallInflightTTL, expire)
	} else {
		// poll-ok: agents-updated is authoritative; this deadline only expires an unanswered request overlay.
		time.AfterFunc(agentInstallInflightTTL, expire)
	}
	trigger := "user"
	if strings.Contains(origin.Via, "source=workbench_mcp") {
		trigger = "agent"
	}
	detail, _ := json.Marshal(map[string]any{"requestId": sent.RequestID, "trigger": trigger, "version": sent.Version})
	a.audit.Log(origin.entry(AuditEntry{Kind: AuditAgentsInstall, MachineID: machineID, Actor: actor, Target: vendor, Result: "dispatched", Detail: string(detail)}))
	return agentInstallResult{Status: installRequested}
}

// postInstallAgent 是网页「安装」按钮（POST /v1/machines/:id/agents/:agent/install）。只回码不回文案。
func (a *App) postInstallAgent(c *gin.Context) {
	res := a.requestAgentInstall(c.Request.Context(), webActor(c), c.Param("id"), c.Param("agent"), auditOrigin{IP: c.ClientIP(), UA: c.Request.UserAgent()}, nil)
	if res.HTTP != 0 {
		c.JSON(res.HTTP, gin.H{"code": res.Err})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": res.Status})
}

// ── 智能体工具 ──

const approvalAgentInstall = "agent_install"

type frozenAgentInstall struct {
	MachineID string             `json:"machineId"`
	Agent     string             `json:"agent"`
	Target    agentInstallTarget `json:"target"`
}

func (a *App) workbenchInstallAgent(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	caller, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !ok {
		caller = agentCredential{Owner: owner, ID: "user:" + owner}
	}
	input, err := a.consentToolInput(ctx, caller, wbInstallAgent, raw)
	if err != nil {
		return nil, err
	}
	id, replay, err := a.lookupConsent(ctx, caller, approvalAgentInstall, input)
	if err != nil || replay != nil {
		return replay, err
	}
	var args struct {
		MachineID string `json:"machineId"`
		Agent     string `json:"agent"`
	}
	if jsonx.DecodeStrict(input.Raw, &args) != nil {
		return nil, errInvalidArguments
	}
	vendor, ok := installableVendorOf(args.Agent)
	if !ok {
		return nil, errors.New(installCodeNotInstallable)
	}
	m, err := a.ownedMachine(owner, args.MachineID)
	if err != nil {
		return nil, err
	}
	if !machineInCredentialScope(ctx, m.ID) {
		return nil, errors.New("machine_scope_denied")
	}
	if !m.Online || !a.hub.DaemonOnline(m.ID) {
		return nil, errors.New(installCodeOffline)
	}
	if !vendorPlatformInstallable(vendor, m.OS) {
		return nil, errors.New(installCodePlatform)
	}
	if vendor != agents.SelfVendor && !a.hub.DaemonSupportsAgentInstallV2(m.ID) {
		return nil, errors.New(installCodeOld)
	}
	lock, _ := agents.Lookup(vendor)
	facts, _ := a.agentInstallFacts(m.ID, vendor)
	target := agentInstallTargetOf(vendor, facts)
	current := installViewState(facts, lock, target.Version)
	if current != "installing" && a.agentInstallInflight(m.ID, vendor) {
		current = "installing"
	}
	if current == "not_installed" && !a.hub.DaemonSupportsAgentInstall(m.ID) {
		return nil, errors.New(installCodeOld)
	}
	if a.hub.DaemonSupportsAgentRuntime(m.ID) && facts.InstallPlan == nil {
		// 新 daemon 一定报预算；没报说明这一家的事实还没到，宁可让智能体稍后再试，也不展示没有依据的大小。
		return nil, errors.New("request_unavailable")
	}
	// 预算字段与约定一致：version / downloadBytes / diskBytes / current。大小不知道时不写数字，
	// 只给 *Known=false——npm 依赖树的下载量要装的时候才知道，不能说成零字节。
	preview := map[string]any{
		"machine":            map[string]any{"id": m.ID, "name": machineName(m)},
		"agent":              vendor,
		"current":            current,
		"version":            target.Version,
		"downloadBytesKnown": target.DownloadBytesKnown,
		"diskBytesKnown":     target.DiskBytesKnown,
		"effect":             "在云鸢自己的目录里准备所需的一切，不改动这台电脑的其他环境",
	}
	if target.DownloadBytesKnown {
		preview["downloadBytes"] = target.DownloadBytes
	}
	if target.DiskBytesKnown {
		preview["diskBytes"] = target.DiskBytes
	}
	if source := installSourceOf(facts, vendor == agents.SelfVendor); source != "" {
		preview["source"] = source
	}
	if v, ok := agentReportedVersion(lock, facts.Version); ok {
		preview["installedVersion"] = v
	}
	frozen := frozenAgentInstall{MachineID: m.ID, Agent: vendor, Target: target}
	ap := actionApproval{Kind: approvalAgentInstall, Payload: actionApprovalPayload{
		Kind: approvalAgentInstall, Subject: machineName(m), MachineIDs: []string{m.ID},
	}}
	return a.createConsent(ctx, caller, id, input, ap, frozen, preview,
		approvalAsk(approvalAgentInstall, "", agenttext.P{"machine": machineName(m), "agent": vendor}), target.Version)
}

func (a *App) executeAgentInstallApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	frozen, err := decodeFrozenApproval[frozenAgentInstall](ap)
	if err != nil {
		return approvalFailure(err)
	}
	res := a.requestAgentInstall(ctx, d.Owner, frozen.MachineID, frozen.Agent, workbenchOrigin(ctx, ap.Payload.Initiator.ID), &frozen.Target)
	if res.Err != "" {
		return approvalFailure(errors.New(res.Err))
	}
	switch res.Status {
	case installRequested, installInProgress:
		return actionApprovalOutcome{Status: "started"}
	case installAlready:
		return actionApprovalOutcome{Status: "applied"}
	}
	return approvalFailure(errors.New("request_unavailable"))
}

func (a *App) reconcileAgentInstallApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[frozenAgentInstall](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	facts, _ := a.agentInstallFacts(frozen.MachineID, frozen.Agent)
	lock, _ := agents.Lookup(frozen.Agent)
	switch installViewState(facts, lock, frozen.Target.Version) {
	case "installing":
		return actionApprovalOutcome{Status: "started"}, true
	case "installed":
		return actionApprovalOutcome{Status: "applied"}, true
	}
	return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
}
