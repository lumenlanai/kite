package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// archiveRescrubReport 是一次回洗的实情。**每一个数都要能对得上账**。
type archiveRescrubReport = ext.ArchiveRescrubReport

// archiveTitleSetter —— 回洗要改标题。单独一个小接口，不动 ArchiveRepo 主契约
// （内存兜底与 MySQL 都实现了它；没实现的部署回洗只写对象、不改标题，如实降级）。
type archiveTitleSetter interface {
	SetTitle(ctx context.Context, id, title string) error
}

// archiveRescrubLister —— 回洗要跨账号翻全量。同样单独一个小接口。
type archiveRescrubLister interface {
	ListForRescrub(ctx context.Context, vendor string, after time.Time, limit int) ([]SessionArchive, error)
}
