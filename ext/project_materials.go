package ext

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"
)

var (
	ErrProjectNotConnected   = errors.New("external project source is not connected")
	ErrAcceptancePlanChanged = errors.New("acceptance plan has changed")
	ErrProjectDenied         = errors.New("external project source denied the request")
)

type ProjectToolFailure struct{ Code string }

func (e *ProjectToolFailure) Error() string { return e.Code }

type ExternalProject struct{ ID, Name, Repo, LinkedProjectID string }
type AcceptanceProject struct{ Code, LinkedProjectID string }
type PlanItemRevision struct {
	ID      string
	Version int
	Status  string
}
type PlanUpdate struct {
	ProjectID, PlanItemID        string
	ExpectedVersion              int
	Operation, Code, EvidenceRef string
}
type PlanUpdateReceipt struct{ ID, Status string }

type AcceptancePlanAnswer struct {
	ConfirmationID, Action, Digest string
	CardVersion                    int64
	Round                          int
	Redlines                       []string
}

type ProjectMaterials interface {
	CreationConfirmationsEnabled() bool
	Projects(ctx context.Context, owner, purpose string) ([]ExternalProject, error)
	Milestones(ctx context.Context, owner, purpose string, projectID string) ([]ProjectMilestone, error)
	MilestoneSummaries(ctx context.Context, owner, purpose string, projectID string) ([]ProjectMilestone, error)
	Milestone(ctx context.Context, owner, purpose string, projectID, milestoneID string) (ProjectMilestone, error)
	PlanItems(ctx context.Context, owner, purpose string, projectID, milestoneID string) ([]ProjectPlanItem, error)
	AcceptanceProjects(ctx context.Context, owner, purpose string) ([]AcceptanceProject, error)
	AcceptancePlans(ctx context.Context, owner, purpose string) ([]AcceptancePlanConfirmation, error)
	CreationConfirmations(ctx context.Context, owner, purpose string) ([]CreationConfirmation, error)
	PlanItemRevisions(ctx context.Context, owner, purpose string, projectID, milestoneID string, offset, limit int) ([]PlanItemRevision, error)
}

type ProjectUpdates interface {
	AnswerAcceptancePlan(ctx context.Context, owner, bearer string, answer AcceptancePlanAnswer) error
	OpenAcceptanceVersion(ctx context.Context, owner, purpose string, project, version, summary string) (AcceptanceVersion, error)
	ApplyPlanUpdate(ctx context.Context, owner, purpose string, update PlanUpdate) (PlanUpdateReceipt, error)
}

// DisconnectedProjects supplies the default when the deployment has no external source.
type DisconnectedProjects struct{}

func (DisconnectedProjects) CreationConfirmationsEnabled() bool { return false }

func (DisconnectedProjects) AnswerAcceptancePlan(context.Context, string, string, AcceptancePlanAnswer) error {
	return ErrProjectNotConnected
}

func (DisconnectedProjects) Projects(ctx context.Context, owner, purpose string) ([]ExternalProject, error) {
	return nil, ErrProjectNotConnected
}

func (DisconnectedProjects) Milestones(ctx context.Context, owner, purpose string, projectID string) ([]ProjectMilestone, error) {
	return nil, ErrProjectNotConnected
}

func (DisconnectedProjects) MilestoneSummaries(ctx context.Context, owner, purpose string, projectID string) ([]ProjectMilestone, error) {
	return nil, ErrProjectNotConnected
}

func (DisconnectedProjects) Milestone(ctx context.Context, owner, purpose string, projectID, milestoneID string) (ProjectMilestone, error) {
	return ProjectMilestone{}, ErrProjectNotConnected
}

func (DisconnectedProjects) PlanItems(ctx context.Context, owner, purpose string, projectID, milestoneID string) ([]ProjectPlanItem, error) {
	return nil, ErrProjectNotConnected
}

func (DisconnectedProjects) AcceptanceProjects(ctx context.Context, owner, purpose string) ([]AcceptanceProject, error) {
	return nil, ErrProjectNotConnected
}

func (DisconnectedProjects) AcceptancePlans(ctx context.Context, owner, purpose string) ([]AcceptancePlanConfirmation, error) {
	return nil, ErrProjectNotConnected
}

func (DisconnectedProjects) CreationConfirmations(ctx context.Context, owner, purpose string) ([]CreationConfirmation, error) {
	return nil, ErrProjectNotConnected
}

func (DisconnectedProjects) PlanItemRevisions(ctx context.Context, owner, purpose string, projectID, milestoneID string, offset, limit int) ([]PlanItemRevision, error) {
	return nil, ErrProjectNotConnected
}

func (DisconnectedProjects) OpenAcceptanceVersion(ctx context.Context, owner, purpose string, project, version, summary string) (AcceptanceVersion, error) {
	return AcceptanceVersion{}, ErrProjectNotConnected
}

func (DisconnectedProjects) ApplyPlanUpdate(ctx context.Context, owner, purpose string, update PlanUpdate) (PlanUpdateReceipt, error) {
	return PlanUpdateReceipt{}, ErrProjectNotConnected
}

type ProjectCriterion struct {
	Handoff      json.RawMessage
	Code         string
	Text         string
	Met          bool
	HasEvidence  bool
	EvidenceRef  string
	EvidenceRefs []string
	Evidence     []string
	HandoffTo    string
	AfterRelease bool
}

