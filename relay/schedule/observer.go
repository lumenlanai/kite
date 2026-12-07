package schedule

import "sync"

// Observer receives activity without coupling the scheduler to a metrics backend.
type Observer interface {
	DBCall(source, kind string)
	DBRows(source string, rows int64)
	ProbeViolation(task string)
	Run(task, outcome string)
	Duration(task string, seconds float64)
	IdleTransaction(task string)
	BudgetExceeded(task, kind string)
	Leader(held bool)
}

var observerMu sync.RWMutex
var installedObserver Observer

func SetObserver(o Observer) { observerMu.Lock(); installedObserver = o; observerMu.Unlock() }
func observer() Observer     { observerMu.RLock(); defer observerMu.RUnlock(); return installedObserver }
