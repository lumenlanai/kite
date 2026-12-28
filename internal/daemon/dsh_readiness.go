package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/acp"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func readinessMCPTools() []mcpTool {
	var result []mcpTool
	for _, tool := range sessiontools.ReadinessTools() {
		result = append(result, mcpTool{Name: tool.Name, Annotations: tool.Annotations, Description: tool.Description, InputSchema: tool.InputSchema})
	}
	return result
}

// readinessBaseEnv 是就绪探测（目录与余额）的基础环境（D16）：saved 来源必须剥掉本机密钥，
// 免得本机的混进已保存的那把；local 来源正是要用本机密钥，环境原样。两个探测都经这里取，不各写一遍判断。
func readinessBaseEnv(plan runtimeKeyPlan) []string {
	if plan.Source == wire.AgentKeySourceLocal {
		return envWithout(os.Environ(), dshSavedKeyEnv)
	}
	return envWithout(os.Environ(), "DEEPSEEK_API_KEY", dshSavedKeyEnv)
}

func (l *RelayLink) probeReadinessCatalog(parent context.Context, launch managedLaunch, plan runtimeKeyPlan) (*wire.ReadinessCatalog, error) {
	key := l.runtimeKeys.EnvFor(parent, "deepseek-harness", readinessBaseEnv(plan), readinessProbe, plan)
	if key.Release != nil {
		defer key.Release()
	}
	if key.Code != "" {
		return nil, errors.New("key unavailable")
	}
	cwd, err := os.MkdirTemp("", "kite-readiness-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(cwd)
	args := []string{"--profile", "acp"}
	patch := dshACPDefaultPatch(key.Env, cwd)
	if key.Identity.Source == "key" {
		patch = append(patch, dshSavedKeyPatch(headlessSelectionSource{ctx: parent, dir: cwd, env: key.Env, profile: "acp", savedKey: true, launch: &launch, dumpTimeout: 5 * time.Second})...)
	}
	if len(patch) > 0 {
		patchArgs, cleanupPatch, err := stageDSHPatch("", patch)
		if err != nil {
			return nil, err
		}
		defer cleanupPatch()
		args = append(args, patchArgs...)
	}
	// 握手的时限从补丁备好才起算，读配置不占它的份额。
	ctx, cancel := context.WithTimeout(parent, acpHandshakeTimeout)
	defer cancel()
	owner, err := launch.command(ctx, args...)
	if err != nil {
		return nil, err
	}
	owner.Cmd.Dir = cwd
	owner.Cmd.Env = key.Env
	key.Env = nil
	owner.Cmd.Stderr = io.Discard
	in, err := owner.Cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := owner.Cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	setProcGroup(owner.Cmd)
	owner.withRuntimeKey(key)
	if err := owner.Start(); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() { _ = owner.Wait(); close(done) }()
	peer := acp.NewPeer(in, out, nil, nil)
	go func() { _ = peer.Serve(ctx) }()
	defer func() { _ = peer.Close(); killProcGroup(owner.Cmd); <-done }()
	var init struct {
		ProtocolVersion int `json:"protocolVersion"`
	}
	if err := peer.Call(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}, &init); err != nil || init.ProtocolVersion != 1 {
		return nil, errors.New("ACP initialization failed")
	}
	var session dshConfigResult
	if err := peer.Call(ctx, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}, &session); err != nil || session.SessionID == "" {
		return nil, errors.New("ACP session failed")
	}
	catalog, err := readinessCatalogFromSession(ctx, peer, session)
	if err != nil || l.modelKeyOn() {
		return catalog, err
	}
	return legacyReadinessCatalog(catalog), nil
}

