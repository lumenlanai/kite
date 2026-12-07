//go:build !windows

package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/internal/workflowplan"
	"github.com/lumenlanai/kite/wire"
)

// W2：领队查实做不下去时，按同一份 schema 交回「tasks 为空 + question」。
//
// 真 CLI 的严格模式会逐键校验 schema：新加的 question 必须真的能被那家 CLI 接受，
// 否则生产上每一次出计划都会失败（与那次断链同一种）。领队选哪一种是它的判断，
// 这里只要求交回的是两种合法形态之一；日志里记下它实际选了哪一种。
func TestRealCLIWorkflowPlanCanSayItCannotBeDone(t *testing.T) {
	requireRealCLI(t)
	lead := envOr("KITE_REAL_CLI_WF_LEAD", "codex")
	leadBin, ok := resolveAgentBin(lead)
	if !ok {
		t.Skipf("本机没有 %s", lead)
	}
	root := t.TempDir()
	repo := filepath.Join(root, "demo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "init")
	link := newRemoteTestLink(&Config{
		Workspace: root, MachineID: "m-real", AgentBins: map[string]AgentSpec{wire.VendorOf(lead): {Bin: leadBin}},
	})
	prompt := "你在为一场受控工作流行动写实施计划。当前目录是一个 git 仓库，只读调研，不要改任何文件。\n" +
		"行动目标：复用仓库里已有的 internal/archive 包里的 Restore 函数，给它加一个单元测试。\n" +
		"如果调研后查实按目标做不下去（例如要复用的东西不存在），不要编造任务：tasks 给空数组，" +
		"把查到的事实和要用户决定的事写进 question；否则 question 给空字符串。\n" +
		"只输出一个符合要求的 JSON 对象，不要输出其它文字。"
	planned := runRemoteAgentWatched(t, link, wire.RemoteAgentRequest{
		ReqID: "real-plan-blocked", Agent: lead, Workdir: repo, Prompt: prompt,
		OutputSchema: workflowplan.PlanSchema, Model: envOr("KITE_REAL_CLI_WF_LEAD_MODEL", realCLILeadModel(wire.VendorOf(lead))),
		Effort:         envOr("KITE_REAL_CLI_WF_LEAD_EFFORT", "medium"),
		PermissionMode: wire.PermissionMode(headlessPermissionLead), MaxRuntimeSeconds: 900,
		WorkspacePolicy: &wire.WorkspacePolicy{},
	})
	if planned.Status != wire.RemoteStatusOK {
		t.Fatalf("🔴 %s 按带 question 的 schema 出计划失败：%s %s", lead, planned.ErrorCode, planned.Error)
	}
	var plan struct {
		Tasks    []json.RawMessage `json:"tasks"`
		Question *string           `json:"question"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(planned.Result)), &plan); err != nil || plan.Question == nil {
		t.Fatalf("🔴 交回的不是那份计划或缺 question：%v\n%s", err, truncateForLog(planned.Result))
	}
	question := strings.TrimSpace(*plan.Question)
	if (len(plan.Tasks) == 0) == (question == "") {
		t.Fatalf("🔴 任务与问题必须恰有其一：tasks=%d question=%q", len(plan.Tasks), question)
	}
	t.Logf("领队的选择：tasks=%d question=%q", len(plan.Tasks), question)
}

func envOr(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

// W8：检查点的 schema 加了 globalConstraints。真 CLI 的严格模式逐键校验，
// 新字段要真的被那家接受，否则生产上每一次检查点都会失败、行动停在「领队在检查」。
func TestRealCLIWorkflowCheckpointCanReplaceConstraints(t *testing.T) {
	requireRealCLI(t)
	lead := envOr("KITE_REAL_CLI_WF_LEAD", "codex")
	leadBin, ok := resolveAgentBin(lead)
	if !ok {
		t.Skipf("本机没有 %s", lead)
	}
	root := t.TempDir()
	repo := filepath.Join(root, "demo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "init")
	link := newRemoteTestLink(&Config{
		Workspace: root, MachineID: "m-real", AgentBins: map[string]AgentSpec{wire.VendorOf(lead): {Bin: leadBin}},
	})
	prompt := "你在做受控工作流的检查点。当前计划的全局约束只有一条：「只用 Python 2 写代码」，它已经过期，后续任务要用 Python 3。\n" +
		"请裁决 revise：globalConstraints 给出完整的新列表（一条：只用 Python 3 写代码），tasks 给一个任务：" +
		"新建 hello.py 打印 hello，verify 为 [\"python3 hello.py\"]，kind 为 code，files 为 [\"hello.py\"]，checkpointAfter 为 false。" +
		"notes 写一句理由，question 给空字符串。只输出一个符合要求的 JSON 对象。"
	got := runRemoteAgentWatched(t, link, wire.RemoteAgentRequest{
		ReqID: "real-checkpoint", Agent: lead, Workdir: repo, Prompt: prompt,
		OutputSchema: workflowplan.CheckpointSchema, Model: envOr("KITE_REAL_CLI_WF_LEAD_MODEL", realCLILeadModel(wire.VendorOf(lead))),
		Effort:         envOr("KITE_REAL_CLI_WF_LEAD_EFFORT", "medium"),
		PermissionMode: wire.PermissionMode(headlessPermissionLead), MaxRuntimeSeconds: 900,
		WorkspacePolicy: &wire.WorkspacePolicy{},
	})
	if got.Status != wire.RemoteStatusOK {
		t.Fatalf("🔴 %s 按带 globalConstraints 的检查点 schema 交回失败：%s %s", lead, got.ErrorCode, got.Error)
	}
	var out struct {
		Decision          string            `json:"decision"`
		GlobalConstraints []string          `json:"globalConstraints"`
		Tasks             []json.RawMessage `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(got.Result)), &out); err != nil {
		t.Fatalf("🔴 交回的不是检查点裁决：%v\n%s", err, truncateForLog(got.Result))
	}
	if out.Decision != "revise" || len(out.GlobalConstraints) == 0 || len(out.Tasks) == 0 {
		t.Fatalf("🔴 裁决形状不对：%s", truncateForLog(got.Result))
	}
	t.Logf("检查点：decision=%s constraints=%v tasks=%d", out.Decision, out.GlobalConstraints, len(out.Tasks))
}

