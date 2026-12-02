package authserver

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// SpentStore remembers the single-use identity tokens that were exchanged,
// for every instance of the server at once.
type SpentStore interface {
	// Spend records id and reports whether this call was the first to do so.
	// It reports true to exactly one caller, however many ask at the same time.
	Spend(ctx context.Context, id string, expires time.Time) (first bool, err error)
}

const (
	// spentRetention is how long a record outlives its identity token. A token
	// is refused once it has expired, so the record is no longer needed then;
	// keeping it a day longer leaves no room for a wrong clock to matter.
	spentRetention = 24 * time.Hour
	spentCleanup   = 10 * time.Minute

	// Tables are named with their schema, here and in the migrations, so
	// that every instance uses the same ones whatever its role's search path is.
	spentInsert = `INSERT INTO public.hypeman_auth_spent_assertions (id, expires_at) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`
	// The database's clock decides, so the instances agree on what is old.
	spentDelete = `DELETE FROM public.hypeman_auth_spent_assertions WHERE expires_at < now() - make_interval(secs => $1)`

	// migrationLock serializes instances that start together. It lasts for
	// the transaction, so it works through a transaction pooler.
	migrationLock  = `SELECT pg_advisory_xact_lock(4801270353920264117)`
	migrationTable = `CREATE TABLE IF NOT EXISTS public.hypeman_auth_schema_migrations (
	version    TEXT PRIMARY KEY,
	applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
)`
	migrationApplied = `SELECT EXISTS (SELECT 1 FROM public.hypeman_auth_schema_migrations WHERE version = $1)`
	migrationRecord  = `INSERT INTO public.hypeman_auth_schema_migrations (version) VALUES ($1)`
)

// PostgresStore keeps spent identity tokens in a PostgreSQL table. The insert
// is one statement on the primary key, so two instances exchanging the same
// identity token cannot both be first.
type PostgresStore struct {
	db *sql.DB
}

// OpenPostgresStore connects to url and brings the schema up to date.
func OpenPostgresStore(ctx context.Context, url string) (*PostgresStore, error) {
	config, err := pgx.ParseConfig(url)
	if err != nil {
		// The URL holds a password, so the parse error is not passed on.
		return nil, fmt.Errorf("the replay store URL is not a PostgreSQL connection string")
	}
	// Plain statements work through a transaction pooler as well as directly.
	config.DefaultQueryExecMode = pgx.QueryExecModeExec
	db := stdlib.OpenDB(*config)
	db.SetMaxOpenConns(10)
	db.SetConnMaxIdleTime(5 * time.Minute)
	if err := migrate(ctx, db, migrations); err != nil {
		db.Close()
		return nil, fmt.Errorf("prepare the replay store: %w", err)
	}
	return &PostgresStore{db: db}, nil
}

// migrations holds the schema: one file for each change, applied in the
// order of the names and never edited afterwards. An older instance may still
// be running while a new file is applied, so a change must leave the schema
// usable by the release before it.
//
//go:embed migrations/*.sql
var migrations embed.FS

// migrate applies the files the database has no record of and records them,
// in one transaction: a start that fails leaves the schema as it was.
func migrate(ctx context.Context, db *sql.DB, files fs.FS) error {
	entries, err := fs.ReadDir(files, "migrations")
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, statement := range []string{migrationLock, migrationTable} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	for _, entry := range entries {
		version := entry.Name()
		var applied bool
		if err := tx.QueryRowContext(ctx, migrationApplied, version).Scan(&applied); err != nil {
			return err
		}
		if applied {
			continue
		}
		statements, err := fs.ReadFile(files, "migrations/"+version)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(statements)); err != nil {
			return fmt.Errorf("migration %s: %w", version, err)
		}
		if _, err := tx.ExecContext(ctx, migrationRecord, version); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *PostgresStore) Spend(ctx context.Context, id string, expires time.Time) (bool, error) {
	result, err := s.db.ExecContext(ctx, spentInsert, id, expires.UTC())
	if err != nil {
		return false, err
	}
	inserted, err := result.RowsAffected()
	return inserted == 1, err
}

// Cleanup deletes the records that are no longer needed, now and then until
// ctx ends. Every instance may run it.
func (s *PostgresStore) Cleanup(ctx context.Context, log *slog.Logger) {
	ticker := time.NewTicker(spentCleanup)
	defer ticker.Stop()
	for {
		if err := s.deleteOld(ctx); err != nil && ctx.Err() == nil {
			log.Warn("old records of spent identity tokens were not deleted", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *PostgresStore) deleteOld(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, spentDelete, spentRetention.Seconds())
	return err
}

func (s *PostgresStore) Close() error {
	return s.db.Close()
}
