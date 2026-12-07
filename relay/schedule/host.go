package schedule

import "context"

// GroupHost registers a plugin's jobs on the live scheduler during assembly.
type GroupHost interface {
	ScheduleGroup(lane string, group func(*Scheduler) error)
}

// PluginJobHost provides the registration points for existing plugin jobs.
type PluginJobHost interface {
	InstallNotificationJobs(forward, maintenance func() []Job)
	AddControlJob(func(Budget) Job)
	SetBackgroundJobsSB(storage, stream func() []Job)
	AddPluginJobsSB(...Job)
	RegisterBillingEnrollment(firstEnroll func(context.Context, string), jobs ...Job)
}

type SecretJobHost interface {
	SetSecretJobs(cleanup func(Budget, Budget) []Job, retry func(Budget) Job)
	StartSecretJobs(context.Context, ...string)
}
