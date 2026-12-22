package ext

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const gitHubReadMaxBody = 4 << 20

type GitHubReadClient struct {
	base, token string
	http        *http.Client
}

func NewGitHubReadClient(base, token string) *GitHubReadClient {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		base = "https://api.github.com"
	}
	return &GitHubReadClient{base: base, token: strings.TrimSpace(token), http: &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *GitHubReadClient) Get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return ErrGitHubReadUnavailable
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return ErrGitHubReadUnavailable
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, gitHubReadMaxBody+1))
	if err != nil || len(body) > gitHubReadMaxBody {
		return ErrGitHubReadUnavailable
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return ErrGitHubNotFound
	case gitHubReadLimited(resp):
		return &GitHubRateLimitError{Reset: gitHubLimitReset(resp.Header, time.Now())}
	case gitHubReadRefused(resp):
		return ErrGitHubReadRefused
	case resp.StatusCode != http.StatusOK:
		return ErrGitHubReadUnavailable
	}
	if json.Unmarshal(body, out) != nil {
		return ErrGitHubReadUnavailable
	}
	return nil
}

// GitHubRateLimitError is a temporary read failure that carries GitHub's recovery time.
type GitHubRateLimitError struct{ Reset time.Time }

func (e *GitHubRateLimitError) Error() string { return "github: rate limited" }
func (e *GitHubRateLimitError) Unwrap() error { return ErrGitHubReadUnavailable }

func gitHubReadLimited(resp *http.Response) bool {
	return resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden &&
		(resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "")
}

// gitHubLimitReset falls back to one minute when GitHub gives no usable recovery time.
func gitHubLimitReset(h http.Header, now time.Time) time.Time {
	if retry, err := strconv.Atoi(h.Get("Retry-After")); err == nil && retry > 0 {
		return now.Add(time.Duration(retry) * time.Second)
	}
	if reset, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil && time.Unix(reset, 0).After(now) {
		return time.Unix(reset, 0)
	}
	return now.Add(time.Minute)
}

// gitHubReadRefused reports a definite answer about the repository itself: moved,
// forbidden or blocked. Rate limits also use 403 and are handled before this.
func gitHubReadRefused(resp *http.Response) bool {
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect, http.StatusUnavailableForLegalReasons, http.StatusForbidden:
		return true
	}
	return false
}

func (c *GitHubReadClient) BaseURL() string { return c.base }

func (c *GitHubReadClient) Timeout() time.Duration { return c.http.Timeout }

var gitRepositoryPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$`)
var releaseScriptPathPattern = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

// ValidGitRepository checks a GitHub owner/repository input before use in an API path.
func ValidGitRepository(repo string) bool { return gitRepositoryPattern.MatchString(repo) }

func ValidReleaseScriptPath(path string) bool {
	return releaseScriptPathPattern.MatchString(path) && !strings.HasPrefix(path, "/") &&
		!slices.Contains(strings.Split(path, "/"), "..")
}

const (
	githubActionsPageSize = 100
	githubActionsMaxPages = 3
)

type githubActionsRun struct {
	ID         int64 `json:"id"`
	WorkflowID int64 `json:"workflow_id"`
	Number     int   `json:"run_number"`
	Attempt    int   `json:"run_attempt"`
}

type GithubActionsGET func(ctx context.Context, path, etag string, out any) (responseETag string, notModified bool, err error)

// GithubActionsChecks reads the latest run by workflow and the latest attempt's jobs.
// The first runs page carries the validator. An unfinished poll must be able to
// recover the run IDs on a 304, since only the validator is persisted.
func GithubActionsChecks(ctx context.Context, get GithubActionsGET, repo, sha, etag string, concluded bool) ([]GithubCheckRun, string, bool, error) {
	base := "/repos/" + repo + "/actions/runs"
	runs, responseETag, unchanged, err := githubActionsPages[githubActionsRun](ctx, get, base+"?head_sha="+url.QueryEscape(sha), "workflow_runs", etag, concluded)
	if err != nil || unchanged {
		return nil, responseETag, unchanged, err
	}
	latest := make(map[int64]githubActionsRun, len(runs))
	order := make([]int64, 0, len(runs))
	for _, run := range runs {
		if run.ID <= 0 || run.WorkflowID <= 0 {
			return nil, "", false, ErrReleaseSourceUnavailable
		}
		previous, exists := latest[run.WorkflowID]
		if !exists {
			order = append(order, run.WorkflowID)
		}
		if !exists || run.Number > previous.Number || run.Number == previous.Number && run.Attempt > previous.Attempt {
			latest[run.WorkflowID] = run
		}
	}
	var jobs []GithubCheckRun
	for _, workflowID := range order {
		path := base + "/" + strconv.FormatInt(latest[workflowID].ID, 10) + "/jobs?filter=latest"
		pageJobs, _, _, err := githubActionsPages[GithubCheckRun](ctx, get, path, "jobs", "", false)
		if err != nil {
			return nil, "", false, err
		}
		jobs = append(jobs, pageJobs...)
	}
	return jobs, responseETag, false, nil
}

func githubActionsPages[T any](ctx context.Context, get GithubActionsGET, path, field, etag string, concluded bool) ([]T, string, bool, error) {
	path += "&per_page=" + strconv.Itoa(githubActionsPageSize)
	var entries []T
	var responseETag string
	for page := 1; page <= githubActionsMaxPages; page++ {
		pagePath := path
		if page > 1 {
			pagePath += "&page=" + strconv.Itoa(page)
		}
		var payload map[string]json.RawMessage
		nextETag, unchanged, err := get(ctx, pagePath, etag, &payload)
		if err == nil && unchanged && etag != "" && !concluded {
			nextETag, unchanged, err = get(ctx, pagePath, "", &payload)
		}
		if err != nil {
			return nil, "", false, err
		}
		if unchanged {
			if etag != "" && concluded {
				return nil, etag, true, nil
			}
			return nil, "", false, ErrReleaseSourceUnavailable
		}
		if page == 1 {
			responseETag = nextETag
		}
		etag = ""
		var count *int
		var items []T
		if json.Unmarshal(payload["total_count"], &count) != nil || count == nil ||
			*count < 0 || *count > githubActionsPageSize*githubActionsMaxPages ||
			json.Unmarshal(payload[field], &items) != nil || items == nil {
			return nil, "", false, ErrReleaseSourceUnavailable
		}
		entries = append(entries, items...)
		if len(entries) >= *count {
			return entries, responseETag, false, nil
		}
		if len(items) != githubActionsPageSize {
			break
		}
	}
	return nil, "", false, ErrReleaseSourceUnavailable
}
