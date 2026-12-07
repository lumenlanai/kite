package relay

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
)

var (
	// ErrReleaseSourceUnavailable：门槛来源（项目管理应用 / 验收应用 / 探查）暂时取不到。
	ErrReleaseSourceUnavailable = ext.ErrReleaseSourceUnavailable
	errGitHubNotFound           = ext.ErrGitHubNotFound
)

type gitHubReadClient struct{ *ext.GitHubReadClient }

func newGitHubReadClient(base, token string) *gitHubReadClient {
	return &gitHubReadClient{GitHubReadClient: ext.NewGitHubReadClient(base, token)}
}

const (
	// 缓存最多留这么多条：只写不删会随 PR 数无界增长，写入时先顺手剔除过期的，仍超过上限再剔最旧的。
	resumePRCacheMax = 512
	resumePRCacheTTL = 30 * time.Second
)

type resumePRCacheEntry struct {
	at   time.Time
	fact resumePRFact
}

var (
	resumePRCacheMu sync.Mutex
	resumePRCache   = map[string]resumePRCacheEntry{}
)

// githubPRFact 是生产的 PR 读取：只读 REST，结果缓存 30 秒（网页与 MCP 都会反复取续接包）。
func (gh *gitHubReadClient) githubPRFact(ctx context.Context, owner, repo string, number int) (resumePRFact, error) {
	key := gh.BaseURL() + "|" + owner + "|" + repo + "|" + strconv.Itoa(number)
	resumePRCacheMu.Lock()
	if e, ok := resumePRCache[key]; ok && time.Since(e.at) < resumePRCacheTTL {
		resumePRCacheMu.Unlock()
		return e.fact, nil
	}
	resumePRCacheMu.Unlock()
	var raw struct {
		State  string `json:"state"`
		Merged bool   `json:"merged"`
		Draft  bool   `json:"draft"`
		Title  string `json:"title"`
		Base   struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := gh.Get(ctx, "/repos/"+repo+"/pulls/"+url.PathEscape(strconv.Itoa(number)), &raw); err != nil {
		if errors.Is(err, errGitHubNotFound) {
			return resumePRFact{}, errPRNotFound
		}
		return resumePRFact{}, errPRUnavailable
	}
	f := resumePRFact{State: raw.State, Merged: raw.Merged, Draft: raw.Draft, Base: raw.Base.Ref, Title: raw.Title}
	resumePRCacheMu.Lock()
	storeResumePRFact(resumePRCache, key, f, time.Now())
	resumePRCacheMu.Unlock()
	return f, nil
}

// storeResumePRFact 写缓存并保持有界：先剔除超过 TTL 的，仍不低于上限就剔最旧的，再写入新条目。调用方持有锁。
func storeResumePRFact(cache map[string]resumePRCacheEntry, key string, f resumePRFact, now time.Time) {
	for k, e := range cache {
		if now.Sub(e.at) >= resumePRCacheTTL {
			delete(cache, k)
		}
	}
	for len(cache) >= resumePRCacheMax {
		oldest, oldestAt := "", now.Add(time.Hour)
		for k, e := range cache {
			if e.at.Before(oldestAt) {
				oldest, oldestAt = k, e.at
			}
		}
		delete(cache, oldest)
	}
	cache[key] = resumePRCacheEntry{at: now, fact: f}
}

func (gh *gitHubReadClient) readRepositoryRuns(ctx context.Context, repo string, start, end time.Time) (*int64, *int64) {
	query := url.Values{"per_page": {"1"}, "created": {start.UTC().Format(time.RFC3339) + ".." + end.UTC().Format(time.RFC3339)}}
	var runs, failed struct {
		Count int64 `json:"total_count"`
	}
	path := "/repos/" + repo + "/actions/runs?"
	if gh.Get(ctx, path+query.Encode(), &runs) != nil {
		return nil, nil
	}
	query.Set("status", "failure")
	if gh.Get(ctx, path+query.Encode(), &failed) != nil {
		return nil, nil
	}
	return &runs.Count, &failed.Count
}

func (p releaseSettings) laneGitClient() *laneGitHTTPClient {
	client := newLaneGitHTTPClient(p.githubAPI)
	if token := strings.TrimSpace(p.githubToken); token != "" {
		client.authorize = func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+token) }
	}
	return client
}
