package relay

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

func TestTeamActionResultUsesRelayUpload(t *testing.T) {
	a := newTestApp()
	a.caps.TeamPolicy = true
	a.archiveStore = &localArchiveStore{base: t.TempDir()}
	order := ext.WorkOrder{ID: "wo_team_result", ResultDeclared: true, ResultSchema: "team-result/v1"}
	args, err := json.Marshal(prepareActionResultUploadArgs{WorkOrderID: order.ID, Schema: order.ResultSchema,
		SHA256: strings.Repeat("a", 64), SizeBytes: 16})
	if err != nil {
		t.Fatal(err)
	}
	result, err := a.prepareActionResultUpload(t.Context(), actionIdentity{owner: "owner", order: order, role: wire.ActionRoleWorker}, args)
	if upload, ok := result.(map[string]any); err != nil || !ok || upload["putUrl"] != "" {
		t.Fatalf("team structured result should use daemon's relay upload: %+v, %v", result, err)
	}
}
