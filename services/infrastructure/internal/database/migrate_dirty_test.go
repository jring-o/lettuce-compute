//go:build integration

package database

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	migratedb "github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lettuce-compute/infrastructure/migrations"
)

func migrationFixture(t *testing.T, start uint) (*migrate.Migrate, *pgxpool.Pool) {
	t.Helper()
	dbURL := testDBURL(t)
	pool, err := pgxpool.New(t.Context(), dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	source, err := iofs.New(migrations.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", source, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	if err := m.Migrate(start); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := RunMigrations(dbURL); err != nil {
			t.Errorf("restore migrations: %v", err)
		}
	})
	return m, pool
}

func checkDirtyBoot(t *testing.T, m *migrate.Migrate, lastClean int, target uint) {
	t.Helper()
	checkMarker := func() {
		t.Helper()
		if version, dirty, err := m.Version(); err != nil || version != target || !dirty {
			t.Fatalf("want dirty target %d, got %d dirty=%t err=%v", target, version, dirty, err)
		}
	}
	checkMarker()
	// These fixtures stop before the failed file changes any rows. Restore
	// the known fixture state before migrating the shared test DB back up.
	t.Cleanup(func() {
		if err := m.Force(lastClean); err != nil {
			t.Error(err)
		}
	})
	err := RunMigrations(testDBURL(t))
	if err == nil {
		t.Fatal("boot succeeded on a dirty schema")
	}
	checkMarker()
	msg := err.Error()
	for _, want := range []string{
		fmt.Sprintf("DIRTY at target version %d", target),
		"direction is unknown", "original command", "first error", "guides/migrations.md",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in dirty-schema error: %s", want, msg)
			break
		}
	}
	for _, unsafe := range []string{".up.sql", ".down.sql", "update schema_migrations", "dirty = false", "force version"} {
		if strings.Contains(strings.ToLower(msg), unsafe) {
			t.Errorf("dirty target alone cannot justify %q", unsafe)
		}
	}
}

func TestRunMigrations_DirtySchemaActionableError(t *testing.T) {
	m, pool := migrationFixture(t, 38)
	if _, err := pool.Exec(t.Context(), "UPDATE schema_migrations SET dirty = true"); err != nil {
		t.Fatal(err)
	}
	checkDirtyBoot(t, m, 38, 38)
}

func TestRunMigrations_RejectedDowngrade(t *testing.T) {
	m, pool := migrationFixture(t, 38)
	ctx := t.Context()
	var id string
	err := pool.QueryRow(ctx, `
		INSERT INTO leafs (name,slug,description,state,task_pattern,creator_public_key,validation_config,data_config)
		VALUES ('Downgrade','down-'||gen_random_uuid(),'Downgrade fixture','ACTIVE','CUSTOM',$1,
		'{"comparison_mode":"EXACT","output_schema":{"type":"object"},"target_copies":1,"min_quorum":1}',
		'{"max_output_size_bytes":1048576}') RETURNING id::text`, []byte("test")).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(ctx, "DELETE FROM leafs WHERE id=$1", id)
	if err := m.Migrate(32); err == nil || !strings.Contains(err.Error(), "Cannot downgrade: incompatible output schema or submitted-byte limit") {
		t.Fatalf("expected migration 38 to refuse the downgrade, got %v", err)
	}
	checkDirtyBoot(t, m, 38, 37)
}

func TestRunMigrations_InterruptedUpgrade(t *testing.T) {
	// Upgrade 36 can finish. Hold off the first UPDATE in 37 until the
	// migration connection cancels it, leaving the same target as 38 down.
	m, pool := migrationFixture(t, 35)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "LOCK TABLE leafs IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(testDBURL(t))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("x-statement-timeout", "1000")
	u.RawQuery = q.Encode()
	err = RunMigrations(u.String())
	var dbErr migratedb.Error
	var pgErr interface{ SQLState() string }
	if !errors.As(err, &dbErr) || !errors.As(dbErr.OrigErr, &pgErr) || pgErr.SQLState() != "57014" {
		t.Fatalf("expected original PostgreSQL cancellation, got %v", err)
	}
	if !strings.Contains(err.Error(), "upgrade from version 36 to target version 37") {
		t.Errorf("missing failed upgrade step: %v", err)
	}
	checkDirtyBoot(t, m, 36, 37)
}
