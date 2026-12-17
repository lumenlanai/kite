package wire

// Conversation store frames are exchanged between daemon and relay.
const (
	TypeConvStreamOpen  Type = "conv.stream.open"
	TypeConvStreamState Type = "conv.stream.state"
	TypeConvIngest      Type = "conv.ingest"
	TypeConvIngestAck   Type = "conv.ingest.ack"
)

type ConvStreamOpen struct {
	SessionID         string `json:"sessionId"`
	Vendor            string `json:"vendor"`
	AgentVersion      string `json:"agentVersion"`
	HasHistory        bool   `json:"hasHistory,omitempty"`
	Existing          bool   `json:"existing,omitempty"`
	Incomplete        string `json:"incomplete,omitempty"`
	Title             string `json:"title,omitempty"`
	Workspace         string `json:"workspace,omitempty"`
	CommittedAfterSeq int64  `json:"committedAfterSeq,omitempty"`
}

type ConvCursor struct {
	Gen     int      `json:"gen"`
	Files   []string `json:"files"` // Native source identifiers without local paths.
	File    int      `json:"file"`
	ReadOff int64    `json:"readOff"`
	Anchor  string   `json:"anchor,omitempty"`
}

type ConvStreamState struct {
	SessionID string      `json:"sessionId"`
	State     string      `json:"state"`
	Gen       int         `json:"gen"`
	Through   int64       `json:"through"`
	MaxSeq    int64       `json:"maxSeq"`
	Cursor    *ConvCursor `json:"cursor,omitempty"`
	Committed []ConvSeqID `json:"committed,omitempty"`
	More      bool        `json:"more,omitempty"`
	Code      string      `json:"code,omitempty"`
}

type ConvSeqID struct {
	Seq    int64  `json:"seq"`
	IDHash string `json:"idHash"`
	Ver    int64  `json:"ver"`
}

// ConvSrc orders items within a source. For Codex, Pos is the record ordinal.
type ConvSrc struct {
	File int   `json:"file"`
	Pos  int64 `json:"pos"`
}

type ConvIngest struct {
	SessionID   string           `json:"sessionId"`
	Batch       int64            `json:"batch"`
	Gen         int              `json:"gen"`
	Items       []ConvIngestItem `json:"items,omitempty"`
	Reanchor    []ConvReanchor   `json:"reanchor,omitempty"` // Applies after Items, before Hides and HideFromSrc.
	Hides       []ConvSeqRange   `json:"hides,omitempty"`
	HideFromSrc *ConvSrc         `json:"hideFromSrc,omitempty"`
	Rebuild     *ConvRebuild     `json:"rebuild,omitempty"` // Applies after Items and Hides.
	Hide        *ConvHideRange   `json:"hide,omitempty"`
	Through     int64            `json:"through"`
	Cursor      ConvCursor       `json:"cursor"`
	Support     *ConvSupport     `json:"support,omitempty"`
	CaughtUp    bool             `json:"caughtUp,omitempty"`
	End         *ConvIngestEnd   `json:"end,omitempty"`
}

type ConvIngestItem struct {
	Item  ConvItem `json:"item"`
	Src   ConvSrc  `json:"src"`
	NavW  int      `json:"navW"`
	Paths []string `json:"paths,omitempty"`
}

// ConvReanchor moves an item carried over a rebuild without being sent again
// to the batch's generation and to its position in the current source. It
// applies only while the stored item at Seq is the same ID, still at Ver.
type ConvReanchor struct {
	ID  string  `json:"id"`
	Seq int64   `json:"seq"`
	Ver int64   `json:"ver"`
	Src ConvSrc `json:"src"`
}

type ConvSeqRange struct {
	From int64 `json:"from"`
	To   int64 `json:"to"`
}

type ConvHideRange struct {
	Gen     int   `json:"gen"`
	FromSeq int64 `json:"fromSeq"`
	ToSeq   int64 `json:"toSeq"`
}

type ConvRebuild struct {
	NewGen int `json:"newGen"`
}

type ConvIngestEnd struct {
	EndedAt  int64             `json:"endedAt"`
	Outcome  ConvRecordOutcome `json:"outcome"`
	Complete bool              `json:"complete"`
	// Incomplete names why an incomplete record lacks part of its native
	// record, as ConvStreamOpen.Incomplete does. Older relays ignore it.
	Incomplete string `json:"incomplete,omitempty"`
}

type ConvIngestAck struct {
	SessionID    string             `json:"sessionId"`
	Batch        int64              `json:"batch"`
	Result       string             `json:"result"` // ok | retry | refused
	Through      int64              `json:"through"`
	RetryAfterMs int                `json:"retryAfterMs,omitempty"`
	Code         string             `json:"code,omitempty"`
	Rejected     []ConvIngestReject `json:"rejected,omitempty"`
}

type ConvIngestReject struct {
	Seq  int64  `json:"seq"`
	Code string `json:"code"`
}
