//go:build integration

package database

import (
	"errors"
	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lettuce-compute/infrastructure/migrations"
	"testing"
)

func TestSharedFilesMigrationPreservesPins(t *testing.T) {
	url := testDBURL(t)
	ctx := t.Context()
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
	step := func(n uint) {
		t.Helper()
		if err := m.Migrate(n); err != nil && !errors.Is(err, migrate.ErrNoChange) {
			t.Fatal(err)
		}
	}
	step(35)
	defer func() {
		if err := RunMigrations(url); err != nil {
			t.Errorf("restore migrations: %v", err)
		}
	}()
	var id string
	const files = `[{"name":"mesh","size_bytes":3221225472,"sha256":"abc","url":"https://example.org/mesh"}]`
	err = pool.QueryRow(ctx, `INSERT INTO leafs (name,slug,description,state,task_pattern,creator_public_key,execution_config)
 VALUES ('file fixture','file-'||gen_random_uuid(),'Shared file migration fixture','ACTIVE','PARAMETER_SWEEP',$1,
 jsonb_build_object('runtime','NATIVE','model_artifacts',$2::jsonb)) RETURNING id::text`, []byte("test"), files).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, id); err != nil {
			t.Error(err)
		}
	}
	defer exec("DELETE FROM leafs WHERE id=$1")
	exec(`INSERT INTO leaf_artifact_versions (leaf_id,version_label,runtime_type,execution_config) SELECT id,'v1','NATIVE',execution_config FROM leafs WHERE id=$1`)
	exec(`INSERT INTO work_units (leaf_id,state,code_artifact_ref,deadline_seconds,pinned_execution_config) SELECT id,'QUEUED','fixture',600,execution_config FROM leafs WHERE id=$1`)
	defer exec("DELETE FROM work_units WHERE leaf_id=$1")
	for _, v := range []uint{37, 35, 37} {
		step(v)
		name := "shared_artifacts"
		if v == 35 {
			name = "model_artifacts"
		}
		var count int
		err = pool.QueryRow(ctx, `SELECT count(*) FROM (
   SELECT execution_config AS cfg FROM leafs WHERE id=$1
   UNION ALL SELECT execution_config FROM leaf_artifact_versions WHERE leaf_id=$1
   UNION ALL SELECT pinned_execution_config FROM work_units WHERE leaf_id=$1
  ) snapshots WHERE cfg=jsonb_build_object('runtime','NATIVE',$2::text,$3::jsonb)`, id, name, files).Scan(&count)
		if err != nil || count != 3 {
			t.Fatalf("v%d preserved %d/3: %v", v, count, err)
		}
	}
}