func checkReadinessNode(ctx context.Context, launch managedLaunch, nodeVersion string) error {
	if launch.Source == dshSourceRetained {
		// 保留的旧包按它自己记录的 NodeVersion 核对，仍须通过真实可执行文件自检；
		// 锁定版本继续核对编译期 m.lock.Node.Version。
		nodeVersion = launch.NodeVersion
	}
	if launch.RuntimeVersion == "" || nodeVersion == "" {
		return errors.New("runtime version unavailable")
	}
	node := agentExecCmd(ctx, launch.Exe, []string{"--version"})
	node.Env = envWithout(os.Environ(), "DEEPSEEK_API_KEY", dshSavedKeyEnv)
	node.Stderr = io.Discard
	nodeOut := &limitedBuffer{limit: 4096}
	node.Stdout = nodeOut
	if err := node.Run(); err != nil || nodeOut.over || strings.TrimPrefix(strings.TrimSpace(string(nodeOut.Bytes())), "v") != nodeVersion {
		return errors.New("node self-check failed")
	}
	return nil
}

func checkReadinessRuntime(ctx context.Context, launch managedLaunch, nodeVersion string) error {
	checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := checkReadinessNode(checkCtx, launch, nodeVersion); err != nil {
		return err
	}
	return checkReadinessDSHVersion(checkCtx, launch)
}

// checkReadinessLaunch validates the executables of one resolved launch and
// fills the override's RuntimeVersion from the lock.
func checkReadinessLaunch(ctx context.Context, m *dshManager, launch *managedLaunch) error {
	if launch.Source == dshSourceOverride {
		if err := checkReadinessOverride(ctx, *launch, m.lock.Version); err != nil {
			return err
		}
		launch.RuntimeVersion = m.lock.Version
		return nil
	}
	return checkReadinessRuntime(ctx, *launch, m.lock.Node.Version)
}

// checkReadinessOverride checks the executable named by KITE_DSH_BIN itself.
// An override has no managed Node pair, so only its reported DSH version is
// compared, against the daemon's built-in lock version.
func checkReadinessOverride(ctx context.Context, launch managedLaunch, lockVersion string) error {
	if lockVersion == "" {
		return errors.New("runtime version unavailable")
	}
	checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	launch.RuntimeVersion = lockVersion
	return checkReadinessDSHVersion(checkCtx, launch)
}

func checkReadinessDSHVersion(checkCtx context.Context, launch managedLaunch) error {
	cmd, err := launch.command(checkCtx, "--version")
	if err != nil {
		return err
	}
	cmd.Cmd.Env = envWithout(os.Environ(), "DEEPSEEK_API_KEY", dshSavedKeyEnv)
	cmd.Cmd.Stderr = io.Discard
	cmd.outputLimit = 4096
	out, err := cmd.Output()
	if err != nil {
		return errors.New("runtime self-check failed")
	}
	for _, part := range strings.Fields(string(out)) {
		if strings.TrimPrefix(part, "v") == launch.RuntimeVersion {
			return nil
		}
	}
	return errors.New("runtime version mismatch")
}

func (l *RelayLink) checkReadinessCatalog(ctx context.Context, launch managedLaunch, plan runtimeKeyPlan) (wire.ReadinessItem, *wire.ReadinessCatalog) {
	item := wire.ReadinessItem{ID: wire.ReadinessCatalogItem, State: wire.ReadinessFailed, Code: wire.DSRErrorCatalogUnavailable}
	catalog, err := l.probeReadinessCatalog(ctx, launch, plan)
	if err != nil {
		return item, nil
	}
	item.State, item.Code = wire.ReadinessOK, ""
	return item, catalog
}

type readinessCatalogResult struct {
	item    wire.ReadinessItem
	catalog *wire.ReadinessCatalog
}

func runReadinessKeyProbes(keyBalanceOnly bool, catalog func() (wire.ReadinessItem, *wire.ReadinessCatalog), balance func() (wire.ReadinessItem, wire.ReadinessItem)) (wire.ReadinessItem, wire.ReadinessItem, wire.ReadinessItem, *wire.ReadinessCatalog) {
	if keyBalanceOnly {
		valid, amount := balance()
		return valid, amount, wire.ReadinessItem{ID: wire.ReadinessCatalogItem, State: wire.ReadinessUnknown, Code: wire.DSRErrorCheckUnavailable}, nil
	}
	catalogDone := make(chan readinessCatalogResult, 1)
	go func() {
		item, value := catalog()
		catalogDone <- readinessCatalogResult{item: item, catalog: value}
	}()
	valid, amount := balance()
	if valid.State != wire.ReadinessOK {
		return valid, amount, wire.ReadinessItem{ID: wire.ReadinessCatalogItem, State: wire.ReadinessFailed, Code: wire.DSRErrorCatalogUnavailable}, nil
	}
	found := <-catalogDone
	return valid, amount, found.item, found.catalog
}

