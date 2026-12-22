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

type gitHubReadClient struct {
	*ext.GitHubReadClient
	visibilityMu sync.Mutex
	visibility   map[string]repositoryVisibility
}

func newGitHubReadClient(base, token string) *gitHubReadClient {
	return &gitHubReadClient{GitHubReadClient: ext.NewGitHubReadClient(base, token)}
}

const (
	repositoryVisibilityTTL = 15 * time.Second
	repositoryVisibilityMax = 512
)

type repositoryVisibility struct {
	public  bool
	expires time.Time
}

func (gh *gitHubReadClient) cachedVisibility(repo string) (public, fresh bool) {
	gh.visibilityMu.Lock()
	defer gh.visibilityMu.Unlock()
	cached := gh.visibility[strings.ToLower(repo)]
	return cached.public, time.Now().Before(cached.expires)
}

// Only visibility metadata may use the shared token for repositories outside
// the account's release profiles. Public data requests use an anonymous client.
func (gh *gitHubReadClient) repositoryIsPublic(ctx context.Context, repo string) (bool, error) {
	if !ext.ValidGitRepository(repo) {
		return false, nil
	}
	if public, fresh := gh.cachedVisibility(repo); fresh {
		return public, nil
	}
	repo = strings.ToLower(repo)
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var raw struct {
		Visibility string `json:"visibility"`
	}
	err := gh.Get(ctx, "/repos/"+repo, &raw)
	// A moved or forbidden answer would reveal that a private repository exists,
	// so it is denied exactly like a missing one.
	if err != nil && !errors.Is(err, errGitHubNotFound) && !errors.Is(err, ext.ErrGitHubReadRefused) {
		return false, err
	}
	public := err == nil && raw.Visibility == "public"
	now := time.Now()
	gh.visibilityMu.Lock()
	defer gh.visibilityMu.Unlock()
	if gh.visibility == nil {
		gh.visibility = make(map[string]repositoryVisibility)
	}
	if len(gh.visibility) >= repositoryVisibilityMax {
		oldest, expiry := "", time.Time{}
		for key, entry := range gh.visibility {
			if oldest == "" || entry.expires.Before(expiry) {
				oldest, expiry = key, entry.expires
			}
		}
		delete(gh.visibility, oldest)
	}
	gh.visibility[repo] = repositoryVisibility{public: public, expires: now.Add(repositoryVisibilityTTL)}
	return public, nil
}

type laneRepositoryAccess uint8

const (
	laneRepositoryDenied laneRepositoryAccess = iota
	laneRepositoryConfigured
	laneRepositoryPublic
)

func (a *App) laneRepoAccess(ctx context.Context, repo string, configured, declared bool) (laneRepositoryAccess, error) {
	if configured {
		return laneRepositoryConfigured, nil
	}
	if !declared {
		return laneRepositoryDenied, nil
	}
	if a.actionGitHubRead == nil {
		return laneRepositoryDenied, ErrReleaseSourceUnavailable
	}
	// Visibility uses the shared token, so it obeys and feeds that token's backoff.
	if _, fresh := a.actionGitHubRead.cachedVisibility(repo); !fresh {
		if until := time.Unix(0, a.laneGitBackoff.Load()); until.After(time.Now()) {
			return laneRepositoryDenied, &ext.GitHubRateLimitError{Reset: until}
		}
	}
	public, err := a.actionGitHubRead.repositoryIsPublic(ctx, repo)
	var limit *ext.GitHubRateLimitError
	if errors.As(err, &limit) {
		a.laneGitResetNanos.Store(limit.Reset.UnixNano())
		a.laneGitBackoff.Store(limit.Reset.UnixNano())
	}
	if err != nil || !public {
		return laneRepositoryDenied, err
	}
	return laneRepositoryPublic, nil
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
	if owner != "" {
		resumePRCacheMu.Lock()
		e, ok := resumePRCache[key]
		resumePRCacheMu.Unlock()
		if ok && time.Since(e.at) < resumePRCacheTTL {
			return e.fact, nil
		}
	}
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
	if owner != "" {
		resumePRCacheMu.Lock()
		storeResumePRFact(resumePRCache, key, f, time.Now())
		resumePRCacheMu.Unlock()
	}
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
