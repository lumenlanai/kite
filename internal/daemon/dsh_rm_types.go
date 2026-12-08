package daemon

import (
	"errors"

	"github.com/lumenlanai/kite/wire"
)

var (
	errDSHTurnRunning = errors.New("dsh: turn running")
	errDSHAnswerTaken = errors.New("dsh: answer taken")
)

const (
	dshWaitPermission         = "permission"
	dshWaitAsk                = "ask"
	dshHistoryUser            = "user_msg"
	dshHistoryUserAttachments = "user_attachments"
	dshHistoryText            = "text_delta"
	dshHistoryThought         = "thought"
	dshHistoryTool            = "tool"
	dshHistoryTurnOpen        = "turn_open"
	dshHistoryTurnClose       = "turn_close"
)

type dshWaitOption struct{ ID, Label string }
type dshWaitView struct {
	WaitID, Kind, Title     string
	Options                 []dshWaitOption
	Multi, Free, WaitQueued bool
}

// dshHistoryFact contains only the facts needed to restore the conversation.
// Field names and kind values preserve existing version-1 records.
type dshHistoryFact struct {
	Seq                              int64
	Kind, TurnID, Text               string
	At                               int64
	ProjectionID, Source, DeliveryID string
	Sender                           *wire.ConvSender
	Attachments                      []wire.ConvAttachment
	TurnState, EndReason             string
	Tool                             *dshHistoryToolView
}
type dshHistoryToolView struct {
	ID, Kind, Title, Status string
	Path                    string `json:"path,omitempty"`
}
