package relay

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/jsonx"
)

const actionRetroPath = "报告/复盘.md"

// retroSection 是一节复盘：ID 对应 agenttext 的 retro.section.<id>，Name 是中文节名（也是库里 Missing 的取值，
// 接口不变）；英文标题可用其别名。
type retroSection struct {
	ID   string
	Name string
}

var retroSections = []retroSection{
	{ID: "goals", Name: "目标对照"},
	{ID: "cost", Name: "花费"},
	{ID: "failures", Name: "失效模式"},
	{ID: "good_bad", Name: "做得好与不好"},
	{ID: "dispatch", Name: "派活策略评估"},
	{ID: "improvements", Name: "改进项"},
}

// retroIsImprovementsHeader 认改进项表头：中文「改进项 + 落点」，或英文 Improvement + Target。
func retroIsImprovementsHeader(line string) bool {
	lower := strings.ToLower(line)
	if strings.Contains(line, "改进项") && strings.Contains(line, "落点") {
		return true
	}
	return strings.Contains(lower, "improvement") && strings.Contains(lower, "target")
}

// retroSectionHeading 认一节标题：含中文节名，或不区分大小写地含英文别名。
func retroSectionHeading(heading string) string {
	lower := strings.ToLower(heading)
	for _, section := range retroSections {
		if strings.Contains(heading, section.Name) {
			return section.Name
		}
	}
	if strings.Contains(heading, "做得好") && strings.Contains(heading, "做得不好") {
		return "做得好与不好"
	}
	for _, section := range retroSections {
		if strings.Contains(lower, strings.ToLower(retroSectionNameEn(section.ID, heading))) {
			return section.Name
		}
	}
	// 「做得好与不好」的英文判据不是整名匹配：同时含 went well 与 didn't / did not。
	if strings.Contains(lower, "went well") && (strings.Contains(lower, "didn't") || strings.Contains(lower, "did not")) {
		return "做得好与不好"
	}
	return ""
}

// retroSectionNameEn 是英文别名的匹配串；只用英文名的小写形态做 contains，短名足够认出来。
func retroSectionNameEn(id, _ string) string {
	switch id {
	case "goals":
		return "goals vs outcome"
	case "cost":
		return "cost"
	case "failures":
		return "failure modes"
	case "good_bad":
		return "what went well"
	case "dispatch":
		return "dispatch review"
	case "improvements":
		return "improvements"
	}
	return ""
}

// retroSectionLocalized 把一节的中文名换成收件语言的节名；认不出原样返回。
func retroSectionLocalized(loc agenttext.Locale, name string) string {
	for _, section := range retroSections {
		if section.Name == name {
			return agenttext.T(loc, "retro.section."+section.ID, nil)
		}
	}
	return name
}

// retroSectionsLocalized 是六节在收件语言里的名字。
func retroSectionsLocalized(loc agenttext.Locale) []string {
	out := make([]string, len(retroSections))
	for i, section := range retroSections {
		out[i] = agenttext.T(loc, "retro.section."+section.ID, nil)
	}
	return out
}

var retroHeading = regexp.MustCompile(`^#{1,6}\s+(.+)$`)
var retroListItem = regexp.MustCompile(`^(?:[-*+]\s+|[0-9]+[.)、]\s*)`)
var retroDestination = regexp.MustCompile(`(?:mls-|pli-|ppl-)[A-Za-z0-9_-]+|(?:Skill|skill)(?:@|\s+v)[0-9]+|skill:[A-Za-z0-9_-]+@[0-9]+|交接[^\n]*第\s*[0-9]+\s*项`)
var retroMemoryID = regexp.MustCompile(`mem_[A-Za-z0-9_-]+`)

// 交接单落点：改进项里写出本行动档案里的交接文件路径。文件必须真的存在。
var retroHandoffDoc = regexp.MustCompile(`(?:交接单/|交接/|报告/交接)[^\s「」『』，,；;、)）]*\.md`)

