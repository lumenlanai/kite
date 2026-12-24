package relay

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

// Linked work is what one key of the association table looks like right now:
// only the member's own sessions and actions, counted and described without
// reading any conversation.

const (
	linkedViewSummary  = "summary"
	linkedViewSessions = "sessions"
	linkedViewCovers   = "covers"
	linkedViewCover    = "cover"

	linkedPageDefault = 20
	linkedPageMax     = 50
	linkedTodoLimit   = 21
	linkedDecisionMax = 200
	linkedAttention   = 20
	linkedTitleRunes  = 200

	linkedUnavailable = "unavailable"
	linkedEnded       = "ended"
	linkedOffline     = "offline"
	linkedWaiting     = "waiting"
	linkedRunning     = "running"
	linkedStalled     = "stalled"
	linkedIdle        = "idle"
)

type linkedQuery struct {
	Key         string `json:"key"`
	View        string `json:"view"`
	MilestoneID string `json:"milestoneId"`
	Cover       string `json:"cover"`
	After       string `json:"after"`
	Limit       int    `json:"limit"`
}

type linkedAction struct {
	task  AgentTask
	link  wire.AppLinkedAction
	lanes []ActionLane
}

type linkedSessionFact struct {
	id string
	s  Session
	// held is false for a linked session no longer in memory; it is looked up
	// only when a page shows it.
	held    bool
	state   string
	waiting *sessionWaiting
	roles   []string
	covers  []string
	lane    *ActionLane
}

type linkedSet struct {
	member      string
	links       wire.AppLinks
	milestoneID string
	actions     []linkedAction
	sessions    []linkedSessionFact
	unavailable []string
}

func (set *linkedSet) miss(source string) {
	set.unavailable = unionText(set.unavailable, []string{source})
}

type linkedWorkRequest struct {
	App string `json:"app"`
	linkedQuery
}

// parseLinkedWork refuses anything off the list before anything is looked up.
func parseLinkedWork(raw json.RawMessage) (linkedWorkRequest, error) {
	var in linkedWorkRequest
	if decodeActionArguments(raw, &in) != nil {
		return in, addonProblem{Code: "mcp_input_invalid"}
	}
	return in, in.normalize()
}

// linkedWorkTool serves kite_get_linked_work: an application reads its own
// table, an agent names the application.
func (a *App) linkedWorkTool(ctx context.Context, who mcpCaller, in linkedWorkRequest) (any, error) {
	install, err := a.appDataInstall(ctx, who, in.App)
	if err != nil {
		return nil, err
	}
	return a.linkedWork(ctx, who.member, install.ID, in.linkedQuery)
}

func (q *linkedQuery) normalize() error {
	if q.View == "" {
		q.View = linkedViewSummary
	}
	if q.Limit == 0 {
		q.Limit = linkedPageDefault
	}
	views := []string{linkedViewSummary, linkedViewSessions, linkedViewCovers, linkedViewCover}
	if !strings.HasPrefix(q.Key, appLinksPrefix) || !slices.Contains(views, q.View) || q.Limit < 1 || q.Limit > linkedPageMax ||
		q.View == linkedViewCover && q.Cover == "" {
		return addonProblem{Code: "mcp_input_invalid"}
	}
	if q.After != "" {
		if n, err := strconv.Atoi(q.After); err != nil || n < 0 {
			return addonProblem{Code: "mcp_input_invalid", Field: "after"}
		}
	}
	return nil
}

func (a *App) linkedWork(ctx context.Context, member, installID string, q linkedQuery) (wire.LinkedWork, error) {
	doc, err := a.loadAppLinks(ctx, member, installID)
	if err != nil {
		return wire.LinkedWork{}, err
	}
	set := &linkedSet{member: member, links: doc.Values[q.Key], milestoneID: q.MilestoneID}
	a.gatherLinkedActions(ctx, set)
	a.gatherLinkedSessions(set)
	out := wire.LinkedWork{ObservedAt: linkedTime(time.Now()), UnmatchedByRole: map[string]int{}}
	countLinkedWork(set, &out)
	a.linkedAttentionOf(ctx, set, &out)
	switch q.View {
	case linkedViewSessions:
		out.Sessions, out.NextAfter = a.linkedSessionPage(ctx, set, set.sessions, q)
	case linkedViewCovers:
		pulls := linkedPulls(set)
		out.Covers, out.Pulls = linkedCovers(set, pulls), pulls
	case linkedViewCover:
		a.linkedCoverDetail(ctx, set, q, &out)
	}
	out.UnavailableSources = append([]string{}, set.unavailable...)
	return out, nil
}

