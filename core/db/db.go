// Package db manages the Postgres connection pool and schema migrations.
package db

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Open connects to Postgres (including Supabase's pooled/direct connection
// strings) and configures sane pool limits for a serverless environment.
func Open(databaseURL string) (*sql.DB, error) {
	cfg, err := pgx.ParseConfig(stripUnrecognizedParams(databaseURL))
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	// Supabase's pooled connection string (Supavisor/PgBouncer in
	// transaction-pooling mode, port 6543 — what this app is deployed
	// against on Vercel) hands out a different backend connection per
	// transaction, so server-side prepared statements don't survive
	// between queries. pgx defaults to using them; force the simple
	// query protocol instead so every query is self-contained. This is a
	// no-op on a direct (non-pooled) connection.
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol

	conn := stdlib.OpenDB(*cfg)

	// A Vercel Go instance serves one request at a time, so the pool only
	// has to cover the widest concurrent fan-out inside a single request —
	// not the request rate. That widest point is the About page: eight
	// page lookups in its errgroup plus the two the shared chrome runs for
	// a signed-in visitor, ten in one wave. The pool must not be smaller
	// than that: the surplus goroutines would block waiting for a
	// connection and one concurrent wave would quietly become two, which
	// is a latency bug that looks like nothing in the code. If the fan-out
	// grows again, this has to grow with it.
	const widestRequestFanOut = 10
	conn.SetMaxOpenConns(widestRequestFanOut + 1)

	// Every connection an instance holds is a *client* slot on Supabase's
	// pooler, which caps the whole project at 200 (EMAXCONN, outage of
	// 2026-12-07: pages 500 with "max client connections reached" while the
	// real Postgres backend was nearly idle, ~6 connections). Vercel freezes
	// idle instances without closing their sockets and never thaws the idle
	// timers, so each warm-but-frozen instance kept up to 11 slots, and a
	// few dozen instances (a crawler burst is enough) exhausted all 200.
	// Burst capacity (MaxOpen above) is only held while a request runs; what
	// an idle instance keeps is MaxIdle, so that is what must stay small.
	// The earlier "keep idle = ceiling" rule was written when the function ran
	// in iad1 (~200 ms to Postgres); the runtime logs now show bom1, same
	// region as the database, so re-establishing connections costs tens of
	// milliseconds, in parallel, and is cheap next to an outage.
	conn.SetMaxIdleConns(3)

	// Short idle time so an instance that is still running returns the rest
	// of its slots quickly; the lifetime bounds any leaked or half-dead one.
	conn.SetConnMaxIdleTime(20 * time.Second)
	conn.SetConnMaxLifetime(10 * time.Minute)

	warnIfNotPooled(cfg.Host)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := conn.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("ping db: %w", err)
	}
	return conn, nil
}

// warnIfNotPooled logs a warning when DATABASE_URL looks like Supabase's
// direct connection rather than the transaction pooler. Nothing verified
// this before, even though the whole app is built on the assumption (see
// the QueryExecModeSimpleProtocol comment above): a fleet of serverless
// instances against the direct connection exhausts Postgres' connection
// limit, and the failure arrives as 500s on pages the database is
// perfectly healthy to serve. A warning rather than a hard failure, so a
// plain local Postgres or a non-Supabase host still boots.
func warnIfNotPooled(host string) {
	if !strings.HasSuffix(host, ".supabase.co") && !strings.HasSuffix(host, ".supabase.com") {
		return
	}
	if strings.Contains(host, "pooler") {
		return
	}
	log.Printf("warning: DATABASE_URL host %q is not Supabase's transaction pooler; "+
		"a serverless fleet on the direct connection will exhaust Postgres' connection limit", host)
}

// stripUnrecognizedParams removes query parameters that are meaningful to
// other ecosystems' pooled-connection conventions (e.g. Prisma's
// "pgbouncer=true" hint, which Supabase's dashboard includes in its
// generated connection strings) but aren't real Postgres or pgx settings.
// Left in place, pgx would forward them to the server as unknown runtime
// parameters and the connection would fail outright.
func stripUnrecognizedParams(databaseURL string) string {
	u, err := url.Parse(databaseURL)
	if err != nil {
		return databaseURL
	}
	q := u.Query()
	q.Del("pgbouncer")
	u.RawQuery = q.Encode()
	return u.String()
}

// Migrate applies every *.sql file under core/db/migrations that hasn't
// already been recorded in schema_migrations, in filename order.
func Migrate(ctx context.Context, conn *sql.DB) error {
	if _, err := conn.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	entries, err := migrationFiles.ReadDir("migrations")
	if err != nil {
		return fmt.Errorf("read migrations dir: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	// One read of the whole table instead of one round trip per file. This
	// runs on every cold start, and the per-file version of it grew by a
	// round trip with every migration added — at ~200 ms to ap-south-1 and
	// 48 files it was most of a second of cold-start latency spent asking
	// whether each file had already run.
	applied, err := appliedMigrations(ctx, conn)
	if err != nil {
		return err
	}

	for _, name := range names {
		if applied[name] {
			continue
		}

		contents, err := migrationFiles.ReadFile("migrations/" + name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}

		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin tx for %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, string(contents)); err != nil {
			tx.Rollback()
			return fmt.Errorf("apply migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx,
			// ON CONFLICT: concurrent cold starts can race to apply the same
			// (idempotent) file; the loser must not turn that into a fatal 500.
			`INSERT INTO schema_migrations (version) VALUES ($1) ON CONFLICT (version) DO NOTHING`, name,
		); err != nil {
			tx.Rollback()
			return fmt.Errorf("record migration %s: %w", name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %s: %w", name, err)
		}
		applied[name] = true
	}
	return nil
}

func appliedMigrations(ctx context.Context, conn *sql.DB) (map[string]bool, error) {
	rows, err := conn.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("read schema_migrations: %w", err)
	}
	defer rows.Close()
	applied := make(map[string]bool)
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return nil, fmt.Errorf("scan schema_migrations: %w", err)
		}
		applied[version] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read schema_migrations: %w", err)
	}
	return applied, nil
}
