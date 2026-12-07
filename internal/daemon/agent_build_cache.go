package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

const buildCacheGenerationMarker = ".kite-generation"

type agentBuildCacheOptions struct {
	Root          string
	MaxBytes      int64
	MaxAge        time.Duration
	CheckInterval time.Duration
	Now           func() time.Time
}

// agentBuildCache gives Kite-launched Codex sessions one shared, persistent, narrowly writable
// build-cache generation. Maintenance rotates the whole generation only while no Codex process
// holds a lease: deleting individual Go/pnpm store files concurrently can corrupt an active build.
type agentBuildCache struct {
	options agentBuildCacheOptions
	log     *zap.Logger

	mu        sync.Mutex
	active    int
	pending   bool
	lastCheck time.Time
}

type agentBuildCacheLease struct {
	Root string
	Args []string
	Env  []string

	cache *agentBuildCache
	once  sync.Once
}

func newAgentBuildCache(options agentBuildCacheOptions, log *zap.Logger) *agentBuildCache {
	options.Root = filepath.Clean(options.Root)
	if options.Now == nil {
		options.Now = time.Now
	}
	if log == nil {
		log = zap.NewNop()
	}
	return &agentBuildCache{options: options, log: log}
}

func (c *agentBuildCache) start(ctx context.Context) {
	if c == nil || c.options.Root == "" || c.options.CheckInterval <= 0 {
		return
	}
	go func() {
		// acquire performs the first inspection lazily. The ticker handles later idle periods without
		// creating cache directories on machines that never launch Codex.
		ticker := time.NewTicker(c.options.CheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.maintain()
			}
		}
	}()
}

func (c *agentBuildCache) acquire() (*agentBuildCacheLease, error) {
	if c == nil || c.options.Root == "" {
		return nil, errors.New("agent build cache is disabled")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.options.Now()
	if c.active == 0 && c.checkDueLocked(now) {
		if err := c.maintainLocked(now); err != nil {
			c.log.Warn("Codex 构建缓存维护失败，保留现有磁盘缓存", zap.Error(err))
		}
	}
	current := filepath.Join(c.options.Root, "current")
	if err := ensureBuildCacheGeneration(current, now); err != nil {
		return nil, fmt.Errorf("prepare Codex build cache: %w", err)
	}
	c.active++
	return &agentBuildCacheLease{
		Root: current,
		Args: []string{"--add-dir", current},
		Env: []string{
			"GOCACHE=" + filepath.Join(current, "go-build"),
			"GOMODCACHE=" + filepath.Join(current, "go-mod"),
			"GOTMPDIR=" + filepath.Join(current, "go-tmp"),
			"PNPM_CONFIG_STORE_DIR=" + filepath.Join(current, "pnpm-store"),
		},
		cache: c,
	}, nil
}

func (l *agentBuildCacheLease) Release() {
	if l == nil || l.cache == nil {
		return
	}
	l.once.Do(func() { l.cache.release() })
}

func (c *agentBuildCache) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active > 0 {
		c.active--
	}
	if c.active != 0 || (!c.pending && !c.checkDueLocked(c.options.Now())) {
		return
	}
	if err := c.maintainLocked(c.options.Now()); err != nil {
		c.log.Warn("Codex 构建缓存转空闲后的补清失败", zap.Error(err))
	}
}

func (c *agentBuildCache) maintain() {
	if c == nil || c.options.Root == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active > 0 {
		c.pending = true
		c.log.Debug("Codex 构建缓存维护延后：仍有活跃会话", zap.Int("active", c.active))
		return
	}
	if !c.checkDueLocked(c.options.Now()) && !c.pending {
		return
	}
	if err := c.maintainLocked(c.options.Now()); err != nil {
		c.log.Warn("Codex 构建缓存定期维护失败", zap.Error(err))
	}
}

func (c *agentBuildCache) checkDueLocked(now time.Time) bool {
	return c.lastCheck.IsZero() || c.options.CheckInterval <= 0 || now.Sub(c.lastCheck) >= c.options.CheckInterval
}