func (a *App) gatherLinkedActions(ctx context.Context, set *linkedSet) {
	for _, link := range set.links.Actions {
		task, ok, err := a.ownLinkedAction(ctx, set.member, link.ID)
		if err != nil {
			set.miss("actions")
		}
		if !ok {
			continue
		}
		action := linkedAction{task: task, link: link}
		if a.dossier != nil && task.hasCodename() {
			lanes, err := a.dossier.ListLanes(ctx, set.member, task.ID)
			if err != nil {
				set.miss("lanes")
			}
			// A full list may have left some out.
			if len(lanes) >= laneListLimit {
				set.miss("lanes")
			}
			action.lanes = lanes
		}
		set.actions = append(set.actions, action)
	}
}

// laneCovers is what a member task works on: what the table says for it, else
// what its own contract says about this milestone. A dropped task works on
// nothing.
func laneCovers(action linkedAction, lane ActionLane, milestoneID string) []string {
	if lane.Status == laneStatusDropped {
		return nil
	}
	if covers, written := action.link.Lanes[lane.LaneKey]; written {
		return covers
	}
	var covers []string
	if lane.Contract != nil && milestoneID != "" {
		for _, c := range lane.Contract.Covers {
			if c.MilestoneID == milestoneID && c.Code != "" {
				// A contract does not limit how long its codes are.
				code := strings.ToValidUTF8(c.Code[:min(len(c.Code), appLinkTextBytes)], "")
				covers = unionText(covers, []string{code})
			}
		}
	}
	return covers
}

// gatherLinkedSessions takes the linked sessions and those of linked actions
// from memory without copying or sorting the whole store.
func (a *App) gatherLinkedSessions(set *linkedSet) {
	direct := map[string]wire.AppLinkedSession{}
	for _, link := range set.links.Sessions {
		direct[link.ID] = link
	}
	tasks := map[string]linkedAction{}
	for _, action := range set.actions {
		tasks[action.task.ID] = action
	}
	picked := a.sessions.Select(func(s *Session) bool {
		_, linked := direct[s.ID]
		_, member := tasks[s.TaskID]
		return linked || s.TaskID != "" && member
	})
	slices.SortFunc(picked, func(x, y Session) int { return cmp.Compare(x.ID, y.ID) })
	held := map[string]bool{}
	for _, s := range picked {
		held[s.ID] = true
		link, linked := direct[s.ID]
		if !a.ownsLiveSession(set.member, s) {
			if linked {
				set.sessions = append(set.sessions, linkedSessionFact{id: s.ID, held: true, state: linkedUnavailable})
			}
			continue
		}
		fact := linkedSessionFact{id: s.ID, s: s, held: true, roles: link.Roles, covers: link.Covers}
		if action, ok := tasks[s.TaskID]; ok {
			at := slices.IndexFunc(action.lanes, func(l ActionLane) bool { return l.LaneKey == s.TaskLane })
			if at >= 0 {
				fact.lane = &action.lanes[at]
				fact.covers = unionText(fact.covers, laneCovers(action, action.lanes[at], set.milestoneID))
			}
		}
		set.sessions = append(set.sessions, fact)
	}
	for _, link := range set.links.Sessions {
		if !held[link.ID] {
			set.sessions = append(set.sessions, linkedSessionFact{id: link.ID, roles: link.Roles, covers: link.Covers})
		}
	}
	a.describeLinkedStates(set)
}

// describeLinkedStates looks at approvals and reviews for the picked sessions
// only.
func (a *App) describeLinkedStates(set *linkedSet) {
	idx := sessionPendingIndex{approvals: map[string]bool{}, reviews: map[string]bool{}}
	for _, v := range a.approvals.Pending() {
		idx.approvals[v.Req.SessionID] = true
	}
	for _, v := range a.reviews.Pending() {
		idx.reviews[v.Req.SessionID] = true
	}
	for i := range set.sessions {
		fact := &set.sessions[i]
		if !fact.held || fact.state == linkedUnavailable {
			continue
		}
		waiting := a.sessionWaitingOf(fact.s, idx)
		if fact.state = a.linkedSessionState(fact.s, waiting); fact.state == linkedWaiting {
			fact.waiting = waiting
		}
	}
}