// 改进项不合格的原因。码和网页 409 的 retro.code 对应：无落点 / 交接文件找不到 → retro_improvement_target_required，
// 记忆问题各有自己的码。
const (
	retroReasonNoTarget        = "no_target"
	retroReasonHandoffNotFound = "handoff_doc_not_found"
	retroReasonMemoryNotFound  = "memory_not_found"
	retroReasonMemoryStale     = "memory_not_updated"
)

// retroAllowedTargets 是错误里告诉智能体的合格落点写法，也是 Skill「复盘」段的同一套口径。
func (a *App) retroAllowedTargets() string {
	return agenttext.T(agenttext.ZH, "runtime.retro.allowed_targets", agenttext.P{
		"target": a.textOverlay.Unit("eco.rt.retro.robin_target", nil),
	})
}

// retroItemProblem 是一条改进项不合格的具体情况。Item 是序号（从 1 起），Text 是该条开头，Ref 是它引用的记忆或交接文件。
type retroItemProblem struct {
	Item   int    `json:"item"`
	Reason string `json:"reason"`
	Text   string `json:"text,omitempty"`
	Ref    string `json:"ref,omitempty"`
}

// forcedEndFact 记一次强制结束：谁、从哪选的、跳过了哪些门（码）。DecisionID 只有决策卡来的才有。
type forcedEndFact struct {
	DecisionID string    `json:"decisionId,omitempty"`
	By         string    `json:"by"`
	Via        string    `json:"via"`
	At         time.Time `json:"at"`
	Skipped    []string  `json:"skipped,omitempty"`
}

type retroDocProof struct {
	Path    string `json:"path"`
	Version int    `json:"version"`
	SHA256  string `json:"sha256"`
}

type actionRetroCheck struct {
	Doc          *retroDocProof `json:"doc,omitempty"`
	Code         string         `json:"code,omitempty"`
	Missing      []string       `json:"missing,omitempty"`
	InvalidItems []int          `json:"invalidItems,omitempty"`
	// ItemProblems 逐条写明哪条改进项为什么不合格。网页和 MCP 读同一份：网页用 invalidItems 画序号，智能体读这里。
	ItemProblems []retroItemProblem `json:"itemProblems,omitempty"`
	Forced       *forcedEndFact     `json:"forced,omitempty"`

	allowedTargets string
}

func retroBodies(text string) map[string]string {
	out := map[string]string{}
	section := ""
	for _, line := range strings.Split(text, "\n") {
		if heading := retroHeading.FindStringSubmatch(strings.TrimSpace(line)); heading != nil {
			matched := retroSectionHeading(heading[1])
			if matched != "" {
				section = matched
				continue
			}
			if strings.HasPrefix(strings.TrimSpace(line), "## ") || strings.HasPrefix(strings.TrimSpace(line), "# ") {
				section = ""
			}
		}
		if section != "" {
			out[section] += line + "\n"
		}
	}
	return out
}

func retroImprovements(body string) []string {
	var items []string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "|") {
			if strings.Contains(line, "---") || retroIsImprovementsHeader(line) {
				continue
			}
			items = append(items, line)
		} else if retroListItem.MatchString(line) || len(items) == 0 {
			items = append(items, line)
		} else {
			items[len(items)-1] += " " + line
		}
	}
	return items
}

