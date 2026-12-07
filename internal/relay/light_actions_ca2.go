package relay

import "context"

func (s *SessionStore) persistMemorySessionStartCA2(tasks *memAgentTaskStore, snap *Session, t *AgentTask) error {
	return tasks.writeCA2(context.Background(), snap.TaskID, func(context.Context) error {
		tasks.mu.Lock()
		defer tasks.mu.Unlock()
		if t != nil {
			if old, exists := tasks.tasks[t.ID]; exists && (old.Owner != t.Owner || old.MainSessionID != t.MainSessionID) {
				return errAgentTaskInvalid
			}
		}
		// Keep the public action reader locked while the in-memory writer (including
		// a fault-injecting wrapper) persists the session. Publish the action only on
		// success. SessionStore publishes the hot session after this boundary returns.
		if err := s.repo.SaveSession(*snap); err != nil {
			return err
		}
		if t != nil {
			if _, exists := tasks.tasks[t.ID]; !exists {
				tasks.tasks[t.ID] = *t
			}
			if g := s.lightActions.grants; g != nil && (snap.DispatchedBySession != "" || snap.DispatchedByCredential != "") {
				g.mu.Lock()
				if g.dispatchers == nil {
					g.dispatchers = map[string]actionDispatcher{}
				}
				g.dispatchers[t.ID] = actionDispatcher{BySession: snap.DispatchedBySession, ByCredential: snap.DispatchedByCredential}
				g.mu.Unlock()
			}
		}
		if old, ok := tasks.tasks[snap.TaskID]; ok && old.MainSessionID == snap.ID && !old.hasCodename() && old.EndReason == taskEndSessionsEnded {
			old.EndedAt = nil
			old.EndReason = ""
			old.EndNote, old.EndedBy = "", ""
			tasks.tasks[old.ID] = old
		}
		return nil
	})
}

func (s *SessionStore) persistMemoryLightLifecycleCA2(tasks *memAgentTaskStore, repo *memSessionRepo, snap Session) (bool, error) {
	err := tasks.writeCA2(context.Background(), snap.TaskID, func(context.Context) error {
		tasks.mu.Lock()
		defer tasks.mu.Unlock()
		repo.mu.Lock()
		defer repo.mu.Unlock()
		repo.sessions[snap.ID] = snap
		t, exists := tasks.tasks[snap.TaskID]
		if exists && !t.hasCodename() && t.MainSessionID == snap.ID && t.EndedAt == nil {
			members := 0
			for _, row := range repo.sessions {
				if row.TaskID == t.ID {
					members++
				}
			}
			if members == 1 {
				t.EndedAt = snap.EndedAt
				t.EndReason = taskEndSessionsEnded
				t.EndedBy = "system"
				tasks.tasks[t.ID] = t
			}
		}
		return nil
	})
	return err == nil, err
}

func syncMemoryLightTitleCA2(tasks *memAgentTaskStore, snap Session, previous string) error {
	return tasks.writeCA2(context.Background(), snap.TaskID, func(context.Context) error {
		tasks.mu.Lock()
		t, exists := tasks.tasks[snap.TaskID]
		if exists && !t.hasCodename() && !t.TitleCustom && t.MainSessionID == snap.ID && (t.Title == "" || t.Title == taskTitleFrom(previous)) {
			t.Title = taskTitleFrom(snap.Title)
			tasks.tasks[t.ID] = t
		}
		tasks.mu.Unlock()
		return nil
	})
}

func (s *SessionStore) releaseMemoryTaskSessionCA2(tasks *memAgentTaskStore, next Session, t AgentTask) error {
	return tasks.writeCA2(context.Background(), t.ID, func(context.Context) error {
		tasks.mu.Lock()
		if err := s.repo.UpdateSession(next, sessionUpdateTask); err != nil {
			tasks.mu.Unlock()
			return err
		}
		tasks.tasks[t.ID] = t
		tasks.mu.Unlock()
		return nil
	})
}
