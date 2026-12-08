package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/digest"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// 生产里撞上的规模（2026-10-18「接力」行动）：20 条中文条件、17 路、每路 12 条交付物。
// 条件的标题、详情、备注都是中文长句——中文一个字 3 字节，字节预算按字数估会偏小一半以上。
const (
	scaleCriteria   = 20
	scaleLanes      = 17
	scaleDeliveries = 12
)

func scaleSentence(kind string, i, runes int) string {
	base := fmt.Sprintf("第%d条%s：续接包超过二十四千字节时，达成条件不能先于各路的交付明细被整组删光，否则新接手的主持连条件编号和版本都看不到，状态也就改不了。", i, kind)
	var b strings.Builder
	for b.Len() < runes*3 {
		b.WriteString(base)
	}
	return string([]rune(b.String())[:runes]) // 恰好 runes 个字，不带省略号
}

// resumeScaleProfile 描述一个夹具的规模。默认档是生产里撞上的那一档；完整档按主持给的口径：
// 20 条自有条件（标题 36 字、详情 320 字，带备注和证据）、一个绑定里程碑含 20 条判据、
// 每路都有实时会话、最近进展、3 条覆盖、报告路径和 12 条交付。
type resumeScaleProfile struct {
	titleRunes, detailRunes int
	noteRunes               int  // 备注字数
	laneTitleRunes          int  // 路标题字数
	reportRunes             int  // 报告路径字数（0 = 默认的短路径）
	heavyEvidence           bool // 每条条件两条长链接，证据 JSON 恰好 320 字符
	bindTextRunes           int  // 绑定判据正文字数
	lanes                   int  // 除夹具自带的路 J 之外再写几路
	covers                  int  // 每路几条覆盖；有 robin 坐标时最后 1 条为项目管理应用判据覆盖，其余为自有条件
	live                    bool // 每路挂一个运行中的真实会话并带 160 字最近进展
	fullJ                   bool // 夹具自带的路 J 也补齐覆盖、报告路径、交付和最近进展，使总路数就是 lanes+1 路同样完整
	robinProject, robinMS   string
	criteria                int // 自有条件条数；0 = scaleCriteria
}

var (
	defaultScale = resumeScaleProfile{titleRunes: 55, detailRunes: 300, noteRunes: 100, laneTitleRunes: 18, lanes: scaleLanes, covers: 2}
	// 偏重档：生产里实测偏长的一档（RV2 按主持给的长度补测）。
	fullScale = resumeScaleProfile{titleRunes: 36, detailRunes: 320, noteRunes: 102, laneTitleRunes: 53, reportRunes: 19, heavyEvidence: true, bindTextRunes: 320,
		lanes: 34, covers: 3, live: true, fullJ: true, robinProject: "p-kite", robinMS: "m3"}
)

// seedResumeScale 按默认规模写入条件与分路，返回行动自有条件（编号、版本都以存储里读回的为准）。
func seedResumeScale(t *testing.T, a *App, taskID string) []ActionCriterion {
	t.Helper()
	return seedResumeProfile(t, a, taskID, defaultScale)
}

