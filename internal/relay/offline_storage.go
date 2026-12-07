package relay

import (
	"context"
	"database/sql"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
)

func (offlineStorageSource) LoadTeamAdminStorage() (ext.TeamAdminStorage, error) {
	cfg, err := LoadConfig(relayEdition())
	if err != nil {
		return nil, err
	}
	return teamAdminStorage{cfg: cfg}, nil
}

type teamAdminStorage struct{ cfg *Config }

func (s teamAdminStorage) Settings() ext.DeploymentSettings { return s.cfg.DeploymentSettings() }

func (s teamAdminStorage) DatabaseConfigured() bool { return s.cfg.DBDSN != "" }

func (s teamAdminStorage) Open(ctx context.Context) (ext.TeamAdminDB, func(), error) {
	cfg := s.cfg
	pg, err := OpenMySQLWithPool(ctx, cfg.DBDSN, zap.NewNop(), DBPool{
		MaxOpenConns: cfg.DBMaxOpenConns, MaxIdleConns: cfg.DBMaxIdleConns,
		ConnMaxLifetime: cfg.DBConnMaxLifetime, ConnMaxIdleTime: cfg.DBConnMaxIdleTime,
	})
	if err != nil {
		return ext.TeamAdminDB{}, nil, err
	}
	return ext.TeamAdminDB{
		DB: pg.db,
		AuditTransaction: func() (func(context.Context, ext.AuditEntry, func(*sql.Tx) error) error, error) {
			audit := NewMysqlAudit(pg)
			key, err := decodeOptionalKey(cfg.AuditHMACKey, "KITE_RELAY_AUDIT_HMAC_KEY")
			if err != nil {
				return nil, err
			}
			audit.auditHMACKey = key
			return audit.WithTransaction, nil
		},
	}, pg.Close, nil
}

type offlineStorageSource struct {
	plugins []ext.RelayPlugin
}

func (offlineStorageSource) NormalizeDSN(dsn, passwordFile string) (string, error) {
	return applyDBPasswordFile(dsn, passwordFile)
}

func (offlineStorageSource) BuildVersion() string { return buildVersion }

func (s offlineStorageSource) LoadOfflineStorage() (ext.OfflineStorage, error) {
	cfg, err := LoadConfig(relayEdition())
	if err != nil {
		return nil, err
	}
	return offlineStorage{cfg: cfg, opener: installedArchiveOpener(s.plugins)}, nil
}

type offlineStorage struct {
	cfg    *Config
	opener ext.ArchiveOpener
}

func (s offlineStorage) Prod() bool { return s.cfg.IsProd() }

func (s offlineStorage) Open(ctx context.Context) (ext.TrashStore, func(), error) {
	pg, err := OpenMySQLRawWithPool(ctx, s.cfg.DBDSN, zap.NewNop(), DBPool{})
	if err != nil {
		return ext.TrashStore{}, nil, err
	}
	store, err := newArchiveStore(s.cfg, zap.NewNop(), s.opener)
	if err != nil {
		pg.Close()
		return ext.TrashStore{}, nil, err
	}
	trash := &trashStore{db: pg.db, store: store, bucket: orDefault(s.cfg.StorageBucketAlias, "private")}
	return trash.StorageBindings(), pg.Close, nil
}
