package testfixture

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// Enrollment drives the same request and frame assertions from the two package fixtures.
type Enrollment struct {
	Request func(*testing.T, string, string, string, any) (int, []byte)
	Tool    func(*testing.T, string, map[string]any) wire.ActionToolResponse
	Require func(*testing.T, bool, string, ...any)

	StartMissing, StartTicket, SingleCard string
}

type EnrollmentStart struct {
	RequestID string            `json:"requestId"`
	Ticket    string            `json:"ticket"`
	ExpiresAt time.Time         `json:"expiresAt"`
	Install   map[string]string `json:"install"`
}

func (f Enrollment) Start(t *testing.T, key string, wantTicket bool) EnrollmentStart {
	t.Helper()
	resp := f.Tool(t, sessiontools.StartMachineEnrollment, map[string]any{"idempotencyKey": key})
	var out EnrollmentStart
	f.Require(t, resp.Status == wire.ActionToolStatusOK && json.Unmarshal(resp.Data, &out) == nil, "start_machine_enrollment: %+v", resp)
	f.Require(t, strings.HasPrefix(out.RequestID, "er_") && !out.ExpiresAt.IsZero(), f.StartMissing, out)
	if wantTicket {
		f.Require(t, out.Ticket != "" && strings.Contains(out.Install["unix"], out.Ticket) && strings.Contains(out.Install["windows"], out.Ticket),
			f.StartTicket, out)
	}
	return out
}

func (f Enrollment) Submit(t *testing.T, ticket string, expiresIn int) (int, []byte) {
	t.Helper()
	return f.Request(t, http.MethodPost, "/v1/machines/enroll-requests", "", map[string]any{
		"ticket": ticket, "userCode": "WDJB-MJHT", "expiresIn": expiresIn,
		"machineId": "m-new", "fingerprint": "fp-new", "hostname": "new-box", "os": "linux", "platform": "linux/amd64",
	})
}

func (f Enrollment) Cards(t *testing.T, bearer, status string) ([]ext.DecisionView, []byte) {
	t.Helper()
	code, raw := f.Request(t, http.MethodGet, "/v1/decisions?kind=access&status="+status, bearer, nil)
	var out struct {
		Decisions []ext.DecisionView `json:"decisions"`
	}
	f.Require(t, code == http.StatusOK && json.Unmarshal(raw, &out) == nil, "GET /v1/decisions: %d %s", code, raw)
	cards := []ext.DecisionView{}
	for _, dv := range out.Decisions {
		if dv.Access != nil && dv.Access.Sub == "enroll" {
			cards = append(cards, dv)
		}
	}
	return cards, raw
}

func (f Enrollment) OnlyCard(t *testing.T, bearer, status string) ext.DecisionView {
	t.Helper()
	cards, _ := f.Cards(t, bearer, status)
	f.Require(t, len(cards) == 1, f.SingleCard, len(cards), cards)
	return cards[0]
}

func (f Enrollment) Status(t *testing.T, requestID string) map[string]any {
	t.Helper()
	resp := f.Tool(t, sessiontools.GetMachineEnrollment, map[string]any{"requestId": requestID})
	var out map[string]any
	f.Require(t, resp.Status == wire.ActionToolStatusOK && json.Unmarshal(resp.Data, &out) == nil, "get_machine_enrollment: %+v", resp)
	return out
}
