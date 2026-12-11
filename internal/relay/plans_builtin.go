package relay

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"golang.org/x/text/unicode/norm"

	"github.com/lumenlanai/kite/ext"
)

type builtinProjectPlans struct {
	db      *sql.DB
	objects *objectStorage
	mu      sync.RWMutex
	mem     map[string][]projectPlanRow
}

type projectPlanRow struct {
	ext.PlanSummary
	owner, projectKey, hash, objectKey string
	size                               int64
}

func (a *App) projectPlans() ext.ProjectPlans { return a.planBackend }

func groupIDWithPrefix(prefix string) string {
	var value [12]byte
	rand.Read(value[:])
	return prefix + hex.EncodeToString(value[:])
}

func groupDuplicateRow(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1062
}

func groupRuneRange(s string, minimum, maximum int) bool {
	length := utf8.RuneCountInString(s)
	return utf8.ValidString(s) && length >= minimum && length <= maximum
}

func validPlanID(id string) bool {
	if !strings.HasPrefix(id, "pp_") || len(id) != 27 || id != strings.ToLower(id) {
		return false
	}
	_, err := hex.DecodeString(id[3:])
	return err == nil
}

func (p *builtinProjectPlans) SavePlan(ctx context.Context, owner string, in ext.PlanWrite) (ext.PlanReceipt, error) {
	if err := scanDossierText(in.Project, in.Title, in.Markdown); err != nil {
		return ext.PlanReceipt{}, err
	}
	if len(in.Markdown) > 2<<20 {
		return ext.PlanReceipt{}, errors.New("doc_too_large")
	}
	in.Title, in.Project = strings.TrimSpace(in.Title), strings.TrimSpace(in.Project)
	projectKey := norm.NFKC.String(in.Project)
	if owner == "" || !utf8.ValidString(in.Markdown) || !groupRuneRange(in.Title, 1, 120) ||
		!groupRuneRange(in.Project, 1, 80) || !groupRuneRange(projectKey, 1, 512) ||
		in.ExpectedVersion != nil && *in.ExpectedVersion < 0 {
		return ext.PlanReceipt{}, errInvalidArguments
	}
	if in.PlanID == "" {
		in.PlanID = groupIDWithPrefix("pp_")
	}
	if !validPlanID(in.PlanID) {
		return ext.PlanReceipt{}, errInvalidArguments
	}
	if in.SourceKind == "" {
		in.SourceKind = "manual"
	}
	if in.SourceKind != "manual" && in.SourceKind != "group_topic" {
		return ext.PlanReceipt{}, errInvalidArguments
	}
	body := []byte(in.Markdown)
	key, hash := objectContentKey(owner, "plans", in.PlanID, body)
	next := projectPlanRow{
		PlanSummary: ext.PlanSummary{PlanID: in.PlanID, Project: in.Project, Title: in.Title,
			SourceKind: in.SourceKind, SourceRef: in.SourceRef, SavedAt: time.Now().UTC().Truncate(time.Millisecond)},
		owner: owner, projectKey: projectKey, objectKey: key, hash: hash, size: int64(len(body)),
	}
	if p.db == nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		history := p.mem[in.PlanID]
		var previous projectPlanRow
		if len(history) > 0 {
			previous = history[len(history)-1]
			if previous.owner != owner {
				return ext.PlanReceipt{}, ext.ErrPlanNotFound
			}
		}
		receipt, err := p.prepareSave(ctx, previous, next, in.ExpectedVersion, body)
		if err == nil && receipt.Version > previous.Version {
			if p.mem == nil {
				p.mem = make(map[string][]projectPlanRow)
			}
			next.Version = receipt.Version
			p.mem[in.PlanID] = append(history, next)
		}
		return receipt, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		previous, err := p.readRow(ctx, owner, in.PlanID, 0)
		if err != nil && !errors.Is(err, ext.ErrPlanNotFound) {
			return ext.PlanReceipt{}, err
		}
		receipt, err := p.prepareSave(ctx, previous, next, in.ExpectedVersion, body)
		if err != nil || receipt.Version == previous.Version {
			return receipt, err
		}
		_, err = p.db.ExecContext(ctx, "INSERT INTO kite_project_plans ("+planColumns+") VALUES (?,?,?,?,?,?,?,?,?,?,?,?)",
			next.PlanID, receipt.Version, owner, next.Project, next.projectKey, next.Title, next.hash,
			next.size, next.objectKey, next.SourceKind, next.SourceRef, next.SavedAt)
		if !groupDuplicateRow(err) {
			return receipt, err
		}
	}
	latest, err := p.readRow(ctx, owner, in.PlanID, 0)
	if err != nil {
		return ext.PlanReceipt{}, err
	}
	return ext.PlanReceipt{}, &ext.PlanConflict{Latest: latest.Version}
}

func (p *builtinProjectPlans) prepareSave(ctx context.Context, previous, next projectPlanRow, expected *int, body []byte) (ext.PlanReceipt, error) {
	if expected != nil && *expected != previous.Version {
		return ext.PlanReceipt{}, &ext.PlanConflict{Latest: previous.Version}
	}
	if previous.Version > 0 && previous.Project == next.Project && previous.Title == next.Title && previous.hash == next.hash {
		return ext.PlanReceipt{PlanID: next.PlanID, Version: previous.Version}, nil
	}
	if err := p.objects.putMarkdown(ctx, next.objectKey, body); err != nil {
		return ext.PlanReceipt{}, err
	}
	return ext.PlanReceipt{PlanID: next.PlanID, Version: previous.Version + 1, Created: previous.Version == 0}, nil
}

