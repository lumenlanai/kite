package schedule

// Job is a prepared specification and callback for scheduler registration.
type Job struct {
	Spec Spec
	Run  RunFunc
}
