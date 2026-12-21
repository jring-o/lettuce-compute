//go:build integration

package database

import (
	"errors"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lettuce-compute/infrastructure/migrations"
)

// Two development builds recorded version 33 for different schemas. Neither
// existing execution snapshots nor existing group assignments can be inferred
// again if an upgrade loses them.
func TestMigrationFromBothVersion33Layouts(t *testing.T) {
	url := testDBURL(t)
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	for _, layout := range []string{"execution snapshot", "correlation group"} {
		t.Run(layout, func(t *testing.T) {
			source, err := iofs.New(migrations.FS, ".")
			if err != nil {
				t.Fatal(err)
			}
			m, err := migrate.NewWithSourceInstance("iofs", source, url)
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			if err := m.Migrate(33); err != nil && !errors.Is(err, migrate.ErrNoChange) {
				t.Fatal(err)
			}
			defer func() {
				if err := RunMigrations(url); err != nil {
					t.Errorf("restore current schema: %v", err)
				}
			}()
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := pool.Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			if layout == "correlation group" {
				// Reproduce the alternate version 33 without changing the version counter.
				exec(`ALTER TABLE work_units DROP COLUMN pinned_execution_config,
					ADD COLUMN correlation_group varchar(128)
					CONSTRAINT chk_work_units_correlation_group CHECK (char_length(correlation_group) BETWEEN 1 AND 128);
					CREATE INDEX idx_work_units_correlation_group ON work_units (correlation_group)
						WHERE correlation_group IS NOT NULL;
					ALTER TYPE comparison_mode ADD VALUE IF NOT EXISTS 'JSON_SCHEMA'`)
			}
			var id string
			err = pool.QueryRow(ctx, `
				INSERT INTO leafs (name, slug, description, state, task_pattern, creator_public_key)
				VALUES ('Upgrade', 'upgrade-' || gen_random_uuid(), 'Migration fixture', 'ACTIVE', 'PARAMETER_SWEEP', $1)
				RETURNING id::text`, []byte("migration-fixture")).Scan(&id)
			if err != nil {
				t.Fatal(err)
			}
			defer exec("DELETE FROM leafs WHERE id=$1", id)
			exec(`INSERT INTO work_units (leaf_id, state, code_artifact_ref, deadline_seconds)
				VALUES ($1, 'QUEUED', 'fixture', 600)`, id)
			defer exec("DELETE FROM work_units WHERE leaf_id=$1", id)
			if layout == "correlation group" {
				exec("UPDATE work_units SET correlation_group='paper-1' WHERE leaf_id=$1", id)
			} else {
				exec(`UPDATE work_units SET pinned_execution_config='{"runtime":"WASM"}' WHERE leaf_id=$1`, id)
			}
			if err := RunMigrations(url); err != nil {
				t.Fatal(err)
			}
			var pin, group *string
			var validIndex, validEnum bool
			err = pool.QueryRow(ctx, `
				SELECT pinned_execution_config->>'runtime', correlation_group,
					(SELECT indisvalid FROM pg_index WHERE indexrelid='idx_work_units_correlation_group'::regclass),
					'JSON_SCHEMA'::comparison_mode::text = 'JSON_SCHEMA'
				FROM work_units WHERE leaf_id=$1`, id).Scan(&pin, &group, &validIndex, &validEnum)
			if err != nil {
				t.Fatal(err)
			}
			if !validIndex || !validEnum {
				t.Fatal("missing group index or JSON_SCHEMA mode")
			}
			if layout == "correlation group" {
				if group == nil || *group != "paper-1" || pin != nil {
					t.Fatal("upgrade lost a group or fabricated an execution snapshot")
				}
			} else if pin == nil || *pin != "WASM" || group != nil {
				t.Fatal("upgrade lost an execution snapshot or fabricated a group")
			}
			if _, err := pool.Exec(ctx, "UPDATE work_units SET correlation_group='' WHERE leaf_id=$1", id); err == nil {
				t.Fatal("empty group accepted")
			}
		})
	}
}