func (c *agentBuildCache) maintainLocked(now time.Time) error {
	c.lastCheck = now
	c.pending = false
	if err := os.MkdirAll(c.options.Root, 0o700); err != nil {
		return err
	}
	// 上次没删完的旧缓存代删不掉（只读目录、被占用……）只记告警，不拦住本次维护：否则它会让每次维护提前返回，
	// current 永远不再轮换，缓存越长越大（10-13 实撞：约 980 MB 旧代一直留着，current 也不再轮换）。
	// 但删不掉的旧代要有上限：累计大小在告警里写明；累计达到两代的上限就暂停轮换——再轮换只会再留下一代删不掉的，
	// 越堆越多（此时需要人看一眼那些目录，告警会一直报）。
	if stuck, err := c.removeRetiredLocked(); err != nil {
		c.log.Warn("旧构建缓存代没删干净", zap.Error(err), zap.Int64("stuckBytes", stuck))
		if c.options.MaxBytes > 0 && stuck >= 2*c.options.MaxBytes {
			c.log.Warn("删不掉的旧构建缓存代已达上限，暂停轮换，请处理后重启", zap.Int64("stuckBytes", stuck), zap.Int64("limitBytes", 2*c.options.MaxBytes))
			return nil
		}
	}
	current := filepath.Join(c.options.Root, "current")
	if err := ensureBuildCacheGeneration(current, now); err != nil {
		return err
	}
	size, err := directorySize(current)
	if err != nil {
		return err
	}
	createdAt := buildCacheGenerationTime(current)
	overSize := c.options.MaxBytes > 0 && size > c.options.MaxBytes
	overAge := c.options.MaxAge > 0 && now.Sub(createdAt) >= c.options.MaxAge
	if !overSize && !overAge {
		return nil
	}
	reason := "age"
	if overSize {
		reason = "size"
	}
	retired := filepath.Join(c.options.Root, ".retired-"+strconv.FormatInt(now.UnixNano(), 10))
	if err := os.Rename(current, retired); err != nil {
		return fmt.Errorf("retire build cache generation: %w", err)
	}
	if err := ensureBuildCacheGeneration(current, now); err != nil {
		// Best-effort rollback keeps the previously working cache usable if disk/permission changed.
		_ = buildCacheRemove(current)
		_ = os.Rename(retired, current)
		return fmt.Errorf("create replacement build cache generation: %w", err)
	}
	if err := buildCacheRemove(retired); err != nil {
		return fmt.Errorf("remove retired build cache generation: %w", err)
	}
	c.log.Info("已轮换 Codex 磁盘构建缓存", zap.String("reason", reason), zap.Int64("bytes", size),
		zap.String("root", c.options.Root))
	return nil
}

// removeRetiredLocked 删掉上次中断留下的旧代。返回仍然删不掉的旧代累计大小（字节）和第一个错误；
// 一个删不掉不影响继续尝试其余的。
func (c *agentBuildCache) removeRetiredLocked() (int64, error) {
	entries, err := os.ReadDir(c.options.Root)
	if err != nil {
		return 0, err
	}
	var stuck int64
	var first error
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), ".retired-") {
			continue
		}
		path := filepath.Join(c.options.Root, entry.Name())
		if err := buildCacheRemove(path); err != nil {
			if size, sizeErr := directorySize(path); sizeErr == nil {
				stuck += size
			}
			if first == nil {
				first = fmt.Errorf("remove interrupted cache retirement %s: %w", entry.Name(), err)
			}
		}
	}
	return stuck, first
}

// buildCacheRemove 是删除一整代缓存的入口；测试里替换，用来造「删不掉」。
var buildCacheRemove = removeBuildCacheTree

// removeBuildCacheTree 删除一整代缓存。Go 模块缓存会把模块目录设成只读（0555），
// os.RemoveAll 删不掉其中的文件；失败时给树内目录补上属主写权限再删一次。
// WalkDir 不跟随符号链接，不会改到缓存目录之外的权限。
func removeBuildCacheTree(path string) error {
	if err := os.RemoveAll(path); err == nil {
		return nil
	}
	_ = filepath.WalkDir(path, func(p string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(path)
}

func ensureBuildCacheGeneration(current string, now time.Time) error {
	if err := os.MkdirAll(current, 0o700); err != nil {
		return err
	}
	for _, name := range []string{"go-build", "go-mod", "go-tmp", "pnpm-store"} {
		if err := os.MkdirAll(filepath.Join(current, name), 0o700); err != nil {
			return err
		}
	}
	marker := filepath.Join(current, buildCacheGenerationMarker)
	if _, err := os.Stat(marker); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.WriteFile(marker, []byte(now.UTC().Format(time.RFC3339Nano)+"\n"), 0o600)
}

func buildCacheGenerationTime(current string) time.Time {
	marker := filepath.Join(current, buildCacheGenerationMarker)
	if raw, err := os.ReadFile(marker); err == nil {
		if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(raw))); err == nil {
			return parsed
		}
	}
	if info, err := os.Stat(current); err == nil {
		return info.ModTime()
	}
	return time.Time{}
}

func directorySize(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 || entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}
