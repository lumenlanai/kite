package relay

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/lumenlanai/kite/ext"
)

// 🔴 「超限 / 类型不对 / 取不到」三种拒绝**不在这里定义错误值**：它们要带着能上界面的
// 稳定码回给用户（image_too_large / image_not_supported / image_unavailable），
// 所以在收图那一处直接用 actionError 构造——见 collectActionImages。
// 这里只留仓储层自己的两个。
var (
	errActionImageNotFound = errors.New("action image not found")
	errActionImageInvalid  = errors.New("action image invalid")
)

// ActionImage 是一张跟着某场行动走的图。
//
// Bytes 只在存取字节的路径上带值：列表接口一律不带，避免把几 MB 的 base64 塞进
// 行动详情的 JSON 里——那会让整个行动页变慢，而界面这时只需要知道"有几张、多大"。
type ActionImage = ext.ActionImage

// actionImageRepo 是行动贴图的持久化边界。
type actionImageRepo interface {
	// PutActionImages 把这一批图落到某场行动名下。整批要么都进去、要么都不进去。
	PutActionImages(ctx context.Context, images []ActionImage) error
	// ListActionImages 列这场行动的图（不带字节）。
	ListActionImages(ctx context.Context, owner, projectID string) ([]ActionImage, error)
	// GetActionImage 取一张图的字节，按 owner 隔离。
	GetActionImage(ctx context.Context, owner, id string) (ActionImage, error)
}

// memActionImageRepo 是内存实现（单测 / dev / 无 DSN）。
type memActionImageRepo struct {
	mu     sync.RWMutex
	images map[string]ActionImage
}

func newMemActionImageRepo() *memActionImageRepo {
	return &memActionImageRepo{images: map[string]ActionImage{}}
}

var _ actionImageRepo = (*memActionImageRepo)(nil)

func (r *memActionImageRepo) PutActionImages(_ context.Context, images []ActionImage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, image := range images {
		if strings.TrimSpace(image.ID) == "" || strings.TrimSpace(image.Owner) == "" {
			return errActionImageInvalid
		}
		r.images[image.ID] = image
	}
	return nil
}

func (r *memActionImageRepo) ListActionImages(
	_ context.Context, owner, projectID string,
) ([]ActionImage, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ActionImage, 0, 4)
	for _, image := range r.images {
		if image.Owner != owner || image.ProjectID != projectID {
			continue
		}
		image.Bytes = nil
		out = append(out, image)
	}
	sortActionImages(out)
	return out, nil
}

func (r *memActionImageRepo) GetActionImage(
	_ context.Context, owner, id string,
) (ActionImage, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	image, ok := r.images[id]
	if !ok || image.Owner != owner {
		return ActionImage{}, errActionImageNotFound
	}
	return image, nil
}

// sortActionImages 按贴上来的先后排：用户是按顺序描述问题的，界面就该按那个顺序显示。
func sortActionImages(list []ActionImage) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j].CreatedAt.Before(list[j-1].CreatedAt); j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
}
