//go:build !windows

package relay

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/relay/localauth"
)

func TestSoloAdminResetUsesDefaultEdition(t *testing.T) {
	command := os.Args[len(os.Args)-1]
	if command == "admin-reset" || command == "solo-admin-reset" {
		// Model the exported binary's registrations after the package inits.
		relayCompositions = map[string]relayComposition{"solo": relayCompositions["solo"]}
		offlineCompositions = nil
		defaultEdition = "solo"
		if err := os.Unsetenv("KITE_RELAY_EDITION"); err != nil {
			t.Fatal(err)
		}
		os.Args = []string{"kite-relay", command}
		Run(Options{})
		return
	}

	for _, command := range []string{"admin-reset", "solo-admin-reset"} {
		t.Run(command, func(t *testing.T) {
			testSoloAdminReset(t, command)
		})
	}
}

func testSoloAdminReset(t *testing.T, command string) {
	pg, ctx := historyTestMySQL(t)
	truncateExtra(t, pg, "solo_sessions", "solo_admin")
	t.Cleanup(func() { truncateExtra(t, pg, "solo_sessions", "solo_admin") })
	previousHash, err := localauth.HashSecret(ids.RandomHex(16))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.db.ExecContext(ctx, "INSERT INTO solo_admin(singleton,actor,password_hash) VALUES(1,?,?)", "solo_"+ids.RandomHex(16), previousHash); err != nil {
		t.Fatal(err)
	}

	terminal, input, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	defer input.Close()
	password := ids.RandomHex(16)
	if _, err := terminal.WriteString(strings.Repeat(password+"\n", 2)); err != nil {
		t.Fatal(err)
	}
	commandCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(commandCtx, os.Args[0], "-test.run=^TestSoloAdminResetUsesDefaultEdition$", "--", command)
	cmd.Env = append(os.Environ(), "KITE_RELAY_DB_DSN="+mysqlDSN(t))
	cmd.Stdin = input
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s with unset edition: %v\n%s", command, err, output)
	}
	admin, err := (&soloStore{db: pg.db}).read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !localauth.VerifySecret(admin.hash, password) {
		t.Fatal("admin password was not reset")
	}
}