func (a *App) validateRetroText(ctx context.Context, t AgentTask, text string) (actionRetroCheck, error) {
	out := actionRetroCheck{}
	bodies := retroBodies(text)
	for _, section := range retroSections {
		if strings.TrimSpace(bodies[section.Name]) == "" {
			out.Missing = append(out.Missing, section.Name)
		}
	}
	if len(out.Missing) > 0 {
		out.Code = "retro_required"
		return out, nil
	}
	items := retroImprovements(bodies["改进项"])
	if len(items) == 0 {
		return actionRetroCheck{Code: "retro_required", Missing: []string{"改进项"}}, nil
	}
	var problems []retroItemProblem
	for i, item := range items {
		found, err := a.retroItemProblems(ctx, t, i+1, item)
		if err != nil {
			return out, err
		}
		problems = append(problems, found...)
	}
	if len(problems) == 0 {
		return out, nil
	}
	out.ItemProblems = problems
	out.allowedTargets = a.retroAllowedTargets()
	// 网页只认一个码加一组序号：记忆问题优先（只带那一条），其余合并成「没写明落点」。
	for _, p := range problems {
		switch p.Reason {
		case retroReasonMemoryNotFound:
			out.Code, out.InvalidItems = "retro_memory_not_found", []int{p.Item}
			return out, nil
		case retroReasonMemoryStale:
			out.Code, out.InvalidItems = "retro_memory_not_updated", []int{p.Item}
			return out, nil
		}
	}
	out.Code = "retro_improvement_target_required"
	for _, p := range problems {
		if len(out.InvalidItems) == 0 || out.InvalidItems[len(out.InvalidItems)-1] != p.Item {
			out.InvalidItems = append(out.InvalidItems, p.Item)
		}
	}
	return out, nil
}

// retroItemProblems 核对一条改进项的落点，返回它不合格的地方（合格返回空）。
// 写了记忆标识的按记忆核对；没写记忆的，要有项目管理应用 / Skill 落点，或一个已存在的交接文件。
func (a *App) retroItemProblems(ctx context.Context, t AgentTask, n int, item string) ([]retroItemProblem, error) {
	head := retroItemHead(item)
	var out []retroItemProblem
	mems := retroMemoryID.FindAllString(item, -1)
	for _, id := range mems {
		m, found, err := a.memories.Get(ctx, t.Owner, id)
		if err != nil {
			return nil, err
		}
		if !found {
			out = append(out, retroItemProblem{Item: n, Reason: retroReasonMemoryNotFound, Text: head, Ref: id})
		} else if m.UpdatedAt.Before(t.CreatedAt) || m.UpdatedAt.After(time.Now()) {
			out = append(out, retroItemProblem{Item: n, Reason: retroReasonMemoryStale, Text: head, Ref: id})
		}
	}
	if len(mems) > 0 || retroDestination.MatchString(item) {
		return out, nil
	}
	if path := retroHandoffDoc.FindString(item); path != "" {
		_, found, err := a.dossier.GetDoc(ctx, t.Owner, t.ID, path, 0)
		if err != nil {
			return nil, err
		}
		if found {
			return nil, nil
		}
		return []retroItemProblem{{Item: n, Reason: retroReasonHandoffNotFound, Text: head, Ref: path}}, nil
	}
	return []retroItemProblem{{Item: n, Reason: retroReasonNoTarget, Text: head}}, nil
}

func retroItemHead(item string) string {
	item = strings.TrimSpace(retroListItem.ReplaceAllString(strings.TrimSpace(item), ""))
	if r := []rune(item); len(r) > 30 {
		return string(r[:30]) + "…"
	}
	return item
}

// Hint 是交给智能体的下一步：哪里不合格、怎么补。网页 409 不用它（网页按码和序号自己查文案）。
func (c actionRetroCheck) Hint(loc agenttext.Locale) string {
	sep := agenttext.T(loc, "retro.prompt.list_sep", nil)
	switch c.Code {
	case "retro_missing":
		return agenttext.T(loc, "retro.prompt.missing", agenttext.P{
			"path":     actionRetroPath,
			"sections": strings.Join(retroSectionsLocalized(loc), sep),
		})
	case "retro_required":
		missing := make([]string, len(c.Missing))
		for i, name := range c.Missing {
			missing[i] = retroSectionLocalized(loc, name)
		}
		return agenttext.T(loc, "retro.prompt.incomplete", agenttext.P{
			"path":     actionRetroPath,
			"sections": strings.Join(missing, sep),
		})
	}
	if len(c.ItemProblems) == 0 {
		return ""
	}
	var parts []string
	for _, p := range c.ItemProblems {
		var why string
		switch p.Reason {
		case retroReasonMemoryNotFound:
			why = "引用的记忆 " + p.Ref + " 在本账号里找不到"
		case retroReasonMemoryStale:
			why = "引用的记忆 " + p.Ref + " 不是本会话期间写入或更新的"
		case retroReasonHandoffNotFound:
			why = "写的交接文件 " + p.Ref + " 在本会话档案里不存在"
		default:
			why = "没有写出可识别的落点"
		}
		part := "第 " + strconv.Itoa(p.Item) + " 条"
		if p.Text != "" {
			part += "（" + p.Text + "）"
		}
		parts = append(parts, part+why)
	}
	return actionRetroPath + " 的改进项里有 " + strconv.Itoa(len(c.ItemProblems)) + " 处不合格：" + strings.Join(parts, "；") + "。" +
		c.allowedTargets + "。只改上面列出的条目，改完再结束；确认票过期就重新预览。"
}