func (l *RelayLink) handleReadinessCheck(req wire.AgentReadinessCheck) {
	if req.Version != wire.AgentReadinessVersion || req.CheckID == "" || req.Agent != "dsh" || req.Provider != "deepseek" || l.cfg == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	checked := time.Now().UnixMilli()
	result := wire.AgentReadiness{Version: wire.AgentReadinessVersion, CheckID: req.CheckID, MachineID: l.cfg.MachineID, Agent: "deepseek", CheckedAt: checked, ExpiresAt: checked + wire.AgentReadinessTTLMillis,
		Items: []wire.ReadinessItem{
			{ID: wire.ReadinessRuntime, State: wire.ReadinessFailed, Code: wire.DSRErrorRuntimeMissing},
			{ID: wire.ReadinessKeyValid, State: wire.ReadinessUnknown, Code: wire.DSRErrorCheckUnavailable},
			{ID: wire.ReadinessBalance, State: wire.ReadinessUnknown, Code: wire.DSRErrorCheckUnavailable},
			{ID: wire.ReadinessCatalogItem, State: wire.ReadinessFailed, Code: wire.DSRErrorCatalogUnavailable},
		}}
	if req.KeyBalanceOnly {
		result.Items[0] = wire.ReadinessItem{ID: wire.ReadinessRuntime, State: wire.ReadinessUnknown, Code: wire.DSRErrorCheckUnavailable}
		result.Items[3] = wire.ReadinessItem{ID: wire.ReadinessCatalogItem, State: wire.ReadinessUnknown, Code: wire.DSRErrorCheckUnavailable}
	}
	defer func() {
		frame, err := wire.NewFrame(wire.TypeAgentReadiness, result)
		if err == nil {
			l.emit(frame)
		}
	}()
	m := dshManaged()
	if !req.KeyBalanceOnly {
		if l.runtimeKeys == nil {
			item, _, _ := dshRuntimeReadiness(ctx, m)
			result.Items[0] = item
			return
		}
		item, launch, lock, ready := dshRuntimeReadinessLocked(ctx, m)
		result.Items[0] = item
		if lock != nil {
			defer func() { _ = lock.Close() }()
		}
		if !ready {
			return
		}
		// Keep the same shared lock held from runtime self-check through key probes.
		l.probeReadinessKeys(ctx, req, launch, &result)
		return
	}
	_, launch, lock := dshReadinessLaunch(ctx, m)
	if lock == nil {
		return
	}
	defer func() { _ = lock.Close() }()
	var err error
	if launch.Source == dshSourceOverride {
		err = checkReadinessOverride(ctx, launch, m.lock.Version)
	} else {
		nodeCtx, cancelNode := context.WithTimeout(ctx, 20*time.Second)
		err = checkReadinessNode(nodeCtx, launch, m.lock.Node.Version)
		cancelNode()
	}
	if err == nil {
		l.probeReadinessKeys(ctx, req, launch, &result)
	}
}

// dshRuntimeReadinessLocked resolves and self-checks the runtime while holding
// rt/.lock. It returns the held lock whenever dshReadinessLaunch acquired one;
// callers must close it.
func dshRuntimeReadinessLocked(ctx context.Context, m *dshManager) (wire.ReadinessItem, managedLaunch, *runtimeLock, bool) {
	item, launch, lock := dshReadinessLaunch(ctx, m)
	if lock == nil {
		return item, managedLaunch{}, nil, false
	}
	if err := checkReadinessLaunch(ctx, m, &launch); err != nil {
		item.Code = wire.DSRErrorRuntimeUnsupported
		return item, managedLaunch{}, lock, false
	}
	item.State, item.Code = wire.ReadinessOK, ""
	item.Detail = &wire.ReadinessDetail{Version: launch.RuntimeVersion}
	return item, launch, lock, true
}

