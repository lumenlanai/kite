package relay

import (
	"sync"
	"time"
)

// 一次起会话请求只有一个真相。
//
// relay 给每个 requestId 记一个内存结果闩：同一 requestId 一旦广播过成功证据（session.started），
// 后来的起会话类错误不再广播给网页；先失败后成功时，成功照常广播。闩十分钟过期，不入库。
type startOutcomeLatch struct {
	mu sync.Mutex
	m  map[string]startOutcomeRecord
}

type startOutcomeRecord struct {
	outcome   string // started / error
	at        time.Time
	lateError bool
}

const (
	startOutcomeStarted = "started"
	startOutcomeError   = "error"
	// startOutcomeLatchTTL：超过它就不再影响判断（网页那边的晚到成功窗口是 150 秒，留足余量）。
	startOutcomeLatchTTL = 10 * time.Minute
)

// note 记下这次请求的结果，返回此前记下的另一种结果（只有状态真正翻转时才有值）。
func (l *startOutcomeLatch) note(requestID, outcome string) (previous string) {
	if requestID == "" || requestID == "\x00" {
		return ""
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[string]startOutcomeRecord{}
	}
	if old, ok := l.m[requestID]; ok {
		if now.Sub(old.at) <= startOutcomeLatchTTL {
			if old.outcome != outcome {
				if old.outcome == startOutcomeStarted {
					if old.lateError {
						return ""
					}
					old.lateError = true
					l.m[requestID] = old
				} else {
					l.m[requestID] = startOutcomeRecord{outcome: outcome, at: now}
				}
				return old.outcome
			}
			return ""
		}
	}
	l.m[requestID] = startOutcomeRecord{outcome: outcome, at: now}
	// 顺手清掉过期记录：这张表只存十分钟内的事，条目数与会话起停同阶。
	if len(l.m) > 4096 {
		for key, rec := range l.m {
			if now.Sub(rec.at) > startOutcomeLatchTTL {
				delete(l.m, key)
			}
		}
	}
	return ""
}

// sawStarted 报告这个 requestId 是否已经广播过成功证据。
func (l *startOutcomeLatch) sawStarted(requestID string) bool {
	if requestID == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.m[requestID]
	return ok && rec.outcome == startOutcomeStarted && time.Since(rec.at) <= startOutcomeLatchTTL
}
