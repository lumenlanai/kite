package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// lane_git_poll.go —— 协理路的 GitHub 只读轮询（DK1 C 段）。
//
// 每 10 秒一轮，对「登记了分支」的路做条件请求：ref / commit / pulls / Actions runs + jobs / compare。
// 只发 GET，令牌仍是 relay 现有的发布只读令牌；观测写 agent_lane_git，事件在 CAS 成功后锁外发出。
// 不丢、至多重一次：事件先与观测同一句写进 pending_pushed/pending_ci，发出后分别清；收件方按 sourceEventId 去重。

const (
	laneGitPollEvery     = 10 * time.Second
	laneGitPollMaxHTTP   = 60
	laneGitPollRepoLimit = 200
	laneGitBodyLimit     = 4 << 20
	laneGitCIStaleAfter  = 2 * time.Hour
	laneGitPRRecheck     = time.Minute
)

// laneGitHTTPResponse 是一次条件请求的结果。
type laneGitHTTPResponse struct {
	Status    int
	Body      []byte
	ETag      string
	RateReset time.Time
}

// laneGitHTTPClient 是给轮询器用的最小 GitHub 客户端：GET + If-None-Match。
type laneGitHTTPClient struct {
	base       string
	authorize  func(*http.Request)
	publicOnly bool
	http       *http.Client
}

func newLaneGitHTTPClient(base string) *laneGitHTTPClient {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		base = "https://api.github.com"
	}
	return &laneGitHTTPClient{base: base, http: &http.Client{Timeout: 5 * time.Second}}
}

func (c *laneGitHTTPClient) get(ctx context.Context, path, etag string) (laneGitHTTPResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return laneGitHTTPResponse{}, errLaneGitUnavailable
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if c.authorize != nil {
		c.authorize(req)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return laneGitHTTPResponse{}, errLaneGitUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	out := laneGitHTTPResponse{Status: resp.StatusCode, ETag: resp.Header.Get("ETag")}
	if rem := resp.Header.Get("X-RateLimit-Remaining"); rem == "0" {
		if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			out.RateReset = time.Unix(reset, 0)
		}
	}
	if retry, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && retry > 0 {
		out.RateReset = time.Now().Add(time.Duration(retry) * time.Second)
	}
	if resp.StatusCode == http.StatusNotModified {
		return out, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, laneGitBodyLimit+1))
	if err != nil || len(body) > laneGitBodyLimit {
		return out, errLaneGitUnavailable
	}
	out.Body = body
	return out, nil
}

var (
	errLaneGitUnavailable  = fmt.Errorf("%s", wire.LaneGitErrorUnavailable)
	errLaneGitBranchGone   = fmt.Errorf("%s", wire.LaneGitErrorBranchMissing)
	errLaneGitRepoGone     = fmt.Errorf("%s", wire.LaneGitErrorRepoUnreadable)
	errLaneGitPollDeferred = errors.New("lane GitHub poll deferred")
)

type laneGitRefPayload struct {
	Object struct {
		SHA string `json:"sha"`
	} `json:"object"`
}

type laneGitCommitPayload struct {
	Commit struct {
		Message   string `json:"message"`
		Committer struct {
			Date time.Time `json:"date"`
		} `json:"committer"`
	} `json:"commit"`
}

type laneGitPRPayload []struct {
	Number   int    `json:"number"`
	State    string `json:"state"`
	Draft    bool   `json:"draft"`
	MergedAt string `json:"merged_at"`
	HTMLURL  string `json:"html_url"`
}

// laneGitGH 可注入（测试用 httptest）。
func (a *App) laneGitGHClient() *laneGitHTTPClient {
	if a.laneGitHTTP != nil {
		return a.laneGitHTTP
	}
	return newLaneGitHTTPClient("")
}

