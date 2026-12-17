package daemon

import "time"

type convStreamDiag struct {
	blockedOn string
	retryAt   time.Time
	bodyBytes int64
}

// publishDiagLocked publishes only metadata for the watchdog and local diagnostics.
func (s *convStream) publishDiagLocked() {
	diag := convStreamDiag{bodyBytes: s.bodyBytes}
	switch {
	case s.mode == convStreamClosed || s.mode == convStreamLegacy:
	case s.mode == convStreamOpening:
		diag.blockedOn = "open"
		switch {
		case s.awaitHello:
			diag.blockedOn = "reconnect"
		case s.initial && s.link != nil && !s.link.convStoreAck.Load():
			diag.blockedOn = "capability"
		case s.resync != nil:
			diag.blockedOn = "resync"
		case !s.openAt.IsZero():
			diag.retryAt = s.openAt.Add(10 * time.Second)
		}
	case s.inflight != nil && !s.sentAt.IsZero():
		diag.blockedOn, diag.retryAt = "batch_ack", s.sentAt.Add(30*time.Second)
	case s.inflight != nil:
		diag.blockedOn, diag.retryAt = "batch_retry", s.retryAt
	case len(s.bodyQueue) > 0:
		diag.blockedOn, diag.retryAt = "blob_upload", s.bodyRetryAt
		if !s.bodyRetryAt.IsZero() {
			diag.blockedOn = "blob_retry"
		}
	case s.sealing:
		diag.blockedOn = "rebuild"
	case s.parent != "":
		diag.blockedOn = "parent"
	}
	if prev := s.diag.Load(); prev == nil || *prev != diag {
		s.diag.Store(&diag)
	}
}

func (l *RelayLink) registerConvStallSignal() {
	registerStallSignal(stallSignalFunc{name: "conv", sample: func() (int64, bool) {
		now := time.Now()
		var oldest int64
		l.convStreams.Range(func(_, value any) bool {
			oldest = max(oldest, ageMillis(now, value.(*convStream).firstSentAt.Load()))
			return true
		})
		return oldest, true
	}})
}

type diagConvSummary struct {
	Available          bool            `json:"available"`
	Streams            int             `json:"streams"`
	InflightAgeMSMax   int64           `json:"inflightAgeMsMax"`
	BlockedOn          string          `json:"blockedOn"`
	NextRetryInMS      int64           `json:"nextRetryInMs"`
	BodyQueueBytes     int64           `json:"bodyQueueBytes"`
	BodyRejected       int64           `json:"bodyRejected"`
	LastReject         *diagConvReject `json:"lastReject"`
	ProjectionItemsMax int             `json:"projectionItemsMax"`
}

type diagConvReject struct {
	Code    string `json:"code"`
	AtAgoMS int64  `json:"atAgoMs"`
}

func (l *RelayLink) collectConvDiag(now time.Time) diagConvSummary {
	var out diagConvSummary
	var nextRetry time.Time
	var lastReject *convUploadReject
	var oldestBlocked int64
	l.convStreams.Range(func(_, value any) bool {
		s := value.(*convStream)
		out.Streams++
		age := ageMillis(now, s.firstSentAt.Load())
		out.InflightAgeMSMax = max(out.InflightAgeMSMax, age)
		out.BodyRejected += s.bodyRejected.Load()
		if reject := s.lastReject.Load(); reject != nil && (lastReject == nil || reject.At.After(lastReject.At)) {
			lastReject = reject
		}
		if s.proj != nil {
			out.ProjectionItemsMax = max(out.ProjectionItemsMax, s.proj.ItemCount())
		}
		if diag := s.diag.Load(); diag != nil {
			out.BodyQueueBytes += diag.bodyBytes
			if diag.blockedOn != "" && (out.BlockedOn == "" || age > oldestBlocked || age == oldestBlocked && diag.blockedOn < out.BlockedOn) {
				out.BlockedOn, oldestBlocked = diag.blockedOn, age
			}
			if diag.retryAt.After(now) && (nextRetry.IsZero() || diag.retryAt.Before(nextRetry)) {
				nextRetry = diag.retryAt
			}
		}
		return true
	})
	out.NextRetryInMS = max(0, nextRetry.Sub(now).Milliseconds())
	if lastReject != nil {
		code := lastReject.Code
		switch code {
		case "batch_invalid", "session_unknown", "stream_absent", "item_conflict", "archived_conflict", "item_too_large",
			"blob_quota", "blob_too_large", "blob_timeout", "session_mismatch", "invalid_arguments":
		default:
			code = "refused"
		}
		out.LastReject = &diagConvReject{Code: code, AtAgoMS: sinceMillis(now, lastReject.At)}
	}
	return out
}
