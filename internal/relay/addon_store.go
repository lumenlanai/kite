package relay

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/wire"
)

func init() {
	dbpolicy.Register(dbpolicy.Table{
		Name: "addon_installs", Class: dbpolicy.Direct, Home: "addon", Reason: dbpolicy.StateMachine,
		Note: "Records installed package versions, scope and lifecycle state.", Retention: "Keep until the plugin is uninstalled.",
		CrossCut: []dbpolicy.CrossRef{{File: "addon_store.go", Kind: dbpolicy.CrossRead, Note: "Load plugin prefixes with their linked service IDs at startup."}},
	})
	dbpolicy.Register(dbpolicy.Table{
		Name: "addon_revocations", Class: dbpolicy.Direct, Home: "addon", Reason: dbpolicy.StateMachine,
		Note: "Retains signed revocations when the directory is offline.", Retention: "Keep observed name and version revocations.",
	})
}

type addonPrefixKey struct {
	scope   wire.MCPSource
	scopeID string
	prefix  string
}

type addonStore struct {
	db       *sql.DB
	loadErr  error
	mu       sync.RWMutex
	claims   map[addonPrefixKey]addon.PrefixConflict
	prefixes map[string]int
}

func (a *App) initAddonStore() {
	a.addons = addonStore{
		db: a.sqlDB(), claims: make(map[addonPrefixKey]addon.PrefixConflict), prefixes: make(map[string]int),
	}
	if a.addons.db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a.addons.loadErr = a.addons.loadPrefixes(ctx)
	if a.addons.loadErr != nil {
		a.log.Error("unable to load plugin tool prefixes", zap.Error(a.addons.loadErr))
	}
}

func (s *addonStore) loadPrefixes(ctx context.Context) error {
	ctx = dbpolicy.WithCrossCut(ctx, "addon_store.go", dbpolicy.CrossRead)
	rows, err := s.db.QueryContext(ctx, `
		SELECT a.scope, a.scope_id, a.tool_prefix, a.id,
		       COALESCE((SELECT MIN(m.id) FROM mcp_services m WHERE m.addon_install_id=a.id), '')
		FROM addon_installs a`)
	if err != nil {
		return err
	}
	defer rows.Close()
	claims := make(map[addonPrefixKey]addon.PrefixConflict)
	prefixes := make(map[string]int)
	for rows.Next() {
		var k addonPrefixKey
		var c addon.PrefixConflict
		if err := rows.Scan(&k.scope, &k.scopeID, &k.prefix, &c.InstallID, &c.ServiceID); err != nil {
			return err
		}
		claims[k] = c
		prefixes[k.prefix]++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.claims, s.prefixes = claims, prefixes
	s.mu.Unlock()
	return nil
}
