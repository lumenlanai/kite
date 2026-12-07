package relay

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lumenlanai/kite/ext"
)

func TestLaunchPendingDraftsDoNotUseDraftQuota(t *testing.T) {
	now := time.Now()
	quota := newMemAgentTaskStore()
	for i := 0; i < ext.ActionDraftLimit; i++ {
		key := fmt.Sprintf("tk_orphan_%d", i)
		quota.tasks[key] = AgentTask{ID: key, Owner: "userA", State: ext.ActionStateDraft, LaunchPending: true}
	}
	if _, err := quota.CreateCodenameTask(context.Background(), AgentTask{ID: "tk_fresh", Owner: "userA", Codename: "fresh", CodenameKey: "fresh", State: ext.ActionStateDraft, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("orphan drafts consumed the draft quota: %v", err)
	}
}