// syncLaneGitRow 在路登记变化后同步观测行；把 git 撤掉就删行。
func (a *App) syncLaneGitRow(ctx context.Context, lane ActionLane) error {
	if a.laneGit == nil {
		return nil
	}
	if lane.Contract == nil || lane.Contract.Git == nil || lane.Contract.Git.Repo == "" && lane.Contract.Git.Branch == "" {
		return a.laneGit.Delete(ctx, lane.TaskID, lane.LaneKey)
	}
	g := lane.Contract.Git
	return a.laneGit.Upsert(ctx, laneGitRow{Owner: lane.Owner, TaskID: lane.TaskID, LaneKey: lane.LaneKey, Repo: g.Repo, Branch: g.Branch, CIState: laneGitCIStateNone, InBatch: laneGitInBatchUnknown, Rev: 1})
}

// R1: drain durable slots before checking the GitHub backoff. Failed sends
// retain the slot; a row with unsent concluded evidence is not observed again.
func (a *App) pollLaneGitRound(ctx context.Context) error {
	if a.laneGit == nil || !a.laneGitPolling.CompareAndSwap(false, true) {
		return nil
	}
	defer a.laneGitPolling.Store(false)
	pending, err := a.laneGit.ListPending(ctx, laneGitPollRepoLimit)
	if err != nil {
		return err
	}
	blocked := map[string]bool{}
	for _, row := range pending {
		if !a.flushLaneGitPending(ctx, row) {
			blocked[laneGitMemKey(row.TaskID, row.LaneKey)] = true
		}
	}
	if now := time.Now().UnixNano(); a.laneGitBackoff.Load() > now && a.laneGitPublicBackoff.Load() > now {
		return nil
	}
	var rows []laneGitRow
	// Remove frozen rows from the front of the window before selecting live work.
	for {
		batch, err := a.laneGit.List(ctx, laneGitPollRepoLimit)
		if err != nil {
			return err
		}
		removed := 0
		for _, row := range batch {
			t, ok := a.taskOf(row.TaskID)
			if !ok || t.DeletedAt != nil || t.codenameState() == actionStateEnded {
				if err := a.laneGit.Delete(ctx, row.TaskID, row.LaneKey); err != nil {
					return err
				}
				removed++
				continue
			}
			lane, found, lerr := a.dossier.GetLane(ctx, t.Owner, t.ID, row.LaneKey)
			if lerr != nil {
				return lerr
			}
			if !found || lane.Contract == nil || lane.Contract.Git == nil || lane.Role != "coordinator" && (lane.Status == laneStatusDone || lane.Status == laneStatusDropped) {
				if err := a.laneGit.Delete(ctx, row.TaskID, row.LaneKey); err != nil {
					return err
				}
				removed++
				continue
			}
			rows = append(rows, row)
		}
		if len(rows) > 0 || removed == 0 || len(batch) < laneGitPollRepoLimit {
			break
		}
	}
	gh, budget := a.laneGitGHClient(), laneGitPollMaxHTTP
	publicGH := *gh
	publicGH.authorize, publicGH.publicOnly = nil, true
	publicHTTP := *gh.http
	publicHTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	publicGH.http = &publicHTTP
	type accountRepos struct {
		allowed map[string]bool
		err     error
	}
	accounts := map[string]accountRepos{}
	for _, row := range rows {
		// Reserve visibility, ref, commit and PR requests for a new public head.
		if budget < 4 || ctx.Err() != nil {
			break
		}
		if blocked[laneGitMemKey(row.TaskID, row.LaneKey)] {
			continue
		}
		t, _ := a.taskOf(row.TaskID)
		lane, found, lerr := a.dossier.GetLane(ctx, t.Owner, t.ID, row.LaneKey)
		if lerr != nil || !found || lane.Contract == nil || lane.Contract.Git == nil {
			continue
		}
		g := lane.Contract.Git
		if g.Repo != row.Repo || g.Branch != row.Branch {
			if err := a.laneGit.Upsert(ctx, laneGitRow{Owner: t.Owner, TaskID: t.ID, LaneKey: row.LaneKey, Repo: g.Repo, Branch: g.Branch}); err != nil {
				return err
			}
			continue
		}
		repos, loaded := accounts[t.Owner]
		if !loaded {
			repos.allowed, repos.err = a.githubReadableRepos(ctx, t.Owner)
			accounts[t.Owner] = repos
		}
		configured := repos.allowed[row.Repo]
		client := gh
		if !configured {
			client = &publicGH
		}
		if a.laneGitBackoffFor(client).Load() > time.Now().UnixNano() {
			continue
		}
		if !configured && repos.err == nil {
			budget-- // Reserve one request, even when the visibility cache can answer.
		}
		access, err := a.laneRepoAccess(ctx, row.Repo, configured, repos.err == nil)
		var limit *ext.GitHubRateLimitError
		if errors.As(err, &limit) {
			continue // Keep the last observation until the shared token recovers.
		}
		if repos.err != nil || err != nil || access == laneRepositoryDenied {
			row.LastPollAt = time.Now().UTC()
			row.LastError = wire.LaneGitErrorRepoUnreadable
			if repos.err != nil || err != nil {
				row.LastError = wire.LaneGitErrorUnavailable
			}
			a.laneGitPersist(ctx, row)
			continue
		}
		updated, used, _ := a.pollLaneGitRow(ctx, client, t, lane, row, budget)
		budget -= used
		a.flushLaneGitPending(ctx, updated)
	}
	return nil
}

