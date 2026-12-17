package schedule

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"sync/atomic"
)

type contextKey uint8

const (
	sourceKey contextKey = iota
	phaseKey
	countsKey
)

type Counts struct {
	reads, writes, begins, rows atomic.Int64
	parent                      *Counts
}

func WithCounts(ctx context.Context) (context.Context, *Counts) {
	parent, _ := ctx.Value(countsKey).(*Counts)
	c := &Counts{parent: parent}
	return context.WithValue(ctx, countsKey, c), c
}
func (c *Counts) Snapshot() (int64, int64, int64, int64) {
	return c.reads.Load(), c.writes.Load(), c.begins.Load(), c.rows.Load()
}
func (c *Counts) add(kind string) {
	for current := c; current != nil; current = current.parent {
		switch kind {
		case "read":
			current.reads.Add(1)
		case "write":
			current.writes.Add(1)
		case "begin":
			current.begins.Add(1)
		}
	}
}
func (c *Counts) addRows(n int64) {
	for current := c; current != nil; current = current.parent {
		current.rows.Add(n)
	}
}

// TaskSource is the source attached to scheduled probes and runs.
func TaskSource(name string) string { return "task:" + name }

func WithSource(ctx context.Context, source string) context.Context {
	return context.WithValue(ctx, sourceKey, source)
}
func withProbe(ctx context.Context) context.Context { return context.WithValue(ctx, phaseKey, true) }
func source(ctx context.Context) string {
	if s, ok := ctx.Value(sourceKey).(string); ok && s != "" {
		return s
	}
	return "untagged"
}
func probe(ctx context.Context) bool { v, _ := ctx.Value(phaseKey).(bool); return v }

func record(ctx context.Context, kind string) {
	if o := observer(); o != nil {
		o.DBCall(source(ctx), kind)
	}
	if c, ok := ctx.Value(countsKey).(*Counts); ok {
		c.add(kind)
	}
}
func rejectProbe(ctx context.Context) error {
	if !probe(ctx) {
		return nil
	}
	if o := observer(); o != nil {
		o.ProbeViolation(strings.TrimPrefix(source(ctx), "task:"))
	}
	return ErrProbeWrite
}
func addRows(ctx context.Context, r driver.Result) {
	if r == nil {
		return
	}
	n, err := r.RowsAffected()
	if err == nil && n > 0 {
		if o := observer(); o != nil {
			o.DBRows(source(ctx), n)
		}
		if c, ok := ctx.Value(countsKey).(*Counts); ok {
			c.addRows(n)
		}
	}
}

type instrumentedConnector struct {
	inner  driver.Connector
	config instrumentConfig
}

func Instrument(inner driver.Connector, opts ...InstrumentOption) driver.Connector {
	c := &instrumentedConnector{inner: inner}
	for _, opt := range opts {
		if opt != nil {
			opt(&c.config)
		}
	}
	return c
}
func (c *instrumentedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	v, e := c.inner.Connect(ctx)
	if e != nil {
		return nil, e
	}
	return &instrumentedConn{Conn: v, config: c.config}, nil
}
func (c *instrumentedConnector) Driver() driver.Driver {
	return instrumentedDriver{inner: c.inner.Driver(), config: c.config}
}

type instrumentedDriver struct {
	inner  driver.Driver
	config instrumentConfig
}

func (d instrumentedDriver) Open(name string) (driver.Conn, error) {
	c, e := d.inner.Open(name)
	if e != nil {
		return nil, e
	}
	return &instrumentedConn{Conn: c, config: d.config}, nil
}

type instrumentedConn struct {
	driver.Conn
	config instrumentConfig
	tx     *instrumentedTx
}