const planColumns = "plan_id,version,owner,project,project_key,title,sha256,size,object_key,source_kind,source_ref,created_at"

func scanPlanRow(s interface{ Scan(...any) error }) (projectPlanRow, error) {
	var p projectPlanRow
	err := s.Scan(&p.PlanID, &p.Version, &p.owner, &p.Project, &p.projectKey, &p.Title, &p.hash, &p.size,
		&p.objectKey, &p.SourceKind, &p.SourceRef, &p.SavedAt)
	return p, err
}

func (p *builtinProjectPlans) readRow(ctx context.Context, owner, id string, version int) (projectPlanRow, error) {
	if p.db == nil {
		p.mu.RLock()
		defer p.mu.RUnlock()
		rows := p.mem[id]
		if version == 0 {
			version = len(rows)
		}
		if version <= 0 || version > len(rows) || rows[version-1].owner != owner {
			return projectPlanRow{}, ext.ErrPlanNotFound
		}
		return rows[version-1], nil
	}
	q := "SELECT " + planColumns + " FROM kite_project_plans WHERE owner=? AND plan_id=?"
	args := []any{owner, id}
	if version > 0 {
		q += " AND version=?"
		args = append(args, version)
	}
	row, err := scanPlanRow(p.db.QueryRowContext(ctx, q+" ORDER BY version DESC LIMIT 1", args...))
	if errors.Is(err, sql.ErrNoRows) {
		return projectPlanRow{}, ext.ErrPlanNotFound
	}
	return row, err
}

func (p *builtinProjectPlans) ReadPlan(ctx context.Context, owner, id string, version int) (ext.PlanDoc, error) {
	if !validPlanID(id) || version < 0 {
		return ext.PlanDoc{}, ext.ErrPlanNotFound
	}
	row, err := p.readRow(ctx, owner, id, version)
	if err != nil {
		return ext.PlanDoc{}, err
	}
	body, err := p.objects.readMarkdown(ctx, row.objectKey, row.hash)
	return ext.PlanDoc{PlanSummary: row.PlanSummary, Markdown: body}, err
}

type planCursor struct {
	At time.Time
	ID string
}

func (p *builtinProjectPlans) ListPlans(ctx context.Context, owner, project, after string, limit int) ([]ext.PlanSummary, string, error) {
	if limit <= 0 {
		limit = 30
	}
	limit = min(limit, 50)
	var cursor planCursor
	if after != "" {
		raw, err := base64.RawURLEncoding.DecodeString(after)
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.At.IsZero() || !validPlanID(cursor.ID) {
			return nil, "", errInvalidArguments
		}
	}
	rows, err := p.listRows(ctx, owner, norm.NFKC.String(strings.TrimSpace(project)), cursor, limit+1)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		raw, _ := json.Marshal(planCursor{At: last.SavedAt, ID: last.PlanID})
		next = base64.RawURLEncoding.EncodeToString(raw)
	}
	return rows, next, nil
}

func (p *builtinProjectPlans) listRows(ctx context.Context, owner, project string, cursor planCursor, limit int) ([]ext.PlanSummary, error) {
	out := make([]ext.PlanSummary, 0)
	if p.db == nil {
		p.mu.RLock()
		defer p.mu.RUnlock()
		for _, history := range p.mem {
			row := history[len(history)-1]
			if row.owner == owner && (project == "" || row.projectKey == project) &&
				(cursor.ID == "" || row.SavedAt.Before(cursor.At) || row.SavedAt.Equal(cursor.At) && row.PlanID < cursor.ID) {
				out = append(out, row.PlanSummary)
			}
		}
		slices.SortFunc(out, func(a, b ext.PlanSummary) int {
			if cmp := b.SavedAt.Compare(a.SavedAt); cmp != 0 {
				return cmp
			}
			return strings.Compare(b.PlanID, a.PlanID)
		})
		return out[:min(limit, len(out))], nil
	}
	query := "SELECT p." + strings.ReplaceAll(planColumns, ",", ",p.") +
		" FROM kite_project_plans AS p WHERE p.owner=? AND NOT EXISTS " +
		"(SELECT 1 FROM kite_project_plans AS newer WHERE newer.plan_id=p.plan_id AND newer.version>p.version)"
	args := []any{owner}
	if project != "" {
		query += " AND p.project_key=?"
		args = append(args, project)
	}
	if cursor.ID != "" {
		query += " AND (p.created_at,p.plan_id)<(?,?)"
		args = append(args, cursor.At, cursor.ID)
	}
	rows, err := p.db.QueryContext(ctx, query+" ORDER BY p.created_at DESC,p.plan_id DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		row, err := scanPlanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row.PlanSummary)
	}
	return out, rows.Err()
}

func (p *builtinProjectPlans) Projects(ctx context.Context, owner string) ([]string, error) {
	names := make([]string, 0)
	seen := make(map[string]bool)
	for after := ""; ; {
		plans, next, err := p.ListPlans(ctx, owner, "", after, 50)
		if err != nil {
			return nil, err
		}
		for _, plan := range plans {
			key := norm.NFKC.String(plan.Project)
			if !seen[key] {
				seen[key] = true
				names = append(names, plan.Project)
			}
		}
		if next == "" {
			return names, nil
		}
		after = next
	}
}