func seedResumeProfile(t *testing.T, a *App, taskID string, p resumeScaleProfile) []ActionCriterion {
	t.Helper()
	ctx := context.Background()
	own := p.criteria
	if own == 0 {
		own = scaleCriteria
	}
	var add []CriteriaOp
	for i := 1; i <= own; i++ {
		title, detail, note := scaleSentence("标题", i, p.titleRunes), scaleSentence("详情", i, p.detailRunes), scaleSentence("备注", i, p.noteRunes)
		progress := i * 4
		evidence := &[]CriterionEvidence{{Label: "测试日志", URL: fmt.Sprintf("https://example.com/evidence/%d/run.log", i)}}
		if p.heavyEvidence {
			evidence = heavyEvidence(i)
		}
		add = append(add, CriteriaOp{
			Op: criteriaOpAdd, Title: &title, Detail: &detail, Note: &note, State: ptrStr(criterionActive), Progress: &progress,
			Evidence: evidence,
		})
	}
	if _, err := a.userEditCriteria(ctx, "userA", userActor, taskID, add, "scale-add"); err != nil {
		t.Fatal(err)
	}
	cur, _, err := a.dossier.ListCriteria(ctx, "userA", taskID)
	if err != nil {
		t.Fatal(err)
	}
	// 一半条件改过一次，版本不全是 1：断言不能靠「都是 v1」蒙混。
	var edit []CriteriaOp
	for i, c := range cur {
		if i%2 == 0 {
			v, detail := c.Version, scaleSentence("改过的详情", i, 200)
			edit = append(edit, CriteriaOp{Op: criteriaOpEdit, ID: c.ID, ExpectedVersion: &v, Detail: &detail})
		}
	}
	if _, err = a.userEditCriteria(ctx, "userA", userActor, taskID, edit, "scale-edit"); err != nil {
		t.Fatal(err)
	}
	cur, _, err = a.dossier.ListCriteria(ctx, "userA", taskID)
	if err != nil || len(cur) != own {
		t.Fatalf("条件应有 %d 条，got %d %v", own, len(cur), err)
	}
	first := 1
	if p.fullJ {
		first = 0
	}
	for i := first; i <= p.lanes; i++ {
		key, sid := scaleLaneKeySession(i)
		var ds []LaneDeliverable
		var deps []string
		if i > 1 {
			deps = []string{"L01"}
		}
		for j := 1; j <= scaleDeliveries; j++ {
			ds = append(ds, LaneDeliverable{Type: "pr", Value: fmt.Sprintf("https://github.com/lumenlanai/kite/pull/%d", i*100+j), ReportVersion: 3, SessionID: sid, At: time.Now().Add(time.Duration(j) * time.Minute)})
		}
		var covers []LaneCover
		for c := 0; c < p.covers; c++ {
			if p.robinProject != "" && c == p.covers-1 {
				covers = append(covers, LaneCover{Kind: "robin_criterion", ProjectID: p.robinProject, MilestoneID: p.robinMS, Code: fmt.Sprintf("C%d", i%scaleCriteria+1)})
			} else {
				covers = append(covers, LaneCover{Kind: "local_criterion", Code: cur[(i+c)%len(cur)].ID})
			}
		}
		report := "报告/" + key + "/报告.md"
		if p.reportRunes > 0 {
			report = exactReportPath(key, p.reportRunes)
		}
		_, err := a.dossier.UpsertLane(ctx, ActionLane{
			Owner: "userA", TaskID: taskID, LaneKey: key, Title: scaleSentence("路名", i, p.laneTitleRunes), BriefDoc: "任务单/" + key + ".md", ReportDoc: report,
			Status: laneStatusDelivered, SessionID: sid, History: []string{fmt.Sprintf("s_%032d", i+100), fmt.Sprintf("s_%032d", i+200)}, UpdatedAt: time.Now(),
			Contract: &LaneContract{
				Kind: "implement", Tags: []string{"v0.24", "续接"}, BriefVersion: 2, DependsOn: deps, Covers: covers,
				Planned:      &LaneCarrier{Tier: "standard", Agent: "claude", Model: "claude-opus-5-5", Effort: "high", MachineID: "m1", Workspace: "/home/you/worktree/kite-" + key},
				Actual:       &LaneCarrier{Tier: "standard", Agent: "claude", Model: "claude-opus-5-5", Effort: "high", MachineID: "m1", Workspace: "/home/you/worktree/kite-" + key},
				Deliverables: ds,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if p.live {
			if i > 0 { // 路 J 的会话由 seedCodenameTask 建好
				a.sessions.NoteDispatch(sid, sessionDispatch{BySession: "sLead", TaskID: taskID, TaskRole: taskRoleMember, TaskLane: key})
				seedTUISession(t, a, "m1", sid, "claude-code")
			}
			if _, err := a.sessions.SetLastNotice(sid, sessionNotice{Text: scaleSentence("最近进展", i, 160)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	return cur
}

// heavyEvidence：两条证据链接，序列化后的证据 JSON 恰好 320 个字符。
func heavyEvidence(i int) *[]CriterionEvidence {
	e := []CriterionEvidence{{Label: "A", URL: fmt.Sprintf("https://example.com/evidence/%02d/a/", i)}, {Label: "B", URL: fmt.Sprintf("https://example.com/evidence/%02d/b/", i)}}
	raw, _ := json.Marshal(e)
	e[0].URL += strings.Repeat("e", 320-len(raw))
	return &e
}

// exactReportPath：恰好 n 个字的报告路径。
func exactReportPath(key string, n int) string {
	base := "报告/" + key + "/"
	return base + strings.Repeat("报", n-len([]rune(base+".md"))) + ".md"
}

// scaleLaneKeySession：第 i 路的路编号和会话编号；0 是夹具自带的路 J。
func scaleLaneKeySession(i int) (string, string) {
	if i == 0 {
		return "J", "sMember"
	}
	return fmt.Sprintf("L%02d", i), fmt.Sprintf("s_%032d", i)
}

// robinScaleFixture 给一个绑定里程碑配 20 条中文判据（36 字）。项目 / 里程碑编号可换成生产形态的长编号。
func robinScaleFixture(project, milestone string, textRunes int) actionProjectFixture {
	var criteria []ext.ProjectCriterion
	for i := 1; i <= scaleCriteria; i++ {
		ev := heavyEvidence(i)
		refs := []string{(*ev)[0].URL, (*ev)[1].URL}
		criteria = append(criteria, ext.ProjectCriterion{Code: fmt.Sprintf("C%d", i), Text: scaleSentence("判据", i, textRunes), Met: i%2 == 0, HasEvidence: true, EvidenceRefs: refs, Evidence: refs})
	}
	return actionProjectFixture{
		projects: []ext.ExternalProject{{ID: project, Name: "云鸢", Repo: "lumenlanai/kite", LinkedProjectID: "proj-kite"}},
		milestones: map[string][]ext.ProjectMilestone{project: {{ProjectID: project, ID: milestone, Name: "v0.24", Status: "active", Seq: 30,
			OpenedAt: time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC), Criteria: criteria}}},
	}
}

// bindResumeScale 把行动绑到 robinScaleFixture 的里程碑，并把它的全部判据引用进来。
func bindResumeScale(t *testing.T, a *App, id, project, milestone string, textRunes int) {
	t.Helper()
	ctx := context.Background()
	a.projectDocuments = robinScaleFixture(project, milestone, textRunes)
	task, err := a.loadCodenameTask(ctx, "userA", id)
	if err != nil {
		t.Fatal(err)
	}
	c := agentCredential{ID: "session:sLead", Owner: "userA", Scopes: agentScopes}
	raw, _ := json.Marshal(map[string]any{"actionId": id, "expectedRevision": task.DossierRev, "binding": map[string]any{"projects": []any{map[string]any{"robinProjectId": project, "milestoneIds": []string{milestone}}}}})
	if _, err = a.agentToolCall(ctx, c, sessiontools.BindActionProject, raw); err != nil {
		t.Fatal(err)
	}
	if task, err = a.loadCodenameTask(ctx, "userA", id); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(map[string]any{"actionId": id, "expectedRevision": task.DossierRev, "projectId": project, "milestoneId": milestone, "all": true})
	if _, err = a.agentToolCall(ctx, c, "kite_add_action_criteria_refs", raw); err != nil {
		t.Fatal(err)
	}
}

// buildResumePackWithin 在限定时间内装箱：装箱停不下来就让测试失败，而不是挂住整个测试进程。
func buildResumePackWithin(t *testing.T, a *App, id string) (actionResumePack, error) {
	t.Helper()
	type result struct {
		pack actionResumePack
		err  error
	}
	done := make(chan result, 1)
	go func() {
		p, err := a.buildResumePack(context.Background(), "userA", id)
		done <- result{p, err}
	}()
	select {
	case r := <-done:
		return r.pack, r.err
	case <-time.After(30 * time.Second):
		t.Fatal("续接包装箱 30 秒没有结束：让位一步没有让出任何东西，却一直报告有变化")
		return actionResumePack{}, nil
	}
}

func marshaledSize(t *testing.T, v any) int {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return len(raw)
}

// 生产里撞上的形态：4 个绑定里程碑、判据总数 11/11/3/1，另有大量插单把包顶过 24 KB。
// 让位只能压掉每个里程碑的名称、状态与未达成明细，进度行必须一条不少；状态如实标成 truncated，
// 并给出取回完整判据的工具与参数。恢复成整条丢弃（旧行为）时，这里的 4 行会变 0 行，测试必须红。
func TestResumePackKeepsBoundMilestoneProgressWhenOversize(t *testing.T) {
	ctx := context.Background()
	a := newTestApp()
	seedOwnedMachine(a, "userA", "m1", "")
	id := seedCodenameTask(t, a, "接力里程碑")
	a.projectDocuments = boundMilestoneFixture()
	bindResumeMilestones(t, a, id, []any{
		map[string]any{"robinProjectId": "p-kite", "milestoneIds": []string{"m1", "m2"}},
		map[string]any{"robinProjectId": "p-robin", "milestoneIds": []string{"m3", "m4"}},
	})
	seedResumeScale(t, a, id)
	seedResumeIntakes(t, a, id, 40, 1200)

	pack, err := buildResumePackWithin(t, a, id)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(pack)
	if len(raw) > resumePackMaxBytes {
		t.Fatalf("续接包 %d 字节，超过 %d", len(raw), resumePackMaxBytes)
	}
	if pack.MilestonesStatus != "truncated" {
		t.Fatalf("里程碑明细被裁时 milestonesStatus 应标 truncated，got %q（truncated=%v）", pack.MilestonesStatus, pack.Truncated)
	}
	if len(pack.Milestones) != 4 {
		t.Fatalf("绑定里程碑进度行应保留 4 条，got %d（truncated=%v）", len(pack.Milestones), pack.Truncated)
	}
	if pack.Truncated["milestones"] != 0 {
		t.Fatalf("不能再整条丢里程碑：truncated=%v", pack.Truncated)
	}
	if pack.Truncated["milestoneDetails"] != 4 {
		t.Fatalf("4 个里程碑的明细被裁，truncated.milestoneDetails 应为 4：%v", pack.Truncated)
	}
	want := []struct {
		project, milestone string
		total, met         int
	}{
		{"p-kite", "m1", 11, 3},
		{"p-kite", "m2", 11, 7},
		{"p-robin", "m3", 3, 1},
		{"p-robin", "m4", 1, 0},
	}
	for i, w := range want {
		m := pack.Milestones[i]
		if m.ProjectID != w.project || m.MilestoneID != w.milestone || m.Total != w.total || m.Met != w.met {
			t.Fatalf("第 %d 条里程碑进度不对：want %s/%s %d/%d，got %+v", i, w.project, w.milestone, w.met, w.total, m)
		}
		if m.Name != "" || m.Status != "" || len(m.Unmet) != 0 || m.UnmetMore != 0 {
			t.Fatalf("第 %d 条里程碑只该留进度行，明细应压掉：%+v", i, m)
		}
	}
	for _, part := range []string{"kite_get_project", "projectId", "milestoneId"} {
		if !strings.Contains(pack.MilestonesFullRead, part) {
			t.Fatalf("取全量的办法缺少 %q：%q", part, pack.MilestonesFullRead)
		}
	}
	// 文字里绑定一节还在，或整节被让出但开头写明取回完整判据的工具；两者都没有才算丢。
	if !strings.Contains(pack.Text, "## 绑定的项目与里程碑") && !strings.Contains(pack.Text, "kite_get_project") {
		t.Fatalf("文字里既没有绑定里程碑，也没有取回完整判据的工具：%s", pack.Text[:min(len(pack.Text), 1200)])
	}

	// MCP 入口会过滤工具名后再装一次箱：状态与 4 行进度不能被第二次装箱弄丢。
	args, _ := json.Marshal(map[string]any{"actionId": id})
	got, err := a.agentToolCall(ctx, agentCredential{ID: "session:sLead", Owner: "userA", Scopes: agentScopes}, sessiontools.GetActionResumePack, args)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(got)
	if len(b) > resumePackMaxBytes {
		t.Fatalf("MCP 返回 %d 字节，超过 %d", len(b), resumePackMaxBytes)
	}
	var viaMCP actionResumePack
	if err = json.Unmarshal(b, &viaMCP); err != nil {
		t.Fatal(err)
	}
	if viaMCP.MilestonesStatus != "truncated" || len(viaMCP.Milestones) != 4 || viaMCP.Truncated["milestoneDetails"] != 4 {
		t.Fatalf("MCP 返回的里程碑进度被第二次装箱改坏：status=%q milestones=%d truncated=%v", viaMCP.MilestonesStatus, len(viaMCP.Milestones), viaMCP.Truncated)
	}
}

// 四个绑定里程碑的判据总数为 11/11/3/1。未达成判据的正文足够长，超限时有明细可压。
func boundMilestoneFixture() actionProjectFixture {
	return actionProjectFixture{
		projects: []ext.ExternalProject{{ID: "p-kite", Name: "云鸢"}, {ID: "p-robin", Name: "知更"}},
		milestones: map[string][]ext.ProjectMilestone{
			"p-kite":  {robinMilestoneWithCriteria("p-kite", "m1", 11, 3, 1), robinMilestoneWithCriteria("p-kite", "m2", 11, 7, 2)},
			"p-robin": {robinMilestoneWithCriteria("p-robin", "m3", 3, 1, 3), robinMilestoneWithCriteria("p-robin", "m4", 1, 0, 4)},
		},
	}
}

func robinMilestoneWithCriteria(project, id string, total, met, seq int) ext.ProjectMilestone {
	m := ext.ProjectMilestone{ProjectID: project, ID: id, Name: "里程碑 " + id, Status: "active", Seq: seq}
	for i := 1; i <= total; i++ {
		m.Criteria = append(m.Criteria, ext.ProjectCriterion{Code: fmt.Sprintf("C%d", i), Text: scaleSentence("判据", i, 80), Met: i <= met})
	}
	return m
}

// bindResumeMilestones 按给定 projects 写绑定；不引用逐条判据，保持 bindingView.criteria 为空，
// 与生产里只靠 milestones 掌握进度的形态一致。
func bindResumeMilestones(t *testing.T, a *App, id string, projects []any) {
	t.Helper()
	ctx := context.Background()
	task, err := a.loadCodenameTask(ctx, "userA", id)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"actionId": id, "expectedRevision": task.DossierRev, "binding": map[string]any{"projects": projects}})
	if _, err = a.agentToolCall(ctx, agentCredential{ID: "session:sLead", Owner: "userA", Scopes: agentScopes}, sessiontools.BindActionProject, raw); err != nil {
		t.Fatal(err)
	}
}

// seedResumeIntakes 直接落插单记录，把续接包顶过 24 KB；插单在让位顺序里排在里程碑明细之后，
// 所以断言的是「先压里程碑明细、再让插单」，而不是靠别的可选内容把包提前压下去。
func seedResumeIntakes(t *testing.T, a *App, taskID string, n, runes int) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < n; i++ {
		data, err := json.Marshal(actionIntake{
			Text:     scaleSentence("插单", i, runes),
			Source:   intakeSource{Kind: "user_message", Ref: fmt.Sprintf("s_scale_%d", i)},
			Recorder: "user",
			Triage:   intakeTriage{State: "pending"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = a.dossier.WriteActionRecord(ctx, ActionRecordWrite{
			Record: ActionWorkRecord{Owner: "userA", TaskID: taskID, Kind: "intake", ID: fmt.Sprintf("in_scale_%03d", i), Data: data},
			Idem:   &WriteKeyClaim{Key: fmt.Sprintf("scale-intake-%03d", i), Op: "intake", ArgsSHA: digest.JSON([]string{fmt.Sprint(i)})},
			Now:    time.Now().Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestResumePackPagesRequiredContentWhenOversize(t *testing.T) {
	ctx := context.Background()
	a := newTestApp()
	seedOwnedMachine(a, "userA", "m1", "")
	id := seedCodenameTask(t, a, "接力极端")
	seedResumeScale(t, a, id)
	now := time.Now()
	var want []int64
	for i := 0; i < 80; i++ {
		body := scaleSentence("待办", i, actionTodoBodyMaxRunes)
		row, _, err := upsertTodoForTest(ctx, a.dossier, ActionTodo{TaskID: id, Owner: "userA", Body: body, Who: "user", State: "open", CreatedAt: now, UpdatedAt: now})
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, row.ID)
	}
	longCovers := make([]LaneCover, 50)
	for i := range longCovers {
		longCovers[i] = LaneCover{Kind: "support", LaneKey: "J", Reason: strings.Repeat("理", 500)}
	}
	if _, err := a.dossier.UpsertLane(ctx, ActionLane{TaskID: id, Owner: "userA", LaneKey: "A-LONG", Contract: &LaneContract{Covers: longCovers}, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	maxCovers := make([]LaneCover, 50)
	for i := range maxCovers {
		maxCovers[i] = LaneCover{Kind: "robin_criterion", ProjectID: fmt.Sprintf("%03d%s", i, strings.Repeat("项", 157)),
			MilestoneID: fmt.Sprintf("%03d%s", i, strings.Repeat("段", 157)), Code: strings.Repeat("条", 64)}
	}
	if _, err := a.dossier.UpsertLane(ctx, ActionLane{TaskID: id, Owner: "userA", LaneKey: "A-MAX", Contract: &LaneContract{Covers: maxCovers}, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	pack, err := buildResumePackWithin(t, a, id)
	if err != nil || marshaledSize(t, pack) > resumePackMaxBytes {
		t.Fatalf("resume pack: %v, %d bytes", err, marshaledSize(t, pack))
	}
	at := slices.IndexFunc(pack.Continuations, func(c resumeContinuation) bool { return c.Section == "todos" })
	if at == -1 || pack.Continuations[at].Total != len(want) {
		t.Fatalf("todo continuations: %+v", pack.Continuations)
	}
	read := func(args resumeSectionArgs) (resumeSectionPage, error) {
		t.Helper()
		raw, _ := json.Marshal(args)
		value, err := a.agentToolCall(ctx, localSessionAgent("userA", "sLead"), sessiontools.GetActionResumePack, raw)
		if err != nil {
			return resumeSectionPage{}, err
		}
		page := value.(resumeSectionPage)
		if marshaledSize(t, page) > resumePackMaxBytes {
			t.Fatal("section exceeds resume budget")
		}
		return page, nil
	}
	first, err := read(pack.Continuations[at].Next.Arguments)
	if err != nil || first.Next == nil || len(first.Items) < 2 {
		t.Fatalf("first page: %+v %v", first.Next, err)
	}
	var got []int64
	for page := first; ; {
		for _, row := range page.Items {
			got = append(got, row.(resumeTodoMin).ID)
		}
		if page.Next == nil {
			break
		}
		page, err = read(page.Next.Arguments)
		if err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("todo ids = %v, want %v", got, want)
	}
	for i, item := range []any{first.Items[0], first.Items[len(first.Items)-1]} {
		todo := item.(resumeTodoMin)
		if _, err := a.dossier.SetTodoState(ctx, TodoStateChange{Owner: "userA", TaskID: id, TodoID: todo.ID, ExpectedVersion: todo.Version,
			State: "done", By: "user", Now: time.Now()}); err != nil {
			t.Fatal(err)
		}
		_, err := read(first.Next.Arguments)
		if i == 0 && err != nil || i == 1 && (err == nil || err.Error() != "resume_cursor_stale") {
			t.Fatalf("cursor after closing todo %d: %v", todo.ID, err)
		}
	}
	found := map[string]bool{}
	for args := (resumeSectionArgs{ActionID: id, Section: "lanes"}); ; {
		page, err := read(args)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range page.Items {
			lane := item.(resumeLaneView)
			if lane.LaneKey != "A-LONG" && lane.LaneKey != "A-MAX" {
				continue
			}
			raw, _ := json.Marshal(lane)
			var compact resumeLaneMin
			if len(raw) > 12288 || json.Unmarshal(raw, &compact) != nil || compact.Covers == nil || len(compact.Covers.Other) != 50 || !compact.Truncated {
				t.Fatalf("lane %s exceeds its budget or lost coverage: %d bytes", lane.LaneKey, len(raw))
			}
			for _, c := range compact.Covers.Other {
				if marshaledSize(t, c) > 200 || !c.Truncated || !utf8.ValidString(c.Code) {
					t.Fatalf("invalid compact cover: %+v", c)
				}
				if lane.LaneKey == "A-LONG" && utf8.RuneCountInString(c.Reason) > 40 {
					t.Fatal("support reason exceeds 40 runes")
				}
				if lane.LaneKey == "A-MAX" {
					pair, ok := page.MilestoneAliases[c.Alias]
					if !ok || !strings.HasSuffix(pair[0], "…") || !strings.HasSuffix(pair[1], "…") || !strings.HasSuffix(c.Code, "…") {
						t.Fatalf("unbounded coordinate: %+v alias=%v", c, pair)
					}
				}
			}
			found[lane.LaneKey] = true
		}
		if page.Next == nil {
			if len(found) != 2 {
				t.Fatalf("long lanes are missing: %v", found)
			}
			break
		}
		args = page.Next.Arguments
	}
}

// fullScaleApp 起一个完整夹具：lanes 路（另有夹具自带的路 J）、20 条自有条件、一个绑定里程碑含 20 条判据。
func fullScaleApp(t *testing.T, lanes int, project, milestone string) (*App, string, []ActionCriterion, resumeScaleProfile) {
	t.Helper()
	a := newTestApp()
	seedOwnedMachine(a, "userA", "m1", "")
	id := seedCodenameTask(t, a, "接力完整")
	rules := a.rules.(*memRuleRepo)
	rules.mu.Lock()
	owner := rules.ownerLocked("userA")
	for i := 1; i <= 20; i++ {
		scene, prefix := "host", "主持"
		if i > 12 {
			scene, prefix = "member", "成员"
		}
		id := fmt.Sprintf("scale-rule-%d", i)
		owner.rules[id] = AccountRule{ID: id, Owner: "userA", Seq: i, OneLine: fmt.Sprintf("%s%02d", prefix, i) + strings.Repeat("规", 56), Scenes: []string{scene}, State: ruleStateActive, Version: 1}
	}
	owner.nextSeq = 21
	rules.mu.Unlock()
	p := fullScale
	p.lanes, p.robinProject, p.robinMS = lanes, project, milestone
	bindResumeScale(t, a, id, project, milestone, p.bindTextRunes)
	return a, id, seedResumeProfile(t, a, id, p), p
}

// assertFullPack 核对一份续接包（JSON 与文字）：条件逐条在、绑定判据逐条在、每路最小名册齐全、总长不超限。
func assertFullPack(t *testing.T, name string, raw []byte, pack actionResumePack, want []ActionCriterion, p resumeScaleProfile) {
	t.Helper()
	if pack.Rules == nil || pack.Rules.Tokens > rulesBlockTokenBudget {
		t.Fatalf("%s：主持守则缺失或超预算：%+v", name, pack.Rules)
	}
	if p.lanes == 34 && (pack.Truncated["rules"] == 0 || len(pack.Rules.Items) != 0 || !strings.Contains(pack.Text, "另有 #")) {
		t.Fatalf("%s：满载时守则应降为编号且不能记成全文已带上：rules=%+v truncated=%v", name, pack.Rules, pack.Truncated)
	}
	start := strings.Index(pack.Text, "## 守则（主持）")
	if start < 0 {
		t.Fatalf("%s：主持守则段缺失", name)
	}
	section := pack.Text[start:]
	if end := strings.Index(section, "\n## "); end >= 0 {
		section = section[:end]
	}
	ids := map[string]bool{}
	for _, word := range strings.Fields(section) {
		ids[word] = true
	}
	for i := 1; i <= 20; i++ {
		present := ids[fmt.Sprintf("#%d", i)]
		if (i <= 12 && !present) || (i > 12 && (present || strings.Contains(section, fmt.Sprintf("成员%02d", i)))) {
			t.Fatalf("%s：守则 %d 未正确按主持场景保留或排除：%s", name, i, section)
		}
	}
	if len(raw) > resumePackMaxBytes {
		t.Fatalf("%s：续接包 %d 字节，超过 %d（truncated=%v）", name, len(raw), resumePackMaxBytes, pack.Truncated)
	}
	if len(pack.Criteria) != len(want) {
		t.Fatalf("%s：自有条件 %d 条，应 %d 条", name, len(pack.Criteria), len(want))
	}
	for i, c := range want {
		got := pack.Criteria[i]
		if got.ID != c.ID || got.Version != c.Version || got.State != c.State || got.Title == "" || got.Progress == nil {
			t.Fatalf("%s：第 %d 条条件必备内容不全：want %s v%d，got %+v", name, i, c.ID, c.Version, got)
		}
		if !strings.Contains(pack.Text, fmt.Sprintf("[%s v%d]", c.ID, c.Version)) {
			t.Fatalf("%s：文字里没有条件 %s v%d", name, c.ID, c.Version)
		}
	}
	if len(pack.BindingView.Criteria) != scaleCriteria {
		t.Fatalf("%s：绑定判据 %d 条，应 %d 条", name, len(pack.BindingView.Criteria), scaleCriteria)
	}
	for i := 1; i <= scaleCriteria; i++ {
		ref := fmt.Sprintf("[%s/%s/C%d]", p.robinProject, p.robinMS, i)
		if alias := aliasLookup(pack.MilestoneAliases)[[2]string{p.robinProject, p.robinMS}]; alias != "" {
			ref = fmt.Sprintf("[%s/C%d]", alias, i) // 最小档：写别名，别名表在 JSON 的 milestoneAliases
		}
		if !strings.Contains(pack.Text, ref) {
			t.Fatalf("%s：文字里没有绑定判据 %s（别名表 %v）", name, ref, pack.MilestoneAliases)
		}
	}
	lanes := map[string]resumeLaneView{}
	for _, l := range pack.Lanes {
		lanes[l.LaneKey] = l
	}
	if len(lanes) != p.lanes+1 || pack.Truncated["lanes"] != 0 {
		t.Fatalf("%s：路数 %d，应 %d（含 J）；truncated=%v", name, len(lanes), p.lanes+1, pack.Truncated)
	}
	for i := 0; i <= p.lanes; i++ {
		key, sid := scaleLaneKeySession(i)
		l, ok := lanes[key]
		if !ok || l.Status == "" || l.Session == nil || l.Session.SessionID != sid || l.Session.State == "" ||
			len(l.Covers) != p.covers || l.ReportDoc != exactReportPath(key, p.reportRunes) {
			t.Fatalf("%s：路 %s 的最小名册不全：%+v", name, key, l)
		}
		local, robin := 0, 0
		for _, c := range l.Covers {
			switch {
			case c.Kind == "local_criterion" && c.Code != "":
				local++
			case c.Kind == "robin_criterion" && c.ProjectID == p.robinProject && c.MilestoneID == p.robinMS && c.Code != "":
				robin++
			}
		}
		if local != p.covers-1 || robin != 1 {
			t.Fatalf("%s：路 %s 的覆盖坐标不全：自有 %d 条、知更 %d 条（应 %d + 1）：%+v", name, key, local, robin, p.covers-1, l.Covers)
		}
		if !strings.Contains(pack.Text, "成员 "+key) || !strings.Contains(pack.Text, sid) {
			t.Fatalf("%s：文字名册里没有路 %s 或它的会话编号", name, key)
		}
	}
	if _, ok := lanes["J"]; !ok {
		t.Fatalf("%s：成员 J 丢了", name)
	}
	if !strings.Contains(pack.Text, "## 还开着的待办") || !strings.HasSuffix(pack.Text, "每做一个裁定、派出、审查、合入，都记一条运行记录。") {
		t.Fatalf("%s：文字的待办与「接手第一步」必须完整在末尾", name)
	}
}

// fullScaleViaBoth 在 buildResumePack 与 MCP 入口两条路上各断言一遍。
func fullScaleViaBoth(t *testing.T, a *App, id string, want []ActionCriterion, p resumeScaleProfile) int {
	t.Helper()
	pack, err := buildResumePackWithin(t, a, id)
	if err != nil {
		t.Fatalf("build：%v", err)
	}
	raw, _ := json.Marshal(pack)
	// 按线上读回的形态断言：紧凑名册里的别名覆盖要能完整还原成项目 / 里程碑 / 判据编号。
	var decoded actionResumePack
	if err = json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	assertFullPack(t, "build", raw, decoded, want, p)

	args, _ := json.Marshal(map[string]any{"actionId": id})
	got, err := a.agentToolCall(context.Background(), agentCredential{ID: "session:sLead", Owner: "userA", Scopes: agentScopes}, sessiontools.GetActionResumePack, args)
	if err != nil {
		t.Fatalf("mcp：%v", err)
	}
	b, _ := json.Marshal(got)
	var viaMCP actionResumePack
	if err = json.Unmarshal(b, &viaMCP); err != nil {
		t.Fatal(err)
	}
	assertFullPack(t, "mcp", b, viaMCP, want, p)
	return len(raw)
}

// 生产形态：项目、里程碑编号都是 36 字符的长编号。
const (
	prodProjectID   = "prj-f2a4d36e0f7fcbbf18090c456e958bdd"
	prodMilestoneID = "mls-e1a8f04fe139a8a3c219b596fb41cf5a"
)

// 主持给的完整规模（生产形态长编号）：20 条条件 + 绑定里程碑 20 条判据 + 35 路各挂实时会话（最近进展、3 条覆盖、报告路径、交付）。
func TestResumePackFullScaleThirtyFiveLanesFit(t *testing.T) {
	a, id, want, p := fullScaleApp(t, 34, prodProjectID, prodMilestoneID)
	size := fullScaleViaBoth(t, a, id, want, p)
	t.Logf("35 路偏重夹具：%d / %d 字节，余量 %d 字节", size, resumePackMaxBytes, resumePackMaxBytes-size)
}

// 生产 11-06：「智能体顺手」42 个对话，必备名册装不下 24 KB，「继续」与 get_action_resume_pack 都报失败。
// 60 路里只有 5 路还在跑：已收尾的只留路编号，在跑的路名册一项不少，整包装得下。
func TestResumePackManyFinishedLanesStillFits(t *testing.T) {
	a := newTestApp()
	seedOwnedMachine(a, "userA", "m1", "")
	id := seedCodenameTask(t, a, "接力六十路")
	p := fullScale
	p.lanes, p.live, p.robinProject, p.robinMS = 59, false, prodProjectID, prodMilestoneID
	bindResumeScale(t, a, id, prodProjectID, prodMilestoneID, p.bindTextRunes)
	seedResumeProfile(t, a, id, p)
	live := map[string]bool{}
	for i := 1; i <= 5; i++ {
		key, sid := scaleLaneKeySession(i)
		a.sessions.NoteDispatch(sid, sessionDispatch{BySession: "sLead", TaskID: id, TaskRole: taskRoleMember, TaskLane: key})
		seedTUISession(t, a, "m1", sid, "claude-code")
		live[key] = true
	}
	args, _ := json.Marshal(map[string]any{"actionId": id})
	got, err := a.agentToolCall(context.Background(), agentCredential{ID: "session:sLead", Owner: "userA", Scopes: agentScopes}, sessiontools.GetActionResumePack, args)
	if err != nil {
		t.Fatalf("续接包应装得下：%v", err)
	}
	raw, _ := json.Marshal(got)
	if len(raw) > resumePackMaxBytes {
		t.Fatalf("续接包 %d 字节，超过 %d", len(raw), resumePackMaxBytes)
	}
	var pack actionResumePack
	if err = json.Unmarshal(raw, &pack); err != nil {
		t.Fatal(err)
	}
	kept := map[string]bool{}
	for _, l := range pack.Lanes {
		kept[l.LaneKey] = true
	}
	for key := range live {
		if !kept[key] {
			t.Fatalf("在跑的路 %s 被收成了编号：lanes=%d finished=%v", key, len(pack.Lanes), pack.FinishedLanes)
		}
	}
	if n := pack.Truncated["finishedLanes"]; n == 0 || len(pack.Lanes)+n != p.lanes+1 {
		t.Fatalf("路数对不上：名册 %d 路 + 收起 %d 路，应共 %d 路", len(pack.Lanes), n, p.lanes+1)
	}
	if !strings.Contains(pack.Text, "已收尾的") {
		t.Fatal("文字里没交代已收尾的路去哪读")
	}
	at := slices.IndexFunc(pack.Continuations, func(c resumeContinuation) bool { return c.Section == "lanes" })
	if at < 0 || pack.Continuations[at].Total != p.lanes+1 || pack.Continuations[at].Shown != len(pack.Lanes) {
		t.Fatalf("finished lanes continuation: %+v", pack.Continuations)
	}
}