func laneGitCIConcluded(row laneGitRow) bool {
	return row.CISHA == row.HeadSHA && (row.CIState == laneGitCIStateSuccess || row.CIState == laneGitCIStateFailure || row.CIState == laneGitCIStateCancelled)
}
func (a *App) flushLaneGitPending(ctx context.Context, row laneGitRow) bool {
	for _, kind := range []string{laneGitEventPushed, laneGitEventCI} {
		slot := row.PendingPushed
		if kind == laneGitEventCI {
			slot = row.PendingCI
			if !laneGitCIConcluded(row) {
				continue
			}
		}
		if slot == nil {
			continue
		}
		if err := a.emitLaneGitEvent(ctx, row, kind, *slot); err != nil {
			return false
		}
		ok, err := a.laneGit.ClearEvent(ctx, row, kind)
		if err != nil || !ok {
			return false
		}
		row.Rev++
		laneGitClearSlot(&row, kind)
	}
	return true
}
func newLaneGitPending(row laneGitRow, kind, previous string) *laneGitPending {
	return &laneGitPending{Head: row.HeadSHA, PreviousHead: previous, SourceEventID: fmt.Sprintf("lanegit:%s:%s:%s:%s:%s", row.TaskID, row.LaneKey, previous, row.HeadSHA, kind), At: time.Now().UTC()}
}