func dshRuntimeReadiness(ctx context.Context, m *dshManager) (wire.ReadinessItem, managedLaunch, bool) {
	item, launch, lock, ready := dshRuntimeReadinessLocked(ctx, m)
	if lock != nil {
		defer func() { _ = lock.Close() }()
	}
	return item, launch, ready
}

func dshReadinessLaunch(ctx context.Context, m *dshManager) (wire.ReadinessItem, managedLaunch, *runtimeLock) {
	item := wire.ReadinessItem{ID: wire.ReadinessRuntime, State: wire.ReadinessFailed, Code: wire.DSRErrorRuntimeMissing}
	if m == nil || m.runtime == nil {
		return item, managedLaunch{}, nil
	}
	if state, _ := m.State(); state == wire.AgentInstalling {
		item.Code = wire.DSRErrorRuntimeInstalling
		return item, managedLaunch{}, nil
	}
	lock, err := lockRuntimeFile(ctx, filepath.Join(filepath.Dir(m.root), "rt", ".lock"), false, false)
	if err != nil || lock == nil {
		if state, _ := m.State(); state == wire.AgentInstalling {
			item.Code = wire.DSRErrorRuntimeInstalling
		} else if m.runtime != nil && m.runtime.info().State == wire.AgentInstallStateUpdating {
			item.Code = wire.DSRErrorRuntimeInstalling
		} else {
			item.State, item.Code = wire.ReadinessUnknown, wire.DSRErrorCheckUnavailable
		}
		return item, managedLaunch{}, nil
	}
	launch, err := resolveManagedLaunch("deepseek-harness")
	if err != nil {
		_ = lock.Close()
		if state, _ := m.State(); state == wire.AgentInstalling {
			item.Code = wire.DSRErrorRuntimeInstalling
		}
		return item, managedLaunch{}, nil
	}
	if launch.Source == dshSourceOverride {
		// KITE_DSH_BIN names the executable directly; dshRuntimeReadiness checks its version against the lock.
		return item, launch, lock
	}
	retained := launch.Source == dshSourceRetained && launch.NodeDir != "" && launch.DSHDir != ""
	if launch.Source == dshSourceLocked {
		if launch.PairID != m.lock.PairID(m.runtime.platform) || launch.RuntimeVersion != m.lock.Version || launch.NodeDir == "" || launch.DSHDir == "" {
			_ = lock.Close()
			item.Code = wire.DSRErrorRuntimeUnsupported
			return item, managedLaunch{}, nil
		}
	} else if retained {
		// Compatible retained pair: schedule the on-use upgrade and let this
		// readiness probe continue with the pair already validated by selection.
		dshUpgradeOnUse()
	} else {
		_ = lock.Close()
		item.Code = wire.DSRErrorRuntimeUnsupported
		return item, managedLaunch{}, nil
	}
	return item, launch, lock
}

