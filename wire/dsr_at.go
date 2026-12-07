package wire

// AttachmentFailure identifies an attachment that could not be delivered.
type AttachmentFailure struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	Code string `json:"code"`
}

const (
	SessionAttachmentsPath          = "/v1/sessions/{id}/attachments"
	StagedAttachmentsPath           = "/v1/attachments/staged"
	AttachmentMaxBytes        int64 = 50 * 1024 * 1024
	AttachmentMaxCount              = 10
	StagedAttachmentTTLMillis int64 = 60 * 60 * 1000
)

// Multipart requests carry files only. SessionID comes from the route, owner from auth.
// No machineId/workspace is accepted from the uploader.
type SessionAttachmentRequest struct {
	SessionID string           `json:"sessionId"`
	Files     []AttachmentFile `json:"files"`
}
type StagedAttachmentRequest struct {
	Files []AttachmentFile `json:"files"`
}

// AttachmentFile describes a multipart file part; bytes travel in the part, not JSON.
type AttachmentFile struct {
	Name string `json:"name"`
	Mime string `json:"mime"`
	Size int64  `json:"size"`
}

// Each successful file returns one response, in request order (no partial success).
type SessionAttachmentResponse struct {
	AttachmentID string `json:"attachmentId"`
	Path         string `json:"path"`
	Name         string `json:"name"`
}
type StagedAttachmentResponse struct {
	StagedID  string `json:"stagedId"`
	Name      string `json:"name"`
	ExpiresAt int64  `json:"expiresAt"`
}

// HTTP success envelopes, including the single-file case. Item shape remains stable.
type SessionAttachmentsResponse struct {
	Attachments []SessionAttachmentResponse `json:"attachments"`
}
type StagedAttachmentsResponse struct {
	Attachments []StagedAttachmentResponse `json:"attachments"`
}