// linkedSessionState takes the first that applies. A question queued behind the
// current turn does not stop the session.
func (a *App) linkedSessionState(s Session, waiting *sessionWaiting) string {
	switch {
	case s.EndedAt != nil || s.Phase == wire.PhaseEnded:
		return linkedEnded
	case s.SuspendedAt != nil || !a.hub.DaemonOnline(s.MachineID):
		return linkedOffline
	case waiting != nil && !(waiting.Reason == "question" && waiting.QuestionMode == "queued"):
		return linkedWaiting
	case s.Phase == wire.PhaseTurnRunning || s.Phase == wire.PhasePreparing:
		return linkedRunning
	case s.Phase == wire.PhaseTurnFailed:
		return linkedStalled
	}
	return linkedIdle
}

func countLinkedWork(set *linkedSet, out *wire.LinkedWork) {
	for _, fact := range set.sessions {
		// A link no longer in memory may be long gone; it is not work to match.
		if fact.held && fact.state != linkedUnavailable && len(fact.covers) == 0 {
			roles := fact.roles
			if len(roles) == 0 {
				roles = []string{""}
			}
			for _, role := range roles {
				out.UnmatchedByRole[role]++
			}
		}
		switch fact.state {
		case linkedRunning:
			out.Counts.Running++
		case linkedWaiting:
			out.Counts.Waiting++
		case linkedStalled:
			out.Counts.Stalled++
		case linkedOffline:
			// Only work cut off half way counts; a finished session on a
			// computer that is off is just inactive.
			if fact.s.Phase == wire.PhaseTurnRunning || fact.s.Phase == wire.PhasePreparing || fact.s.Phase == wire.PhaseTurnFailed {
				out.Counts.Offline++
			} else {
				out.Counts.Inactive++
			}
		default:
			out.Counts.Inactive++
		}
	}
	for _, action := range set.actions {
		for _, lane := range action.lanes {
			if lane.Status == laneStatusBlocked {
				out.Counts.BlockedLanes++
			}
		}
	}
}

func linkedTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// linkedText is what of a title or summary may leave: masked, then shortened.
func linkedText(text string) string {
	runes := []rune(redact.String(text))
	return string(runes[:min(len(runes), linkedTitleRunes)])
}

func linkedSince(fact linkedSessionFact) time.Time {
	s := fact.s
	switch {
	case fact.state == linkedWaiting && s.PhaseWaitStartedAt != nil:
		return *s.PhaseWaitStartedAt
	case s.PhaseAt > 0:
		return time.UnixMilli(s.PhaseAt)
	}
	return s.UpdatedAt
}

func (a *App) linkedAttentionOf(ctx context.Context, set *linkedSet, out *wire.LinkedWork) {
	items := []wire.LinkedAttention{}
	asked := map[string]bool{}
	a.linkedDecisions(ctx, set, &items, asked, out)
	listed := len(items)
	for _, fact := range set.sessions {
		if fact.state == linkedWaiting && !asked[fact.id] {
			items = append(items, wire.LinkedAttention{Kind: "waiting", Title: linkedText(fact.s.Title), At: linkedTime(linkedSince(fact)), SessionID: fact.id})
		}
	}
	a.linkedTodos(ctx, set, &items, items[:listed], out)
	// The longest waiting comes first.
	slices.SortStableFunc(items, func(x, y wire.LinkedAttention) int { return cmp.Compare(x.At, y.At) })
	out.AttentionTotal = len(items)
	if len(items) > linkedAttention {
		items, out.AttentionMore = items[:linkedAttention], true
	}
	out.Attention = items
}

