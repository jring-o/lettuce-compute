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

func TestOutputContractUpgrade(t *testing.T) {
	ctx, url := t.Context(), testDBURL(t)
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	source, err := iofs.New(migrations.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", source, url)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	defer func() {
		if err := RunMigrations(url); err != nil {
			t.Errorf("restore schema: %v", err)
		}
	}()
	move := func(n uint) {
		t.Helper()
		if err := m.Migrate(n); err != nil && !errors.Is(err, migrate.ErrNoChange) {
			t.Fatal(err)
		}
	}
	move(35)
	expected := map[string]int{}
	for _, tc := range []struct{ data, schema, want int }{
		{100, 11, 11}, {12, 80, 12}, {20000000, 0, 10485760},
	} {
		var id string
		err := pool.QueryRow(ctx, `
			INSERT INTO leafs (name,slug,description,state,task_pattern,creator_public_key,validation_config,data_config)
			VALUES ('Output upgrade','output-'||gen_random_uuid(),'output migration fixture','ACTIVE','CUSTOM',$1,
			'{"comparison_mode":"JSON_SCHEMA","output_schema":{"type":"integer"},"target_copies":1}'::jsonb ||
			jsonb_build_object('max_output_bytes',$2::bigint),
			jsonb_build_object('max_output_size_bytes',$3::bigint)) RETURNING id::text`, []byte("test"), tc.schema, tc.data).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Exec(ctx, "DELETE FROM leafs WHERE id=$1", id)
		expected[id] = tc.want
	}
	check := func(mode string, hasRetired bool) {
		t.Helper()
		for id, want := range expected {
			var valid bool
			err := pool.QueryRow(ctx, `SELECT validation_config->>'comparison_mode'=$2
				AND validation_config ? 'max_output_bytes' = $3
				AND validation_config#>>'{output_schema,type}'='integer'
				AND (validation_config->>'target_copies')::int = 1
				AND (data_config->>'max_output_size_bytes')::int=$4
				FROM leafs WHERE id=$1`, id, mode, hasRetired, want).Scan(&valid)
			if err != nil || !valid {
				t.Fatalf("mode %s, cap %d: valid=%t err=%v", mode, want, valid, err)
			}
		}
	}
	move(38)
	check("NONE", false)
	move(35)
	check("JSON_SCHEMA", true)
	move(38)
	check("NONE", false)
}
