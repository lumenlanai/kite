package relay

import (
	"sync"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/schedule"
)

type infSBState struct {
	storageJobSource    func() []schedule.Job
	streamJobSource     func() []schedule.Job
	hydrationDoneSB     chan struct{}
	hydrationDoneOnceSB sync.Once

	categoryMuSB        sync.Mutex
	categoryDoneSB      chan struct{}
	categoryDoneOnceSB  sync.Once
	categoryWatchOnceSB sync.Once
	categoryWorkerSB    *sessionCategoryBackfill
	categoryFinishedSB  bool

	refsCandidatesSB *cache.Entity[struct{}, []referenceTaskSB]
	jobMuSB          sync.Mutex
	jobOnceSB        sync.Once
	jobsSB           []schedule.Job
	// pluginJobsSB 是装上的插件并入 sb 道作业表的作业，插件 Start 时给出（早于作业表首次建立）。
	pluginJobsSB []schedule.Job
	handlesSB    map[string]*schedule.Handle
	enabledSB    map[string]bool

	sharesResidentSB             *cache.Resident
	observationRetentionMuSB     sync.Mutex
	observationRetentionCursorSB observationCursorSB
	retentionAudit               pruner
	retentionEvents              eventPruner
}

func (a *App) AddPluginJobsSB(jobs ...schedule.Job) {
	a.pluginJobsSB = append(a.pluginJobsSB, jobs...)
}

func (s *infSBState) init(a *App) error {
	if p, ok := installedOperation[ext.BackgroundSourceProvider](a.plugins); ok {
		p.BindBackgroundSources()
	} else {
		a.actionQuotaReqs.BindExternalSB(a.ensureExternalRegistrySB())
	}
	s.hydrationDoneSB = make(chan struct{})
	s.categoryDoneSB = make(chan struct{})
	if pg, ok := a.db.(*MySQLStore); ok && pg != nil {
		s.categoryWorkerSB = newSessionCategoryBackfill(pg.db, a.noticeRules)
	}

	s.refsCandidatesSB = cache.NewEntity(a.cache, cache.EntitySpec[struct{}, []referenceTaskSB]{Name: "sb.storage.ref.candidates", Table: "agent_tasks", NoStore: true, MaxEntries: 1, Owner: func(struct{}) string { return "" }, Load: a.loadReferenceCandidatesSB})
	previousStart := a.sessions.afterStart
	a.sessions.afterStart = func(id string) {
		if previousStart != nil {
			previousStart(id)
		}
		saNotifySessionSA(a.sessions, id)
	}
	s.sharesResidentSB = declareSharesSB(a.cache, a.shares)
	if r, ok := a.shares.repo.(*mysqlShareRepo); ok {
		r.residentSB = s.sharesResidentSB
	}
	return nil
}
