package relay

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// memoryMachineUpdateRunRepo is an explicitly injected unit-test double.
// MySQL integration tests always exercise the real database implementation.
type memoryMachineUpdateRunRepo struct {
	mu   sync.Mutex
	rows map[string]machineUpdateRunRecord
}

func newMemoryMachineUpdateRunRepo() *memoryMachineUpdateRunRepo {
	return &memoryMachineUpdateRunRepo{rows: make(map[string]machineUpdateRunRecord)}
}
func (r *memoryMachineUpdateRunRepo) Save(run machineUpdateRunRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.rows[run.RunID]; ok {
		return fmt.Errorf("duplicate run")
	}
	for _, old := range r.rows {
		if run.ConfirmationHash != "" && old.ConfirmationHash == run.ConfirmationHash {
			return fmt.Errorf("duplicate confirmation")
		}
	}
	r.rows[run.RunID] = run
	return nil
}
func (r *memoryMachineUpdateRunRepo) LoadByToken(account, hash string) (machineUpdateRunRecord, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, run := range r.rows {
		if run.AccountID == account && run.ConfirmationHash == hash {
			return run, true, nil
		}
	}
	return machineUpdateRunRecord{}, false, nil
}
func (r *memoryMachineUpdateRunRepo) Load(account, machine, id string) (machineUpdateRunRecord, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var result machineUpdateRunRecord
	found := false
	for _, run := range r.rows {
		if run.AccountID == account && run.MachineID == machine && (id == "" || run.RunID == id) && (!found || run.StartedAt.After(result.StartedAt)) {
			result, found = run, true
		}
	}
	return result, found, nil
}
func (r *memoryMachineUpdateRunRepo) HasUnresolved(machine string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, run := range r.rows {
		if run.MachineID == machine && (run.Outcome == "dispatched" || run.Outcome == "unknown") {
			return true, nil
		}
	}
	return false, nil
}
func (r *memoryMachineUpdateRunRepo) MarkUnknown(id, reason string, receipt json.RawMessage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	run, ok := r.rows[id]
	if !ok {
		return fmt.Errorf("run missing")
	}
	run.Outcome, run.Reason, run.Receipt, run.FinishedAt = "unknown", reason, receipt, time.Now().UTC()
	r.rows[id] = run
	return nil
}
