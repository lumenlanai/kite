package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/containerprovider"
	"github.com/lumenlanai/kite/wire"
)

type containerRecord = ext.ContainerRecord

type containerStore struct{ db *sql.DB }

// Earlier releases stored these values. Reads map them to the current names.
// Remove them once no stored row carries them.
const (
	legacyUsageLimitedState = "insufficient_balance"
	legacyUsageLimitCode    = "container_balance_exhausted"
)

func validContainer(v containerRecord) bool {
	spec, ok := specFor(v.Agent)
	provider := "aliyuneci"
	if v.Channel == "team" && v.Purpose == "interactive" {
		provider = "docker"
	}
	if !ok || !channelAllowed(spec, v.Channel) || v.Spec != spec.Spec || !strings.HasPrefix(v.ID, "dc_") || v.Owner == "" || v.Name == "" || v.Provider != provider || v.CreatedAtMS <= 0 || v.UpdatedAtMS <= 0 {
		return false
	}
	if v.Purpose != "interactive" && v.Purpose != "run" || v.Purpose == "run" && (!spec.HostedRun || v.Channel != "platform") {
		return false
	}
	for _, field := range []struct {
		value string
		limit int
	}{{v.ID, 64}, {v.Owner, 255}, {v.Name, 255}, {v.LastCode, 64}, {v.MachineID.String, 255}, {v.ProviderRef, 1024}, {v.CreateIdemKey.String, 128}, {v.SavedSHA256, 64}} {
		if utf8.RuneCountInString(field.value) > field.limit {
			return false
		}
	}
	switch v.State {
	case "starting", "running", "idle", "saving", "stopped", "start_failed", "out_of_stock", ext.ContainerUsageLimited, "archived", "released":
	default:
		return false
	}
	if v.IdleDeadlineMS < 0 || v.ArchiveDeadlineMS < 0 || v.SavedSeq < 0 || v.SavedBytes < 0 || v.SavedAtMS < 0 {
		return false
	}
	if v.ProviderRef != "" {
		var ref containerprovider.Reference
		if json.Unmarshal([]byte(v.ProviderRef), &ref) != nil || ref.GroupID == "" && (ref.GroupName == "" || ref.ClientToken == "") {
			return false
		}
	}
	return true
}

const containerColumns = `id,owner,name,agent,channel,purpose,spec,state,last_code,machine_id,provider,provider_ref,idle_deadline_ms,archive_deadline_ms,saved_seq,saved_bytes,saved_sha256,saved_at_ms,create_idem_key,created_at_ms,updated_at_ms,name_custom,restarting`

func scanContainer(row interface{ Scan(...any) error }) (containerRecord, error) {
	v, err := scanStoredContainer(row)
	v.Name = containerDisplayName(v.Purpose, v.Name, v.NameCustom)
	return v, err
}

// scanStoredContainer reads a row without applying display names.
func scanStoredContainer(row interface{ Scan(...any) error }) (containerRecord, error) {
	var v containerRecord
	err := row.Scan(&v.ID, &v.Owner, &v.Name, &v.Agent, &v.Channel, &v.Purpose, &v.Spec, &v.State, &v.LastCode, &v.MachineID, &v.Provider, &v.ProviderRef, &v.IdleDeadlineMS, &v.ArchiveDeadlineMS, &v.SavedSeq, &v.SavedBytes, &v.SavedSHA256, &v.SavedAtMS, &v.CreateIdemKey, &v.CreatedAtMS, &v.UpdatedAtMS, &v.NameCustom, &v.Restarting)
	if err != nil {
		return v, err
	}
	if v.State == legacyUsageLimitedState {
		v.State = ext.ContainerUsageLimited
	}
	if v.LastCode == legacyUsageLimitCode {
		v.LastCode = "container_" + wire.ContainerGatewayUsageLimitReached
	}
	return v, nil
}

var legacyContainerName = regexp.MustCompile(`^DSH ([0-9]+)$`)

// containerDisplayName shows never-renamed legacy interactive names ("DSH n")
// as the current default names. It is computed on read; the row keeps its name.
func containerDisplayName(purpose, name string, custom bool) string {
	if purpose != "interactive" || custom {
		return name
	}
	match := legacyContainerName.FindStringSubmatch(name)
	if match == nil {
		return name
	}
	n, err := strconv.Atoi(match[1])
	if err != nil || n < 1 {
		return name
	}
	if n == 1 {
		return agenttext.T(agenttext.ZH, "ctr.default_name", nil)
	}
	return agenttext.T(agenttext.ZH, "ctr.default_name_n", agenttext.P{"n": strconv.Itoa(n - 1)})
}

func containerStoreError(err error) error {
	var duplicate *mysql.MySQLError
	if errors.As(err, &duplicate) && duplicate.Number == 1062 && strings.Contains(duplicate.Message, "uq_dsh_containers_active_owner") {
		return errors.New(ext.ContainerBusy)
	}
	return err
}

type containerWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (s *containerStore) create(ctx context.Context, v containerRecord) error {
	return s.insert(ctx, s.db, v)
}
func (s *containerStore) insert(ctx context.Context, executor containerWriter, v containerRecord) error {
	if !validContainer(v) {
		return errors.New("invalid_arguments")
	}
	_, err := executor.ExecContext(ctx, `INSERT INTO dsh_containers (`+containerColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, v.ID, v.Owner, v.Name, v.Agent, v.Channel, v.Purpose, v.Spec, v.State, v.LastCode, v.MachineID, v.Provider, v.ProviderRef, v.IdleDeadlineMS, v.ArchiveDeadlineMS, v.SavedSeq, v.SavedBytes, v.SavedSHA256, v.SavedAtMS, v.CreateIdemKey, v.CreatedAtMS, v.UpdatedAtMS, v.NameCustom, v.Restarting)
	return containerStoreError(err)
}

func (s *containerStore) get(ctx context.Context, owner, id string) (containerRecord, error) {
	return scanContainer(s.db.QueryRowContext(ctx, `SELECT `+containerColumns+` FROM dsh_containers WHERE owner=? AND id=?`, owner, id))
}

func (s *containerStore) list(ctx context.Context, owner string) ([]containerRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+containerColumns+` FROM dsh_containers WHERE owner=? AND state<>'released' ORDER BY created_at_ms,id`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []containerRecord{}
	for rows.Next() {
		v, err := scanContainer(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, v)
	}
	return result, rows.Err()
}

// mutate locks the row and rechecks ownership and immutable choices before every
// write. The generated unique index also protects C1 across relay processes.
func (s *containerStore) mutate(ctx context.Context, owner, id string, change func(*containerRecord) error) (containerRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return containerRecord{}, err
	}
	defer rollbackServerTx(tx)
	before, after, err := s.mutateTx(ctx, tx, owner, id, change)
	if err != nil {
		return before, err
	}
	if err := tx.Commit(); err != nil {
		return before, err
	}
	return after, nil
}

func (s *containerStore) mutateTx(ctx context.Context, tx *sql.Tx, owner, id string, change func(*containerRecord) error) (containerRecord, containerRecord, error) {
	stored, err := scanStoredContainer(tx.QueryRowContext(ctx, `SELECT `+containerColumns+` FROM dsh_containers WHERE owner=? AND id=? FOR UPDATE`, owner, id))
	if err != nil {
		return containerRecord{}, containerRecord{}, err
	}
	before := stored
	before.Name = containerDisplayName(stored.Purpose, stored.Name, stored.NameCustom)
	after := before
	if err = change(&after); err != nil {
		return before, before, err
	}
	if !validContainer(after) || before.ID != after.ID || before.Owner != after.Owner || before.Agent != after.Agent || before.Channel != after.Channel || before.Purpose != after.Purpose || before.Provider != after.Provider || before.Spec != after.Spec || before.CreatedAtMS != after.CreatedAtMS || before.CreateIdemKey != after.CreateIdemKey {
		return before, before, errors.New("invalid_arguments")
	}
	if after == before {
		return before, after, nil
	}
	name := after.Name
	if name == before.Name {
		name = stored.Name // an unchanged display name is not written back
	}
	_, err = tx.ExecContext(ctx, `UPDATE dsh_containers SET name=?,name_custom=?,restarting=?,state=?,last_code=?,machine_id=?,provider_ref=?,idle_deadline_ms=?,archive_deadline_ms=?,saved_seq=?,saved_bytes=?,saved_sha256=?,saved_at_ms=?,updated_at_ms=? WHERE id=? AND owner=?`, name, after.NameCustom, after.Restarting, after.State, after.LastCode, after.MachineID, after.ProviderRef, after.IdleDeadlineMS, after.ArchiveDeadlineMS, after.SavedSeq, after.SavedBytes, after.SavedSHA256, after.SavedAtMS, after.UpdatedAtMS, after.ID, after.Owner)
	if err != nil {
		return before, before, containerStoreError(err)
	}
	return before, after, nil
}

func (s *containerStore) byCreateKey(ctx context.Context, owner, key string) (containerRecord, error) {
	return scanContainer(s.db.QueryRowContext(ctx, `SELECT `+containerColumns+` FROM dsh_containers WHERE owner=? AND create_idem_key=?`, owner, key))
}

