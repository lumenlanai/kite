package ext

import (
	"context"
	"time"
)

// ArchiveRepo is the relay's persisted archive index.
type ArchiveRepo interface {
	Save(context.Context, SessionArchive) error
	ListByAccount(ctx context.Context, accountID string, limit int) ([]SessionArchive, error)
	ListByMachineIDs(ctx context.Context, machineIDs []string, limit int) ([]SessionArchive, error)
	ListPage(context.Context, ArchiveListSpec) ([]SessionArchive, error)
	Count(context.Context, ArchiveListSpec) (int, error)
	GroupCounts(ctx context.Context, spec ArchiveListSpec, edges []time.Time) (ArchiveGroups, error)
	Get(ctx context.Context, id string) (SessionArchive, bool, error)
	RecordStateCounts(ctx context.Context) (map[string]int, error)
	RecordFailures(ctx context.Context, limit int) (map[string]string, error)
}

// ArchiveSessionInfoReader optionally reads archive metadata for selected sessions.
type ArchiveSessionInfoReader interface {
	InfoBySessionIDs(ctx context.Context, owner string, ids []string) (map[string]ArchivedSessionInfo, error)
}

// ArchiveSessionTitleReader optionally reads archive titles for selected sessions.
type ArchiveSessionTitleReader interface {
	TitlesBySessionIDs(ctx context.Context, owner string, ids []string) (map[string]string, error)
}

// ArchiveListSpec selects owners, filters and page boundaries for the archive index.
type ArchiveListSpec struct {
	// AccountID 是本人（归档记在谁名下）。dev 逃生身份用空串。
	AccountID string
	// MachineIDs 是本人自有的机器：这些机器上他人起的归档本人也看得见。空 = 只看本人名下。
	MachineIDs []string

	// 分组维度上的筛选（与 archiveFilter 同义）：Vendor 空值按 archiveDefaultVendor 算；Since 含，Before 不含。
	Vendor    string
	MachineID string
	Since     time.Time
	Before    time.Time

	// Keyword 是关键字（大小写不敏感的子串）：命中标题 / 机器名 / 机器 ID / 智能体 / 工作区，KeywordSessionID 时还含会话 ID。
	// KeywordMachineIDs 是「显示名命中关键字的机器」（relay 从 registry 解析）：旧归档没存机器名，列表上显示的是 registry 里的名字，
	// 所以这些机器上机器名为空的旧归档也算命中——与列出来的机器名一致。
	Keyword           string
	KeywordSessionID  bool
	KeywordMachineIDs []string

	// OnlyPending：只要还没纳入记忆的。
	OnlyPending bool

	// Oldest：旧的在前（默认新的在前）。同一时刻的几条按编号同向排。
	Oldest bool

	// After 是游标：上一页最后一行的位置（HasAfter 才生效）。游标之后取 Limit 行。
	HasAfter bool
	AfterAt  time.Time
	AfterID  string

	// Skip 跳过前面多少行（旧的 offset 形态）；与游标二选一。
	Skip  int
	Limit int
}