func (c *instrumentedConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	var st driver.Stmt
	var err error
	if v, ok := c.Conn.(driver.ConnPrepareContext); ok {
		st, err = v.PrepareContext(ctx, q)
	} else {
		st, err = c.Conn.Prepare(q)
	}
	if err != nil {
		return nil, err
	}
	return &instrumentedStmt{Stmt: st, conn: c, query: q}, nil
}
func (c *instrumentedConn) Prepare(q string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), q)
}
func (c *instrumentedConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *instrumentedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := rejectProbe(ctx); err != nil {
		return nil, err
	}
	done, hookErr := c.statement(ctx, "", StmtBegin, nil)
	if hookErr != nil {
		return nil, hookErr
	}
	record(ctx, "begin")
	var tx driver.Tx
	var err error
	if v, ok := c.Conn.(driver.ConnBeginTx); ok {
		tx, err = v.BeginTx(ctx, opts)
	} else if opts.Isolation != 0 || opts.ReadOnly {
		return nil, errors.New("schedule: unsupported transaction options")
	} else {
		tx, err = c.Conn.Begin() //nolint:staticcheck // Preserve legacy driver fallback.
	}
	done(0, err)
	if err != nil {
		return nil, err
	}
	w := &instrumentedTx{Tx: tx, ctx: ctx, conn: c}
	c.tx = w
	return w, nil
}
func (c *instrumentedConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if err := rejectProbe(ctx); err != nil {
		return nil, err
	}
	v, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	done, err := c.statement(ctx, q, StmtWrite, args)
	if err != nil {
		return nil, err
	}
	r, e := v.ExecContext(ctx, q, args)
	if e != driver.ErrSkip {
		var n int64
		if e == nil && r != nil {
			n, _ = r.RowsAffected()
		}
		done(n, e)
	}
	if e != driver.ErrSkip {
		record(ctx, "write")
		if c.tx != nil {
			c.tx.wrote = true
		}
		if e == nil {
			addRows(ctx, r)
		}
	}
	return r, e
}
func (c *instrumentedConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	v, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	done, err := c.statement(ctx, q, StmtRead, args)
	if err != nil {
		return nil, err
	}
	r, e := v.QueryContext(ctx, q, args)
	if e != driver.ErrSkip {
		done(0, e)
	}
	if e != driver.ErrSkip {
		record(ctx, "read")
	}
	return r, e
}
func (c *instrumentedConn) CheckNamedValue(v *driver.NamedValue) error {
	if x, ok := c.Conn.(driver.NamedValueChecker); ok {
		return x.CheckNamedValue(v)
	}
	return driver.ErrSkip
}
func (c *instrumentedConn) ResetSession(ctx context.Context) error {
	if x, ok := c.Conn.(driver.SessionResetter); ok {
		return x.ResetSession(ctx)
	}
	return nil
}
func (c *instrumentedConn) IsValid() bool {
	if x, ok := c.Conn.(driver.Validator); ok {
		return x.IsValid()
	}
	return true
}
func (c *instrumentedConn) Ping(ctx context.Context) error {
	if x, ok := c.Conn.(driver.Pinger); ok {
		return x.Ping(ctx)
	}
	return nil
}

type instrumentedTx struct {
	driver.Tx
	ctx   context.Context
	conn  *instrumentedConn
	wrote bool
}

func (t *instrumentedTx) Commit() error {
	done, err := t.conn.statement(t.ctx, "", StmtCommit, nil)
	if err != nil {
		return err
	}
	e := t.Tx.Commit()
	done(0, e)
	record(t.ctx, "commit")
	t.conn.tx = nil
	return e
}
func (t *instrumentedTx) Rollback() error {
	done, err := t.conn.statement(t.ctx, "", StmtRollback, nil)
	if err != nil {
		return err
	}
	e := t.Tx.Rollback()
	done(0, e)
	record(t.ctx, "rollback")
	if !t.wrote {
		record(t.ctx, "rollback_empty")
	}
	t.conn.tx = nil
	return e
}

type instrumentedStmt struct {
	driver.Stmt
	conn  *instrumentedConn
	query string
}

func values(args []driver.NamedValue) ([]driver.Value, error) {
	out := make([]driver.Value, len(args))
	for i, arg := range args {
		if arg.Name != "" {
			return nil, errors.New("schedule: named parameters unsupported by legacy statement")
		}
		out[i] = arg.Value
	}
	return out, nil
}
func (s *instrumentedStmt) CheckNamedValue(v *driver.NamedValue) error {
	if x, ok := s.Stmt.(driver.NamedValueChecker); ok {
		return x.CheckNamedValue(v)
	}
	return driver.ErrSkip
}
func (s *instrumentedStmt) ColumnConverter(i int) driver.ValueConverter {
	if x, ok := s.Stmt.(driver.ColumnConverter); ok { //nolint:staticcheck // Preserve legacy driver conversion.
		return x.ColumnConverter(i)
	}
	return driver.DefaultParameterConverter
}
func (s *instrumentedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if e := rejectProbe(ctx); e != nil {
		return nil, e
	}
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	done, hookErr := s.conn.statement(ctx, s.query, StmtWrite, args)
	if hookErr != nil {
		return nil, hookErr
	}
	var r driver.Result
	var e error
	if v, ok := s.Stmt.(driver.StmtExecContext); ok {
		r, e = v.ExecContext(ctx, args)
	} else {
		var vals []driver.Value
		vals, e = values(args)
		if e == nil {
			r, e = s.Stmt.Exec(vals) //nolint:staticcheck // Preserve legacy driver fallback.
		}
	}
	if e != driver.ErrSkip {
		var n int64
		if e == nil && r != nil {
			n, _ = r.RowsAffected()
		}
		done(n, e)

		record(ctx, "write")
		if s.conn.tx != nil {
			s.conn.tx.wrote = true
		}
		if e == nil {
			addRows(ctx, r)
		}
	}
	return r, e
}
func (s *instrumentedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	done, hookErr := s.conn.statement(ctx, s.query, StmtRead, args)
	if hookErr != nil {
		return nil, hookErr
	}
	var r driver.Rows
	var e error
	if v, ok := s.Stmt.(driver.StmtQueryContext); ok {
		r, e = v.QueryContext(ctx, args)
	} else {
		var vals []driver.Value
		vals, e = values(args)
		if e == nil {
			r, e = s.Stmt.Query(vals) //nolint:staticcheck // Preserve legacy driver fallback.
		}
	}
	if e != driver.ErrSkip {
		var n int64
		done(n, e)

		record(ctx, "read")
	}
	return r, e
}

func legacyNamed(args []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(args))
	for i, v := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}
func (s *instrumentedStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), legacyNamed(args))
}
func (s *instrumentedStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), legacyNamed(args))
}
