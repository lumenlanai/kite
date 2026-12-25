package relay

import "testing"

// One run lifecycle, shared by the parts of the engine: each lists its group here.
func TestFlowRunLifecycle(t *testing.T) {
	t.Run("another process takes over without sending twice", flowTakeoverCases)
	t.Run("one run at a time, and its deadlines", flowSlotCases)
	t.Run("checks and holds without a database", flowWaitingStepCases)
}