// pollLaneGitRow 观测一路。返回更新后的行（已在 CAS 成功后写回）、本轮用掉的 HTTP 次数与错误。
func (a *App) pollLaneGitRow(ctx context.Context, gh *laneGitHTTPClient, t AgentTask, lane ActionLane, row laneGitRow, budget int) (laneGitRow, int, error) {
	used := 1
	row.LastPollAt = time.Now().UTC()
	row.LastError = ""
	ref, err := a.laneGitGET(ctx, gh, "/repos/"+row.Repo+"/git/ref/heads/"+url.PathEscape(row.Branch), row.ETagRef)
	if err != nil {
		row.LastError = err.Error()
		row = a.laneGitPersist(ctx, row)
		return row, used, err
	}

	switch ref.Status {
	case http.StatusNotModified:
	case http.StatusNotFound:
		row.LastError = wire.LaneGitErrorBranchMissing
		row = a.laneGitPersist(ctx, row)
		return row, used, errLaneGitBranchGone
	case http.StatusForbidden, http.StatusTooManyRequests:
		row.LastError = wire.LaneGitErrorRateLimited
		row = a.laneGitPersist(ctx, row)
		return row, used, fmt.Errorf("%s", wire.LaneGitErrorRateLimited)
	case http.StatusOK:
		var payload laneGitRefPayload
		if json.Unmarshal(ref.Body, &payload) != nil || payload.Object.SHA == "" {
			row.LastError = wire.LaneGitErrorUnavailable
			row = a.laneGitPersist(ctx, row)
			return row, used, errLaneGitUnavailable
		}
		row.ETagRef = ref.ETag
		if payload.Object.SHA != row.HeadSHA {
			previous := row.HeadSHA
			row.HeadSHA = payload.Object.SHA
			row.HeadSeen = time.Now().UTC()
			row.PendingPushed = newLaneGitPending(row, laneGitEventPushed, previous)
			row.PendingCI = newLaneGitPending(row, laneGitEventCI, previous)
			row.BatchHeadSHA, row.InBatch = "", laneGitInBatchUnknown
			// 头变了：读提交说明与时间、取最新 PR。
			used++
			commit, cerr := a.laneGitGET(ctx, gh, "/repos/"+row.Repo+"/commits/"+payload.Object.SHA, "")
			if cerr != nil || commit.Status != http.StatusOK {
				if cerr != nil {
					row.LastError = cerr.Error()
				}
			} else {
				var cp laneGitCommitPayload
				if json.Unmarshal(commit.Body, &cp) == nil {
					row.HeadCommittedAt = cp.Commit.Committer.Date
					row.RevertCheck = strings.Contains(cp.Commit.Message, "Kite-Revert-Check:")
				}
			}
			used++
			if pr, code := a.readLaneGitPR(ctx, gh, row, true); code == "" {
				row = pr
			} else {
				row.LastError = code
			}
			row.CISHA, row.CIState, row.CIJSON, row.Checks = "", laneGitCIStateNone, nil, nil
			row.ETagCI = ""
		}
	default:
		row.LastError = wire.LaneGitErrorUnavailable
		row = a.laneGitPersist(ctx, row)
		return row, used, errLaneGitUnavailable
	}

	// CI：结论按头提交缓存。观察窗口内用 runs 的 ETag 跳过未变的终态；
	// 超过两小时只继续跟进已在跑的检查。
	if row.HeadSHA != "" && (!laneGitCIConcluded(row) || row.ETagCI != "") {
		committed := row.HeadCommittedAt
		if committed.IsZero() {
			committed = row.HeadSeen
		}
		if row.CIState == laneGitCIStatePending || committed.IsZero() || time.Since(committed) < laneGitCIStaleAfter {
			var requests int
			row, requests = a.readLaneGitChecks(ctx, gh, row, budget-used)
			used += requests
		} else if row.CIState == laneGitCIStateNone {
			row.PendingCI = nil // no CI event exists after the two-hour observation window
		}
	}

	// PR：开着时每分钟复查一次；已合并 / 已关闭不再问。
	if row.HeadSHA != "" && (row.PRState == "" || row.PRState == laneGitPRStateOpen || row.PRState == laneGitPRStateDraft) {
		key := row.TaskID + "\x00" + row.LaneKey
		last := time.Time{}
		if v, ok := a.laneGitPRSeen.Load(key); ok {
			last, _ = v.(time.Time)
		}
		if used < budget && (row.PRState == "" || time.Since(last) >= laneGitPRRecheck) {
			used++
			if pr, code := a.readLaneGitPR(ctx, gh, row, false); code == "" {
				row = pr
				a.laneGitPRSeen.Store(key, time.Now())
			} else {
				row.LastError = code
			}
		}
	}

	// 进批次：成员路与协理头做 compare（behind / identical 算已进）。
	if row.HeadSHA != "" && lane.Coordinator != "" {
		if coordLane, ok, _ := a.dossier.GetLane(ctx, t.Owner, t.ID, lane.Coordinator); ok && coordLane.SessionID != "" {
			if coordRow, ok, _ := a.laneGit.Get(ctx, t.ID, coordLane.LaneKey); ok && coordRow.HeadSHA != "" {
				if used < budget && row.BatchHeadSHA != coordRow.HeadSHA {
					used++
					cmp, cerr := a.laneGitGET(ctx, gh, "/repos/"+row.Repo+"/compare/"+coordRow.HeadSHA+"..."+row.HeadSHA, "")
					switch {
					case cerr != nil:
						row.InBatch = laneGitInBatchUnknown
						row.LastError = cerr.Error()
					case cmp.Status != http.StatusOK:
						row.InBatch = laneGitInBatchUnknown
					default:
						var out struct {
							Status string `json:"status"`
						}
						if json.Unmarshal(cmp.Body, &out) == nil && (out.Status == "behind" || out.Status == "identical") {
							row.InBatch = laneGitInBatchYes
						} else {
							row.InBatch = laneGitInBatchNo
						}
						row.BatchHeadSHA = coordRow.HeadSHA
					}
				}
			}
		} else {
			row.InBatch = laneGitInBatchNA
		}
	} else {
		row.InBatch = laneGitInBatchNA
	}

	row = a.laneGitPersist(ctx, row)
	return row, used, nil
}

