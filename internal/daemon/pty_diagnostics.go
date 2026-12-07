package daemon

import (
	"time"

	"github.com/lumenlanai/kite/wire"
)

// ptyDiagnosticObserver is an opt-in, observation-only tap. Normal sessions
// leave it nil. The network diagnostic test owns bounded buffering and files;
// no callback returns a result to a resize, guard, write or wait decision.
type ptyDiagnosticObserver struct {
	Read   func(time.Time, uint64, int)
	Output func(time.Time, int64, []byte) // Existing secret filter applied; before VT parsing.
	Fed    func(time.Time, int64)
	Resize func(string, time.Time, uint16, uint16)
	Ask    func(askDiagnosticEvent)
}

type askDiagnosticEvent struct {
	At             time.Time           `json:"at"`
	Phase          string              `json:"phase"`
	Step           int                 `json:"step"`
	CompletedSteps int                 `json:"completedSteps"`
	Keys           []byte              `json:"keys,omitempty"`
	Final          bool                `json:"final,omitempty"`
	Matched        *bool               `json:"matched,omitempty"`
	CheckedScreen  string              `json:"checkedScreen,omitempty"`
	Reason         string              `json:"reason,omitempty"`
	Detail         string              `json:"detail,omitempty"`
	RequestID      string              `json:"requestId,omitempty"`
	MenuID         string              `json:"menuId,omitempty"`
	Questions      []wire.ConvQuestion `json:"questions,omitempty"`
}

func (s *ptySession) diagnoseAsk(event askDiagnosticEvent) {
	if observer := s.diagnostic.Load(); observer != nil && observer.Ask != nil {
		event.At = time.Now()
		observer.Ask(event)
	}
}

func (t ptyAskTerm) diagnoseAsk(event askDiagnosticEvent) { t.s.diagnoseAsk(event) }

func (d *askDriver) diagnose(event askDiagnosticEvent) {
	if term, ok := d.t.(interface{ diagnoseAsk(askDiagnosticEvent) }); ok {
		term.diagnoseAsk(event)
	}
}