func (s *containerStore) getByID(ctx context.Context, id string) (containerRecord, error) {
	return scanContainer(s.db.QueryRowContext(ctx, `SELECT `+containerColumns+` FROM dsh_containers WHERE id=?`, id))
}
func (s *containerStore) forMachine(ctx context.Context, machine string) (containerRecord, error) {
	return scanContainer(s.db.QueryRowContext(ctx, `SELECT `+containerColumns+` FROM dsh_containers WHERE machine_id=? AND state<>'released'`, machine))
}
func (s *containerStore) runtimeRows(ctx context.Context) ([]containerRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+containerColumns+` FROM dsh_containers WHERE state IN ('starting','running','idle','saving') OR (machine_id IS NOT NULL AND state<>'released')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []containerRecord{}
	for rows.Next() {
		v, err := scanContainer(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, v)
	}
	return result, rows.Err()
}
func (s *containerStore) sweepOwners(ctx context.Context, kind string, now int64) ([]string, error) {
	query := `SELECT DISTINCT owner FROM dsh_containers WHERE (state='archived' AND archive_deadline_ms<=?) OR (state='stopped' AND purpose='interactive' AND saved_seq>0)`
	args := []any{now + 7*86400000}
	if kind == "release" {
		query = `SELECT DISTINCT owner FROM dsh_containers WHERE provider_ref<>'' AND state IN ('stopped','start_failed','out_of_stock','usage_limited','insufficient_balance','archived')`
		args = nil
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	owners := []string{}
	for rows.Next() {
		var owner string
		if err := rows.Scan(&owner); err != nil {
			return nil, err
		}
		owners = append(owners, owner)
	}
	return owners, rows.Err()
}

func (s *containerStore) activeInteractive(ctx context.Context, owner string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM dsh_containers WHERE owner=? AND purpose='interactive' AND state IN ('starting','running','idle','saving') LIMIT 1`, owner).Scan(&id)
	return id, err
}

func (s *containerStore) unreleasedRuns(ctx context.Context, owner string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM dsh_containers WHERE owner=? AND purpose='run' AND (state IN ('starting','running','idle','saving') OR provider_ref<>'')`, owner).Scan(&n)
	return n, err
}

func (s *containerStore) createNamed(ctx context.Context, v containerRecord, locale agenttext.Locale) (containerRecord, error) {
	for attempt := 0; attempt < 3; attempt++ {
		created, err := s.createNamedTx(ctx, v, locale)
		var failure *mysql.MySQLError
		if err != nil && errors.As(err, &failure) && (failure.Number == 1213 || failure.Number == 1205) {
			continue
		}
		return created, err
	}
	return v, errors.New("request_unavailable")
}
func (s *containerStore) createNamedTx(ctx context.Context, v containerRecord, locale agenttext.Locale) (containerRecord, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return v, err
	}
	defer rollbackServerTx(tx)
	used, err := containerNamesForUpdate(ctx, tx, v.Owner)
	if err != nil {
		return v, err
	}
	v.Name = agenttext.T(locale, "ctr.default_name", nil)
	for number := 1; used[v.Name] != ""; number++ {
		v.Name = agenttext.T(locale, "ctr.default_name_n", agenttext.P{"n": strconv.Itoa(number)})
	}
	if err = s.insert(ctx, tx, v); err != nil {
		return v, err
	}
	return v, tx.Commit()
}

func containerNamesForUpdate(ctx context.Context, tx *sql.Tx, owner string) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,name,name_custom FROM dsh_containers WHERE owner=? AND purpose='interactive' AND state<>'released' FOR UPDATE`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	used := map[string]string{}
	for rows.Next() {
		var id, name string
		var custom bool
		if err := rows.Scan(&id, &name, &custom); err != nil {
			return nil, err
		}
		used[containerDisplayName("interactive", name, custom)] = id
	}
	return used, rows.Err()
}

func (s *containerStore) rename(ctx context.Context, owner, id, name string) (containerRecord, error) {
	var v containerRecord
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return v, err
	}
	defer rollbackServerTx(tx)
	names, err := containerNamesForUpdate(ctx, tx, owner)
	if err != nil {
		return v, err
	}
	v, err = scanContainer(tx.QueryRowContext(ctx, `SELECT `+containerColumns+` FROM dsh_containers WHERE owner=? AND id=? AND purpose='interactive' AND state<>'released' FOR UPDATE`, owner, id))
	if err != nil {
		return v, err
	}
	if name != v.Name && names[name] != "" {
		return v, errors.New(ext.ContainerNameTaken)
	}
	if name != v.Name || !v.NameCustom {
		if _, err = tx.ExecContext(ctx, `UPDATE dsh_containers SET name=?,name_custom=1 WHERE id=? AND owner=?`, name, id, owner); err != nil {
			return v, err
		}
	}
	v.Name, v.NameCustom = name, true
	return v, tx.Commit()
}

const (
	ContainerLost           = "container_lost"
	ContainerMachineManaged = "container_machine_managed"
	ContainerOutOfStock     = "container_out_of_stock"
)

func containerInactive(v containerRecord) bool {
	return v.State != "starting" && v.State != "running" && v.State != "idle" && v.State != "saving"
}
