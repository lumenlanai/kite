package relay

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"
)

var convReadLatencyBounds = [...]time.Duration{10 * time.Millisecond, 50 * time.Millisecond, 200 * time.Millisecond, time.Second, 5 * time.Second, 12 * time.Second}

type convStatsWindow struct {
	paths   map[string]int
	denials map[string]int
	latency map[string][len(convReadLatencyBounds) + 1]int
}

type convStats struct {
	mu     sync.Mutex
	window convStatsWindow
}

func (s *convStats) read(path, reason string, elapsed time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.window.paths == nil {
		s.window.paths = make(map[string]int)
	}
	s.window.paths[path]++
	if reason != "" {
		s.window.paths[path+"/"+reason]++
	}
	if path != "daemon" {
		s.observeLatencyLocked(path, elapsed)
	}
}

func (s *convStats) observeLatency(path string, elapsed time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observeLatencyLocked(path, elapsed)
}

func (s *convStats) observeLatencyLocked(path string, elapsed time.Duration) {
	if s.window.latency == nil {
		s.window.latency = make(map[string][len(convReadLatencyBounds) + 1]int)
	}
	bucket := len(convReadLatencyBounds)
	for i, bound := range convReadLatencyBounds {
		if elapsed <= bound {
			bucket = i
			break
		}
	}
	hist := s.window.latency[path]
	hist[bucket]++
	s.window.latency[path] = hist
}

func (s *convStats) denied(source, code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.window.denials == nil {
		s.window.denials = make(map[string]int)
	}
	s.window.denials[source+"/"+code]++
}

func (s *convStats) flush(log *zap.Logger, detached int64) {
	s.mu.Lock()
	window := s.window
	s.window = convStatsWindow{}
	s.mu.Unlock()
	if len(window.paths) == 0 && len(window.denials) == 0 && len(window.latency) == 0 && detached == 0 {
		return
	}
	log.Info("对话快照路径统计", zap.Any("paths", window.paths), zap.Any("denials", window.denials),
		zap.Any("latencyBuckets", window.latency), zap.Int64("detached", detached))
}

func init() {
	registerLoop("conv", "convStats", loopPhase("main.runTerminalPushOutbox"), func(ctx context.Context, a *App) {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				var detached int64
				if store, ok := a.convStore.(mysqlConvStore); ok {
					queryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
					err := store.db.QueryRowContext(queryCtx, "SELECT COUNT(*) FROM conv_streams WHERE state=?", convDetached).Scan(&detached)
					cancel()
					if err != nil {
						a.log.Debug("读取已脱离的对话流存量失败", zap.Error(err))
					}
				}
				a.convStats.flush(a.log, detached)
			}
		}
	})
}