func (a *App) linkedDecisions(ctx context.Context, set *linkedSet, items *[]wire.LinkedAttention, asked map[string]bool, out *wire.LinkedWork) {
	if a.decisions == nil || len(set.sessions)+len(set.actions) == 0 {
		return
	}
	list, err := a.decisions.ListDecisions(ctx, set.member, true, linkedDecisionMax)
	if err != nil {
		set.miss("decisions")
		return
	}
	if len(list) >= linkedDecisionMax {
		set.miss("decisions")
		out.AttentionMore = true
	}
	for _, d := range list {
		linked := d.SessionID != "" && slices.ContainsFunc(set.sessions, func(f linkedSessionFact) bool {
			return f.id == d.SessionID && f.state != linkedUnavailable
		})
		action := d.TaskID != "" && slices.ContainsFunc(set.actions, func(x linkedAction) bool { return x.task.ID == d.TaskID })
		if !linked && !action {
			continue
		}
		asked[d.SessionID] = true
		item := wire.LinkedAttention{Kind: "decision", Title: linkedText(d.Question), At: linkedTime(d.CreatedAt),
			DecisionID: d.ID, SessionID: d.SessionID}
		// An action that is not linked is not named.
		if action {
			item.ActionID = d.TaskID
		}
		*items = append(*items, item)
	}
}

// linkedTodos adds the to-dos waiting for the user whose card is not listed yet.
func (a *App) linkedTodos(ctx context.Context, set *linkedSet, items *[]wire.LinkedAttention, decisions []wire.LinkedAttention, out *wire.LinkedWork) {
	if a.dossier == nil || len(set.actions) == 0 {
		return
	}
	ids := make([]string, 0, len(set.actions))
	for _, action := range set.actions {
		ids = append(ids, action.task.ID)
	}
	todos, err := a.dossier.ListOpenUserTodos(ctx, set.member, ids, linkedTodoLimit)
	if err != nil {
		set.miss("todos")
		return
	}
	if len(todos) >= linkedTodoLimit {
		set.miss("todos")
		out.AttentionMore = true
	}
	for _, todo := range todos {
		if slices.ContainsFunc(decisions, func(d wire.LinkedAttention) bool { return d.DecisionID == todo.DecisionID }) {
			continue
		}
		*items = append(*items, wire.LinkedAttention{Kind: "todo", Title: linkedText(todo.Body), At: linkedTime(todo.CreatedAt), ActionID: todo.TaskID})
	}
}

func linkedRank(state string) int {
	switch state {
	case linkedWaiting:
		return 0
	case linkedRunning:
		return 1
	case linkedStalled:
		return 2
	}
	return 3
}

// linkedSessionPage orders waiting, running and stalled first and the rest by
// latest activity, and describes one page of them.
func (a *App) linkedSessionPage(ctx context.Context, set *linkedSet, facts []linkedSessionFact, q linkedQuery) ([]wire.LinkedSession, string) {
	facts = slices.Clone(facts)
	slices.SortStableFunc(facts, func(x, y linkedSessionFact) int {
		return cmp.Or(cmp.Compare(linkedRank(x.state), linkedRank(y.state)), y.s.UpdatedAt.Compare(x.s.UpdatedAt), cmp.Compare(x.id, y.id))
	})
	from, _ := strconv.Atoi(q.After)
	from = min(from, len(facts))
	to := min(from+q.Limit, len(facts))
	page := make([]wire.LinkedSession, 0, to-from)
	for _, fact := range facts[from:to] {
		page = append(page, a.linkedSessionView(ctx, set.member, fact))
	}
	if to < len(facts) {
		return page, strconv.Itoa(to)
	}
	return page, ""
}

func (a *App) linkedSessionView(ctx context.Context, member string, fact linkedSessionFact) wire.LinkedSession {
	switch {
	case !fact.held:
		s, ok := a.ownLinkedSession(ctx, member, fact.id)
		fact.s, fact.state = s, linkedEnded
		if !ok {
			fact.state = linkedUnavailable
		}
	case fact.state == linkedEnded && a.linkedRecordGone(ctx, fact.id):
		fact.state = linkedUnavailable
	}
	if fact.state == linkedUnavailable {
		return wire.LinkedSession{SessionID: fact.id, State: linkedUnavailable}
	}
	view := wire.LinkedSession{
		SessionID: fact.id, Title: linkedText(fact.s.Title), Agent: fact.s.Agent, MachineName: a.machineNameOnly(fact.s.MachineID),
		Roles: fact.roles, Covers: fact.covers, State: fact.state, Since: linkedTime(linkedSince(fact)),
		Summary: linkedText(a.declared.summaryOf(fact.id)),
	}
	if fact.waiting != nil {
		view.WaitingReason = fact.waiting.Reason
	}
	if fact.lane != nil {
		view.Lane = &wire.LinkedLaneInfo{Title: linkedText(fact.lane.Title), Status: fact.lane.Status}
	}
	return view
}