// probeReadinessKeys 按请求里的密钥来源跑密钥相关的几项探测（key_bound 仅 local 来源由本机判；
// key_valid / balance / catalog 两种来源共用 runReadinessKeyProbes）。从 handleReadinessCheck 拆出，
// 让它可以脱离受管运行时单独验证。
func (l *RelayLink) probeReadinessKeys(ctx context.Context, req wire.AgentReadinessCheck, launch managedLaunch, result *wire.AgentReadiness) {
	if l.runtimeKeys == nil {
		return
	}
	var plan runtimeKeyPlan
	switch req.KeySource.Kind {
	case wire.ReadinessKeySourceBound:
		if req.KeySource.KeyVersion == nil {
			return
		}
		plan = runtimePlan(wire.AgentKeySourceSaved, req.KeySource.KeyVersion)
		if !plan.validSaved() {
			return
		}
	case wire.ReadinessKeySourceLocal:
		// A0：key_bound 由本机判——环境里有密钥才探测，探测用的环境与真实开对话是同一份。
		if os.Getenv("DEEPSEEK_API_KEY") == "" {
			result.Items = append(result.Items, wire.ReadinessItem{ID: wire.ReadinessKeyBound, State: wire.ReadinessFailed, Code: wire.DSRErrorKeyMissing})
			// 没有密钥就不探测：密钥有效 / 余额 / 目录三项都保持「查不了」，不是「坏了」。
			result.Items[3] = wire.ReadinessItem{ID: wire.ReadinessCatalogItem, State: wire.ReadinessUnknown, Code: wire.DSRErrorCheckUnavailable}
			return
		}
		result.Items = append(result.Items, wire.ReadinessItem{ID: wire.ReadinessKeyBound, State: wire.ReadinessOK})
		plan = runtimePlan(wire.AgentKeySourceLocal, nil)
	default:
		return
	}
	result.Items[1], result.Items[2], result.Items[3], result.Catalog = runReadinessKeyProbes(req.KeyBalanceOnly,
		func() (wire.ReadinessItem, *wire.ReadinessCatalog) { return l.checkReadinessCatalog(ctx, launch, plan) },
		func() (wire.ReadinessItem, wire.ReadinessItem) {
			key := l.runtimeKeys.EnvFor(ctx, "deepseek-harness", readinessBaseEnv(plan), readinessProbe, plan)
			return probeReadinessBalance(ctx, launch.Exe, key)
		})
}

// readinessCatalogFromSession retains the agent's opaque model values and
// asks for the option set again after every model switch.
func readinessCatalogFromSession(ctx context.Context, peer dshConfigCaller, session dshConfigResult) (*wire.ReadinessCatalog, error) {
	var modelOption *dshConfigOption
	sessionOptions := normalizeDSHOptions(session.ConfigOptions)
	for i := range sessionOptions {
		if sessionOptions[i].ID == dshOptModel {
			modelOption = &sessionOptions[i]
			break
		}
	}
	if modelOption == nil || modelOption.CurrentValue == "" {
		return nil, errors.New("model options unavailable")
	}
	// 厂商显示名取自选项分组节点的名字；厂商本身来自值里数组的第一项。
	type catalogChoice struct {
		dshConfigChoice
		providerLabel string
	}
	var choices []catalogChoice
	var walk func([]dshConfigChoice, string)
	walk = func(in []dshConfigChoice, providerLabel string) {
		for _, c := range in {
			if len(c.Options) > 0 {
				walk(c.Options, c.Name)
			} else if c.Value != "" {
				choices = append(choices, catalogChoice{dshConfigChoice: c, providerLabel: providerLabel})
			}
		}
	}
	walk(modelOption.Options, "")
	if len(choices) == 0 || len(choices) > wire.EffortMatrixModels {
		return nil, errors.New("invalid model catalog")
	}
	// 目录一律先建成规范键写法（ID = 厂商/模型，Native = DSH 的原始选项串，含空格等原样）；
	// 没见到 model.key.v1 时由 probeReadinessCatalog 退回原始选项串写法。
	catalog := &wire.ReadinessCatalog{Default: wire.ReadinessSelection{Model: keyOfNative("deepseek-harness", modelOption.CurrentValue, nil)}, Models: []wire.ReadinessModel{}}
	seen := make(map[string]bool, len(choices))
	seenKeys := make(map[string]bool, len(choices))
	for _, choice := range choices {
		if seen[choice.Value] || !wire.DSRModelValueValid("deepseek", choice.Value) || len(choice.Name) > 256 || len(runtimeSafeCatalogValues([]string{choice.Value, choice.Name})) != 2 {
			return nil, errors.New("invalid model value")
		}
		seen[choice.Value] = true
		// 不在目录里的：拆不出「厂商 + 模型」、厂商 / 键超长，或规范化后与前面某项同键（歧义，只收第一个）。
		ref, paired := modelRefOfNative("deepseek-harness", choice.Value)
		if !paired || !ref.Valid() || seenKeys[ref.Key()] {
			continue
		}
		seenKeys[ref.Key()] = true
		raw, err := setDSHConfigOption(ctx, peer, session.SessionID, modelOption.WireID, choice.Value, true)
		if err != nil {
			return nil, err
		}
		echoed := normalizeDSHOptions(raw)
		model := wire.ReadinessModel{ID: ref.Key(), Label: choice.Name, Efforts: []string{}, Image: wire.ImageUnknown,
			Provider: ref.Provider, Model: ref.Model, Native: choice.Value, ProviderLabel: sanitizeACPText(choice.providerLabel, wire.ModelLabelMaxLen)}
		if model.Label == "" {
			model.Label = choice.Value
		}
		foundEfforts := false
		for _, option := range echoed {
			if option.ID != dshOptEffort {
				continue
			}
			foundEfforts = true
			model.Efforts = append(model.Efforts, runtimeSafeCatalogValues(dshConfigValues(echoed, dshOptEffort))...)
			if choice.Value == modelOption.CurrentValue && slices.Contains(model.Efforts, option.CurrentValue) {
				catalog.Default.Effort = option.CurrentValue
			}
		}
		if !foundEfforts || len(model.Efforts) == 0 {
			return nil, errors.New("model effort options unavailable")
		}
		catalog.Models = append(catalog.Models, model)
	}
	if !slices.ContainsFunc(catalog.Models, func(m wire.ReadinessModel) bool { return m.ID == catalog.Default.Model }) {
		return nil, errors.New("default model missing")
	}
	if err := sealReadinessCatalog(catalog); err != nil {
		return nil, err
	}
	return catalog, nil
}

