package schedule

import (
	"context"
	"database/sql/driver"
	"time"
)

type StmtKind string

const (
	StmtRead     StmtKind = "read"
	StmtWrite    StmtKind = "write"
	StmtBegin    StmtKind = "begin"
	StmtCommit   StmtKind = "commit"
	StmtRollback StmtKind = "rollback"
)

type Statement struct {
	Query   string
	Args    []driver.NamedValue
	Kind    StmtKind
	InTx    bool
	Source  string
	Rows    int64
	Err     error
	Elapsed time.Duration
}
type StatementHook func(context.Context, Statement) error
type instrumentConfig struct{ before, after []StatementHook }
type InstrumentOption func(*instrumentConfig)

func WithStatementHook(before, after StatementHook) InstrumentOption {
	return func(c *instrumentConfig) {
		if before != nil {
			c.before = append(c.before, before)
		}
		if after != nil {
			c.after = append(c.after, after)
		}
	}
}
func SourceOf(ctx context.Context) string { return source(ctx) }
func InProbe(ctx context.Context) bool    { return probe(ctx) }
func (c *instrumentedConn) statement(ctx context.Context, q string, k StmtKind, args []driver.NamedValue) (func(int64, error), error) {
	st := Statement{Query: q, Args: args, Kind: k, InTx: c.tx != nil, Source: source(ctx)}
	for _, h := range c.config.before {
		if err := h(ctx, st); err != nil {
			return nil, err
		}
	}
	start := time.Now()
	return func(rows int64, err error) {
		st.Rows, st.Err, st.Elapsed = rows, err, time.Since(start)
		for _, h := range c.config.after {
			_ = h(ctx, st)
		}
	}, nil
}
