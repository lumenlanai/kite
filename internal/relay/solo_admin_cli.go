package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"

	"github.com/charmbracelet/x/term"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/localauth"
)

func init() { registerRelayComposition("solo", composeSolo, false) }

var soloResetCommand = ext.RelaySubcommand{
	Match: func() bool {
		return len(os.Args) > 1 && (os.Args[1] == "admin-reset" || os.Args[1] == "solo-admin-reset")
	},
	Run: func() {
		if err := runSoloReset(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	},
}

func runSoloReset(ctx context.Context) error {
	if len(os.Args) != 2 {
		return errors.New("usage: kite-relay admin-reset")
	}
	cfg, err := LoadConfig(relayEdition())
	if err != nil {
		return err
	}
	if cfg.DBDSN == "" {
		return errors.New("password reset requires the deployment database")
	}
	db, err := OpenMySQLRawWithPool(ctx, cfg.DBDSN, zap.NewNop(), DBPool{MaxOpenConns: 2})
	if err != nil {
		return err
	}
	defer db.Close()
	audit := NewMysqlAudit(db)
	audit.auditHMACKey, err = decodeOptionalKey(cfg.AuditHMACKey, "KITE_RELAY_AUDIT_HMAC_KEY")
	if err != nil {
		return err
	}
	fd := os.Stdin.Fd()
	fmt.Fprint(os.Stderr, "New administrator password: ")
	first, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return err
	}
	defer clear(first)
	fmt.Fprint(os.Stderr, "Repeat password: ")
	second, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return err
	}
	defer clear(second)
	if string(first) != string(second) {
		return errors.New("passwords differ")
	}
	return resetSoloAdmin(ctx, &soloStore{db: db.db}, string(first), audit)
}
func resetSoloAdmin(ctx context.Context, store *soloStore, password string, audit *mysqlAudit) error {
	admin, err := store.read(ctx)
	if err != nil {
		return err
	}
	if admin.hash == "" {
		return errors.New("set the initial administrator password in the browser")
	}
	if !validSoloPassword(password) {
		return errors.New("password must have at least 12 characters and at most 1024 bytes")
	}
	hash, err := localauth.HashSecret(password)
	if err != nil {
		return err
	}
	entry := AuditEntry{Kind: AuditAuthLogin, Actor: admin.actor, Result: "ok", Detail: "solo_password_reset_local"}
	return audit.WithTransaction(ctx, entry, func(tx *sql.Tx) error {
		return updateSoloPassword(ctx, tx, admin, hash)
	})
}