// sealReadinessCatalog 按目录现在的内容算摘要（目录写法变了摘要跟着变）。
func sealReadinessCatalog(catalog *wire.ReadinessCatalog) error {
	catalog.Digest = ""
	raw, err := json.Marshal(catalog)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(raw)
	catalog.Digest = "sha256:" + hex.EncodeToString(digest[:])
	return nil
}

// legacyReadinessCatalog 把规范键写法的就绪目录退回 DSH 的原始选项串写法（没见到 model.key.v1 时用）：
// ID 与默认模型回到 Native，键写法才有的字段清掉，摘要重算。
func legacyReadinessCatalog(catalog *wire.ReadinessCatalog) *wire.ReadinessCatalog {
	if catalog == nil {
		return nil
	}
	legacy := *catalog
	legacy.Models = make([]wire.ReadinessModel, len(catalog.Models))
	for i, m := range catalog.Models {
		if m.ID == catalog.Default.Model {
			legacy.Default.Model = m.Native
		}
		m.ID, m.Provider, m.Model, m.Native, m.ProviderLabel, m.Group = m.Native, "", "", "", "", nil
		legacy.Models[i] = m
	}
	if sealReadinessCatalog(&legacy) != nil {
		return catalog
	}
	return &legacy
}

// The key is injected only into the subprocess environment by runtimeKeys.
// The child returns the bounded provider response, never its environment.
const readinessBalanceProgram = `
const https = require('https');
const req = https.get('https://api.deepseek.com/user/balance', {
  headers: { Authorization: 'Bearer ' + (process.env.KITE_DEEPSEEK_API_KEY || process.env.DEEPSEEK_API_KEY) }
}, res => {
  let data = '';
  res.setEncoding('utf8');
  res.on('data', chunk => { data += chunk; if (data.length > 65536) req.destroy(); });
  res.on('end', () => process.stdout.write(JSON.stringify({status: res.statusCode, body: data})));
});
req.on('error', () => process.exit(1));
`

func dshReadinessModelID(value string) string {
	if wire.DSRModelValueValid("deepseek", value) {
		return value
	}
	return ""
}

func (s *acpSession) readinessWireConfigID(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, option := range s.configOptions {
		if option.ID == id && option.WireID != "" {
			return option.WireID
		}
	}
	return id
}

func readinessToolWait() time.Duration { return 65 * time.Second }

func probeReadinessBalance(ctx context.Context, node string, key runtimeKeyResult) (wire.ReadinessItem, wire.ReadinessItem) {
	return probeReadinessBalanceCommand(agentExecCmd(ctx, node, []string{"-e", readinessBalanceProgram}), key)
}