// forceEndDecisionID 沿用改版前「跳过复盘」卡的编号，已经发出的卡不会变成第二张。
func forceEndDecisionID(t AgentTask) string {
	return "av_retro_" + digest.JSON([]string{t.Owner, t.ID})[:32]
}

func (a *App) checkActionRetro(ctx context.Context, t AgentTask) (actionRetroCheck, error) {
	if !t.hasCodename() {
		return actionRetroCheck{}, nil
	}
	doc, found, err := a.dossier.GetDoc(ctx, t.Owner, t.ID, actionRetroPath, 0)
	if err != nil {
		return actionRetroCheck{}, err
	}
	text := ""
	if found {
		text = string(doc.Content)
	}
	out, err := a.validateRetroText(ctx, t, text)
	if !found {
		out.Code = "retro_missing"
	}
	if err == nil && out.Code == "" && found {
		out.Doc = &retroDocProof{Path: doc.Path, Version: doc.Version, SHA256: doc.SHA256}
	}
	return out, err
}

// forceEndDecision 读用户在决策卡上是否选了「强制结束」；没选（或卡还没答）返回 nil。
func (a *App) forceEndDecision(ctx context.Context, t AgentTask) (*forcedEndFact, error) {
	d, found, err := a.decisions.GetDecision(ctx, t.Owner, forceEndDecisionID(t))
	if err != nil {
		return nil, err
	}
	if !found || d.TaskID != t.ID || d.Status != decisionAnswered || d.ResolvedBy != decisionByUser || d.ResolvedAt == nil {
		return nil, nil
	}
	if relayChoiceIs(d, "force_end.force") {
		return &forcedEndFact{DecisionID: d.ID, By: d.ResolvedBy, Via: d.ResolvedVia, At: *d.ResolvedAt}, nil
	}
	return nil, nil
}

func (a *App) requestActionForceEnd(ctx context.Context, c agentCredential, raw []byte) (any, error) {
	var p dossierTarget
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errInvalidArguments
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p)
	if err != nil {
		return nil, err
	}
	if err = a.authorizeDossierWrite(t, a.dossierActorOf(c), ""); err != nil {
		return nil, err
	}
	if t.EndedAt != nil {
		return nil, errors.New("action_not_writable")
	}
	d := AgentDecision{ID: forceEndDecisionID(t), Owner: t.Owner, TaskID: t.ID, SessionID: t.MainSessionID, AskerCredential: c.ID,
		Question: "这场会话还有没完成的条件或复盘，要强制结束吗？", Context: "强制结束会跳过所有没完成的检查，并记下这是你的选择；会话报告和历史仍保留。", Options: relayChoiceLabels("force_end"), Persistent: true, CreatedAt: time.Now().UTC()}
	if sess, ok := a.sessions.Get(t.MainSessionID); ok {
		d.MachineID = sess.MachineID
	}
	card, created, err := a.decisions.CreateDecision(ctx, d)
	if err != nil {
		return nil, err
	}
	if created {
		a.publishDecisionCard(t, card)
	}
	return map[string]any{"status": "needs_user_decision", "decisionId": card.ID, "actionId": t.ID}, nil
}