type ProjectMilestone struct {
	ProjectID string
	ID        string
	Name      string
	Goal      string
	Status    string
	ParentID  string
	Criteria  []ProjectCriterion
	Seq       int
	OpenedAt  time.Time
	ClosedAt  time.Time
}

type ProjectPlanItem struct {
	ID         string
	Title      string
	Status     string
	Seq        int
	Acceptance int
}

type AcceptanceVersion struct {
	Project     string `json:"project"`
	Version     string `json:"version"`
	MilestoneID string `json:"milestoneId"`
	Created     bool   `json:"created"`
}

type AcceptancePlanItem struct {
	ID          string `json:"id"`
	Statement   string `json:"statement"`
	Ownership   string `json:"ownership"`
	VerifyStage string `json:"verifyStage"`
	Redline     bool   `json:"redline"`
}

type AcceptancePlanConfirmation struct {
	ConfirmationID  string `json:"confirmationId"`
	Project         string `json:"project"`
	ProjectName     string `json:"projectName"`
	LinkedProjectID string `json:"deerlightProjectId,omitempty"`
	Version         string `json:"version"`
	PlanID          string `json:"planId,omitempty"`
	Digest          string `json:"digest"`
	CardVersion     int64  `json:"cardVersion"`
	Round           int    `json:"round"`
	Preview         struct {
		Total              int `json:"total"`
		Redline            int `json:"redline"`
		PreRelease         int `json:"preRelease"`
		PostRelease        int `json:"postRelease"`
		SupersedesRevision int `json:"supersedesRevision"`
	} `json:"preview"`
	ExpiresAt      time.Time            `json:"expiresAt"`
	Items          []AcceptancePlanItem `json:"items"`
	ItemsTruncated bool                 `json:"itemsTruncated"`
	WebURL         string               `json:"webUrl"`
}

type CreationMusic struct {
	Title        string   `json:"title"`
	Styles       []string `json:"styles"`
	Vocal        string   `json:"vocal"`
	Lyrics       string   `json:"lyrics"`
	LyricsSource string   `json:"lyricsSource"`
	Versions     int      `json:"versions"`
}

type CreationEdit struct {
	SourceURL   string `json:"sourceUrl"`
	MaskURL     string `json:"maskUrl"`
	Instruction string `json:"instruction"`
}

type CreationReference struct {
	Kind     string `json:"kind"`
	Title    string `json:"title,omitempty"`
	ThumbURL string `json:"thumbUrl,omitempty"`
}

// CreationCanvas 是这次按什么尺寸画（纸张与自定义才有）。
type CreationCanvas struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Label struct {
		Zh string `json:"zh"`
		En string `json:"en"`
	} `json:"label"`
	Unit string `json:"unit,omitempty"`
	MM   *struct {
		Width  float64 `json:"width"`
		Height float64 `json:"height"`
	} `json:"mm,omitempty"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// CreationRatio 是这次按什么比例画（普通比例才有，与 Canvas 不同时出现）。
type CreationRatio struct {
	ID    string `json:"id"`
	Label struct {
		Zh string `json:"zh"`
		En string `json:"en"`
	} `json:"label"`
}

type CreationConfirmation struct {
	// CreatedAt is filled by the edition when it knows when the request was made.
	// It dates the decision card and is not part of the confirmation content.
	CreatedAt  time.Time           `json:"-"`
	Ref        string              `json:"ref"`
	Subject    string              `json:"subject"`
	Tool       string              `json:"tool"`
	Summary    string              `json:"summary"`
	Points     ConfirmationPoints  `json:"points"`
	TimePoints *ConfirmationPoints `json:"timePoints,omitempty"`
	Pricing    string              `json:"pricing"`
	Funding    struct {
		Renewable ConfirmationPoints `json:"renewable"`
		Permanent ConfirmationPoints `json:"permanent"`
		Shortfall ConfirmationPoints `json:"shortfall"`
	} `json:"funding"`
	WorkTitle       string             `json:"workTitle,omitempty"`
	Count           int                `json:"count,omitempty"`
	Shared          int                `json:"shared,omitempty"`
	CardVersion     int64              `json:"cardVersion"`
	Digest          string             `json:"digest"`
	ExpiresAt       time.Time          `json:"expiresAt"`
	RunOn           string             `json:"runOn,omitempty"`
	ComputerName    string             `json:"computerName,omitempty"`
	Prompt          string             `json:"prompt,omitempty"`
	EffectivePrompt string             `json:"effectivePrompt,omitempty"`
	PolishState     string             `json:"polishState,omitempty"`
	Edit            *CreationEdit      `json:"edit,omitempty"`
	Reference       *CreationReference `json:"reference,omitempty"`
	Music           *CreationMusic     `json:"music,omitempty"`
	Canvas          *CreationCanvas    `json:"canvas,omitempty"`
	Ratio           *CreationRatio     `json:"ratio,omitempty"`
}

var errInvalidPoints = errors.New("invalid confirmation points")

type ConfirmationPoints string

var pointsLiteral = regexp.MustCompile(`^(0|[1-9][0-9]{0,11})(\.[0-9]{0,2}[1-9])?$`)

func (p *ConfirmationPoints) UnmarshalJSON(raw []byte) error {
	if !pointsLiteral.Match(raw) {
		return errInvalidPoints
	}
	*p = ConfirmationPoints(string(raw))
	return nil
}
func (p ConfirmationPoints) MarshalJSON() ([]byte, error) {
	raw := []byte(p)
	if !pointsLiteral.Match(raw) {
		return nil, errInvalidPoints
	}
	return raw, nil
}