func (a *App) laneGitPersist(ctx context.Context, row laneGitRow) laneGitRow {
	if ok, err := a.laneGit.SaveCAS(ctx, row); err == nil && ok {
		row.Rev++
	} else {
		if current, found, _ := a.laneGit.Get(ctx, row.TaskID, row.LaneKey); found {
			return current
		}
		row.PendingPushed, row.PendingCI = nil, nil
	}
	return row
}

func (a *App) readLaneGitPR(ctx context.Context, gh *laneGitHTTPClient, row laneGitRow, fresh bool) (laneGitRow, string) {
	etag := row.ETagPR
	if fresh {
		etag = ""
	}
	resp, err := a.laneGitGET(ctx, gh, "/repos/"+row.Repo+"/pulls?head="+url.QueryEscape(strings.SplitN(row.Repo, "/", 2)[0]+":"+row.Branch)+"&state=all&per_page=5", etag)
	if err != nil {
		return row, err.Error()
	}
	if resp.Status == http.StatusNotModified {
		return row, ""
	}
	if resp.Status != http.StatusOK {
		if resp.Status == http.StatusNotFound {
			return row, wire.LaneGitErrorRepoUnreadable
		}
		return row, wire.LaneGitErrorUnavailable
	}
	row.ETagPR = resp.ETag
	var prs laneGitPRPayload
	if json.Unmarshal(resp.Body, &prs) != nil {
		return row, wire.LaneGitErrorUnavailable
	}
	if len(prs) == 0 {
		row.PRNumber, row.PRState = 0, ""
		return row, ""
	}
	pr := prs[0]
	row.PRNumber = pr.Number
	switch {
	case pr.MergedAt != "":
		row.PRState = laneGitPRStateMerged
	case pr.State == "closed":
		row.PRState = laneGitPRStateClosed
	case pr.Draft:
		row.PRState = laneGitPRStateDraft
	default:
		row.PRState = laneGitPRStateOpen
	}
	return row, ""
}

func (a *App) readLaneGitChecks(ctx context.Context, gh *laneGitHTTPClient, row laneGitRow, budget int) (laneGitRow, int) {
	used := 0
	get := func(ctx context.Context, path, etag string, out any) (string, bool, error) {
		if used >= budget || a.laneGitBackoffFor(gh).Load() > time.Now().UnixNano() {
			return "", false, errLaneGitPollDeferred
		}
		used++
		response, err := a.laneGitGET(ctx, gh, path, etag)
		if err != nil || response.Status == http.StatusNotModified {
			return response.ETag, response.Status == http.StatusNotModified, err
		}
		if response.Status != http.StatusOK || json.Unmarshal(response.Body, out) != nil {
			return "", false, errLaneGitUnavailable
		}
		return response.ETag, false, nil
	}
	concluded := laneGitCIConcluded(row)
	jobs, etag, unchanged, err := ext.GithubActionsChecks(ctx, get, row.Repo, row.HeadSHA, row.ETagCI, concluded)
	switch {
	case err == errLaneGitPollDeferred:
	case err == ErrReleaseSourceUnavailable:
		row.LastError = wire.LaneGitErrorUnavailable
	case err != nil:
		row.LastError = err.Error()
	case !unchanged:
		row.ETagCI = etag
		row.CISHA = row.HeadSHA
		row.CIState, row.Checks, row.CIJSON = summarizeLaneGitChecks(jobs)
		if !concluded && laneGitCIConcluded(row) && row.PendingCI == nil {
			row.PendingCI = newLaneGitPending(row, laneGitEventCI, "")
		}
	}
	return row, used
}

