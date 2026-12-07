package ext

type TeamMemoryRevision struct {
	Version      uint64 `json:"version"`
	WriterID     string `json:"writerId"`
	WriterName   string `json:"writerName"`
	Via          string `json:"via"`
	ProposalID   string `json:"proposalId,omitempty"`
	Reason       string `json:"reason,omitempty"`
	CreatedAt    int64  `json:"createdAt"`
	ContentRunes int    `json:"contentRunes"`
}

type TeamMemoryRevisionDetail struct {
	TeamMemoryRevision
	Content string        `json:"content"`
	Library MemoryLibrary `json:"library"`
	State   string        `json:"state"`
}

type TeamMemoryPayload struct {
	Category MemoryCategory `json:"category"`
	Content  string         `json:"content"`
	Library  MemoryLibrary  `json:"library"`
}

type TeamMemoryProposal struct {
	TeamMemoryLayerRef
	ID            string            `json:"id"`
	Op            string            `json:"op"`
	TargetID      string            `json:"targetId,omitempty"`
	BaseVersion   uint64            `json:"baseVersion"`
	Version       uint64            `json:"version"`
	Payload       TeamMemoryPayload `json:"payload"`
	Note          string            `json:"note"`
	ProposerID    string            `json:"proposerId"`
	ProposerName  string            `json:"proposerName"`
	Via           string            `json:"via"`
	SourceSession string            `json:"sourceSession,omitempty"`
	Evidence      []MemoryEvidence  `json:"evidence,omitempty"`
	State         string            `json:"state"`
	ReviewerID    string            `json:"reviewerId,omitempty"`
	ReviewNote    string            `json:"reviewNote,omitempty"`
	ResultEntryID string            `json:"resultEntryId,omitempty"`
	CreatedAt     int64             `json:"createdAt"`
	DecidedAt     int64             `json:"decidedAt,omitempty"`
	Stale         bool              `json:"stale"`
}

// TeamMemoryProposalRow includes the storage owner used by the proposal transaction.
type TeamMemoryProposalRow struct {
	TeamMemoryProposal
	LayerOwner string `json:"-"`
}
