package relay

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
)

var _ ext.PromptEpisodes = (*App)(nil)

type promptEpisodeKey struct{ Owner, Session string }
type promptEpisodeState struct {
	Active bool
	Number uint64
}

// promptEpisodeDBTimeout 是单次库调用的上限：调用方带着的上下文更短就用它的。
const promptEpisodeDBTimeout = 5 * time.Second

// promptEpisodeStore 记会话等待作答的轮次：有库落 device_prompt_episodes，没有库记在内存。
type promptEpisodeStore struct {
	db       *sql.DB
	mu       sync.Mutex
	episodes map[promptEpisodeKey]promptEpisodeState
}

func newPromptEpisodeStore(db *sql.DB) *promptEpisodeStore {
	return &promptEpisodeStore{db: db, episodes: map[promptEpisodeKey]promptEpisodeState{}}
}

// Repeated blocked=true, reconnect, and process restart preserve the persisted
// episode. Only an observed false->true transition starts another episode.
func (s *promptEpisodeStore) episode(ctx context.Context, owner, session string, active *bool) (uint64, error) {
	key := promptEpisodeKey{owner, session}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		p := s.episodes[key]
		if active != nil {
			if *active && !p.Active {
				p.Number++
			}
			p.Active = *active
			s.episodes[key] = p
		}
		if !p.Active {
			return 0, nil
		}
		return p.Number, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, promptEpisodeDBTimeout)
	defer cancel()
	if active == nil {
		var n uint64
		e := s.db.QueryRowContext(ctx, "SELECT episode FROM device_prompt_episodes WHERE owner=? AND session_id=? AND active=TRUE", owner, session).Scan(&n)
		if errors.Is(e, sql.ErrNoRows) {
			return 0, nil
		}
		return n, e
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return 0, e
	}
	defer tx.Rollback() //nolint:errcheck
	if _, e = tx.ExecContext(ctx, "INSERT IGNORE INTO device_prompt_episodes(owner,session_id) VALUES(?,?)", owner, session); e != nil {
		return 0, e
	}
	var p promptEpisodeState
	if e = tx.QueryRowContext(ctx, "SELECT active,episode FROM device_prompt_episodes WHERE owner=? AND session_id=? FOR UPDATE", owner, session).Scan(&p.Active, &p.Number); e != nil {
		return 0, e
	}
	if p.Active != *active {
		if *active {
			p.Number++
		}
		if _, e = tx.ExecContext(ctx, "UPDATE device_prompt_episodes SET active=?,episode=? WHERE owner=? AND session_id=?", *active, p.Number, owner, session); e != nil {
			return 0, e
		}
	}
	return p.Number, tx.Commit()
}

// observePromptEpisode 在会话进入或离开等待作答时记一笔，记在会话的通知对象名下；会话对谁都不可见就不记。
func (a *App) observePromptEpisode(session string, active bool) {
	sess, ok := a.sessions.Get(session)
	if !ok {
		return
	}
	owner, visible, e := a.sessionNotificationRecipient(sess)
	if e != nil || !visible {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, e = a.promptEpisodes.episode(ctx, owner, session, &active); e != nil {
		a.log.Warn("desktop waiting episode update failed", zap.Error(e))
	}
}

// PromptEpisode 读会话当前的等待轮次（ext.PromptEpisodes）；会话没在等待时为 0。
func (a *App) PromptEpisode(ctx context.Context, owner, session string) (uint64, error) {
	return a.promptEpisodes.episode(ctx, owner, session, nil)
}

// installPromptEpisodes 在三版都建提示轮次仓：有 MySQL 用库，否则记在内存。
func (a *App) installPromptEpisodes(deps AppDeps) {
	var db *sql.DB
	if pg, ok := deps.DB.(*MySQLStore); ok && pg != nil {
		db = pg.db
	}
	a.promptEpisodes = newPromptEpisodeStore(db)
}
