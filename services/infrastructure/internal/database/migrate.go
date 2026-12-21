package database

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"

	"github.com/golang-migrate/migrate/v4"
	migratedb "github.com/golang-migrate/migrate/v4/database"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/lettuce-compute/infrastructure/migrations"
)

// Execution bound for the MIGRATION connection only (never the serving pool).
// Boot-time DDL such as ALTER TABLE takes ACCESS EXCLUSIVE: on a busy table it
// queues behind long-running queries and blocks every query behind it for as
// long as it waits. golang-migrate's x-statement-timeout bounds each migration
// FILE's execution client-side (a context timeout around the file's single
// Exec), so a migration wedged in a lock queue — or simply runaway — aborts
// within the bound and boot exits with an actionable error instead of freezing
// traffic indefinitely.
//
// Deliberately NOT a server-side lock_timeout: that GUC would also govern
// golang-migrate's own pg_advisory_lock serialization call, which the
// non-winning replicas of a multi-replica boot BLOCK on by design while the
// winner applies migrations — a lock_timeout there crash-loops healthy
// replicas whenever a migration outlives it. The waiters' wait is already
// transitively bounded by the winner's per-file bound. Migrations that
// legitimately need longer than this are maintenance-window migrations — see
// guides/migrations.md.
const migrationStatementTimeoutMs = 60000

// migrationSessionURL returns databaseURL with golang-migrate's
// x-statement-timeout applied (the x- parameter is consumed by golang-migrate
// and stripped from the URL before it reaches the database driver). Existing
// query parameters are preserved, and a caller-supplied x-statement-timeout
// wins over the default.
func migrationSessionURL(databaseURL string) (string, error) {
	u, err := url.Parse(databaseURL)
	if err != nil {
		return "", fmt.Errorf("parsing database URL: %w", err)
	}
	q := u.Query()
	if q.Get("x-statement-timeout") == "" {
		q.Set("x-statement-timeout", strconv.Itoa(migrationStatementTimeoutMs))
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// A previous process may have been migrating in either direction. Both
// directions write the target version before executing the SQL.
func dirtySchemaError(version int) error {
	return fmt.Errorf(`migrations: database DIRTY at target version %d. The previous migration's direction is unknown.
Stop all writers. Check the original command and first error for the source version and failed step.
Verify the schema and data before changing any migration records. See guides/migrations.md ("Recovering from a dirty schema").`, version)
}

// Track this boot's upgrades under golang-migrate's advisory lock. A timeout
// can break the connection before we can query the version again.
type upgradeDriver struct {
	migratedb.Driver
	source, target int
}

func (d *upgradeDriver) Version() (int, bool, error) {
	version, dirty, err := d.Driver.Version()
	if err == nil && !dirty {
		d.source, d.target = version, version
	}
	return version, dirty, err
}

func (d *upgradeDriver) SetVersion(version int, dirty bool) error {
	if dirty {
		d.target = version
		slog.Info("starting database upgrade", "source", d.source, "target", d.target)
	}
	if err := d.Driver.SetVersion(version, dirty); err != nil {
		return err
	}
	if !dirty {
		d.source = version
	}
	return nil
}

// RunMigrations applies all pending migrations to the database.
// Uses golang-migrate with embedded SQL files from the migrations/ directory.
// The migration session runs with a fail-fast per-file execution bound (see
// migrationSessionURL); the serving pool is unaffected.
func RunMigrations(databaseURL string) error {
	source, err := iofs.New(migrations.FS, ".")
	if err != nil {
		return fmt.Errorf("creating migration source: %w", err)
	}

	sessionURL, err := migrationSessionURL(databaseURL)
	if err != nil {
		return err
	}

	db, err := migratedb.Open(sessionURL)
	if err != nil {
		return fmt.Errorf("opening migration database: %w", err)
	}
	driver := &upgradeDriver{Driver: db}
	m, err := migrate.NewWithInstance("iofs", source, "postgres", driver)
	if err != nil {
		db.Close()
		return fmt.Errorf("creating migrator: %w", err)
	}
	defer m.Close()

	if err := m.Up(); err != nil {
		if errors.Is(err, migrate.ErrNoChange) {
			slog.Info("migrations: no changes to apply")
			return nil
		}
		var dirty migrate.ErrDirty
		if errors.As(err, &dirty) {
			return dirtySchemaError(dirty.Version)
		}
		if driver.source != driver.target {
			return fmt.Errorf("upgrade from version %d to target version %d failed: %w", driver.source, driver.target, err)
		}
		return fmt.Errorf("applying migrations: %w", err)
	}

	slog.Info("migrations applied successfully", "version", driver.source)
	return nil
}