// linkedPulls joins the pull requests of the table with those member tasks
// delivered.
func linkedPulls(set *linkedSet) []wire.LinkedPull {
	var pulls []wire.LinkedPull
	put := func(repo string, number int, url string, covers []string) {
		at := slices.IndexFunc(pulls, func(p wire.LinkedPull) bool { return p.Repo == repo && p.Number == number })
		if at < 0 {
			at, pulls = len(pulls), append(pulls, wire.LinkedPull{Repo: repo, Number: number})
		}
		pulls[at].URL = cmp.Or(pulls[at].URL, url)
		pulls[at].Covers = unionText(pulls[at].Covers, covers)
	}
	for _, p := range set.links.Pulls {
		put(p.Repo, p.Number, "", p.Covers)
	}
	for _, action := range set.actions {
		for _, lane := range action.lanes {
			if lane.Contract == nil || lane.Status == laneStatusDropped {
				continue
			}
			for _, d := range lane.Contract.Deliverables {
				if d.Type != "pr" {
					continue
				}
				// The address is rebuilt: nothing else the member task wrote leaves.
				if m := resumePRURL.FindStringSubmatch(strings.TrimSpace(d.Value)); m != nil {
					if number, err := strconv.Atoi(m[2]); err == nil {
						repo := redact.String(m[1])
						put(repo, number, "https://github.com/"+repo+"/pull/"+strconv.Itoa(number), laneCovers(action, lane, set.milestoneID))
					}
				}
			}
		}
	}
	return pulls
}

// linkedCovers has one row for everything anything is said to work on, so a
// requirement's state never depends on which page a session is on.
func linkedCovers(set *linkedSet, pulls []wire.LinkedPull) []wire.LinkedCover {
	rows := map[string]*wire.LinkedCover{}
	row := func(cover string) *wire.LinkedCover {
		if rows[cover] == nil {
			rows[cover] = &wire.LinkedCover{Cover: cover}
		}
		return rows[cover]
	}
	for _, fact := range set.sessions {
		for _, cover := range fact.covers {
			switch fact.state {
			case linkedWaiting:
				row(cover).Waiting++
			case linkedRunning:
				row(cover).Running++
			default:
				row(cover).Stopped++
			}
		}
	}
	for _, action := range set.actions {
		for _, lane := range action.lanes {
			for _, cover := range laneCovers(action, lane, set.milestoneID) {
				if lane.Status == laneStatusPlanned || lane.Status == laneStatusQueued {
					row(cover).LanesPlanned++
				} else {
					row(cover).LanesOther++
				}
			}
		}
	}
	for _, p := range pulls {
		for _, cover := range p.Covers {
			row(cover).Pulls++
		}
	}
	out := make([]wire.LinkedCover, 0, len(rows))
	for _, r := range rows {
		out = append(out, *r)
	}
	slices.SortFunc(out, func(x, y wire.LinkedCover) int { return cmp.Compare(x.Cover, y.Cover) })
	return out
}

func (a *App) linkedCoverDetail(ctx context.Context, set *linkedSet, q linkedQuery, out *wire.LinkedWork) {
	facts := slices.DeleteFunc(slices.Clone(set.sessions), func(f linkedSessionFact) bool { return !slices.Contains(f.covers, q.Cover) })
	out.Sessions, out.NextAfter = a.linkedSessionPage(ctx, set, facts, q)
	for _, action := range set.actions {
		for _, lane := range action.lanes {
			if !slices.Contains(laneCovers(action, lane, set.milestoneID), q.Cover) {
				continue
			}
			out.Lanes = append(out.Lanes, wire.LinkedLane{ActionID: action.task.ID, Title: linkedText(lane.Title), Status: lane.Status,
				ReportDoc: linkedText(lane.ReportDoc), SessionID: lane.SessionID})
		}
	}
	out.Pulls = slices.DeleteFunc(linkedPulls(set), func(p wire.LinkedPull) bool { return !slices.Contains(p.Covers, q.Cover) })
}