func summarizeLaneGitChecks(jobs []githubCheckRun) (string, []wireBatchBoardCheckJSON, []byte) {
	if len(jobs) == 0 {
		return laneGitCIStateNone, nil, []byte("null")
	}
	checks := make([]wireBatchBoardCheckJSON, 0, len(jobs))
	pending, failed, cancelled := false, false, false
	for _, cr := range jobs {
		concl := cr.Conclusion
		if cr.Status != "completed" || concl == "" {
			concl = "pending"
			pending = true
		}
		switch concl {
		case "failure", "timed_out", "action_required":
			failed = true
		case "cancelled":
			cancelled = true
		}
		checks = append(checks, wireBatchBoardCheckJSON{Name: cr.Name, Conclusion: concl, URL: cr.HTMLURL})
	}
	sort.SliceStable(checks, func(i, j int) bool { return checks[i].Name < checks[j].Name })
	state := laneGitCIStateSuccess
	switch {
	case pending:
		state = laneGitCIStatePending
	case failed:
		state = laneGitCIStateFailure
	case cancelled:
		state = laneGitCIStateCancelled
	}
	raw, _ := json.Marshal(checks)
	return state, checks, raw
}

// laneEventRecipient 按事件所属的路选收件人：协理在跑 → 协理；否则行动主对话；都不在 → hold。
// 不依赖成员对话是否还在：成员交付关掉会话后，推送与 CI 结论仍要送给该收的人。
func (a *App) laneEventRecipient(t AgentTask, lane ActionLane) string {
	coord := lane.Coordinator
	if lane.Role == "coordinator" {
		coord = lane.LaneKey
	}
	if coord != "" {
		if cl, ok, _ := a.dossier.GetLane(context.Background(), t.Owner, t.ID, coord); ok && cl.Role == "coordinator" && cl.SessionID != "" {
			if s, ok := a.sessions.Get(cl.SessionID); ok && s.Running && a.hub != nil && a.hub.DaemonOnline(s.MachineID) {
				return s.ID
			}
		}
	}
	if s, ok := a.mainLive(t); ok {
		return s.ID
	}
	if t.hasCodename() && t.codenameState() != actionStateEnded && t.DeletedAt == nil {
		return holdRecipient(t.ID)
	}
	return ""
}

