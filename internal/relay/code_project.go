package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/gitremote"
)

// ── 代码项目：这件事在哪儿做────────────────────────────────
//
// 那场行动派到了一台没有那条路径的机器上，根子在更前面：行动的工作区是隐式的。
// 网页发起时不问，于是取「默认领队」配置里那个目录，绑死在一台机器上，界面不显示、
// 领队也改不了。这一版把「这件事在哪儿做」变成一个能被查询、能被记住的对象。
//
// 🔴 这里的 project 是**用户的代码项目**（云鸢 Kite、项目管理应用 project tracker…），
// 不是 ActionProject（一场行动）。relay 里 project 一词已被行动占住，因此本文件
// 全部带 Code 前缀——两者同名会让每一处 join 都要先想一秒「这是哪个 project」。

// CodeProject 是账号级的一个代码项目。
type CodeProject struct {
	ID          string `json:"id"`
	Owner       string `json:"-"`
	DisplayName string `json:"displayName"`
	// Aliases 是用户平时怎么称呼它。本版只存不用：从原话里提炼别名属上下文层。
	Aliases []string `json:"aliases,omitempty"`
	// Fingerprint 是归一化 remote，空 = 没托管 git。空的项目照样成立，只是不自动认亲。
	Fingerprint string    `json:"-"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// CodeProjectWorkspace 是「这个项目在这台机器上的这个目录」。
type CodeProjectWorkspace struct {
	Owner     string `json:"-"`
	ProjectID string `json:"-"`
	MachineID string `json:"machineId"`
	Path      string `json:"path"`
	// Remote 是原样 remote（未归一化）：界面上显示用户认得的那一串，不是指纹。
	Remote     string     `json:"remote,omitempty"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
}

var (
	errCodeProjectNotFound = errors.New("code project not found")
	errCodeProjectInvalid  = errors.New("invalid code project")
)

// codeProjectRepo 是事实层的持久化口。内存实现供单测，MySQL 实现供生产。
type codeProjectRepo interface {
	// UpsertByFingerprint 按归一化 remote 认亲：指纹非空且已有同指纹项目时返回那一个，
	// 否则新建。指纹为空时**每次都新建**——没有 remote 就没有认亲依据，
	// 硬凑一个（比如按目录名）会把两个同名不同源的项目粘成一个。
	UpsertByFingerprint(ctx context.Context, owner, fingerprint, displayName string) (CodeProject, error)
	GetProject(ctx context.Context, owner, id string) (CodeProject, bool, error)
	ListProjects(ctx context.Context, owner string) ([]CodeProject, error)
	UpdateProject(ctx context.Context, owner, id, displayName string, aliases []string) (CodeProject, error)
	DeleteProject(ctx context.Context, owner, id string) error
	// RememberWorkspace 记一笔「项目 × 机器 × 目录」，并把 last_used_at 推到 usedAt。
	RememberWorkspace(ctx context.Context, ws CodeProjectWorkspace) error
	ListWorkspaces(ctx context.Context, owner, projectID string) ([]CodeProjectWorkspace, error)
	// ListWorkspacesByMachine 列出某台机器上记过的全部路径（失效判定与界面表格用）。
	ListWorkspacesByMachine(ctx context.Context, owner, machineID string) ([]CodeProjectWorkspace, error)
	// ListWorkspacesByOwner 一次取出这个账号记过的全部路径（按最近使用倒序），供按项目归组。
	// 记忆页此前对每个项目各查一次（N+1），项目一多首屏就慢在这里。
	ListWorkspacesByOwner(ctx context.Context, owner string) ([]CodeProjectWorkspace, error)
	ForgetWorkspace(ctx context.Context, owner, machineID, path string) error
	// LookupByNameOrRemote 是 lookup_workspace 的底：按显示名 / 别名 / remote 找项目。
	LookupByNameOrRemote(ctx context.Context, owner, query string) ([]CodeProject, error)
}

// ── 归一化 remote ────────────────────────────────────────────────────────────
//
// 🔴 归一化只解决「这两个目录是不是同一个东西」，解决不了「用户嘴里那个词指哪个东西」。
// 「云鸢 ↔ kite」在字符串上毫无关联，那一层归上下文记忆。
//
// 校验规则：
//   - git@host:owner/repo 与 https://host/owner/repo 与 ssh://git@host/owner/repo 归成同一形态；
//   - 去 .git 后缀、去尾斜杠；
//   - host 小写（路径**不**小写：GitHub 不区分大小写，但自建 gitea / gitlab 区分，
//     把 owner/repo 也压小写会把两个不同的仓认成同一个）；
//   - 去掉 userinfo（git@ / oauth token@）与端口外的一切多余部分。

// NormalizeGitRemote 把一串 remote 归一成 `host/owner/repo` 形态。
//
// 实现搬去了 internal/gitremote —— daemon 侧「落点上已有的仓是不是同一个」要用同一把尺
// 这里留一个名字，relay 里既有的调用一个字都不用改。
func NormalizeGitRemote(raw string) string { return gitremote.Normalize(raw) }

// pathFingerprint 是路径的 sha256（十六进制）。路径进不了 MySQL 索引，用它当主键的一段。
func pathFingerprint(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:])
}

// projectDisplayNameFromRemote 从 remote 或路径里取一个能给人看的默认名。
// 取不出来时返回空——**宁可让用户自己命名，也不造一个像模像样的错名字**。
func projectDisplayNameFromRemote(fingerprint, path string) string {
	if fingerprint != "" {
		parts := strings.Split(fingerprint, "/")
		if last := parts[len(parts)-1]; last != "" {
			return last
		}
	}
	trimmed := strings.TrimRight(strings.TrimSpace(path), "/\\")
	if trimmed == "" {
		return ""
	}
	idx := strings.LastIndexAny(trimmed, "/\\")
	if idx < 0 {
		return trimmed
	}
	return trimmed[idx+1:]
}
