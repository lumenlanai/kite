package relay

import (
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

type reviewAttempt = ext.ReviewAttempt
type decisionViewReview = ext.DecisionViewReview
type reviewItem struct {
	Index int    `json:"index"`
	Text  string `json:"text"`
	Path  string `json:"path,omitempty"`
}
type reviewShot struct {
	ID           string     `json:"id"`
	Round        int        `json:"round"`
	Items        []int      `json:"items"`
	Path         string     `json:"path"`
	Viewport     string     `json:"viewport"`
	State        string     `json:"state"`
	Code         string     `json:"code,omitempty"`
	HTTPStatus   int        `json:"httpStatus,omitempty"`
	RedirectedTo string     `json:"redirectedTo,omitempty"`
	Width        int        `json:"width"`
	Height       int        `json:"height"`
	DPR          float64    `json:"dpr"`
	CSSWidth     int        `json:"cssWidth"`
	Truncated    bool       `json:"truncated,omitempty"`
	Bytes        int64      `json:"bytes"`
	Mime         string     `json:"mime,omitempty"`
	URL          string     `json:"url,omitempty"`
	ThumbURL     string     `json:"thumbUrl,omitempty"`
	URLExpiresAt *time.Time `json:"urlExpiresAt,omitempty"`
	ObjectKey    string     `json:"-"`
	ThumbKey     string     `json:"-"`
	SHA256       string     `json:"-"`
	CapturedAt   time.Time  `json:"-"`
}
type reviewMark struct {
	ID     string   `json:"id"`
	Seq    int      `json:"seq"`
	ShotID string   `json:"shotId"`
	Kind   string   `json:"kind"`
	Color  string   `json:"color"`
	Width  int      `json:"width"`
	X      int      `json:"x"`
	Y      int      `json:"y"`
	W      int      `json:"w"`
	H      int      `json:"h"`
	X2     int      `json:"x2"`
	Y2     int      `json:"y2"`
	Points [][2]int `json:"points,omitempty"`
	Text   string   `json:"text,omitempty"`
}
type reviewAnnotated struct {
	ShotID    string `json:"shotId"`
	ImageID   string `json:"imageId,omitempty"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	UploadRef string `json:"uploadRef,omitempty"`
}
type reviewItemFeedback struct {
	Index     int               `json:"index"`
	Verdict   string            `json:"verdict"`
	Comment   string            `json:"comment"`
	Marks     []reviewMark      `json:"marks"`
	Annotated []reviewAnnotated `json:"annotated,omitempty"`
}
type reviewBody struct {
	Comment string               `json:"comment"`
	Items   []reviewItemFeedback `json:"items"`
}
type reviewDraft struct {
	Version   int64      `json:"version"`
	Round     int        `json:"round"`
	UpdatedAt time.Time  `json:"updatedAt"`
	Body      reviewBody `json:"body"`
}
type reviewFeedback struct {
	reviewBody
	Verdict      string    `json:"verdict"`
	Round        int       `json:"round"`
	SubmittedAt  time.Time `json:"submittedAt"`
	SubmittedVia string    `json:"submittedVia"`
	ImagesPurged bool      `json:"imagesPurged,omitempty"`
}
type reviewDoc struct {
	DecisionID   string    `json:"decisionId"`
	Title        string    `json:"title"`
	Note         string    `json:"note,omitempty"`
	Agent        string    `json:"agent,omitempty"`
	MachineLabel string    `json:"machineLabel,omitempty"`
	ExpiresAt    time.Time `json:"expiresAt"`
	decisionViewReview
	Items    []reviewItem    `json:"items"`
	Shots    []reviewShot    `json:"shots"`
	Draft    *reviewDraft    `json:"draft,omitempty"`
	Feedback *reviewFeedback `json:"feedback,omitempty"`
}
type reviewImage struct {
	ID, SHA256, Mime, ObjectKey, State string
	Bytes                              int64
	ExpiresAt, CreatedAt               time.Time
}
type reviewRecord struct {
	ExpiresAt              time.Time
	TargetTasks            map[string]string
	ID, Owner, State       string
	Round                  int
	ShownRevision          uint32
	Spec                   *wire.ReviewShotsSpec
	Items                  []reviewItem
	Planned                int
	Attempt                *reviewAttempt
	CaptureIdem            string
	UpdateOffered          bool
	CapturedAt, NotifiedAt *time.Time
	Draft                  *reviewDraft
	DraftVersion           int64
	Feedback               *reviewFeedback
	SubmitIdem             string
	SubmittedAt            *time.Time
	SubmittedVia, Verdict  string
	DeliveryAttempts       int
	DeliveryNextAt         *time.Time
	Undeliverable          string
	PurgeAfter             *time.Time
	ImagesPurged           bool
	Shots                  []reviewShot
	Images                 []reviewImage
	CreatedAt, UpdatedAt   time.Time
}

func (r reviewRecord) terminal() bool { return r.State == "closed" || r.State == "submitted" }
func (r reviewRecord) stale(v AgentView, now time.Time) string {
	if r.CapturedAt == nil {
		return ""
	}
	if r.ShownRevision != v.Revision {
		return "page_updated"
	}
	if now.Sub(*r.CapturedAt) >= 10*time.Minute {
		return "aged"
	}
	return ""
}
func (r reviewRecord) summary(v AgentView, now time.Time) decisionViewReview {
	s := decisionViewReview{ImagesPurged: r.ImagesPurged, State: r.State, Round: r.Round, ItemCount: len(r.Items), Planned: r.Planned, Attempt: r.Attempt, Stale: r.stale(v, now), Reviewing: r.Draft != nil, UpdateOffered: r.UpdateOffered, CapturedAt: r.CapturedAt, SubmittedAt: r.SubmittedAt, Verdict: r.Verdict}
	for _, sh := range r.Shots {
		if sh.Round == r.Round && sh.State == "ok" {
			s.ShotCount++
			if len(s.ThumbIDs) < 4 {
				s.ThumbIDs = append(s.ThumbIDs, sh.ID)
			}
		}
	}
	return s
}