func (a *App) emitLaneGitEvent(ctx context.Context, row laneGitRow, eventKind string, slot laneGitPending) error {
	t, ok := a.taskOf(row.TaskID)
	if !ok || t.DeletedAt != nil {
		return nil
	}
	lane, found, err := a.dossier.GetLane(ctx, t.Owner, t.ID, row.LaneKey)
	if err != nil || !found {
		return nil
	}
	var kind string
	detail := map[string]any{
		"taskId": row.TaskID, "laneKey": row.LaneKey, "repo": row.Repo, "branch": row.Branch, "head": slot.Head, "previousHead": slot.PreviousHead, "sourceEventId": slot.SourceEventID,
		"title":     lane.Title,
		"machineId": a.laneMachineID(lane),
	}
	switch eventKind {
	case laneGitEventPushed:
		kind = sessiontools.EventLanePushed
		detail["committedAt"] = row.HeadCommittedAt.UTC().Format(time.RFC3339)
		detail["revertCheck"] = row.RevertCheck
		detail["inBatch"] = row.InBatch
		if row.PRNumber > 0 {
			detail["pr"] = map[string]any{"number": row.PRNumber, "state": row.PRState, "url": laneGitPRURL(row)}
		}
	case laneGitEventCI:
		kind = sessiontools.EventLaneCI
		detail["conclusion"] = row.CIState
		failed := []string{}
		checks := make([]map[string]any, 0, len(row.Checks))
		for _, c := range row.Checks {
			checks = append(checks, map[string]any{"name": c.Name, "conclusion": c.Conclusion, "url": c.URL})
			if c.Conclusion == "failure" || c.Conclusion == "timed_out" || c.Conclusion == "action_required" || c.Conclusion == "cancelled" {
				failed = append(failed, c.Name)
			}
		}
		detail["checks"] = checks
		detail["failed"] = failed
		if row.PRNumber > 0 {
			detail["pr"] = map[string]any{"number": row.PRNumber, "state": row.PRState, "url": laneGitPRURL(row)}
		}
	default:
		return nil
	}
	sessionID := lane.SessionID
	if sessionID == "" {
		sessionID = laneHistoryLast(lane)
	}
	ev := AgentEvent{Owner: t.Owner, Kind: kind, SessionID: sessionID}
	if s, ok := a.sessions.Get(sessionID); ok {
		ev.DispatcherSession, ev.DispatcherCredential = s.DispatchedBySession, s.DispatchedByCredential
	}
	class, severity := sessiontools.ClassifyEvent(kind, detail)
	detail["v"], detail["class"], detail["severity"] = sessiontools.EventVersion, class, severity
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	ev.Payload = raw
	dedupe, _ := detail["sourceEventId"].(string)
	recorded, appended, err := a.agentEvents.AppendAgentEvent(ctx, ev, dedupe)
	if err != nil {
		return err
	}
	_ = appended
	recipient := a.laneEventRecipient(t, lane)
	if recipient == "" {
		return nil
	}
	return a.upsertMemberNotice(ctx, memberNoticeRow{Owner: t.Owner, Recipient: recipient, Member: sessionID, Event: recorded})
}

func (a *App) laneMachineID(lane ActionLane) string {
	if lane.SessionID == "" {
		return ""
	}
	if s, ok := a.sessions.Get(lane.SessionID); ok {
		return s.MachineID
	}
	return ""
}

func laneHistoryLast(lane ActionLane) string {
	if len(lane.History) == 0 {
		return ""
	}
	return lane.History[len(lane.History)-1]
}

func laneGitPRURL(row laneGitRow) string {
	if row.PRNumber <= 0 {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/pull/%d", row.Repo, row.PRNumber)
}

func (a *App) laneGitBackoffFor(gh *laneGitHTTPClient) *atomic.Int64 {
	if gh.publicOnly {
		return &a.laneGitPublicBackoff
	}
	return &a.laneGitBackoff
}

// Each GitHub endpoint shares quota handling for the credential it uses. A successful last
// permitted response is consumed before the next observation is deferred.
func (a *App) laneGitGET(ctx context.Context, gh *laneGitHTTPClient, path, etag string) (laneGitHTTPResponse, error) {
	r, err := gh.get(ctx, path, etag)
	if err != nil {
		return r, err
	}
	limited := r.Status == http.StatusTooManyRequests || r.Status == http.StatusForbidden && !r.RateReset.IsZero()
	if limited || r.RateReset.After(time.Now()) {
		reset := r.RateReset
		if !reset.After(time.Now()) {
			reset = time.Now().Add(time.Minute)
		}
		if !gh.publicOnly {
			a.laneGitResetNanos.Store(reset.UnixNano())
		}
		a.laneGitBackoffFor(gh).Store(reset.UnixNano())
	}
	if limited {
		return r, fmt.Errorf("%s", wire.LaneGitErrorRateLimited)
	}
	if r.Status == http.StatusForbidden {
		return r, errLaneGitRepoGone
	}
	return r, nil
}