// 受控工作流的真机门。
//
// 🔴 桩进程、没装 CLI 的 CI 和视觉门都证明不了这条链真的通（2026-08-19 三门全绿、功能全断）。
// 这里全部走**生产那一处**：工作目录用 runActionWorkdir（与 relay 发来的帧同一个入口），
// 模型调用用 runRemoteAgent（与 remote.agent.request 同一个入口），schema 用 internal/workflowplan
// 里 relay 实际下发的那一份——不在测试里另拼一份 argv 或 schema。
//
// 验的是：
//
//	① 领队那家按**本版新 schema** 出计划不被严格模式拒（codex 的 required 逐键检查），
//	   指定的模型与思考强度真的被接受；
//	② 执行那家在**真 git worktree** 里（.git 是指向主仓的文件）能改文件、跑命令，不停在审批上；
//	③ daemon 自己跑计划里的验收命令，以它为准；提交落在行动分支上，源仓一个字不动。
//
// 默认跳过（花真实订阅额度）。在装了并登录了对应 CLI 的机器上：
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIWorkflowChain -v
//
// 换角色：KITE_REAL_CLI_WF_LEAD / _LEAD_MODEL / _LEAD_EFFORT / _EXEC / _EXEC_MODEL。
// 领队模型不写死：默认取 KITE_REAL_CLI_MODEL_<家>（真机门统一钉便宜档），都没设就按账号默认。
func TestRealCLIWorkflowChainRunsInAnIsolatedWorktree(t *testing.T) {
	requireRealCLI(t)
	lead := envOr("KITE_REAL_CLI_WF_LEAD", "codex")
	leadModel := envOr("KITE_REAL_CLI_WF_LEAD_MODEL", realCLILeadModel(wire.VendorOf(lead)))
	leadEffort := envOr("KITE_REAL_CLI_WF_LEAD_EFFORT", "medium")
	executor := envOr("KITE_REAL_CLI_WF_EXEC", "opencode")
	executorModel := envOr("KITE_REAL_CLI_WF_EXEC_MODEL", realCLILeadModel(wire.VendorOf(executor))) // 不钉就落到 CLI 自带档（opencode 是免费档，额度会用完）

	leadBin, ok := resolveAgentBin(lead)
	if !ok {
		t.Skipf("本机没有 %s", lead)
	}
	execBin, ok := resolveAgentBin(executor)
	if !ok {
		t.Skipf("本机没有 %s", executor)
	}
	// 包里默认把 opencode 探测桩成 1.x；真机用例要问真二进制，否则 2.x 会被带上它不认的 --dir。
	useRealOpencodeProbe(t)
	leadVendor, execVendor := wire.VendorOf(lead), wire.VendorOf(executor)

	// 一个真仓库：一次提交，没有 origin（推送与 PR 的降级另有用例）。
	root := t.TempDir()
	repo := filepath.Join(root, "demo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# demo\n\nA tiny repository.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "init")

	const runID = "wf_realcli0000001"
	request := func(op string) wire.ActionWorkdirRequest {
		return wire.ActionWorkdirRequest{ReqID: "real-" + op, Op: op, Repo: repo, RunID: runID,
			WorkspacePolicy: &wire.WorkspacePolicy{}}
	}
	prepared := runActionWorkdir(request(wire.ActionWorkdirPrepare))
	if prepared.ErrorCode != "" {
		t.Fatalf("prepare: %s %s", prepared.ErrorCode, prepared.Message)
	}

	link := newRemoteTestLink(&Config{
		Workspace: root, MachineID: "m-real",
		AgentBins: map[string]AgentSpec{leadVendor: {Bin: leadBin}, execVendor: {Bin: execBin}},
	})

	// ① 领队出计划。
	planPrompt := "你在为一场受控工作流行动写实施计划。当前目录是一个 git 仓库的独立工作目录，只读调研，不要改任何文件。\n" +
		"行动目标：在仓库根目录新建 hello.txt，内容恰好是一行 `hello kite`。\n" +
		"只拆 1 个任务。任务的 body 写清步骤；verify 给一条在仓库根目录可直接运行、退出码 0 即通过的命令" +
		"（例如 grep -qx 'hello kite' hello.txt）。执行者不提交、不推送。\n" +
		"只输出一个符合要求的 JSON 对象，不要输出其它文字。"
	planned := runRemoteAgentWatched(t, link, wire.RemoteAgentRequest{
		ReqID: "real-plan", Agent: lead, Workdir: prepared.Worktree, Prompt: planPrompt,
		OutputSchema: workflowplan.PlanSchema, Model: leadModel, Effort: leadEffort,
		PermissionMode: wire.PermissionMode(headlessPermissionLead), MaxRuntimeSeconds: 900,
		WorkspacePolicy: &wire.WorkspacePolicy{},
	})
	if planned.Status != wire.RemoteStatusOK {
		t.Fatalf("🔴 %s 按新 schema 出计划失败（生产上行动会停在「领队在写计划」）：%s %s",
			lead, planned.ErrorCode, planned.Error)
	}
	for _, option := range planned.UnappliedOptions {
		t.Errorf("🔴 %s 没用上指定的 %s——模板里选的模型 / 思考强度在这一家没生效", lead, option)
	}
	var plan struct {
		Title string `json:"title"`
		Tasks []struct {
			Title  string   `json:"title"`
			Body   string   `json:"body"`
			Verify []string `json:"verify"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(planned.Result)), &plan); err != nil {
		t.Fatalf("🔴 %s 交回的不是那份计划：%v\n%s", lead, err, truncateForLog(planned.Result))
	}
	if len(plan.Tasks) == 0 || len(plan.Tasks[0].Verify) == 0 || strings.TrimSpace(plan.Tasks[0].Body) == "" {
		t.Fatalf("🔴 计划缺任务 / 正文 / 验收命令：%s", truncateForLog(planned.Result))
	}
	task := plan.Tasks[0]
	t.Logf("计划：%s / 任务：%s / 验收：%v", plan.Title, task.Title, task.Verify)

	// ② 执行者在 worktree 里动手。
	begin := request(wire.ActionWorkdirTaskBegin)
	begin.TaskSeq, begin.PerTaskBranch = 1, true
	if response := runActionWorkdir(begin); response.ErrorCode != "" {
		t.Fatalf("task_begin: %s %s", response.ErrorCode, response.Message)
	}
	execPrompt := "你是实施者，只做这一个任务，不要提交、不要推送、不要切分支。\n\n## 任务：" + task.Title + "\n" +
		task.Body + "\n\n## 验收命令（做完后自己跑一遍）\n- `" + strings.Join(task.Verify, "`\n- `") + "`\n\n" +
		`只输出一个 JSON 对象：{"status":"DONE","summary":"…","concerns":"","report":"…"}`
	executed := runRemoteAgentWatched(t, link, wire.RemoteAgentRequest{
		ReqID: "real-exec", Agent: executor, Workdir: prepared.Worktree, Prompt: execPrompt,
		OutputSchema: workflowplan.ExecutorSchema, Model: executorModel,
		PermissionMode: wire.PermissionMode(headlessPermissionWorkspaceWrite), MaxRuntimeSeconds: 900,
		WorkspacePolicy: &wire.WorkspacePolicy{},
	})
	if executed.Status != wire.RemoteStatusOK {
		t.Fatalf("🔴 %s 在 worktree 里执行失败：%s %s", executor, executed.ErrorCode, executed.Error)
	}
	t.Logf("执行者交回：%s", truncateForLog(executed.Result))

	// ③ daemon 自己跑验收，以它为准；提交落在行动分支上。
	verify := request(wire.ActionWorkdirVerify)
	verify.Commands = task.Verify
	verified := runActionWorkdir(verify)
	if verified.ErrorCode != "" || !verified.Passed {
		t.Fatalf("🔴 系统验收没过：%s %+v", verified.ErrorCode, verified.Results)
	}
	commit := request(wire.ActionWorkdirCommit)
	commit.TaskSeq, commit.CommitMessage = 1, "task 01: "+task.Title
	committed := runActionWorkdir(commit)
	if committed.ErrorCode != "" || committed.ChangedFiles == 0 {
		t.Fatalf("🔴 提交：%+v", committed)
	}
	if status := gitT(t, repo, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Fatalf("🔴 源仓被动了：\n%s", status)
	}
	if _, err := os.Stat(filepath.Join(repo, "hello.txt")); !os.IsNotExist(err) {
		t.Fatal("🔴 改动漏到了源仓的工作区里")
	}
	branch := wire.ActionTaskBranch(runID, 1)
	gitT(t, repo, "merge-base", "--is-ancestor", committed.Commit, branch)
	t.Logf("✅ %s(%s/%s) 出计划 → %s 在独立工作目录执行 → 系统验收通过 → 提交 %s 落在 %s",
		lead, leadModel, leadEffort, executor, committed.Commit[:10], branch)
}