func probeReadinessBalanceCommand(cmd *exec.Cmd, key runtimeKeyResult) (wire.ReadinessItem, wire.ReadinessItem) {
	valid, balance := parseDeepSeekBalance(0, nil)
	if key.Release != nil {
		defer key.Release()
	}
	if key.Code != "" {
		return valid, balance
	}
	cmd.Env = key.Env
	key.Env = nil
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	if err := startRuntimeCommand(cmd, key); err != nil {
		return valid, balance
	}
	if err := cmd.Wait(); err != nil {
		return valid, balance
	}
	var response struct {
		Status int    `json:"status"`
		Body   string `json:"body"`
	}
	if stdout.Len() > 131072 || json.Unmarshal(stdout.Bytes(), &response) != nil {
		return valid, balance
	}
	return parseDeepSeekBalance(response.Status, []byte(response.Body))
}

type deepseekBalanceResponse struct {
	Available *bool `json:"is_available"`
	Balances  []struct {
		Currency string `json:"currency"`
		Amount   string `json:"total_balance"`
	} `json:"balance_infos"`
}

func readinessDecimal(value string) (*big.Rat, bool) {
	if value == "" || len(value) > 128 {
		return nil, false
	}
	dot := false
	for i, c := range value {
		if c == '.' && !dot && i > 0 && i < len(value)-1 {
			dot = true
			continue
		}
		if c < '0' || c > '9' {
			return nil, false
		}
	}
	n, ok := new(big.Rat).SetString(value)
	return n, ok
}

// parseDeepSeekBalance keeps decimal amounts as strings and treats malformed
// or incomplete responses as unavailable rather than claiming readiness.
func parseDeepSeekBalance(status int, body []byte) (wire.ReadinessItem, wire.ReadinessItem) {
	valid := wire.ReadinessItem{ID: wire.ReadinessKeyValid, State: wire.ReadinessUnknown}
	balance := wire.ReadinessItem{ID: wire.ReadinessBalance, State: wire.ReadinessUnknown, Code: wire.DSRErrorCheckUnavailable}
	if status == 401 || status == 403 {
		valid.State, valid.Code = wire.ReadinessFailed, wire.DSRErrorKeyInvalid
		return valid, balance
	}
	if status != 200 {
		valid.Code = wire.DSRErrorCheckUnavailable
		return valid, balance
	}
	var result deepseekBalanceResponse
	if json.Unmarshal(body, &result) != nil || result.Available == nil {
		valid.Code = wire.DSRErrorCheckUnavailable
		return valid, balance
	}
	valid.State = wire.ReadinessOK
	if !*result.Available {
		balance.State, balance.Code = wire.ReadinessFailed, wire.DSRErrorQuotaExhausted
		if len(result.Balances) > 0 {
			item := result.Balances[0]
			if len(item.Amount) <= 128 && len(item.Currency) <= 16 && wire.DSRModelValueValid("deepseek", item.Currency) && len(runtimeSafeCatalogValues([]string{item.Currency, item.Amount})) == 2 {
				if _, ok := readinessDecimal(item.Amount); ok {
					balance.Detail = &wire.ReadinessDetail{Currency: item.Currency, Amount: item.Amount}
				}
			}
		}
		return valid, balance
	}
	if len(result.Balances) == 0 {
		return valid, balance
	}
	positive := false
	for _, item := range result.Balances {
		if len(item.Amount) > 128 {
			return valid, balance
		}
		value, ok := readinessDecimal(item.Amount)
		if !ok || len(item.Currency) > 16 || !wire.DSRModelValueValid("deepseek", item.Currency) || len(runtimeSafeCatalogValues([]string{item.Currency, item.Amount})) != 2 {
			balance.Code = wire.DSRErrorCheckUnavailable
			return valid, balance
		}
		if balance.Detail == nil || value.Sign() > 0 {
			balance.Detail = &wire.ReadinessDetail{Currency: item.Currency, Amount: item.Amount}
		}
		positive = positive || value.Sign() > 0
	}
	if !positive {
		balance.State, balance.Code = wire.ReadinessFailed, wire.DSRErrorQuotaExhausted
	} else {
		balance.State, balance.Code = wire.ReadinessOK, ""
	}
	return valid, balance
}
