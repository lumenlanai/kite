package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
)

// 发布档案来自部署配置（KITE_RELAY_RELEASE_PROFILES，JSON 数组），不写死在代码里：
// 发布机、入口名、仓库里的入口路径、各产品有没有灰度 / 文档门都是运维事实，随部署变。
// 存量 scriptSha256 和 hasTestEnv 按未知 JSON 字段忽略。
// 任何一条不合法都整体报错——一份半生效的发布档案比没有更危险。
//
//	[{"owner":"<账号>","product":"kite","displayName":"云鸢","machine":"<发布机>","entry":"kite",
//	  "scriptPath":"scripts/release-prod.sh","hasCanary":true,"docsGate":true,"observeMinutes":10}]
//
// 云鸢声明两段（hasCanary=true，对应 deploy --stage canary / full），其它产品一段。

var (
	releaseProductPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	releaseEntryPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`) // 与 daemon 登记的入口名同一格式
)

type releaseSettings struct {
	enabled     bool
	profiles    []ext.ReleaseProfile
	githubToken string
	githubAPI   string
}

func loadReleaseSettings() (releaseSettings, error) {
	profiles, err := parseReleaseProfiles(env("KITE_RELAY_RELEASE_PROFILES", ""))
	return releaseSettings{
		enabled:     envBool("KITE_RELAY_RELEASE_ENABLED", false),
		profiles:    profiles,
		githubToken: env("KITE_RELAY_RELEASE_GITHUB_TOKEN", ""),
		githubAPI:   env("KITE_RELAY_RELEASE_GITHUB_API", ""),
	}, err
}

type releaseProfileEntry struct {
	Owner string `json:"owner"`
	ext.ReleaseProfile
}

func parseReleaseProfiles(raw string) ([]ext.ReleaseProfile, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var entries []releaseProfileEntry
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("KITE_RELAY_RELEASE_PROFILES 不是合法 JSON 数组: %w", err)
	}
	seen := map[string]bool{}
	out := make([]ext.ReleaseProfile, 0, len(entries))
	for _, entry := range entries {
		p := entry.ReleaseProfile
		p.Owner = strings.TrimSpace(entry.Owner)
		p.Product = strings.TrimSpace(p.Product)
		p.Machine = strings.TrimSpace(p.Machine)
		p.Entry = strings.TrimSpace(p.Entry)
		p.Repo = strings.TrimSpace(p.Repo)
		switch {
		case p.Owner == "":
			return nil, fmt.Errorf("发布档案缺 owner")
		case !releaseProductPattern.MatchString(p.Product):
			return nil, fmt.Errorf("发布档案的 product 非法: %q", p.Product)
		case p.Machine == "":
			return nil, fmt.Errorf("发布档案 %q 缺发布机", p.Product)
		case !releaseEntryPattern.MatchString(p.Entry):
			return nil, fmt.Errorf("发布档案 %q 的入口名非法: %q", p.Product, p.Entry)
		case p.ScriptPath != "" && !ext.ValidReleaseScriptPath(p.ScriptPath):
			return nil, fmt.Errorf("release profile %q has an invalid scriptPath: %q", p.Product, p.ScriptPath)
		case p.Repo != "" && !ext.ValidGitRepository(p.Repo):
			return nil, fmt.Errorf("发布档案 %q 的 repo 须为 owner/name: %q", p.Product, p.Repo)
		case slices.ContainsFunc(p.RequiredChecks, func(n string) bool { return strings.TrimSpace(n) == "" }):
			return nil, fmt.Errorf("发布档案 %q 的 requiredChecks 不能有空名字", p.Product)
		case p.ObserveMins < 0 || p.ObserveMins > 330:
			return nil, fmt.Errorf("发布档案 %q 的观察分钟数需在 0~330（发布机任务的运行时限上限）", p.Product)
		}
		key := p.Owner + "\x00" + p.Product
		if seen[key] {
			return nil, fmt.Errorf("发布档案重复: %q", p.Product)
		}
		seen[key] = true
		out = append(out, p)
	}
	return out, nil
}

type releaseProfileRegistry struct {
	repo     ext.ReleaseProfiles
	profiles []ext.ReleaseProfile
	log      *zap.Logger
}

// syncReleaseProfiles 在启动时用部署配置覆盖同名档案并停用已移除的档案。
func (r *releaseProfileRegistry) syncReleaseProfiles(ctx context.Context) {
	configured := map[string]bool{}
	for _, p := range r.profiles {
		p.UpdatedAt = time.Now().UTC()
		p.Disabled = false
		configured[p.Owner+"\x00"+p.Product] = true
		if err := r.repo.StoreReleaseProfile(ctx, p); err != nil {
			r.log.Warn("relay: 写入发布档案失败", zap.String("product", p.Product), zap.Error(err))
		}
	}
	// 配置里删掉的档案在库里标为停用：历史发布还要引用它，但不再接新发布、不再自动演练。
	existing, err := r.repo.LoadReleaseProfiles(ctx, "")
	if err != nil {
		return
	}
	for _, p := range existing {
		if configured[p.Owner+"\x00"+p.Product] || p.Disabled {
			continue
		}
		p.Disabled, p.UpdatedAt = true, time.Now().UTC()
		if err := r.repo.StoreReleaseProfile(ctx, p); err != nil {
			r.log.Warn("relay: 停用发布档案失败", zap.String("product", p.Product), zap.Error(err))
		}
	}
}

func (r *releaseProfileRegistry) readableRepositories(ctx context.Context, owner string) (map[string]bool, error) {
	allowed := map[string]bool{}
	profiles, err := r.repo.LoadReleaseProfiles(ctx, owner)
	if err != nil {
		return nil, err
	}
	for _, p := range profiles {
		allowed[p.Repo] = true
	}
	return allowed, nil
}
