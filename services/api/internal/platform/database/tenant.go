// Package database — tenant binding for every statement (ADR-036 T3, ADR-051).
//
// Paca keeps one database per tenant, and until SPA-14150 that connection
// choice was the whole isolation story: no row carried a tenant, so a request
// routed into the wrong tenant's graph would have read and written that
// tenant's rows with nothing below the application to notice. ADR-051 says
// isolation must survive a wrong connection.
//
// The schema half lives in migrations 000034 and 900000: every public table
// carries tenant_id, pinned to the database's own `__tenant` marker, under
// FORCE row-level security whose policy compares the row to the GUC
// app.tenant_id — closed when the GUC is unset.
//
// This file is the other half: it puts app.tenant_id on the connection before
// every statement, from the tenant the REQUEST belongs to, carried in the
// context. The tenant router (bootstrap/tenant_mux.go) reads it from the
// credential's effective tenant (act_as_tenant, else tenant) and the OIDC
// callback rebinds it to the verified id_token's. Work with no credential at
// all — workers, seeds, the login itself — runs as the tenant of the graph
// that owns the pool, which is the only tenant it can be acting for.
//
// So a token of tenant A that reaches tenant B's database reads nothing there
// and cannot write: B's rows say B, the connection says A.
package database

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// TenantGUC is the setting every RLS policy compares tenant_id against.
const TenantGUC = "app.tenant_id"

// NamelessTenant is the tenant key of the single nameless tenant a
// deployment without SSO runs (config.buildTenants). Not a valid tenant code
// — codes are [a-z0-9-] — so it can never collide with a real tenant.
const NamelessTenant = "_"

// TenantKey maps a configured tenant code to the value stored in tenant_id
// and in the database's `__tenant` marker.
func TenantKey(code string) string {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return NamelessTenant
	}
	return code
}

type tenantCtxKey struct{}

// WithTenant binds ctx to the tenant a request acts for. Every statement run
// with this context sets app.tenant_id to it, whatever pool runs it. An empty
// code is ignored: it leaves the pool's own tenant in charge rather than
// binding the request to "no tenant" by accident.
func WithTenant(ctx context.Context, code string) context.Context {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return ctx
	}
	return context.WithValue(ctx, tenantCtxKey{}, code)
}

// TenantFrom returns the tenant bound to ctx by WithTenant, if any.
func TenantFrom(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	t, ok := ctx.Value(tenantCtxKey{}).(string)
	return t, ok && t != ""
}

// tenantConnector opens pgx connections that bind app.tenant_id before each
// statement. tenant is the pool's own tenant, used when the context names
// none.
type tenantConnector struct {
	inner  driver.Connector
	tenant string
}

func newTenantConnector(dsn, tenant string) (driver.Connector, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("database: parse dsn: %w", err)
	}
	return &tenantConnector{inner: stdlib.GetConnector(*cfg), tenant: tenant}, nil
}

func (c *tenantConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	sc, ok := conn.(*stdlib.Conn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("database: unexpected driver conn %T", conn)
	}
	return &tenantConn{inner: sc, tenant: c.tenant}, nil
}

func (c *tenantConnector) Driver() driver.Driver { return c.inner.Driver() }

// tenantConn forwards everything to the pgx conn, binding the tenant first.
//
// Outside a transaction the setting is session-level and re-sent before EVERY
// statement — no cache, so nothing that ran on this connection before
// (another request, a plugin's SQL) decides which tenant the next statement
// runs as. Inside a transaction it is SET LOCAL, sent right after BEGIN and
// again only if a statement's context names a different tenant; it ends with
// the transaction. A failure to bind is returned, never swallowed: a
// statement that could not be bound must not run.
type tenantConn struct {
	inner  *stdlib.Conn
	tenant string
	// txTenant is what SET LOCAL bound for the open transaction, "" when none.
	txTenant string
}

var (
	_ driver.Conn               = (*tenantConn)(nil)
	_ driver.ConnBeginTx        = (*tenantConn)(nil)
	_ driver.ConnPrepareContext = (*tenantConn)(nil)
	_ driver.ExecerContext      = (*tenantConn)(nil)
	_ driver.QueryerContext     = (*tenantConn)(nil)
	_ driver.Pinger             = (*tenantConn)(nil)
	_ driver.SessionResetter    = (*tenantConn)(nil)
	_ driver.NamedValueChecker  = (*tenantConn)(nil)
)

func (c *tenantConn) tenantFor(ctx context.Context) string {
	if t, ok := TenantFrom(ctx); ok {
		return t
	}
	return c.tenant
}

// bind puts the context's tenant on the connection before a statement.
func (c *tenantConn) bind(ctx context.Context) error {
	want := c.tenantFor(ctx)
	switch c.inner.Conn().PgConn().TxStatus() {
	case 'I': // no transaction: session-level, every statement
		c.txTenant = ""
		return c.set(ctx, want, false)
	case 'T': // open transaction: SET LOCAL, once per tenant
		if c.txTenant == want {
			return nil
		}
		if err := c.set(ctx, want, true); err != nil {
			return err
		}
		c.txTenant = want
		return nil
	default: // failed transaction: the statement fails on its own
		return nil
	}
}

func (c *tenantConn) set(ctx context.Context, tenant string, local bool) error {
	if _, err := c.inner.Conn().Exec(ctx, "SELECT set_config($1, $2, $3)", TenantGUC, tenant, local); err != nil {
		return fmt.Errorf("database: bind %s=%q: %w", TenantGUC, tenant, err)
	}
	return nil
}

func (c *tenantConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *tenantConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	st, err := c.inner.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return &tenantStmt{inner: st.(*stdlib.Stmt), conn: c}, nil
}

func (c *tenantConn) Close() error { return c.inner.Close() }

func (c *tenantConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *tenantConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.inner.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	want := c.tenantFor(ctx)
	if err := c.set(ctx, want, true); err != nil {
		return nil, errors.Join(err, tx.Rollback())
	}
	c.txTenant = want
	return tx, nil
}

func (c *tenantConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.bind(ctx); err != nil {
		return nil, err
	}
	return c.inner.ExecContext(ctx, query, args)
}

func (c *tenantConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.bind(ctx); err != nil {
		return nil, err
	}
	return c.inner.QueryContext(ctx, query, args)
}

func (c *tenantConn) Ping(ctx context.Context) error { return c.inner.Ping(ctx) }

func (c *tenantConn) ResetSession(ctx context.Context) error {
	c.txTenant = ""
	return c.inner.ResetSession(ctx)
}

func (c *tenantConn) CheckNamedValue(v *driver.NamedValue) error {
	return c.inner.CheckNamedValue(v)
}

// tenantStmt binds the tenant of the context the statement EXECUTES with —
// which may differ from the one it was prepared with.
type tenantStmt struct {
	inner *stdlib.Stmt
	conn  *tenantConn
}

var (
	_ driver.StmtExecContext  = (*tenantStmt)(nil)
	_ driver.StmtQueryContext = (*tenantStmt)(nil)
)

func (s *tenantStmt) Close() error  { return s.inner.Close() }
func (s *tenantStmt) NumInput() int { return s.inner.NumInput() }

func (s *tenantStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), valuesToNamed(args))
}

func (s *tenantStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), valuesToNamed(args))
}

func (s *tenantStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := s.conn.bind(ctx); err != nil {
		return nil, err
	}
	return s.inner.ExecContext(ctx, args)
}

func (s *tenantStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := s.conn.bind(ctx); err != nil {
		return nil, err
	}
	return s.inner.QueryContext(ctx, args)
}

func valuesToNamed(args []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(args))
	for i, v := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}
