package wire

import "time"

const (
	// TypeGroupEvent carries group updates to the owner's web connections.
	TypeGroupEvent Type = "group.event"
	// CapGroupsV1 enables group and project plan tools in the daemon.
	CapGroupsV1 = "groups.v1"
	// OriginGroup identifies delivery initiated by a group ask.
	OriginGroup = "group"
)

type GroupEvent struct {
	GroupID string            `json:"groupId"`
	Rev     uint64            `json:"rev"`
	Kind    string            `json:"kind"`
	Group   *GroupView        `json:"group,omitempty"`
	Member  *GroupMemberView  `json:"member,omitempty"`
	Topic   *GroupTopicView   `json:"topic,omitempty"`
	Message *GroupMessageView `json:"message,omitempty"`
	File    *GroupFileView    `json:"file,omitempty"`
}

type GroupView struct {
	GroupID           string                  `json:"groupId"`
	Name              string                  `json:"name"`
	Purpose           string                  `json:"purpose"`
	MaxChars          int                     `json:"maxChars"`
	ModeratorMemberID string                  `json:"moderatorMemberId,omitempty"`
	Members           []GroupMemberView       `json:"members"`
	Topic             *GroupTopicView         `json:"topic,omitempty"`
	NextSeq           uint64                  `json:"nextSeq"`
	Rev               uint64                  `json:"rev"`
	CreatedAt         time.Time               `json:"createdAt"`
	Unread            uint64                  `json:"unread,omitempty"`
	LatestAt          time.Time               `json:"latestAt"`
	LatestMinutes     *GroupLatestMinutesView `json:"latestMinutes,omitempty"`
}

type GroupMemberView struct {
	BotID          string     `json:"botId,omitempty"`
	MemberID       string     `json:"memberId"`
	Kind           string     `json:"kind"`
	DisplayName    string     `json:"displayName,omitempty"`
	SessionID      string     `json:"sessionId,omitempty"`
	MachineID      string     `json:"machineId"`
	Name           string     `json:"name"`
	Agent          string     `json:"agent"`
	Vendor         string     `json:"vendor"`
	State          string     `json:"state"`
	Offline        bool       `json:"offline"`
	WaitingSince   *time.Time `json:"waitingSince,omitempty"`
	DeliveryState  string     `json:"deliveryState,omitempty"`
	DeliveryReason string     `json:"deliveryReason,omitempty"`
	PendingReason  string     `json:"pendingReason,omitempty"`
	JoinedAt       time.Time  `json:"joinedAt"`
	Role           string     `json:"role"`
	CanInvite      bool       `json:"canInvite"`
	JoinState      string     `json:"joinState"`
	JoinFailCode   string     `json:"joinFailCode,omitempty"`
	Model          string     `json:"model,omitempty"`
	Effort         string     `json:"effort,omitempty"`

	CreatedForGroup bool `json:"createdForGroup,omitempty"`
	Ended           bool `json:"ended,omitempty"`
}

type GroupTopicView struct {
	TopicID        string     `json:"topicId"`
	Title          string     `json:"title"`
	State          string     `json:"state"`
	PauseReason    string     `json:"pauseReason,omitempty"`
	Round          int        `json:"round"`
	MaxRounds      int        `json:"maxRounds"`
	BudgetUsd      float64    `json:"budgetUsd"`
	UsedUsd        float64    `json:"usedUsd"`
	UsageMode      string     `json:"usageMode"`
	WriterMemberID string     `json:"writerMemberId,omitempty"`
	MinutesLink    string     `json:"minutesLink,omitempty"`
	DraftActionID  string     `json:"draftActionId,omitempty"`
	PlanDocURL     string     `json:"planDocUrl,omitempty"`
	StartedAt      time.Time  `json:"startedAt"`
	EndedAt        *time.Time `json:"endedAt,omitempty"`
}

type GroupMessageView struct {
	Seq            uint64            `json:"seq"`
	TopicID        string            `json:"topicId"`
	Kind           string            `json:"kind"`
	AuthorKind     string            `json:"authorKind"`
	AuthorMemberID string            `json:"authorMemberId,omitempty"`
	Text           string            `json:"text"`
	Truncated      bool              `json:"truncated"`
	FullLink       string            `json:"fullLink,omitempty"`
	Mentions       []string          `json:"mentions,omitempty"`
	ToAll          bool              `json:"toAll"`
	Meta           map[string]string `json:"meta,omitempty"`
	Minutes        *GroupMinutesView `json:"minutes,omitempty"`
	At             time.Time         `json:"at"`
}

type GroupMinutesView struct {
	Path    string   `json:"path"`
	Version int      `json:"version"`
	Summary []string `json:"summary"`
}

type GroupLatestMinutesView struct {
	GroupMinutesView
	TopicID string `json:"topicId"`
	Title   string `json:"title"`
}

type GroupFileView struct {
	Path       string    `json:"path"`
	Version    int       `json:"version"`
	Sha256     string    `json:"sha256"`
	Size       int64     `json:"size"`
	WriterKind string    `json:"writerKind"`
	WriterID   string    `json:"writerId,omitempty"`
	Link       string    `json:"link"`
	CreatedAt  time.Time `json:"createdAt"`
}

type PlanSourceView struct {
	Kind      string `json:"kind"`
	GroupID   string `json:"groupId,omitempty"`
	GroupName string `json:"groupName,omitempty"`
	TopicID   string `json:"topicId,omitempty"`
}

type PlanSummaryView struct {
	PlanID  string         `json:"planId"`
	Project string         `json:"project"`
	Title   string         `json:"title"`
	Version int            `json:"version"`
	From    PlanSourceView `json:"from"`
	SavedAt time.Time      `json:"savedAt"`
}

type PlanDocView struct {
	PlanSummaryView
	Markdown string `json:"markdown"`
}
