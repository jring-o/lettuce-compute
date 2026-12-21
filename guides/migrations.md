# Database migrations — operations runbook & authoring policy

The head manages its PostgreSQL schema with [golang-migrate](https://github.com/golang-migrate/migrate).
The SQL files live in `services/infrastructure/migrations/` (numbered `NNNNN_name.up.sql` /
`.down.sql` pairs), are embedded into the server binary, and are **applied automatically every time
the head boots** — there is no separate migration step in a normal deploy. Concurrent boot of
several replicas is safe: golang-migrate serializes appliers with an internal advisory lock.

This guide covers the two things that are *not* automatic: recovering when a migration fails
partway (the "dirty schema" state), and the rules for writing new migrations.

## Preserving unversioned work

Migration 33 adds a nullable JSONB column, `work_units.pinned_execution_config`.
At first dispatch the head stores one configuration per unversioned unit.
Versioned units continue to store only the artifact version ID. Allow for
the extra database space and backup size on large unversioned runs.

Older heads did not save the original configuration of an unversioned unit.
The migration leaves old rows unchanged. Keep their configuration stable
until those units finish and every replica runs the new head. In particular,
wait to publish the leaf's first version. Rolling back the schema discards
these snapshots, so drain affected work first.

## Upgrading a database with correlation groups

An early development build also used version 33 for correlation groups
and the `JSON_SCHEMA` comparison mode. The version number alone cannot
distinguish the two layouts. On a clean version 33 database, migration 34
adds whichever columns are missing and preserves existing group assignments
and execution snapshots. Migration 35 builds the partial group index
concurrently or reuses the one already present.

Use the normal upgrade path with a backup. Leave the recorded version
unchanged. After upgrading, verify that `work_units` has both
`pinned_execution_config` and `correlation_group`. Rolling back below 34
discards group assignments and leaves the PostgreSQL enum value in place.

## Upgrading scoped assignments and shared files

Migration 36 scopes a group to the leaf owner and campaign. Existing
groups receive the empty campaign. Use the same campaign and label on
sibling leaves belonging to that owner. See [head setup](head-setup.md).

Migration 37 renames `model_artifacts` to `shared_artifacts` in leaf
configuration, published versions, work unit pins, and audit snapshots.
The migration preserves file names, URLs, sizes, and digests. It stops
if a snapshot already has both keys with different values. Resolve that
conflict from the original publication before retrying. Plan a maintenance
window for large tables and allow space for updated rows and backups.

Before upgrading a development installation, drain outstanding tasks and
coordinate the head, clients, and leaf executables. The binary wire field
keeps number 9. The HTTP field and the runner interface change. Update
programs to use [named files](first-leaf.md#reuse-a-file-across-work-units)
and allow for a cold cache. Reverting the database key cannot change the
interface a compiled program expects.

## Upgrading result checks

Migration 38 changes the old `JSON_SCHEMA` comparison mode to `NONE` and
keeps the tighter of the former limits, including the previous 10 MiB
schema ceiling. New requests use `data_config.max_output_size_bytes`.
Review existing schemas for unsupported assertions before upgrading.
The old enum label stays in PostgreSQL for historical data.

Before downgrading, remove schemas from replicated comparisons and reduce
the submitted-byte limit on single-result schemas to at most 10 MiB.
The down migration refuses incompatible settings. It preserves the
effective limit but cannot reconstruct two independent values.

## How a migration failure presents

If a migration fails mid-apply, golang-migrate records the attempted version in the
`schema_migrations` table with `dirty = true` and the head exits. Because the compose stack runs
the head with `restart: unless-stopped`, the container then restart-loops; every attempt logs an
error naming the dirty version and pointing here. The head deliberately refuses to run on an
indeterminate schema — the loop is the alarm, not the problem.

The migration session runs with a fail-fast execution bound (serving traffic is unaffected — it
applies to the migration connection only): **each migration file's execution is bounded at 60
seconds** (golang-migrate's `x-statement-timeout`). Boot-time DDL such as `ALTER TABLE` needs an
`ACCESS EXCLUSIVE` lock; on a busy table it would otherwise queue behind long-running queries
*and block every query behind it* for as long as it waits. With the bound, a migration wedged in
that lock queue — or simply runaway — aborts within 60 seconds (marking the schema dirty) instead
of freezing traffic indefinitely; retry it off-peak. A migration that legitimately needs longer is
a *maintenance-window migration* (see the policy below) and should be run with traffic stopped.

The bound is deliberately **not** a server-side `lock_timeout`: a session-level `lock_timeout`
would also govern golang-migrate's own advisory serialization lock, which the non-winning replicas
of a multi-replica boot block on — healthily, by design — while the winner applies migrations.
That wait needs no timeout of its own: it is already bounded by the winner's per-file bound.

## Recovering from a dirty schema

You need `psql` access to the head's database. On the compose stack:

```bash
docker compose -f compose.production.yaml exec postgres psql -U lettuce -d lettuce
```

1. **Find the dirty version.**

   ```sql
   SELECT version, dirty FROM schema_migrations;
   ```

2. **Inspect the failed migration** — `services/infrastructure/migrations/NNNNN_*.up.sql` for the
   reported version — and compare it against the live schema (`\d <table>` in psql) to determine
   which of its statements applied before the failure. Each migration file runs as a single
   multi-statement execution, but DDL in PostgreSQL is not atomic across a mid-execution
   connection loss or timeout, so partial application is possible.

3. **Repair by hand** — either finish the migration (run its remaining statements yourself) or
   undo the statements that did apply. Pick one side; do not leave it half-done.

4. **Clear the dirty flag** to match what you did:

   ```sql
   -- If you completed migration N by hand:
   UPDATE schema_migrations SET version = N, dirty = false;

   -- If you undid migration N's partial changes:
   UPDATE schema_migrations SET version = N - 1, dirty = false;
   ```

   (The `migrate` CLI's `force` command does the same thing if you prefer it:
   `migrate -path services/infrastructure/migrations -database "$DATABASE_URL" force <version>`.)

5. **Restart the head** (`docker compose -f compose.production.yaml up -d infrastructure`). Boot
   re-applies anything still pending — including migration N itself if you set `version = N - 1`.

If the failure was the execution bound firing while the migration waited on a table lock, step 2
will usually show *nothing* applied (each file runs as one implicit transaction, rolled back on
abort — unless the file itself contains explicit `COMMIT`s): no repair is needed, clear the flag
with `version = N - 1` and restart when the table is quiet.

## Policy for writing new migrations

These rules exist because migrations run unattended at boot, on every deployment, against
databases we do not control. They bind all future migrations; they are checked at review.

1. **Never edit an applied migration.** Once a migration has shipped in a release, its file is
   frozen — fixes go in a *new* migration. Editing shipped SQL makes fresh installs diverge from
   upgraded ones and turns the version history into a lie.
2. **Additive first.** Prefer adding columns/tables/indexes over dropping or rewriting, so a code
   rollback does not require a schema rollback.
3. **Drop in two releases.** To remove a column that live code reads or writes: release 1 stops
   the code using it; release 2 (after release 1 is deployed everywhere) drops it. A single-step
   drop breaks any replica still running the previous code during a rolling deploy.
4. **Indexes on hot tables use `CREATE INDEX CONCURRENTLY`, one statement per file.**
   A plain `CREATE INDEX` blocks writes to the table for the whole build. `CONCURRENTLY` cannot
   run inside a transaction, and golang-migrate executes each file as one multi-statement
   execution (an implicit transaction) — so a concurrent index build must be the **only**
   statement in its migration file.
5. **Batch backfills.** An unbatched `UPDATE table SET … WHERE …` over a large table locks and
   rewrites it in one shot, at boot. Backfills over potentially-large tables must loop in bounded
   batches — or be explicitly declared maintenance-window (below).
6. **Declare maintenance-window migrations.** A migration that cannot meet the session timeouts
   (long index build, large backfill, table rewrite) must say so in a header comment in the file
   (`-- MAINTENANCE WINDOW: <why, expected duration>`), and its release notes must tell operators
   to stop traffic (or accept the pause) before deploying.
7. **Write an honest `.down.sql`.** Every migration ships a down pair. If the down is lossy
   (restored columns come back empty, deleted rows are gone), say so in a comment at the top of
   the down file — an operator deciding whether to roll back needs that fact.

**Retroactive record:** migrations `00002` (index builds) and `00006` (per-copy dispatch: plain
index builds, unbatched backfill `UPDATE`s, and a column drop whose down restores the columns
empty — its reservation data is unrecoverable) predate this policy and are, by these rules,
maintenance-window migrations with a lossy down. They are long applied on every live head and are
**not** being edited (rule 1); this note is their required declaration.
