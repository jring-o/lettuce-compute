package workunit

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lettuce-compute/infrastructure/internal/apierror"
	"github.com/lettuce-compute/infrastructure/internal/leaf"
	"github.com/lettuce-compute/infrastructure/internal/types"
)

// DBTX is the common interface satisfied by *pgxpool.Pool and pgx.Tx,
// allowing repository methods to work within explicit transactions.
type DBTX interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	CopyFrom(ctx context.Context, tableName pgx.Identifier, columnNames []string, rowSrc pgx.CopyFromSource) (int64, error)
	// Begin opens a transaction (a savepoint when the receiver is already a pgx.Tx). The
	// dead-letter executor needs it to take the work_units row lock BEFORE its guard/disposal
	// snapshot (★BG-21i) — the same lock-then-read discipline the finalization tx and the
	// submit/promote doors use.
	Begin(ctx context.Context) (pgx.Tx, error)
}

// defaultClaimLeaseSeconds is the fallback dispatch-claim lease (seconds) used by
// the repo when a caller passes a non-positive lease. It mirrors the config-package
// default; the config Validate floors keep the configured value sane.
const defaultClaimLeaseSeconds = 120

// workUnitColumns is the standard column list for SELECT queries on work_units.
// The per-unit reserved_until/reserved_volunteer_id columns were retired in
// migration 00006 (live dispatch state is now per-copy in work_unit_assignment_history);
// max_total_copies (the dead-letter ceiling) takes their place.
const workUnitColumns = `id, leaf_id, batch_id, state, priority,
	input_data, input_data_ref, code_artifact_ref, parameters,
	estimated_duration_seconds, deadline_seconds, output_spec,
	assigned_volunteer_id, assigned_at, started_at, completed_at, validated_at,
	reassignment_count, max_reassignments, max_total_copies, last_heartbeat_at,
	flagged_for_review, spot_check, last_checkpoint_at, last_checkpoint_sequence,
	created_at, updated_at, hr_class, correlation_group, correlation_campaign,
	CASE WHEN correlation_group IS NOT NULL THEN correlation_owner(leaf_id) ELSE '' END AS owner_key,
	target_copies, min_quorum, max_error_copies`

// scanWorkUnit scans a work unit row into a WorkUnit struct.
// The column order must match workUnitColumns.
func scanWorkUnit(row pgx.Row) (*WorkUnit, error) {
	var wu WorkUnit
	err := row.Scan(
		&wu.ID,
		&wu.LeafID,
		&wu.BatchID,
		&wu.State,
		&wu.Priority,
		&wu.InputData,
		&wu.InputDataRef,
		&wu.CodeArtifactRef,
		&wu.Parameters,
		&wu.EstimatedDurationSeconds,
		&wu.DeadlineSeconds,
		&wu.OutputSpec,
		&wu.AssignedVolunteerID,
		&wu.AssignedAt,
		&wu.StartedAt,
		&wu.CompletedAt,
		&wu.ValidatedAt,
		&wu.ReassignmentCount,
		&wu.MaxReassignments,
		&wu.MaxTotalCopies,
		&wu.LastHeartbeatAt,
		&wu.FlaggedForReview,
		&wu.SpotCheck,
		&wu.LastCheckpointAt,
		&wu.LastCheckpointSequence,
		&wu.CreatedAt,
		&wu.UpdatedAt,
		&wu.HRClass,
		&wu.CorrelationGroup, &wu.CorrelationCampaign, &wu.CorrelationOwner,
		&wu.TargetCopies,
		&wu.MinQuorum,
		&wu.MaxErrorCopies,
	)
	return &wu, err
}

// batchColumns is the standard column list for SELECT queries on batches.
const batchColumns = `id, leaf_id, sequence_number, total_work_units,
	completed_work_units, created_at, updated_at`

// scanBatch scans a batch row into a Batch struct.
func scanBatch(row pgx.Row) (*Batch, error) {
	var b Batch
	err := row.Scan(
		&b.ID,
		&b.LeafID,
		&b.SequenceNumber,
		&b.TotalWorkUnits,
		&b.CompletedWorkUnits,
		&b.CreatedAt,
		&b.UpdatedAt,
	)
	return &b, err
}

// --- PgxWorkUnitRepository ---

// PgxWorkUnitRepository implements WorkUnitRepository using pgx.
type PgxWorkUnitRepository struct {
	db                  DBTX
	trustDispatch       TrustDispatchPolicy
	dispatchShuffleSeed string
}

// NewPgxWorkUnitRepository creates a new PgxWorkUnitRepository.
// Accepts *pgxpool.Pool for normal use or pgx.Tx for transactional use.
func NewPgxWorkUnitRepository(db DBTX) *PgxWorkUnitRepository {
	return &PgxWorkUnitRepository{db: db}
}

// TrustDispatchPolicy is the head-level trust-gate configuration the dispatch
// queries resolve per-leaf (K, floor) from for the trusted-corroborator
// reservation. It mirrors transition.TrustPolicy field-for-field — this package
// cannot import transition (transition imports workunit) — and the SQL twin of
// transition.TrustPolicy.ResolveTrust built from it is pinned to the Go
// resolution by a golden parity test.
//
// The zero value is the trust gate OFF: every reservation clause resolves
// K == 0 and admits exactly what the pre-reservation predicate admitted, so a
// repository whose caller never calls WithTrustDispatch behaves byte-for-byte
// as before the reservation existed.
type TrustDispatchPolicy struct {
	// GateEnabled is the head master switch (LETTUCE_HEAD_TRUST_GATE_ENABLED).
	// When false the resolved K is 0 and the reservation never withholds a slot.
	GateEnabled bool
	// DefaultMinCorroborators is the head-default K when a leaf does not
	// override it (LETTUCE_HEAD_TRUST_MIN_CORROBORATORS).
	DefaultMinCorroborators int
	// DefaultFloor is the head-default trust floor when a leaf does not
	// override it (LETTUCE_HEAD_TRUST_FLOOR).
	DefaultFloor int
}

// WithTrustDispatch sets the trust-gate policy the dispatch queries feed their
// per-leaf (K, floor) resolution from, returning the repository for chaining.
// Callers that skip it keep the zero policy: gate off, reservation inert.
func (r *PgxWorkUnitRepository) WithTrustDispatch(p TrustDispatchPolicy) *PgxWorkUnitRepository {
	r.trustDispatch = p
	return r
}

// WithDispatchShuffleSeed configures deterministic seeded hash ordering within each
// priority band for dispatch selection (FindNextAssignable, FindAssignableBatch,
// FindDispatchableBatch, ClaimDispatchableBatch). Empty string (the default) keeps
// FIFO created_at order backed directly by idx_work_units_queue_order.
func (r *PgxWorkUnitRepository) WithDispatchShuffleSeed(seed string) *PgxWorkUnitRepository {
	r.dispatchShuffleSeed = seed
	return r
}

// Create inserts a new work unit. On return, wu is populated with DB-generated
// id and timestamps.
func (r *PgxWorkUnitRepository) Create(ctx context.Context, wu *WorkUnit) error {
	if err := wu.normalizeCorrelation(); err != nil {
		return apierror.ValidationError(err.Error(), nil)
	}

	row := r.db.QueryRow(ctx, `
		INSERT INTO work_units (
			leaf_id, batch_id, state, priority,
			input_data, input_data_ref, code_artifact_ref, parameters,
			estimated_duration_seconds, deadline_seconds, output_spec,
			assigned_volunteer_id, assigned_at, started_at, completed_at, validated_at,
			reassignment_count, max_reassignments, max_total_copies, last_heartbeat_at,
			flagged_for_review, spot_check,
			target_copies, min_quorum, max_error_copies, correlation_group, correlation_campaign
		) VALUES (
			$1, $2, $3, $4,
			$5, $6, $7, $8,
			$9, $10, $11,
			$12, $13, $14, $15, $16,
			$17, $18, $19, $20,
			$21, $22,
			$23, $24, $25, $26, $27
		) RETURNING `+workUnitColumns,
		wu.LeafID, wu.BatchID, wu.State, wu.Priority,
		wu.InputData, wu.InputDataRef, wu.CodeArtifactRef, wu.Parameters,
		wu.EstimatedDurationSeconds, wu.DeadlineSeconds, wu.OutputSpec,
		wu.AssignedVolunteerID, wu.AssignedAt, wu.StartedAt, wu.CompletedAt, wu.ValidatedAt,
		wu.ReassignmentCount, wu.MaxReassignments, wu.MaxTotalCopies, wu.LastHeartbeatAt,
		wu.FlaggedForReview, wu.SpotCheck,
		wu.TargetCopies, wu.MinQuorum, wu.MaxErrorCopies, wu.CorrelationGroup, wu.CorrelationCampaign,
	)

	result, err := scanWorkUnit(row)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			if pgErr.Code == "23503" {
				return apierror.Conflict(
					"referenced entity does not exist",
					map[string]string{"constraint": pgErr.ConstraintName},
				)
			}
		}
		return apierror.Internal("failed to create work unit", err)
	}
	*wu = *result
	return nil
}

// GetByID retrieves a work unit by its UUID.
func (r *PgxWorkUnitRepository) GetByID(ctx context.Context, id types.ID) (*WorkUnit, error) {
	row := r.db.QueryRow(ctx,
		"SELECT "+workUnitColumns+" FROM work_units WHERE id = $1", id)

	wu, err := scanWorkUnit(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, apierror.NotFound("work_unit", id.String())
		}
		return nil, apierror.Internal("failed to get work unit", err)
	}
	return wu, nil
}

// List retrieves work units with optional filters and cursor-based pagination.
// When filtering by state = QUEUED, uses priority ordering (CRITICAL > HIGH > NORMAL,
// then FIFO by created_at) to leverage the idx_work_units_queue partial index.
func (r *PgxWorkUnitRepository) List(ctx context.Context, filters WorkUnitListFilters, page types.PaginationRequest) ([]*WorkUnit, types.PaginationResponse, error) {
	pageSize := page.ClampPageSize()

	var conditions []string
	var args []any
	argIdx := 1

	if filters.LeafID != nil {
		conditions = append(conditions, fmt.Sprintf("leaf_id = $%d", argIdx))
		args = append(args, *filters.LeafID)
		argIdx++
	}
	if filters.BatchID != nil {
		conditions = append(conditions, fmt.Sprintf("batch_id = $%d", argIdx))
		args = append(args, *filters.BatchID)
		argIdx++
	}
	if filters.State != nil {
		conditions = append(conditions, fmt.Sprintf("state = $%d", argIdx))
		args = append(args, *filters.State)
		argIdx++
	}
	if filters.Priority != nil {
		conditions = append(conditions, fmt.Sprintf("priority = $%d", argIdx))
		args = append(args, *filters.Priority)
		argIdx++
	}
	if filters.AssignedVolunteerID != nil {
		conditions = append(conditions, fmt.Sprintf("assigned_volunteer_id = $%d", argIdx))
		args = append(args, *filters.AssignedVolunteerID)
		argIdx++
	}
	if filters.FlaggedForReview != nil {
		conditions = append(conditions, fmt.Sprintf("flagged_for_review = $%d", argIdx))
		args = append(args, *filters.FlaggedForReview)
		argIdx++
	}
	if filters.CorrelationCampaign != nil {
		conditions = append(conditions, fmt.Sprintf("correlation_campaign = $%d", argIdx))
		args = append(args, *filters.CorrelationCampaign)
		argIdx++
	}
	if filters.CorrelationGroup != nil && *filters.CorrelationGroup != "" {
		conditions = append(conditions, fmt.Sprintf("correlation_group = $%d", argIdx))
		args = append(args, *filters.CorrelationGroup)
		argIdx++
	}

	// Cursor-based pagination.
	if page.Cursor != "" {
		cursorTime, cursorID, err := types.DecodeCursor(page.Cursor)
		if err != nil {
			return nil, types.PaginationResponse{}, apierror.ValidationError("invalid cursor", nil)
		}
		conditions = append(conditions, fmt.Sprintf("(created_at, id) < ($%d, $%d)", argIdx, argIdx+1))
		args = append(args, cursorTime, cursorID)
		argIdx += 2
	}

	where := ""
	if len(conditions) > 0 {
		where = "WHERE " + strings.Join(conditions, " AND ")
	}

	// When filtering by QUEUED state, use priority ordering to leverage the
	// partial index idx_work_units_queue. Priority enum ordering:
	// CRITICAL (highest) → HIGH → NORMAL (lowest), then FIFO by created_at.
	var orderClause string
	if filters.State != nil && *filters.State == WorkUnitStateQueued {
		orderClause = "ORDER BY priority DESC, created_at ASC, id ASC"
	} else {
		orderClause = "ORDER BY created_at DESC, id DESC"
	}

	query := fmt.Sprintf("SELECT %s FROM work_units %s %s LIMIT $%d",
		workUnitColumns, where, orderClause, argIdx)
	args = append(args, pageSize+1)

	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, types.PaginationResponse{}, apierror.Internal("failed to list work units", err)
	}
	defer rows.Close()

	var workUnits []*WorkUnit
	for rows.Next() {
		wu, err := scanWorkUnit(rows)
		if err != nil {
			return nil, types.PaginationResponse{}, apierror.Internal("failed to scan work unit", err)
		}
		workUnits = append(workUnits, wu)
	}
	if err := rows.Err(); err != nil {
		return nil, types.PaginationResponse{}, apierror.Internal("failed to iterate work units", err)
	}

	pagination := types.PaginationResponse{}
	if len(workUnits) > pageSize {
		workUnits = workUnits[:pageSize]
		last := workUnits[pageSize-1]
		pagination.HasMore = true
		pagination.NextCursor = types.EncodeCursor(last.CreatedAt, last.ID)
	}

	return workUnits, pagination, nil
}

// UpdateState transitions a work unit from one state to another.
// Uses ValidateTransition to check legality. For REJECTED/EXPIRED → QUEUED,
// applies TransitionToQueued business rules. For → FAILED, applies TransitionToFailed.
// Returns apierror.Conflict if the current DB state doesn't match `from`.
func (r *PgxWorkUnitRepository) UpdateState(ctx context.Context, id types.ID, from, to WorkUnitState) (*WorkUnit, error) {
	if err := ValidateTransition(from, to); err != nil {
		return nil, err
	}

	// Read current state from DB to verify it matches `from`.
	wu, err := r.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if wu.State != from {
		return nil, apierror.Conflict(
			fmt.Sprintf("work unit state is %s, expected %s", wu.State, from),
			map[string]string{
				"code":     "STATE_MISMATCH",
				"actual":   string(wu.State),
				"expected": string(from),
			},
		)
	}

	// Apply business rules for special transitions.
	if to == WorkUnitStateQueued && (from == WorkUnitStateRejected || from == WorkUnitStateExpired) {
		if err := TransitionToQueued(wu); err != nil {
			return nil, err
		}
	} else if to == WorkUnitStateFailed {
		TransitionToFailed(wu)
	} else if to == WorkUnitStateValidated {
		TransitionToValidated(wu)
	} else {
		wu.State = to
	}

	// Persist state and all business-rule-modified fields with optimistic concurrency
	// on the `from` state to prevent concurrent transitions.
	tag, err := r.db.Exec(ctx, `
		UPDATE work_units SET
			state = $2,
			priority = $3,
			assigned_volunteer_id = $4,
			assigned_at = $5,
			started_at = $6,
			completed_at = $7,
			validated_at = $8,
			last_heartbeat_at = $9,
			reassignment_count = $10,
			flagged_for_review = $11,
			-- An audit can reopen a finished unit after its leaf has
			-- changed modes. Serialize that edge with contract edits.
			-- A fresh round under NONE cannot request a second opinion.
			spot_check = CASE WHEN state = 'VALIDATED' AND $2::work_unit_state = 'REJECTED' AND spot_check
				THEN (SELECT validation_config->>'comparison_mode' IS DISTINCT FROM $13
					FROM leafs WHERE id = work_units.leaf_id FOR KEY SHARE)
				ELSE spot_check END,
			-- Layer 3: clear any dispatch claim on EVERY state transition (defensive /
			-- self-healing). EXPIRED/REJECTED -> QUEUED reassignment routes through here
			-- (Reassign -> UpdateState), so the requeue path is claim-clean: a re-QUEUED
			-- unit is always immediately re-claimable. Per-copy run-start (Assign) keeps
			-- the unit QUEUED and does NOT touch the claim, so terminal transitions
			-- (COMPLETED/VALIDATED/FAILED) here are what release a finished unit's claim.
			dispatch_claimed_by = NULL,
			dispatch_claim_expires_at = NULL
		WHERE id = $1 AND state = $12`,
		id,
		wu.State,
		wu.Priority,
		wu.AssignedVolunteerID,
		wu.AssignedAt,
		wu.StartedAt,
		wu.CompletedAt,
		wu.ValidatedAt,
		wu.LastHeartbeatAt,
		wu.ReassignmentCount,
		wu.FlaggedForReview,
		from,
		leaf.ComparisonNone,
	)
	if err != nil {
		return nil, apierror.Internal("failed to update work unit state", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, apierror.Conflict(
			"work unit state changed concurrently",
			map[string]string{"code": "CONCURRENT_STATE_CHANGE"},
		)
	}

	// Re-read to get updated_at from trigger.
	return r.GetByID(ctx, id)
}

// BulkCreate inserts multiple work units efficiently using pgx.CopyFrom. Each input
// struct is stamped (in order) with a client-generated ID — pgx.CopyFrom returns no
// DB-generated values, so the IDs are produced here (the work_units.id column otherwise
// defaults to gen_random_uuid()) so callers can report the created work-unit IDs. Any
// ID already set on an input is preserved. DB-generated timestamps (created_at/updated_at)
// are NOT back-filled onto the structs — re-read with GetByID/List if you need them.
func (r *PgxWorkUnitRepository) BulkCreate(ctx context.Context, wus []*WorkUnit) error {
	if len(wus) == 0 {
		return nil
	}

	columns := []string{
		"id",
		"leaf_id", "batch_id", "state", "priority",
		"input_data", "input_data_ref", "code_artifact_ref", "parameters",
		"estimated_duration_seconds", "deadline_seconds", "output_spec",
		"assigned_volunteer_id", "assigned_at", "started_at", "completed_at", "validated_at",
		"reassignment_count", "max_reassignments", "max_total_copies", "last_heartbeat_at",
		"flagged_for_review", "spot_check",
		"target_copies", "min_quorum", "max_error_copies", "correlation_group", "correlation_campaign",
	}

	rows := make([][]any, len(wus))
	for i, wu := range wus {
		if err := wu.normalizeCorrelation(); err != nil {
			return apierror.ValidationError(err.Error(), nil)
		}
		if wu.ID == types.NilID() {
			wu.ID = types.NewID()
		}
		rows[i] = []any{
			wu.ID,
			wu.LeafID, wu.BatchID, wu.State, wu.Priority,
			wu.InputData, wu.InputDataRef, wu.CodeArtifactRef, wu.Parameters,
			wu.EstimatedDurationSeconds, wu.DeadlineSeconds, wu.OutputSpec,
			wu.AssignedVolunteerID, wu.AssignedAt, wu.StartedAt, wu.CompletedAt, wu.ValidatedAt,
			wu.ReassignmentCount, wu.MaxReassignments, wu.MaxTotalCopies, wu.LastHeartbeatAt,
			wu.FlaggedForReview, wu.SpotCheck,
			wu.TargetCopies, wu.MinQuorum, wu.MaxErrorCopies, wu.CorrelationGroup, wu.CorrelationCampaign,
		}
	}

	copyCount, err := r.db.CopyFrom(
		ctx,
		pgx.Identifier{"work_units"},
		columns,
		pgx.CopyFromRows(rows),
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return apierror.Conflict(
				"referenced entity does not exist",
				map[string]string{"constraint": pgErr.ConstraintName},
			)
		}
		return apierror.Internal("failed to bulk create work units", err)
	}

	if int(copyCount) != len(wus) {
		return apierror.Internal(
			fmt.Sprintf("bulk create: expected %d rows, inserted %d", len(wus), copyCount),
			nil,
		)
	}

	return nil
}

// BulkTransitionByBatch transitions all work units in a batch from one state to another
// in a single UPDATE. Returns the number of rows affected.
func (r *PgxWorkUnitRepository) BulkTransitionByBatch(ctx context.Context, batchID types.ID, from, to WorkUnitState) (int64, error) {
	if err := ValidateTransition(from, to); err != nil {
		return 0, err
	}
	tag, err := r.db.Exec(ctx,
		`UPDATE work_units SET state = $1 WHERE batch_id = $2 AND state = $3`,
		to, batchID, from,
	)
	if err != nil {
		return 0, apierror.Internal("failed to bulk transition work units", err)
	}
	return tag.RowsAffected(), nil
}

// prefixedWorkUnitColumns is workUnitColumns with a wu. table alias prefix.
const prefixedWorkUnitColumns = `wu.id, wu.leaf_id, wu.batch_id, wu.state, wu.priority,
	wu.input_data, wu.input_data_ref, wu.code_artifact_ref, wu.parameters,
	wu.estimated_duration_seconds, wu.deadline_seconds, wu.output_spec,
	wu.assigned_volunteer_id, wu.assigned_at, wu.started_at, wu.completed_at, wu.validated_at,
	wu.reassignment_count, wu.max_reassignments, wu.max_total_copies, wu.last_heartbeat_at,
	wu.flagged_for_review, wu.spot_check, wu.last_checkpoint_at, wu.last_checkpoint_sequence,
	wu.created_at, wu.updated_at, wu.hr_class, wu.correlation_group, wu.correlation_campaign,
	CASE WHEN wu.correlation_group IS NOT NULL THEN correlation_owner(wu.leaf_id) ELSE '' END AS owner_key,
	wu.target_copies, wu.min_quorum, wu.max_error_copies`

// scanDispatchCandidate scans the prefixedWorkUnitColumns set (column order matching
// the const above) into a WorkUnit. Shared by FindDispatchableBatch /
// ClaimDispatchableBatch which append extra trailing columns.
func scanDispatchWorkUnit(rows pgx.Rows, wu *WorkUnit, extra ...any) error {
	dst := []any{
		&wu.ID, &wu.LeafID, &wu.BatchID, &wu.State, &wu.Priority,
		&wu.InputData, &wu.InputDataRef, &wu.CodeArtifactRef, &wu.Parameters,
		&wu.EstimatedDurationSeconds, &wu.DeadlineSeconds, &wu.OutputSpec,
		&wu.AssignedVolunteerID, &wu.AssignedAt, &wu.StartedAt, &wu.CompletedAt, &wu.ValidatedAt,
		&wu.ReassignmentCount, &wu.MaxReassignments, &wu.MaxTotalCopies, &wu.LastHeartbeatAt,
		&wu.FlaggedForReview, &wu.SpotCheck, &wu.LastCheckpointAt, &wu.LastCheckpointSequence,
		&wu.CreatedAt, &wu.UpdatedAt, &wu.HRClass, &wu.CorrelationGroup, &wu.CorrelationCampaign, &wu.CorrelationOwner,
		&wu.TargetCopies, &wu.MinQuorum, &wu.MaxErrorCopies,
	}
	dst = append(dst, extra...)
	return rows.Scan(dst...)
}

// subjectExprSQL returns the SQL twin of trust.SubjectForVolunteer for the volunteers
// row aliased volAlias: the bound DID while the binding is live (did non-empty and
// did_binding_status IN ('OK','STALE') — a STALE binding is still the SAME principal,
// only its quorum power is suppressed elsewhere), else the per-keypair sentinel
// "vol:<volunteer-uuid>" (unbound, empty DID, or REVOKED). The 'vol:' literal mirrors
// trust.SubjectVolunteerPrefix.
//
// This is the single SQL definition of the subject; every dispatch site below embeds
// it so the expression is written exactly once. Its semantics MUST equal
// trust.SubjectForVolunteer (internal/trust/model.go), the account-level trust key:
// two devices bound to one live DID share ONE subject, so the subject-distinctness
// exclusions treat them as one principal. The Go/SQL twins are pinned by the golden
// parity test TestSubjectExprSQL_MatchesSubjectForVolunteer — a change to either side
// that drifts from the other fails that test. Columns did / did_binding_status exist
// since migration 00012; this PR adds no schema.
func subjectExprSQL(volAlias string) string {
	return `(CASE
		WHEN ` + volAlias + `.did IS NOT NULL AND ` + volAlias + `.did <> ''
		     AND ` + volAlias + `.did_binding_status IN ('OK','STALE')
			THEN ` + volAlias + `.did
		ELSE 'vol:' || ` + volAlias + `.id::text
	END)`
}

// BenchPoolExhaustedGraceSeconds is the pool-exhausted fallback grace of the
// post-failure cooldown (PB-9, the head-setup.md §Redundancy promise): a volunteer
// whose copy of a unit timed out / was abandoned mid-run is benched for ~one deadline
// so a fresh volunteer gets first refusal — but once the benching outcome is older
// than this grace AND the unit currently has ZERO live copies (no fresh volunteer
// took it in all that time), the bench yields and the volunteer is re-admitted, so a
// small pool never strands the work. 120s gives fresh volunteers a two-minute first
// refusal window before the fallback can fire; the effective bench is therefore
// min(cooldown, time-to-exhaustion-plus-grace). The dispatch cache mirrors the same
// rule in memory (server.benchEntry).
const BenchPoolExhaustedGraceSeconds = 120

// ReturnedReofferCooldownSeconds is how long a RETURNED give-back (TB-35) keeps the
// SAME volunteer from being re-offered the SAME unit. A give-back is budget-neutral
// and non-punitive, so this short window is its only teeth: without it the head
// re-handed a just-returned copy to the machine that returned it seconds ago, and the
// pair ping-ponged one unit for hours (one traced unit made 29 laps in a day, TB-34).
// Ten minutes is far above the observed 2.5-minute lap time yet short beside the
// bench cooldown (~one deadline); the pool-exhausted fallback still applies, so a
// small pool where that volunteer is the only taker re-admits it after the grace
// rather than stranding the unit.
const ReturnedReofferCooldownSeconds = 600

// cooldownGuardSQL builds the post-failure cooldown guard shared by the three
// authoritative landing/read gates (FindNextAssignable, FlushReservations,
// ReserveCopy): refuse the requester a copy of the unit while a recent benching
// outcome of its own is inside the cooldown window — UNLESS the pool-exhausted
// fallback applies (see BenchPoolExhaustedGraceSeconds). unitExpr / volExpr are the
// SQL expressions for the target unit id and requesting volunteer id in the caller's
// scope; wuAlias is the work_units alias carrying deadline_seconds. The cg_* internal
// aliases collide with none of the dispatch queries' aliases.
//
// Every EXPIRED or ABANDONED copy benches, started or not (TB-81). The client
// distinguishes a graceful return of un-started buffered work by flagging it a
// give-back, which closes RETURNED — so an un-started ABANDONED is, by the client's
// own account, a failure to even start the unit (no runtime, an unreachable
// container engine, a prepare error). The #59 exemption for un-started ABANDONED
// rows predates that flag and let one machine with a dead engine re-take the same
// unit every ten minutes while its abandons spent the unit's copy budget. A
// RETURNED give-back (TB-35) refuses on its own, much shorter window
// (ReturnedReofferCooldownSeconds — a re-offer throttle, not a reliability bench).
// The clause is keyed on volunteer_id, NOT the trust subject, BY DESIGN: the
// cooldown is a per-account reliability signal — one device timing out does not
// bench its siblings bound to the same DID.
func cooldownGuardSQL(unitExpr, volExpr, wuAlias string) string {
	return `NOT EXISTS (
		SELECT 1 FROM work_unit_assignment_history cg_h
		WHERE cg_h.work_unit_id = ` + unitExpr + ` AND cg_h.volunteer_id = ` + volExpr + `
		  AND (
		    (
		      cg_h.outcome IN ('EXPIRED', 'ABANDONED')
		      AND cg_h.outcome_at > NOW() - GREATEST(` + wuAlias + `.deadline_seconds, 1) * INTERVAL '1 second'
		    )
		    OR (
		      cg_h.outcome = 'RETURNED'
		      AND cg_h.outcome_at > NOW() - INTERVAL '` + strconv.Itoa(ReturnedReofferCooldownSeconds) + ` seconds'
		    )
		  )
		  AND cg_h.outcome_at IS NOT NULL
		  -- Pool-exhausted fallback (PB-9): the bench holds only while fresh volunteers
		  -- are (or may still be) covering the unit. Once this benching outcome is older
		  -- than the fallback grace AND the unit currently has ZERO live copies — nobody
		  -- else took it in all that time — the bench yields so work never strands.
		  AND NOT (
		    cg_h.outcome_at < NOW() - INTERVAL '` + strconv.Itoa(BenchPoolExhaustedGraceSeconds) + ` seconds'
		    AND NOT EXISTS (
		      SELECT 1 FROM work_unit_assignment_history cg_lc
		      WHERE cg_lc.work_unit_id = ` + unitExpr + ` AND cg_lc.outcome IS NULL
		    )
		  )
	)`
}

// benchedSnapshotSQL builds the refill-time benched-volunteer snapshot for the
// dispatchable queries: one 'volunteer_id|epoch_of_latest_benching_outcome[|R]' text
// per refused volunteer of the unit aliased by wuAlias. Carrying the outcome time (not
// just membership) lets the dispatch cache seed TIMED bench entries that mirror the
// SQL cooldown window instead of out-living it while the candidate sits staged
// (PB-9's stale-set defect). Two entry kinds, matching cooldownGuardSQL's two arms:
// plain bench entries (EXPIRED / ABANDONED, ~one deadline window) and
// '|R'-suffixed RETURNED give-back entries (TB-35, the short
// ReturnedReofferCooldownSeconds re-offer throttle). A volunteer with both kinds
// yields two entries; the cache keeps whichever bench holds longest (benchSet).
// Parsed by parseBenchTexts. The cb_* internal aliases collide with none of the
// dispatch queries' aliases.
func benchedSnapshotSQL(wuAlias string) string {
	return `ARRAY(
		SELECT cb.volunteer_id::text || '|' || floor(extract(epoch FROM MAX(cb.outcome_at)))::bigint::text
		 FROM work_unit_assignment_history cb
		 WHERE cb.work_unit_id = ` + wuAlias + `.id AND cb.volunteer_id IS NOT NULL
		   AND cb.outcome IN ('EXPIRED', 'ABANDONED')
		   AND cb.outcome_at IS NOT NULL
		   AND cb.outcome_at > NOW() - GREATEST(` + wuAlias + `.deadline_seconds, 1) * INTERVAL '1 second'
		 GROUP BY cb.volunteer_id
	) || ARRAY(
		SELECT cbr.volunteer_id::text || '|' || floor(extract(epoch FROM MAX(cbr.outcome_at)))::bigint::text || '|R'
		 FROM work_unit_assignment_history cbr
		 WHERE cbr.work_unit_id = ` + wuAlias + `.id AND cbr.volunteer_id IS NOT NULL
		   AND cbr.outcome = 'RETURNED'
		   AND cbr.outcome_at IS NOT NULL
		   AND cbr.outcome_at > NOW() - INTERVAL '` + strconv.Itoa(ReturnedReofferCooldownSeconds) + ` seconds'
		 GROUP BY cbr.volunteer_id
	)`
}

// BenchedVolunteer is one entry of a DispatchCandidate's benched snapshot: the
// volunteer and the time of its most recent benching outcome on the unit, from which
// the cache derives the bench window (outcome + ~one deadline, or the short
// ReturnedReofferCooldownSeconds when Returned — TB-35) and the pool-exhausted
// fallback moment (outcome + BenchPoolExhaustedGraceSeconds).
type BenchedVolunteer struct {
	VolunteerID types.ID
	OutcomeAt   time.Time
	// Returned marks a give-back entry (the '|R' snapshot suffix): the volunteer
	// returned its copy un-run, so the window is the short re-offer throttle, not the
	// deadline-scaled reliability bench.
	Returned bool
}

// parseBenchTexts parses benchedSnapshotSQL's 'uuid|epoch[|R]' texts. Defensive: a
// malformed entry is dropped rather than failing the whole refill (the parseIDTexts
// precedent).
func parseBenchTexts(texts []string) []BenchedVolunteer {
	if len(texts) == 0 {
		return nil
	}
	out := make([]BenchedVolunteer, 0, len(texts))
	for _, t := range texts {
		idPart, rest, found := strings.Cut(t, "|")
		if !found {
			continue
		}
		epochPart, kind, _ := strings.Cut(rest, "|")
		id, err := types.ParseID(idPart)
		if err != nil {
			continue
		}
		epoch, err := strconv.ParseInt(epochPart, 10, 64)
		if err != nil {
			continue
		}
		out = append(out, BenchedVolunteer{
			VolunteerID: id,
			OutcomeAt:   time.Unix(epoch, 0).UTC(),
			Returned:    kind == "R",
		})
	}
	return out
}

// LiveContributor is one live copy (history row, outcome IS NULL) of a staged unit at
// refill time: the account holding it, the account's trust subject, and whether the
// copy counts toward the unit's coverage (the holder's current effective standing is
// OK — countableLiveCopiesSQL's rule for one row). The dispatch cache keys its record
// of the copy on the account, because a copy close reaches it by account.
type LiveContributor struct {
	VolunteerID types.ID
	Subject     string
	Countable   bool
}

// liveContributorsSQL builds the refill-time live-copy snapshot of the unit aliased by
// wuAlias: one 'volunteer_id|c|subject' text per live copy whose holder row exists,
// where c is '1' when the copy counts toward coverage and '0' when its holder's
// standing neutralizes it. The subject is last because it is the only free-form part (a
// DID); parseLiveContributorTexts splits on the first two separators only. A history
// row with no holder has no subject and is dropped by the inner join, as the
// contributor set always dropped it (it still counts in ActiveAssignments). The lc_*
// aliases collide with none of the dispatch queries' aliases.
func liveContributorsSQL(wuAlias string) string {
	return `ARRAY(
		SELECT lc_h.volunteer_id::text || '|'
		       || (CASE WHEN ` + standingExprSQL("lc_v") + ` = 'OK' THEN '1' ELSE '0' END) || '|'
		       || ` + subjectExprSQL("lc_v") + `
		 FROM work_unit_assignment_history lc_h
		 JOIN volunteers lc_v ON lc_v.id = lc_h.volunteer_id
		 WHERE lc_h.work_unit_id = ` + wuAlias + `.id AND lc_h.outcome IS NULL
	)`
}

// pendingContributorSubjectsSQL builds the distinct trust subjects that authored a
// PENDING result on the unit aliased by wuAlias. The pc_* aliases collide with none of
// the dispatch queries' aliases.
func pendingContributorSubjectsSQL(wuAlias string) string {
	return `ARRAY(
		SELECT DISTINCT ` + subjectExprSQL("pc_v") + `
		 FROM results pc_r
		 JOIN volunteers pc_v ON pc_v.id = pc_r.volunteer_id
		 WHERE pc_r.work_unit_id = ` + wuAlias + `.id AND pc_r.validation_status = 'PENDING'
	)`
}

// parseLiveContributorTexts parses liveContributorsSQL's 'uuid|c|subject' texts.
// Defensive, like parseBenchTexts: a malformed entry is dropped rather than failing the
// whole refill.
func parseLiveContributorTexts(texts []string) []LiveContributor {
	if len(texts) == 0 {
		return nil
	}
	out := make([]LiveContributor, 0, len(texts))
	for _, t := range texts {
		idPart, rest, found := strings.Cut(t, "|")
		if !found {
			continue
		}
		flag, subject, found := strings.Cut(rest, "|")
		if !found || subject == "" || (flag != "0" && flag != "1") {
			continue
		}
		id, err := types.ParseID(idPart)
		if err != nil {
			continue
		}
		out = append(out, LiveContributor{VolunteerID: id, Subject: subject, Countable: flag == "1"})
	}
	return out
}

// trustedPresentCountSQL builds the scalar subquery that counts the DISTINCT TRUSTED
// subjects already covering the work unit identified by unitID (a column expression such as
// "wu.id" or "v.id"), for the trusted-corroborator reservation. A subject counts trusted
// when EITHER:
//   - it holds a LIVE copy (work_unit_assignment_history, outcome IS NULL) whose subject's
//     CURRENT volunteer_trust score is at or above floorExpr, OR
//   - it authored a PENDING result whose STAMPED submission-time score
//     (results.trust_score_at_submit) is at or above floorExpr.
//
// The pending arm reads the STAMP, not the current score — deliberately the exact number
// the validation verdict will count (a device re-scored or suppressed after submit does not
// change a pending result's corroborating power). The live arm reads the CURRENT score
// because a buffered copy has stamped nothing yet. The two arms are UNIONed (a subject
// present in both is counted once). This is the scalar mirror of
// DispatchCandidate.TrustedContributorSubjects that the FindNextAssignable /
// FlushReservations reservation arithmetic subtracts from K. floorExpr is the resolved-floor
// SQL (effTrustFloorSQL) for the query's leaf alias. The fixed tp_* internal aliases collide
// with none of the dispatch queries' aliases.
func trustedPresentCountSQL(unitID, floorExpr string) string {
	return `(SELECT COUNT(*) FROM (
		SELECT ` + subjectExprSQL("tp_hv") + ` AS subj
		 FROM work_unit_assignment_history tp_wuah
		 JOIN volunteers tp_hv ON tp_hv.id = tp_wuah.volunteer_id
		 JOIN volunteer_trust tp_vt ON tp_vt.subject = ` + subjectExprSQL("tp_hv") + `
		 WHERE tp_wuah.work_unit_id = ` + unitID + ` AND tp_wuah.outcome IS NULL
		   AND tp_vt.score >= ` + floorExpr + `
		   -- Only a COUNTABLE live holder corroborates (BG-24b): its CURRENT effective
		   -- standing must be 'OK', the live arm of the countability contract. A trusted
		   -- but PROBATION/BENCHED holder's result can never count toward quorum, so it must
		   -- not shrink the still-unfilled trusted reservation either.
		   AND ` + standingExprSQL("tp_hv") + ` = 'OK'
		UNION
		SELECT tp_res.trust_subject AS subj
		 FROM results tp_res
		 WHERE tp_res.work_unit_id = ` + unitID + `
		   AND tp_res.validation_status = 'PENDING'
		   AND tp_res.trust_subject IS NOT NULL
		   AND tp_res.trust_score_at_submit >= ` + floorExpr + `
		   -- Pending arm of the countability contract: the result counts only if it was
		   -- stamped OK at submit (NULL = legacy = OK), exactly what the validation verdict
		   -- will credit.
		   AND (tp_res.standing_at_submit IS NULL OR tp_res.standing_at_submit = 'OK')
	) tp_present)`
}

// trustedContributorSubjectsSQL builds the ARRAY(...) of DISTINCT TRUSTED subjects already
// covering wu.id, for DispatchCandidate.TrustedContributorSubjects. It uses the SAME trusted
// definition as trustedPresentCountSQL — a live-copy holder by its CURRENT volunteer_trust
// score, a PENDING-result author by the STAMPED submission-time score — but emits the
// subjects themselves as a text[] rather than a count. The in-memory hand-out unions this
// refill snapshot with the trusted holds it stages afterwards to size how many of the unit's
// remaining copies stay reserved for trusted subjects (the volunteer-agnostic batch selects
// cannot run the per-requester reservation, so they hand the raw material to the cache).
// Fixed to the wu / l aliases the two batch selects share; floorExpr is effTrustFloorSQL for
// the "l" leaf alias. The tc_* internal aliases collide with none of the batch queries'.
func trustedContributorSubjectsSQL(floorExpr string) string {
	return `ARRAY(
		SELECT DISTINCT subj FROM (
			SELECT ` + subjectExprSQL("tc_hv") + ` AS subj
			 FROM work_unit_assignment_history tc_wuah
			 JOIN volunteers tc_hv ON tc_hv.id = tc_wuah.volunteer_id
			 JOIN volunteer_trust tc_vt ON tc_vt.subject = ` + subjectExprSQL("tc_hv") + `
			 WHERE tc_wuah.work_unit_id = wu.id AND tc_wuah.outcome IS NULL
			   AND tc_vt.score >= ` + floorExpr + `
			   -- Countable live holder only (BG-24b): a PROBATION/BENCHED holder cannot
			   -- corroborate, so it is not a trusted contributor. This standing filter is
			   -- what lets the in-memory trustedPresentLocked take these refill-provided
			   -- subjects as already standing-filtered.
			   AND ` + standingExprSQL("tc_hv") + ` = 'OK'
			UNION
			SELECT tc_res.trust_subject AS subj
			 FROM results tc_res
			 WHERE tc_res.work_unit_id = wu.id
			   AND tc_res.validation_status = 'PENDING'
			   AND tc_res.trust_subject IS NOT NULL
			   AND tc_res.trust_score_at_submit >= ` + floorExpr + `
			   -- Pending arm: counts only an OK-stamped submission (NULL = legacy = OK).
			   AND (tc_res.standing_at_submit IS NULL OR tc_res.standing_at_submit = 'OK')
		) tc_present
	)`
}

// CorrelationLiveCopy is one live copy (history row, outcome IS NULL) on ANOTHER
// work unit sharing a candidate's non-empty correlation_group at refill time.
// Keyed with both WorkUnitID and VolunteerID so a copy close without a result
// (closeCopyLocked) removes that sibling copy from staged candidates in memory,
// allowing that volunteer to take a different unit in the same group.
type CorrelationLiveCopy struct {
	WorkUnitID  types.ID
	VolunteerID types.ID
	HostKey     types.ID
	Subject     string
}

// All dispatch paths use the same definition of a related contribution.
// Keep the expensive lookup out of ordinary, ungrouped assignments.
func correlationArgsSQL(wu string) string {
	return wu + ".id, correlation_owner(" + wu + ".leaf_id), " + wu + ".correlation_campaign, " + wu + ".correlation_group"
}

func correlationGroupGuardSQL(wu, account, subject, host string) string {
	return `(CASE WHEN ` + wu + `.correlation_group IS NULL THEN TRUE ELSE NOT EXISTS (
		SELECT 1 FROM correlation_participants(` + correlationArgsSQL(wu) + `) p
		WHERE p.account_id = ` + account + ` OR p.principal = ` + subject + ` OR p.host_key = ` + host + `
	) END)`
}

// The read predicate alone is insufficient when siblings are reserved in
// independent transactions. Both reservation writes take the same locks and
// recheck committed participants before they can return a copy.
func reserveCorrelationSQL(wu, account, subject, host string) string {
	return `(CASE WHEN ` + wu + `.correlation_group IS NULL THEN TRUE ELSE
		try_reserve_correlation(` + correlationArgsSQL(wu) + `, ` + account + `, ` + subject + `, ` + host + `)
	END)`
}

// ReserveLateContribution runs on the submit transaction after the unit row
// is locked. Expiry or abandonment released the original group reservation.
// Reacquire it through the same gate as a competing sibling assignment, for
// both the current identity and any different subject stamped on the result.
func (r *PgxWorkUnitRepository) ReserveLateContribution(ctx context.Context, unit, account types.ID, host *types.ID, stamped string) (bool, error) {
	var ok bool
	current := subjectExprSQL("v")
	err := r.db.QueryRow(ctx, `
		SELECT `+reserveCorrelationSQL("wu", "$2", current, "COALESCE($3::uuid, $2)")+`
		    AND ($4::text = `+current+` OR `+reserveCorrelationSQL("wu", "$2", "$4", "COALESCE($3::uuid, $2)")+`)
		FROM work_units wu JOIN volunteers v ON v.id = $2
		WHERE wu.id = $1`, unit, account, host, stamped).Scan(&ok)
	return ok, err
}

func correlationDurableSubjectsSQL(wu string) string {
	return `(CASE WHEN ` + wu + `.correlation_group IS NULL THEN ARRAY[]::text[] ELSE ARRAY(
		SELECT DISTINCT principal FROM correlation_participants(` + correlationArgsSQL(wu) + `) WHERE NOT live
	) END)`
}

func correlationDurableHostsSQL(wu string) string {
	return `(CASE WHEN ` + wu + `.correlation_group IS NULL THEN ARRAY[]::text[] ELSE ARRAY(
		SELECT DISTINCT host_key::text FROM correlation_participants(` + correlationArgsSQL(wu) + `) WHERE NOT live
	) END)`
}

func correlationLiveCopiesSQL(wu string) string {
	return `(CASE WHEN ` + wu + `.correlation_group IS NULL THEN ARRAY[]::text[] ELSE ARRAY(
		SELECT unit_id::text || '|' || account_id::text || '|' || host_key::text || '|' || principal
		FROM correlation_participants(` + correlationArgsSQL(wu) + `) WHERE live
	) END)`
}

func parseCorrelationLiveCopies(texts []string) []CorrelationLiveCopy {
	if len(texts) == 0 {
		return nil
	}
	out := make([]CorrelationLiveCopy, 0, len(texts))
	for _, t := range texts {
		wuPart, rest, ok := strings.Cut(t, "|")
		if !ok {
			continue
		}
		volPart, rest, ok := strings.Cut(rest, "|")
		if !ok {
			continue
		}
		hostPart, subj, ok := strings.Cut(rest, "|")
		if !ok || subj == "" {
			continue
		}
		wuID, err := types.ParseID(wuPart)
		if err != nil {
			continue
		}
		volID, err := types.ParseID(volPart)
		if err != nil {
			continue
		}
		hostID, err := types.ParseID(hostPart)
		if err != nil {
			continue
		}
		out = append(out, CorrelationLiveCopy{
			WorkUnitID:  wuID,
			VolunteerID: volID,
			HostKey:     hostID,
			Subject:     subj,
		})
	}
	return out
}

// dispatchOrderBySQL returns the ORDER BY expressions for dispatch selection:
// priority DESC, then FIFO created_at ASC when shuffleParam is empty (backed directly
// by idx_work_units_queue_order), or deterministic SHA-256(seed:leaf_id:id) hex order
// within each priority band when shuffleParam is a SQL parameter placeholder (e.g. "$21").
func dispatchOrderBySQL(wuAlias, shuffleParam string) string {
	if shuffleParam == "" {
		return wuAlias + `.priority DESC, ` + wuAlias + `.created_at ASC`
	}
	return wuAlias + `.priority DESC, encode(sha256(convert_to(` + shuffleParam + `::text || ':' || ` + wuAlias + `.leaf_id::text || ':' || ` + wuAlias + `.id::text, 'UTF8')), 'hex') ASC, ` + wuAlias + `.created_at ASC`
}

// FindNextAssignable finds the highest-priority QUEUED work unit from active projects
// that matches the volunteer's capabilities and has fewer active assignments than
// the project's redundancy_factor. Uses FOR UPDATE SKIP LOCKED to prevent
// concurrent assignment of the same work unit. Returns nil, nil if no work available.
func (r *PgxWorkUnitRepository) FindNextAssignable(ctx context.Context, opts AssignmentOptions) (*WorkUnit, error) {
	args := r.assignableArgs(opts)
	shuffleParam := ""
	if r.dispatchShuffleSeed != "" {
		args = append(args, r.dispatchShuffleSeed)
		shuffleParam = fmt.Sprintf("$%d", len(args))
	}
	row := r.db.QueryRow(ctx, assignableSelectSQLWithOrder(prefixedWorkUnitColumns, "", "1", shuffleParam), args...)

	wu, err := scanWorkUnit(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, apierror.Internal("failed to find assignable work unit", err)
	}
	return wu, nil
}

// assignableSelectSQL is the per-requester dispatch predicate shared by FindNextAssignable and
// its batch form, FindAssignableBatch: every capability, visibility, redundancy, copy-budget,
// trusted-corroborator, distinctness, correlation-group, standing, cooldown, in-flight,
// hardware-class and feasibility rule for ONE requester, written once so the two cannot drift.
func assignableSelectSQL(selectList, extraWhere, limit string) string {
	return assignableSelectSQLWithOrder(selectList, extraWhere, limit, "")
}

// effectiveProgramSQL matches PinExecutionConfigTx. A snapshot taken before
// the first publication wins over every later version. Otherwise the unit's
// version wins over the leaf's current publication and its editable config.
const effectiveProgramSQL = `COALESCE(wu.pinned_execution_config, (
	SELECT av.execution_config FROM leaf_artifact_versions av
	WHERE av.id = COALESCE(wu.pinned_artifact_version_id, l.current_artifact_version_id)
), l.execution_config)`

// Evaluate the effective program once per unit. Keep binaries, environment
// variables and other payload data out of the ready pool.
const programJoinSQL = ` CROSS JOIN LATERAL (SELECT ` + effectiveProgramSQL + ` AS config OFFSET 0) program `

// Only a pinned program is durable. Until the first dispatch the cache
// follows the leaf metadata, including publications made since refill.
const programRequirementsSQL = `CASE WHEN wu.pinned_execution_config IS NULL AND wu.pinned_artifact_version_id IS NULL
	THEN NULL ELSE (SELECT jsonb_build_object(
	'runtime', COALESCE(NULLIF(config->>'runtime', ''), 'NATIVE'),
	'max_memory_mb', config->'max_memory_mb',
	-- Only the supported platform keys, never download URLs.
	'binaries', (SELECT jsonb_object_agg(key, 'available'::text)
	             FROM jsonb_each_text(NULLIF(config->'binaries', 'null'::jsonb))
	             WHERE value <> ''),
	'gpu_required', config->'gpu_required',
	'gpu_type', config->'gpu_type',
	-- Keep only presence, never the files' URLs, names, or checksums.
	'shared_artifacts', CASE WHEN config->'shared_artifacts'->0 IS NOT NULL THEN '[{}]'::jsonb END,
	'rsc_fpops_est', config->'rsc_fpops_est')
	FROM (SELECT ` + effectiveProgramSQL + ` AS config OFFSET 0) program) END`

func assignableSelectSQLWithOrder(selectList, extraWhere, limit, shuffleParam string) string {
	return "SELECT " + selectList + assignableFromSQL() + extraWhere + `
		ORDER BY ` + dispatchOrderBySQL("wu", shuffleParam) + `
		LIMIT ` + limit + `
		FOR UPDATE OF wu SKIP LOCKED`
}

func assignableFromSQL() string {
	return `
		FROM work_units wu
		JOIN leafs l ON wu.leaf_id = l.id
		` + programJoinSQL + `
		-- Requester's account-level trust subject (trust.SubjectForVolunteer's SQL
		-- twin) AND its CURRENT effective account standing (volunteer.EffectiveStanding's
		-- SQL twin, standingExprSQL), both computed ONCE per query. subject: the bound DID
		-- while the binding is live, else the per-keypair "vol:<uuid>" sentinel; the
		-- subject-distinctness exclusions below compare each holder's subject to it, so two
		-- devices bound to one live DID count as ONE principal. effective_standing (BG-24b):
		-- 'BENCHED' while a live bench holds, 'PROBATION' for a stored/expired-bench
		-- probation, else 'OK'; the BENCHED gate below refuses a benched requester. A
		-- missing volunteers row (should not happen for a live requester) degrades to the
		-- sentinel / 'OK' via COALESCE — the same defensive fallback for both.
		CROSS JOIN (
			SELECT COALESCE(
			         (SELECT ` + subjectExprSQL("rv") + ` FROM volunteers rv WHERE rv.id = $9),
			         'vol:' || $9::text) AS subject,
			       COALESCE(
			         (SELECT ` + standingExprSQL("rv") + ` FROM volunteers rv WHERE rv.id = $9),
			         'OK') AS effective_standing
		) req
		WHERE wu.state = 'QUEUED'
		  AND l.state = 'ACTIVE'
		  AND (array_length($1::uuid[], 1) IS NULL OR wu.leaf_id = ANY($1))
		  AND (array_length($2::uuid[], 1) IS NULL OR NOT wu.leaf_id = ANY($2))
		  -- Visibility gate (PB-38): a non-PUBLIC (UNLISTED/PRIVATE) leaf's units are
		  -- served ONLY to a requester that named the leaf explicitly in its leaf filter
		  -- ($1) — the pin-by-id opt-in (attach --leaf / a browser request body naming
		  -- the id). An any-leaf request (empty $1) gets PUBLIC only, matching the
		  -- catalog (GetHeadInfo lists PUBLIC ACTIVE only): a leaf hidden from discovery
		  -- must not dispatch through discovery-driven requests.
		  AND (l.visibility = 'PUBLIC' OR wu.leaf_id = ANY($1))
		  -- Cores and memory are matched against the budget of the leaf's runtime
		  -- (AssignmentOptions.BudgetsFor, TB-85): a NATIVE or WASM leaf (no runtime
		  -- counts as NATIVE, the in-memory default) against the requester's host
		  -- budgets ($19 cores, $20 memory) when it reported them, anything else — and
		  -- every leaf for a requester that did not — against $3 / $4, which the
		  -- client clips to its container engine's VM.
		  AND COALESCE((l.resource_requirements->>'min_cpu_cores')::int, 0) <=
		      CASE WHEN $19::int > 0
		            AND COALESCE(NULLIF(program.config->>'runtime', ''), 'NATIVE') IN ('NATIVE', 'WASM')
		           THEN $19::int ELSE $3::int END
		  -- Memory matches on the container limit (execution_config.max_memory_mb),
		  -- the single source of truth: the volunteer's budget must cover the cap,
		  -- identical to the client's canAccommodateWU admission check. Matching on a
		  -- separate min_memory_mb let the two drift (matched-but-can't-run).
		  AND COALESCE((program.config->>'max_memory_mb')::int, 0) <=
		      CASE WHEN $20::int > 0
		            AND COALESCE(NULLIF(program.config->>'runtime', ''), 'NATIVE') IN ('NATIVE', 'WASM')
		           THEN $20::int ELSE $4::int END
		  AND COALESCE((l.resource_requirements->>'min_disk_mb')::bigint, 0) <= $5
		  AND (program.config->>'runtime') = ANY($8::text[])
		  AND ($22::boolean OR program.config->'shared_artifacts'->0 IS NULL)
		  AND (program.config->>'runtime' <> 'NATIVE'
		       OR ($21::text <> '' AND program.config->'binaries'->>$21::text <> ''))
		  -- Zip the four dimensions by device/runtime offer. The cache
		  -- matches the same tuple in leafMatchesCapabilities.
		  AND (
		    (NOT COALESCE((l.resource_requirements->>'gpu_required')::boolean, false)
		     AND NOT COALESCE((program.config->>'gpu_required')::boolean, false))
		    OR EXISTS (
		      SELECT 1
		      FROM unnest($6::text[], $7::int[], $10::text[], $11::text[])
		           AS gpu(runtime, allowed_mb, vendor, capability)
		      WHERE gpu.runtime = program.config->>'runtime'
		        AND gpu.allowed_mb >= COALESCE((l.resource_requirements->>'min_gpu_vram_mb')::int, 0)
		        AND (UPPER(BTRIM(COALESCE(program.config->>'gpu_type', ''))) IN ('', 'ANY', gpu.vendor)
		             OR (UPPER(BTRIM(program.config->>'gpu_type')) = 'METAL' AND gpu.vendor = 'APPLE'))
		        AND COALESCE(l.resource_requirements->>'gpu_compute_capability','') IN ('',gpu.capability)
		    )
		  )
		  -- Per-copy redundancy (migration 00006): a unit is dispatchable while the
		  -- copies already COUNTABLY covering its redundancy need are below the leaf's
		  -- effective redundancy. Coverage = COUNTABLE live copies (RESERVED/RUNNING history
		  -- rows, outcome IS NULL, held by an 'OK'-standing account) + COUNTABLE PENDING
		  -- results (a finished copy that closed its history row and holds its slot via the
		  -- result, stamped OK at submit). Each live copy and each result is a DISTINCT
		  -- volunteer (uq_wuah_live_copy_per_volunteer + uq_results_work_unit_volunteer), so
		  -- up to N copies of one unit are dispatched IN PARALLEL to N different volunteers.
		  -- The two terms never overlap (a completed copy is closed, no longer outcome IS
		  -- NULL). Account standing (BG-24b): a copy/result held or submitted by a
		  -- PROBATION/BENCHED account does NOT count here (countableCoverageSQL), so full
		  -- replication is FORCED around neutralized results; with an all-OK population this
		  -- reduces byte-for-byte to the raw live+pending count.
		  AND ` + countableCoverageSQL("wu.id") + ` < ` + effTargetWuL + `
		  -- Copy budget not exhausted (capsNotExhaustedSQL — TB-35): the browser
		  -- immediate-assign twin of the refill/landing gates — a unit whose budget is
		  -- spent can never mint another copy row, so it is not assignable.
		  AND ` + capsNotExhaustedWuL + `
		  -- Trusted-corroborator reservation (trust gate): when this unit's leaf resolves a
		  -- trusted-corroborator requirement K > 0 (effTrustKSQL, the SQL twin of
		  -- transition.TrustPolicy.ResolveTrust), the unit keeps its last slots RESERVED for
		  -- TRUSTED subjects, so an untrusted requester cannot burn a slot a trusted
		  -- corroborator still needs to reach K. Applied per requester: admit iff ANY of
		  --   * K = 0 — the gate is off for this leaf (gate disabled, or no override + a 0
		  --     default); the OR collapses to TRUE and this reduces EXACTLY to the redundancy
		  --     headroom check above (provably inert when the gate is off), OR
		  --   * the requester is itself TRUSTED — its subject has a volunteer_trust score at or
		  --     above the resolved floor; a trusted requester is NEVER blocked by the
		  --     reservation, OR
		  --   * headroom remains even after reserving the still-unfilled trusted slots: the
		  --     copies already covering redundancy (live copies + PENDING results), plus this
		  --     one, plus GREATEST(0, K - trusted_present), do not exceed the effective target.
		  -- trusted_present is the DISTINCT trusted subjects already covering the unit — live
		  -- holders by their CURRENT score, PENDING authors by the SUBMIT-TIME stamp (exactly
		  -- what the validation verdict counts). Two deliberate simplifications, documented
		  -- here and shared by the FlushReservations twin: (1) dispatch ignores STALE/frozen
		  -- quorum-power suppression — it reads the subject-level score only; suppression is a
		  -- submission-time stamping rule, and a suppressed device taking a reserved slot costs
		  -- at most a wasted slot while validation stays authoritative; (2) the counts are a
		  -- per-statement snapshot (same race class as the redundancy headroom check — the
		  -- in-memory layer budgets slots sequentially under its lock).
		  AND (
		    ` + effTrustKSQL("wu", "l", "$16", "$17") + ` = 0
		    OR EXISTS (
		      SELECT 1 FROM volunteer_trust rvt
		      WHERE rvt.subject = req.subject
		        AND rvt.score >= ` + effTrustFloorSQL("l", "$18") + `
		    )
		    OR (
		      (
		        ` + countableCoverageSQL("wu.id") + `
		        + 1
		        + GREATEST(0, ` + effTrustKSQL("wu", "l", "$16", "$17") + `
		                      - ` + trustedPresentCountSQL("wu.id", effTrustFloorSQL("l", "$18")) + `)
		      ) <= ` + effTargetWuL + `
		    )
		  )
		  -- Subject-distinct self-copy exclusion: never hand this requester a unit a
		  -- LIVE copy of which is already held by ANY volunteer sharing the requester's
		  -- trust subject — its own device, or a SIBLING device bound to the same live
		  -- DID (one principal). A second same-subject copy could only ever produce a
		  -- result that validation counts as the SAME subject, so it buys no extra
		  -- corroboration — pure wasted compute. Lifted from volunteer_id = $9 to subject
		  -- equality; a history row with NULL volunteer_id has no subject and can never
		  -- match (the inner join drops it), exactly as before the lift.
		  AND NOT EXISTS (
		    SELECT 1 FROM work_unit_assignment_history wuah2
		    JOIN volunteers hv2 ON hv2.id = wuah2.volunteer_id
		    WHERE wuah2.work_unit_id = wu.id
		      AND wuah2.outcome IS NULL
		      AND ` + subjectExprSQL("hv2") + ` = req.subject
		  )
		  -- Subject-distinct already-contributed exclusion: never hand this requester a
		  -- unit for which a volunteer sharing its trust subject already authored a
		  -- PENDING result, so each of the N redundant results comes from a DISTINCT
		  -- principal (two devices of one live DID count as one). Lifted from
		  -- volunteer_id = $9 to subject equality for the same reason as the clause above.
		  AND NOT EXISTS (
		    SELECT 1 FROM results res3
		    JOIN volunteers hv3 ON hv3.id = res3.volunteer_id
		    WHERE res3.work_unit_id = wu.id
		      AND res3.validation_status = 'PENDING'
		      AND ` + subjectExprSQL("hv3") + ` = req.subject
		  )
		  -- Cross-unit correlation_group separation (TI-36 widened): exclude any volunteer
		  -- subject OR effective host holding an active or completed copy (or pending/agreed
		  -- result) on another unit in the same non-empty correlation_group.
		  AND ` + correlationGroupGuardSQL("wu", "$9", "req.subject", "COALESCE($14::uuid, $9)") + `
		  -- BENCHED requester (account standing, BG-24b): an account the head has BENCHED
		  -- gets NO dispatch at all until its bench lapses — the per-ACCOUNT standing twin of
		  -- the per-unit post-failure cooldown just below, enforced beside it because both
		  -- answer "may this requester take work right now". Reads the requester's CURRENT
		  -- effective standing resolved once in req (standingExprSQL): only a live bench
		  -- refuses — an expired bench resolves to PROBATION, and a PROBATION account is still
		  -- dispatched (its results simply never corroborate; the countable-coverage and
		  -- reservation arithmetic above neutralize them). With every account OK this is inert.
		  AND req.effective_standing <> 'BENCHED'
		  -- Prefer-distinct on requeue (property 6): a volunteer whose recent copy of
		  -- this unit TIMED OUT or was abandoned is benched (cooldownGuardSQL,
		  -- incl. the PB-9 pool-exhausted fallback) so a fresh volunteer gets first
		  -- refusal without a small pool ever stranding the work. Keyed on volunteer_id
		  -- ($9), NOT the trust subject, BY DESIGN — see cooldownGuardSQL.
		  AND ` + cooldownGuardSQL("wu.id", "$9", "wu") + `
		  -- Per-MACHINE inflight cap (TODO #19): this HOST's live copies across all units.
		  -- Keyed on COALESCE(host_id, volunteer_id) = the requester's effective host id
		  -- ($14, the account id when no host was reported) so a user's rig and laptop have
		  -- independent budgets. This is DELIBERATELY separate from the subject-distinctness
		  -- predicates above (now keyed on the requester's trust SUBJECT) and the
		  -- per-account cooldown (keyed on volunteer_id $9): three different keys BY DESIGN
		  -- — distinctness is per-principal, the cooldown is per-account, the in-flight cap
		  -- is per-machine.
		  AND (
		    $12::int <= 0
		    OR (SELECT COUNT(*) FROM work_unit_assignment_history wuah5
		        WHERE COALESCE(wuah5.host_id, wuah5.volunteer_id) = COALESCE($14::uuid, $9)
		          AND wuah5.outcome IS NULL) < $12
		  )
		  -- Homogeneous Redundancy: a unit already pinned to a hardware class only goes to
		  -- volunteers of that SAME class — including a requester that reports NO class
		  -- (an unknown-class machine is not the pinned class, and its results would not
		  -- be bit-comparable with the pinned cohort's). Unpinned units (hr_class IS NULL
		  -- or '', incl. all non-HR leafs) are unconstrained. This clause must mirror
		  -- eligibleLocked's rejectHRClassMismatch (dispatch_cache.go) exactly; the
		  -- dispatch-predicate parity suite (internal/dispatchparity) pins the agreement.
		  AND (wu.hr_class IS NULL OR wu.hr_class = '' OR wu.hr_class = $13)
		  -- Feasibility-at-dispatch: exclude a unit this host's measured benchmark ($15,
		  -- FP-ops/sec) says it cannot finish before its deadline. Skipped (no exclusion)
		  -- when any input is unknown -- benchmark, leaf rsc_fpops_est, or deadline <= 0 --
		  -- so an un-benchmarked host or un-estimated leaf is never refused on a guess.
		  -- Mirrors workunit.FeasibleByDeadline and the FlushReservations/ReserveCopy gates.
		  AND (
		    $15::float8 <= 0
		    OR COALESCE((program.config->>'rsc_fpops_est')::float8, 0) <= 0
		    OR wu.deadline_seconds <= 0
		    OR (COALESCE((program.config->>'rsc_fpops_est')::float8, 0)
		        / NULLIF($15::float8, 0)) <= wu.deadline_seconds
		  )
		  `
}

// LiveCopySharedArtifacts reads just the files from the program selected by
// dispatch. A start can follow a new publication or a change of client.
// Only a holder can learn whether the program needs files.
func (r *PgxWorkUnitRepository) LiveCopySharedArtifacts(ctx context.Context, unitID, volunteerID types.ID) ([]leaf.SharedArtifact, bool, error) {
	var files []leaf.SharedArtifact
	err := r.db.QueryRow(ctx, `
		SELECT (`+effectiveProgramSQL+`)->'shared_artifacts'
		FROM work_units wu
		JOIN leafs l ON l.id = wu.leaf_id
		JOIN work_unit_assignment_history h ON h.work_unit_id = wu.id
		WHERE wu.id = $1 AND h.volunteer_id = $2 AND h.outcome IS NULL`,
		unitID, volunteerID).Scan(&files)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	return files, err == nil, err
}

// NeedsSharedArtifactUpdate checks an empty reply without locking or claiming
// any work. Older clients stop polling the whole head on an update error,
// even when they asked for just one leaf. Keep them polling while any public
// leaf has ordinary work they could take. Never diagnose a hidden leaf.
func (r *PgxWorkUnitRepository) NeedsSharedArtifactUpdate(ctx context.Context, opts AssignmentOptions) (bool, error) {
	if opts.SupportsSharedArtifacts {
		return false, nil
	}
	probe := opts
	probe.SupportsSharedArtifacts = true
	var needsFiles bool
	err := r.db.QueryRow(ctx, `SELECT NOT EXISTS (
		    SELECT 1 FROM unnest($1::uuid[]) AS requested(id)
		    WHERE NOT EXISTS (SELECT 1 FROM leafs WHERE id=requested.id AND visibility='PUBLIC')
		) AND EXISTS (SELECT 1 `+assignableFromSQL()+`
		    AND l.visibility = 'PUBLIC' AND program.config->'shared_artifacts'->0 IS NOT NULL)`,
		r.assignableArgs(probe)...).Scan(&needsFiles)
	if err != nil || !needsFiles {
		return false, err
	}
	opts.LeafIDs = nil
	var ordinary bool
	err = r.db.QueryRow(ctx, "SELECT EXISTS (SELECT 1 "+assignableFromSQL()+")", r.assignableArgs(opts)...).Scan(&ordinary)
	return !ordinary, err
}

// assignableArgs returns the $1-$22 parameters of assignableSelectSQL for one request.
func (r *PgxWorkUnitRepository) assignableArgs(opts AssignmentOptions) []any {
	var runtimes, vendors, capabilities []string
	var budgets []int
	for _, card := range opts.GPUOffers {
		runtimes = append(runtimes, card.Runtime)
		budgets = append(budgets, card.AllowedVRAMMB)
		vendors = append(vendors, card.Vendor)
		capabilities = append(capabilities, card.ComputeCapability)
	}
	return []any{
		opts.LeafIDs,
		opts.BlockedLeafIDs,
		opts.MaxCPUCores,
		opts.MaxMemoryMB,
		opts.MaxDiskMB,
		runtimes,
		budgets,
		opts.AvailableRuntimes,
		opts.VolunteerID,
		vendors,
		capabilities,
		opts.MaxInflightPerVolunteer,
		opts.HRClass,
		opts.HostID,
		opts.BenchmarkFPOPS,
		// $16-$18: the head trust-gate policy (TrustDispatchPolicy) feeding the resolved
		// (K, floor) of the reservation clause. The zero policy resolves K = 0, so the
		// reservation clause is inert — behavior is byte-for-byte unchanged with the gate off.
		r.trustDispatch.GateEnabled,
		r.trustDispatch.DefaultMinCorroborators,
		r.trustDispatch.DefaultFloor,
		// $19-$20: the requester's host budgets for NATIVE/WASM leaves (TB-85).
		opts.HostMaxCPUCores,
		opts.HostMaxMemoryMB,
		opts.NativePlatform,
		opts.SupportsSharedArtifacts,
	}
}

// FindAssignableBatch is the batch form of FindNextAssignable, for the dispatch cache's
// per-requester fallback: up to limit QUEUED units this ONE requester may be given, chosen by
// exactly the predicate FindNextAssignable applies (assignableSelectSQL) and in the same
// order. It reserves nothing: the caller lands the copies through FlushReservations, the
// landing write every cache hand-out goes through, so the SQL landing gates stay
// authoritative.
//
// Two terms are added for a batch:
//   - The in-flight cap bounds the whole batch, not each row. The LIMIT is the smaller of
//     limit and the machine's remaining room (opts.MaxInflightPerVolunteer less its live
//     copies), so a batch cannot take a machine past its cap the way N rows, each tested
//     against the same pre-statement count, could.
//   - excludeIDs (the cache's staged and in-memory-held units) are skipped: a held unit's
//     copy may not have landed yet, so the per-row rules cannot see it.
//
// With a head id (scale-out), the select also skips every unit another replica holds a live
// dispatch claim on, and stamps this head's claim on the units it returns (the
// ClaimDispatchableBatch rule), so two replicas can never both hand one unit out.
// FindNextAssignable itself stays claim-blind: the browser dispatch path uses it and is
// arbitrated by the landing gates.
func (r *PgxWorkUnitRepository) FindAssignableBatch(ctx context.Context, opts AssignmentOptions, limit int, excludeIDs []types.ID, headID types.ID, claimLease time.Duration) ([]*WorkUnit, error) {
	if limit <= 0 {
		return nil, nil
	}
	// $23 is the batch limit, $24 the ids to skip.
	args := append(r.assignableArgs(opts), limit, excludeIDs)
	extraWhere := `AND (array_length($24::uuid[], 1) IS NULL OR NOT (wu.id = ANY($24::uuid[])))`
	limitSQL := `LEAST($23::int, CASE WHEN $12::int <= 0 THEN $23::int ELSE GREATEST(0, $12::int - (
			SELECT COUNT(*) FROM work_unit_assignment_history cap_h
			WHERE COALESCE(cap_h.host_id, cap_h.volunteer_id) = COALESCE($14::uuid, $9)
			  AND cap_h.outcome IS NULL))::int END)`
	if headID == (types.ID{}) {
		shuffleParam := ""
		if r.dispatchShuffleSeed != "" {
			args = append(args, r.dispatchShuffleSeed)
			shuffleParam = fmt.Sprintf("$%d", len(args))
		}
		query := assignableSelectSQLWithOrder(prefixedWorkUnitColumns, extraWhere, limitSQL, shuffleParam)
		rows, err := r.db.Query(ctx, query, args...)
		if err != nil {
			return nil, apierror.Internal("failed to find assignable batch", err)
		}
		defer rows.Close()

		var out []*WorkUnit
		for rows.Next() {
			wu, err := scanWorkUnit(rows)
			if err != nil {
				return nil, apierror.Internal("failed to scan assignable work unit", err)
			}
			out = append(out, wu)
		}
		if err := rows.Err(); err != nil {
			return nil, apierror.Internal("failed to iterate assignable work units", err)
		}
		return out, nil
	}

	leaseSecs := claimLease.Seconds()
	if leaseSecs <= 0 {
		leaseSecs = float64(defaultClaimLeaseSeconds)
	}
	// $25 is this head, $26 the claim lease in seconds.
	args = append(args, headID, leaseSecs)
	shuffleParam := ""
	if r.dispatchShuffleSeed != "" {
		args = append(args, r.dispatchShuffleSeed)
		shuffleParam = fmt.Sprintf("$%d", len(args))
	}
	extraWhere += `
		  -- CLAIM EXCLUDE: another replica's LIVE claim hides the unit; a NULL claim, an
		  -- expired claim, or THIS head's own claim is claimable.
		  AND (wu.dispatch_claimed_by IS NULL
		       OR wu.dispatch_claim_expires_at < NOW()
		       OR wu.dispatch_claimed_by = $25)`
	query := `
		WITH picked AS (` + assignableSelectSQLWithOrder("wu.id", extraWhere, limitSQL, shuffleParam) + `
		), claimed AS (
			UPDATE work_units wu SET
				dispatch_claimed_by = $25,
				dispatch_claim_expires_at = NOW() + make_interval(secs => $26)
			FROM picked
			WHERE wu.id = picked.id
			RETURNING ` + prefixedWorkUnitColumns + `
		)
		SELECT * FROM claimed ORDER BY ` + dispatchOrderBySQL("claimed", shuffleParam)
	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, apierror.Internal("failed to find assignable batch", err)
	}
	defer rows.Close()

	var out []*WorkUnit
	for rows.Next() {
		wu, err := scanWorkUnit(rows)
		if err != nil {
			return nil, apierror.Internal("failed to scan assignable work unit", err)
		}
		out = append(out, wu)
	}
	if err := rows.Err(); err != nil {
		return nil, apierror.Internal("failed to iterate assignable work units", err)
	}
	return out, nil
}

// DispatchCandidate is one stageable QUEUED unit returned by
// FindDispatchableBatch, carrying everything the in-memory dispatch cache needs
// to hand it out and build the proto assignment without any further DB read.
type DispatchCandidate struct {
	WorkUnit *WorkUnit
	// LeafID is wu.LeafID, duplicated for the cache's per-leaf metadata lookup.
	LeafID types.ID
	// RedundancyFactor is the leaf's effective redundancy (validation_config), the
	// cap the cache enforces on in-memory hand-outs of this unit.
	RedundancyFactor int
	// ActiveAssignments is the unit's CURRENT active-history-row count (outcome IS
	// NULL) at refill time. The cache seeds its per-unit redundancy headroom from
	// this authoritative DB count so a unit already partially dispatched (e.g. a
	// redundancy>1 unit with one running holder) is staged with the correct
	// remaining headroom.
	ActiveAssignments int
	// ProbationCoverage is the NON-COUNTABLE portion of ActiveAssignments at refill
	// time (account standing, BG-24b): the unit's live copies held by a non-OK account
	// plus its PENDING results stamped non-OK (nonCountableCoverageSQL). The cache
	// subtracts it from the raw ActiveAssignments seed so its in-memory redundancy
	// headroom counts only COUNTABLE coverage — the same number countableCoverageSQL
	// enforces in the SQL headroom — forcing full replication around neutralized
	// copies/results. 0 for an all-OK population, so the cache arithmetic is unchanged.
	ProbationCoverage int
	// ProgramRequirements holds pinned matching fields, nil before dispatch.
	// Runtime is its runtime, including for copies pinned to an older version.
	ProgramRequirements *leaf.ExecutionConfig
	Runtime             string
	// LiveContributors and PendingContributorSubjects together are the trust
	// SUBJECTS (a live-bound DID, else the per-keypair "vol:<uuid>" sentinel —
	// trust.SubjectForVolunteer's SQL twin) that ALREADY count toward this unit's
	// redundancy at refill time. Each of the unit's redundant results must come from
	// a DISTINCT principal — two devices bound to one DID are ONE — so the hand-out
	// path excludes any requester whose subject is in either: the in-memory mirror
	// of the subject-level distinctness FindNextAssignable enforces in SQL but
	// FindDispatchableBatch (volunteer-agnostic) cannot.
	//
	// The two are kept apart because they end differently. A PENDING result's
	// coverage stands while the unit is staged. A live copy's coverage ends when the
	// copy is closed without a result (timed out, abandoned, given back): the SQL
	// landing then admits its holder again once the post-failure cooldown allows,
	// so the cache must stop counting that holder too, and it can only do so for a
	// copy it can name by holder.
	//
	// LiveContributors is one entry per live copy (history row, outcome IS NULL:
	// reserved or running) whose holder row exists, carrying the holder's account,
	// its subject, and whether the copy counts toward coverage (the holder's
	// current account standing is OK — the per-row split of ProbationCoverage's
	// live arm).
	LiveContributors []LiveContributor
	// PendingContributorSubjects is the distinct subjects that authored a PENDING
	// result on this unit at refill time.
	PendingContributorSubjects []string
	// Benched is the set of volunteers whose recent copy of this unit TIMED OUT or
	// was ABANDONED mid-run within roughly one deadline window, each with the time
	// of its latest benching outcome. They are benched (given last refusal) so a
	// fresh volunteer gets first crack on a requeue; the cache derives each entry's
	// bench window and pool-exhausted fallback moment from OutcomeAt (PB-9), so the
	// in-memory bench mirrors — never out-lives — the SQL cooldown and a small
	// volunteer pool never strands the work.
	Benched []BenchedVolunteer
	// TrustedContributorSubjects is the subset of the live and pending contributor
	// subjects that counts TRUSTED for the trusted-corroborator reservation at refill
	// time: a live-copy
	// holder whose subject's CURRENT volunteer_trust score meets the resolved
	// floor, or a PENDING-result author whose STAMPED submission-time score
	// (results.trust_score_at_submit — exactly what the validation verdict will
	// count) meets it. The in-memory hand-out path unions this refill snapshot
	// with the trusted holds it stages afterwards to compute how many of the
	// unit's remaining copies stay reserved for trusted subjects.
	TrustedContributorSubjects []string
	// EffectiveTrustK is the resolved trusted-corroborator requirement for this
	// unit's leaf — the SQL twin of transition.TrustPolicy.ResolveTrust: 0 when
	// the head trust gate is disabled (reservation inert), else the leaf override
	// (validation_config.min_trusted_corroborators) or the head default, clamped
	// to the effective min quorum.
	EffectiveTrustK int
	// EffectiveTrustFloor is the resolved trust floor for this unit's leaf: the
	// leaf override (validation_config.trust_floor) when > 0, else the head
	// default. Resolved regardless of the gate switch, mirroring ResolveTrust.
	EffectiveTrustFloor int
	// CorrelationDurableSubjects / CorrelationDurableHosts / CorrelationLiveCopies
	// snapshot sibling-unit exclusions at refill time when WorkUnit.CorrelationGroup
	// is non-empty: subjects and effective host keys with COMPLETED copies or
	// PENDING/AGREED results on other units in the same correlation_group, plus
	// live copies (outcome IS NULL) on other units in the same correlation_group.
	CorrelationDurableSubjects []string
	CorrelationDurableHosts    []types.ID
	CorrelationLiveCopies      []CorrelationLiveCopy
}

// FindDispatchableBatch bulk-selects up to `limit` QUEUED, dispatch-eligible work
// units for the in-memory dispatch cache to refill from. It is the LIMIT-N,
// volunteer-AGNOSTIC counterpart of FindNextAssignable: the global no-double-hand
// and redundancy/reservation guards are kept in SQL, but the per-requester
// predicates (capability fit, blocked-leaf, self-exclusion, the per-volunteer
// inflight cap) are dropped — those are re-checked in memory at hand-out against
// each requester.
//
// Differences from FindNextAssignable, all deliberate:
//   - LIMIT $1 (the refill batch), not LIMIT 1.
//   - No specific requester: the redundancy term counts active history rows + any
//     live NORMAL reservation (held by anyone); the reservation guard hides any
//     live-reserved NORMAL unit. A redundancy>1 unit with one live reservation but
//     unmet redundancy is still staged (its remaining headroom is carried out in
//     DispatchCandidate.ActiveAssignments + the cache's reservation accounting).
//   - excludeIDs (the cache's in-memory-reserved id set) are excluded via
//     NOT wu.id = ANY($2): a DB-level backstop so two refill ticks cannot re-stage
//     a unit the cache already handed out but has not yet flushed.
//   - WASM-runtime leafs are INCLUDED (PB-11). They used to be excluded ("dispatched
//     by the immediate-assign browser path, not the cache"), which made the CLI's
//     fully-working wazero/WASI runtime unreachable: gRPC serves only from the cache,
//     so a WASM leaf's units sat QUEUED for CLI volunteers forever while the CLI
//     advertised WASM and counted its leafs eligible. The browser immediate-assign
//     path still dispatches WASM independently (it reads via FindNextAssignable,
//     which ignores dispatch claims); the two dispatchers are arbitrated by the SQL
//     landing gates exactly like two head replicas' caches — per-volunteer
//     distinctness / cooldown / the live-copy unique are authoritative at landing.
//     The residual browser-tx-vs-cache-flush headroom race over-dispatches at most
//     +(R-1) extra copies per unit, R being the leaf's effective redundancy — NOT
//     the +1 originally documented (PB-37 doc correction, from the Batch-B closeout
//     refuters): the cache freezes a staged candidate's DB active-count at refill
//     and never refreshes it for browser landings, and FlushReservations enforces
//     headroom against a per-statement snapshot blind to its own batch, so each of
//     the unit's remaining R-1 cache slots can individually over-land against a
//     browser copy it cannot see. Still a wasted-compute corner, never a wrong
//     validation: validate-at-quorum supersedes the extras and terminal-state
//     transitions are idempotent.
//   - FOR UPDATE OF wu SKIP LOCKED is KEPT (short-lived for a bulk read), the proven
//     no-double-hand primitive; the refill writes nothing, so the lock is released
//     at the end of this SELECT's transaction.
func (r *PgxWorkUnitRepository) FindDispatchableBatch(ctx context.Context, limit int, excludeIDs []types.ID, leafIDs []types.ID) ([]DispatchCandidate, error) {
	if limit <= 0 {
		return nil, nil
	}
	args := []any{
		limit, excludeIDs, leafIDs,
		// $4-$6: the head trust-gate policy (TrustDispatchPolicy) feeding the resolved
		// (K, floor) of the per-row reservation fields.
		r.trustDispatch.GateEnabled,
		r.trustDispatch.DefaultMinCorroborators,
		r.trustDispatch.DefaultFloor,
	}
	shuffleParam := ""
	if r.dispatchShuffleSeed != "" {
		args = append(args, r.dispatchShuffleSeed)
		shuffleParam = fmt.Sprintf("$%d", len(args))
	}
	rows, err := r.db.Query(ctx, `
		SELECT `+prefixedWorkUnitColumns+`,
			`+effTargetWuL+` AS effective_redundancy,
			(
				(SELECT COUNT(*) FROM work_unit_assignment_history wuah
				 WHERE wuah.work_unit_id = wu.id AND wuah.outcome IS NULL)
				+ (SELECT COUNT(*) FROM results res2
				   WHERE res2.work_unit_id = wu.id AND res2.validation_status = 'PENDING')
			) AS active_assignments,
			`+nonCountableCoverageSQL("wu.id")+` AS probation_coverage,
			COALESCE(l.execution_config->>'runtime', 'NATIVE') AS runtime,
			`+programRequirementsSQL+` AS program_requirements,
			`+liveContributorsSQL("wu")+` AS live_contributors,
			`+pendingContributorSubjectsSQL("wu")+` AS pending_contributor_subjects,
			`+benchedSnapshotSQL("wu")+` AS benched_ids,
			`+trustedContributorSubjectsSQL(effTrustFloorSQL("l", "$6"))+` AS trusted_contributor_subjects,
			`+effTrustKSQL("wu", "l", "$4", "$5")+` AS effective_trust_k,
			`+effTrustFloorSQL("l", "$6")+` AS effective_trust_floor,
			`+correlationDurableSubjectsSQL("wu")+` AS corr_durable_subjects,
			`+correlationDurableHostsSQL("wu")+` AS corr_durable_hosts,
			`+correlationLiveCopiesSQL("wu")+` AS corr_live_copies
		FROM work_units wu
		JOIN leafs l ON wu.leaf_id = l.id
		WHERE wu.state = 'QUEUED'
		  AND l.state = 'ACTIVE'
		  AND (array_length($2::uuid[], 1) IS NULL OR NOT (wu.id = ANY($2::uuid[])))
		  AND (array_length($3::uuid[], 1) IS NULL OR wu.leaf_id = ANY($3::uuid[]))
		  AND (l.visibility = 'PUBLIC' OR wu.leaf_id = ANY($3::uuid[]))
		  AND `+countableCoverageSQL("wu.id")+` < `+effTargetWuL+`
		  AND `+capsNotExhaustedWuL+`
		ORDER BY `+dispatchOrderBySQL("wu", shuffleParam)+`
		LIMIT $1
		FOR UPDATE OF wu SKIP LOCKED`,
		args...,
	)
	if err != nil {
		return nil, apierror.Internal("failed to find dispatchable batch", err)
	}
	defer rows.Close()

	var out []DispatchCandidate
	for rows.Next() {
		var wu WorkUnit
		var redundancy, active, probationCoverage int
		var runtime string
		var program *leaf.ExecutionConfig
		var liveTexts, pendingTexts, benchedTexts, trustedContribTexts []string
		var corrSubjTexts, corrHostTexts, corrLiveTexts []string
		var trustK, trustFloor int
		if err := scanDispatchWorkUnit(rows, &wu, &redundancy, &active, &probationCoverage, &runtime, &program, &liveTexts, &pendingTexts, &benchedTexts, &trustedContribTexts, &trustK, &trustFloor, &corrSubjTexts, &corrHostTexts, &corrLiveTexts); err != nil {
			return nil, apierror.Internal("failed to scan dispatchable work unit", err)
		}
		if program != nil {
			runtime = program.Runtime
		}
		cand := wu
		out = append(out, DispatchCandidate{
			WorkUnit:                   &cand,
			LeafID:                     wu.LeafID,
			RedundancyFactor:           redundancy,
			ActiveAssignments:          active,
			ProbationCoverage:          probationCoverage,
			Runtime:                    runtime,
			ProgramRequirements:        program,
			LiveContributors:           parseLiveContributorTexts(liveTexts),
			PendingContributorSubjects: pendingTexts,
			Benched:                    parseBenchTexts(benchedTexts),
			TrustedContributorSubjects: trustedContribTexts,
			EffectiveTrustK:            trustK,
			EffectiveTrustFloor:        trustFloor,
			CorrelationDurableSubjects: corrSubjTexts,
			CorrelationDurableHosts:    parseIDTexts(corrHostTexts),
			CorrelationLiveCopies:      parseCorrelationLiveCopies(corrLiveTexts),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, apierror.Internal("failed to iterate dispatchable work units", err)
	}
	return out, nil
}

// parseIDTexts converts a slice of uuid text values (as scanned from a Postgres
// text[] column) into types.ID, skipping any that fail to parse. Defensive: a
// malformed id is dropped rather than failing the whole refill.
func parseIDTexts(texts []string) []types.ID {
	if len(texts) == 0 {
		return nil
	}
	ids := make([]types.ID, 0, len(texts))
	for _, t := range texts {
		if id, err := types.ParseID(t); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// ClaimDispatchableBatch is the horizontal-scale-out (Layer 3) claim-on-refill
// counterpart of FindDispatchableBatch: it selects the same LIMIT-N batch of
// QUEUED, dispatch-eligible units but ATOMICALLY stamps a per-head dispatch claim
// on each one (dispatch_claimed_by = headID, dispatch_claim_expires_at = NOW() +
// lease) in a single UPDATE...RETURNING. The unit stays state='QUEUED' — the claim
// is a SECOND, head-owned lease distinct from the volunteer reservation (00002) —
// but it is now DB-owned by headID, so every OTHER replica's refill excludes it
// (its claim is live and owned by another head) and cannot stage the same unit. A
// unit staged in this head's in-memory ready pool is therefore invisible to every
// other replica, closing the cross-replica double-hand.
//
// The claim cost is amortized at bulk-refill (one UPDATE per LIMIT-N refill), so
// the per-request HandOut hot path stays 100% in memory — the Layer-2 win is
// preserved. A held unit's claim is renewed off the hot path by the async
// reservation flush (FlushReservations bumps dispatch_claim_expires_at). A crashed
// replica's claims simply expire and become re-claimable by any survivor.
//
// The claim WHERE-term added to the FindDispatchableBatch predicate set:
//   - dispatch_claimed_by IS NULL  → never claimed: claimable.
//   - dispatch_claim_expires_at < NOW()  → claim expired (e.g. a crashed owner that
//     stopped renewing): re-claimable.
//   - dispatch_claimed_by = headID  → this head's OWN claim (re-stage / renew on a
//     subsequent refill tick): re-claimable.
//   - otherwise (another head's LIVE claim): excluded.
//
// FOR UPDATE OF wu SKIP LOCKED is kept on the inner select (the proven
// no-double-hand primitive); the outer UPDATE makes the claim atomic with that
// select so two replicas cannot both stamp the same row.
func (r *PgxWorkUnitRepository) ClaimDispatchableBatch(ctx context.Context, headID types.ID, lease time.Duration, limit int, excludeIDs []types.ID, leafIDs []types.ID) ([]DispatchCandidate, error) {
	if limit <= 0 {
		return nil, nil
	}
	leaseSecs := lease.Seconds()
	if leaseSecs <= 0 {
		leaseSecs = float64(defaultClaimLeaseSeconds)
	}
	args := []any{
		limit, excludeIDs, leafIDs, headID, leaseSecs,
		// $6-$8: the head trust-gate policy (TrustDispatchPolicy).
		r.trustDispatch.GateEnabled,
		r.trustDispatch.DefaultMinCorroborators,
		r.trustDispatch.DefaultFloor,
	}
	shuffleParam := ""
	if r.dispatchShuffleSeed != "" {
		args = append(args, r.dispatchShuffleSeed)
		shuffleParam = fmt.Sprintf("$%d", len(args))
	}
	rows, err := r.db.Query(ctx, `
		UPDATE work_units AS wu SET
			dispatch_claimed_by = $4,
			dispatch_claim_expires_at = NOW() + make_interval(secs => $5)
		FROM leafs l
		WHERE wu.id IN (
			SELECT wu2.id
			FROM work_units wu2
			JOIN leafs l2 ON wu2.leaf_id = l2.id
			WHERE wu2.state = 'QUEUED'
			  AND l2.state = 'ACTIVE'
			  AND (array_length($2::uuid[], 1) IS NULL OR NOT (wu2.id = ANY($2::uuid[])))
			  AND (array_length($3::uuid[], 1) IS NULL OR wu2.leaf_id = ANY($3::uuid[]))
			  AND (l2.visibility = 'PUBLIC' OR wu2.leaf_id = ANY($3::uuid[]))
			  AND (wu2.dispatch_claimed_by IS NULL
			       OR wu2.dispatch_claim_expires_at < NOW()
			       OR wu2.dispatch_claimed_by = $4)
			  AND `+countableCoverageSQL("wu2.id")+` < `+effTargetSQL("wu2", "l2")+`
			  AND `+capsNotExhaustedSQL("wu2", "l2")+`
			ORDER BY `+dispatchOrderBySQL("wu2", shuffleParam)+`
			LIMIT $1
			FOR UPDATE OF wu2 SKIP LOCKED
		)
		  AND l.id = wu.leaf_id
		RETURNING `+prefixedWorkUnitColumns+`,
			`+effTargetWuL+` AS effective_redundancy,
			(
				(SELECT COUNT(*) FROM work_unit_assignment_history wuah
				 WHERE wuah.work_unit_id = wu.id AND wuah.outcome IS NULL)
				+ (SELECT COUNT(*) FROM results res2
				   WHERE res2.work_unit_id = wu.id AND res2.validation_status = 'PENDING')
			) AS active_assignments,
			`+nonCountableCoverageSQL("wu.id")+` AS probation_coverage,
			COALESCE(l.execution_config->>'runtime', 'NATIVE') AS runtime,
			`+programRequirementsSQL+` AS program_requirements,
			`+liveContributorsSQL("wu")+` AS live_contributors,
			`+pendingContributorSubjectsSQL("wu")+` AS pending_contributor_subjects,
			`+benchedSnapshotSQL("wu")+` AS benched_ids,
			`+trustedContributorSubjectsSQL(effTrustFloorSQL("l", "$8"))+` AS trusted_contributor_subjects,
			`+effTrustKSQL("wu", "l", "$6", "$7")+` AS effective_trust_k,
			`+effTrustFloorSQL("l", "$8")+` AS effective_trust_floor,
			`+correlationDurableSubjectsSQL("wu")+` AS corr_durable_subjects,
			`+correlationDurableHostsSQL("wu")+` AS corr_durable_hosts,
			`+correlationLiveCopiesSQL("wu")+` AS corr_live_copies`,
		args...,
	)
	if err != nil {
		return nil, apierror.Internal("failed to claim dispatchable batch", err)
	}
	defer rows.Close()

	var out []DispatchCandidate
	for rows.Next() {
		var wu WorkUnit
		var redundancy, active, probationCoverage int
		var runtime string
		var program *leaf.ExecutionConfig
		var liveTexts, pendingTexts, benchedTexts, trustedContribTexts []string
		var corrSubjTexts, corrHostTexts, corrLiveTexts []string
		var trustK, trustFloor int
		if err := scanDispatchWorkUnit(rows, &wu, &redundancy, &active, &probationCoverage, &runtime, &program, &liveTexts, &pendingTexts, &benchedTexts, &trustedContribTexts, &trustK, &trustFloor, &corrSubjTexts, &corrHostTexts, &corrLiveTexts); err != nil {
			return nil, apierror.Internal("failed to scan claimed work unit", err)
		}
		if program != nil {
			runtime = program.Runtime
		}
		cand := wu
		out = append(out, DispatchCandidate{
			WorkUnit:                   &cand,
			LeafID:                     wu.LeafID,
			RedundancyFactor:           redundancy,
			ActiveAssignments:          active,
			ProbationCoverage:          probationCoverage,
			Runtime:                    runtime,
			ProgramRequirements:        program,
			LiveContributors:           parseLiveContributorTexts(liveTexts),
			PendingContributorSubjects: pendingTexts,
			Benched:                    parseBenchTexts(benchedTexts),
			TrustedContributorSubjects: trustedContribTexts,
			EffectiveTrustK:            trustK,
			EffectiveTrustFloor:        trustFloor,
			CorrelationDurableSubjects: corrSubjTexts,
			CorrelationDurableHosts:    parseIDTexts(corrHostTexts),
			CorrelationLiveCopies:      parseCorrelationLiveCopies(corrLiveTexts),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, apierror.Internal("failed to iterate claimed work units", err)
	}
	return out, nil
}

// ClearExpiredDispatchClaims NULLs the dispatch-claim columns on every unit whose
// claim has expired (dispatch_claim_expires_at < NOW()). This is HYGIENE ONLY: a
// unit with an expired claim is ALREADY re-claimable by any replica's refill (the
// claim WHERE-term treats an expired claim as claimable), so reclaim does not depend
// on this sweep — it keeps the table tidy and observability clean. Run from the
// leader-gated fault monitor. Returns the number of rows cleared.
func (r *PgxWorkUnitRepository) ClearExpiredDispatchClaims(ctx context.Context) (int64, error) {
	tag, err := r.db.Exec(ctx, `
		UPDATE work_units SET
			dispatch_claimed_by = NULL,
			dispatch_claim_expires_at = NULL
		WHERE dispatch_claimed_by IS NOT NULL
		  AND dispatch_claim_expires_at < NOW()`)
	if err != nil {
		return 0, apierror.Internal("failed to clear expired dispatch claims", err)
	}
	return tag.RowsAffected(), nil
}

// FlushReservation is one copy-reservation write produced by the dispatch
// cache: it materializes an in-memory hold as a RESERVED copy row (a
// work_unit_assignment_history row with reserved_until set, started_at NULL,
// outcome NULL).
type FlushReservation struct {
	// Synchronous offers bind the program, hardware class, and any spot
	// check only when the reservation succeeds.
	Program     *leaf.WorkUnitPin
	HRClass     string
	SpotCheck   bool
	WorkUnitID  types.ID
	VolunteerID types.ID
	// HostID attributes the copy to the requesting machine (TODO #19); nil = no host
	// reported (the copy row's host_id is left NULL → it counts under the account).
	HostID          *types.ID
	ReservedUntil   time.Time
	DeadlineSeconds int
}

// FlushedCopy identifies a copy reservation that actually landed in the DB, so the
// cache can void exactly the (unit, volunteer) holds whose copy did NOT persist.
type FlushedCopy struct {
	WorkUnitID  types.ID
	VolunteerID types.ID
}

// FlushReservations writes a batch of dispatch-cache reservations in ONE multi-row
// UPDATE, using the SAME optimistic guard ReserveNextAssignable uses per-row: a
// reservation lands only if the unit is still QUEUED and either unreserved, lease-
// lapsed, or already reserved to this same volunteer. The set of work_unit_ids that
// actually landed is returned (via RETURNING); any id NOT in the returned set is a
// conflict — the cache voids that in-memory hand-out (decrementing its headroom /
// inflight counters) so a reservation it could not persist is never counted.
//
// This is the head's single batched reservation-write path that takes Postgres off
// the RequestWorkUnit hot path: hand-out is authoritative in memory immediately and
// the flush lags by at most flushInterval / flushBatchSize.
//
// Layer 3 (claim renewal): the SAME statement that lands the reservation also
// RENEWS this head's dispatch claim on the unit (dispatch_claim_expires_at = NOW()
// + claimLease) whenever the unit is still claimed by headID. This is the
// deterministic close of the unflushed-reservation race: a unit that lives in this
// replica's ready pool or in-flight has its claim continuously renewed off the hot
// path (piggybacked on the existing flush batch, ZERO new per-request DB write), so
// a held-but-unflushed unit's claim never expires under it. The renewal is gated on
// dispatch_claimed_by = headID so it can NEVER void or hijack another replica's
// legitimate claim/flush (gotcha 1). headID == uuid.Nil disables renewal
// (single-replica / pre-Layer-3 callers): the COALESCE keeps the existing claim.
func (r *PgxWorkUnitRepository) FlushReservations(ctx context.Context, recs []FlushReservation, headID types.ID, claimLease time.Duration) ([]FlushedCopy, error) {
	for _, rec := range recs {
		if rec.Program != nil || rec.HRClass != "" || rec.SpotCheck {
			return r.confirmReservations(ctx, recs, headID, claimLease)
		}
	}
	return r.flushCopies(ctx, recs, headID, claimLease)
}

// confirmReservations serializes hardware-class selection across replicas.
// Lock in ID order before checking eligibility, then stamp only copies the
// landing query actually accepted. Ordinary asynchronous batches skip this.
func (r *PgxWorkUnitRepository) confirmReservations(ctx context.Context, recs []FlushReservation, headID types.ID, claimLease time.Duration) ([]FlushedCopy, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	ids := make([]types.ID, 0, len(recs))
	for _, rec := range recs {
		ids = append(ids, rec.WorkUnitID)
	}
	rows, err := tx.Query(ctx, `
		SELECT wu.id, COALESCE(wu.hr_class, ''),
			   COALESCE((l.validation_config->>'homogeneous_redundancy')::boolean, false)
		FROM work_units wu JOIN leafs l ON l.id = wu.leaf_id
		WHERE wu.id = ANY($1::uuid[])
		ORDER BY wu.id FOR NO KEY UPDATE OF wu`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	classes := make(map[types.ID]string)
	for rows.Next() {
		var id types.ID
		var class string
		var homogeneous bool
		if err := rows.Scan(&id, &class, &homogeneous); err != nil {
			return nil, err
		}
		if homogeneous || class != "" {
			classes[id] = class
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	accepted := make([]FlushReservation, 0, len(recs))
	programs := make(map[FlushedCopy]*leaf.WorkUnitPin)
	spots := make(map[FlushedCopy]bool)
	for _, rec := range recs {
		id := rec.WorkUnitID
		if class, required := classes[id]; required {
			if rec.HRClass == "" || (class != "" && class != rec.HRClass) {
				continue
			}
			classes[id] = rec.HRClass
		}
		accepted = append(accepted, rec)
		cp := FlushedCopy{WorkUnitID: id, VolunteerID: rec.VolunteerID}
		// The landing query keeps the first offer per subject.
		if _, seen := spots[cp]; !seen {
			spots[cp] = rec.SpotCheck
		}
		if rec.Program != nil {
			programs[cp] = rec.Program
		}
	}
	scoped := *r
	scoped.db = tx
	landed, err := scoped.flushCopies(ctx, accepted, headID, claimLease)
	if err != nil {
		return nil, err
	}
	selected := make(map[types.ID]*leaf.WorkUnitPin)
	var pins []string
	var checks []bool
	ids = ids[:0]
	for _, cp := range landed {
		id := cp.WorkUnitID
		if expected := programs[cp]; expected != nil {
			selected[id] = expected
		}
		if classes[id] != "" || spots[cp] {
			ids = append(ids, id)
			pins = append(pins, classes[id])
			checks = append(checks, spots[cp])
		}
	}
	if err := leaf.ConfirmWorkUnitPinsTx(ctx, tx, selected); err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE work_units wu SET hr_class = COALESCE(wu.hr_class, NULLIF(p.class, '')),
			    spot_check = wu.spot_check OR p.spot
			FROM unnest($1::uuid[], $2::text[], $3::boolean[]) p(id, class, spot)
			WHERE wu.id = p.id`, ids, pins, checks); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return landed, nil
}

func (r *PgxWorkUnitRepository) flushCopies(ctx context.Context, recs []FlushReservation, headID types.ID, claimLease time.Duration) ([]FlushedCopy, error) {
	if len(recs) == 0 {
		return nil, nil
	}
	ids := make([]types.ID, len(recs))
	vols := make([]types.ID, len(recs))
	hosts := make([]*types.ID, len(recs))
	untils := make([]time.Time, len(recs))
	deadlines := make([]int, len(recs))
	var spotChecks []bool
	for i, rec := range recs {
		ids[i] = rec.WorkUnitID
		vols[i] = rec.VolunteerID
		hosts[i] = rec.HostID
		untils[i] = rec.ReservedUntil
		deadlines[i] = rec.DeadlineSeconds
		if rec.SpotCheck {
			if spotChecks == nil {
				spotChecks = make([]bool, len(recs))
			}
			spotChecks[i] = true
		}
	}
	// Land each in-memory hold as a RESERVED copy row. This is the authoritative
	// per-volunteer eligibility gate for the normal (non-spot-check) hand-out path —
	// the single place those reservations come into existence — so every distinctness
	// rule is enforced here regardless of what the in-memory hand-out decided to offer.
	// Guards:
	//   * the unit is still QUEUED (the aggregate accepts copies),
	//   * redundancy headroom remains (live copies + PENDING results < redundancy),
	//   * NO volunteer sharing this requester's trust SUBJECT (its bound live DID, else
	//     the "vol:<uuid>" sentinel — trust.SubjectForVolunteer's SQL twin) has already
	//     authored a PENDING result for the unit, so each of the N redundant results comes
	//     from a DISTINCT principal (the guard whose absence let a re-queued unit be
	//     re-handed to its own prior submitter — now subject-level, so a sibling device of
	//     one DID cannot re-contribute either),
	//   * NO volunteer sharing this requester's subject already holds a LIVE copy of the
	//     unit — its own device OR a sibling device bound to the same live DID (two devices
	//     of one live DID are ONE principal; a second same-subject copy buys no extra
	//     corroboration, only wasted compute). The ON CONFLICT below covers only the EXACT
	//     same volunteer; this guard closes the sibling-device case,
	//   * the volunteer is NOT in post-failure cooldown (a recent copy of this unit it
	//     STARTED but did not finish — EXPIRED, or ABANDONED mid-run — benches it for ~one
	//     deadline so a fresh volunteer gets first crack; a graceful return of un-started
	//     buffered work, ABANDONED with started_at NULL, is not unreliable and does not
	//     bench). Cooldown stays keyed on volunteer_id (per-account), NOT the subject, BY
	//     DESIGN: one device's timeout does not bench its siblings,
	//   * ON CONFLICT on the live-copy partial unique enforces "one live copy per
	//     volunteer" (a duplicate hold for the same volunteer is silently dropped and
	//     thus voided by the caller).
	// The source rows are first deduplicated per (work unit, subject) so two same-subject
	// holds for one unit in ONE batch — which would both pass the same-snapshot NOT EXISTS
	// guards — collapse to a single landed copy (see the DISTINCT ON note in the query).
	// A reservation the guard rejects is simply absent from RETURNING, so the caller
	// voids that in-memory hold and the volunteer never run-starts it — no wasted compute.
	// Two rows for the SAME unit but DISTINCT SUBJECTS both land when redundancy
	// allows — that is exactly the parallel-copy case (property 7).
	rows, err := r.db.Query(ctx, `
		INSERT INTO work_unit_assignment_history
			(work_unit_id, volunteer_id, host_id, assigned_at, reserved_until, deadline_seconds)
		SELECT v.id, v.vol, v.host_id, NOW(), v.reserved_until, v.deadline_seconds
		FROM (
			-- Deduplicate incoming holds BEFORE the pre-statement snapshot guards run:
			--   1. At most one copy per (unit, trust subject) in a batch.
			--   2. When correlation_group is non-empty, at most one copy per
			--      (correlation_group, trust subject) AND per (correlation_group, eff_host)
			--      in a single batch so two correlated units for one upstream item cannot both
			--      land for the same principal or machine against the same snapshot.
			SELECT vd.id, vd.vol, vd.host_id, vd.reserved_until, vd.deadline_seconds, vd.spot
			FROM (
				SELECT u.id, u.vol, u.host_id, u.reserved_until, u.deadline_seconds, u.spot, u.ord,
				       ROW_NUMBER() OVER (
				           PARTITION BY u.id, `+subjectExprSQL("dv")+`
				           ORDER BY u.ord
				       ) AS rn_unit_subj,
				       CASE WHEN du.correlation_group IS NOT NULL AND du.correlation_group <> '' THEN
				           ROW_NUMBER() OVER (
				               PARTITION BY CASE WHEN du.correlation_group IS NOT NULL THEN correlation_owner(du.leaf_id) END,
				                     du.correlation_campaign, du.correlation_group, `+subjectExprSQL("dv")+`
				               ORDER BY u.ord
				           )
				       ELSE 1 END AS rn_corr_subj,
				       CASE WHEN du.correlation_group IS NOT NULL AND du.correlation_group <> '' THEN
				           ROW_NUMBER() OVER (
				               PARTITION BY CASE WHEN du.correlation_group IS NOT NULL THEN correlation_owner(du.leaf_id) END,
				                     du.correlation_campaign, du.correlation_group, COALESCE(u.host_id, u.vol)
				               ORDER BY u.ord
				           )
				       ELSE 1 END AS rn_corr_host
				FROM unnest($1::uuid[], $2::uuid[], $5::uuid[], $3::timestamptz[], $4::int[], $9::boolean[])
				     WITH ORDINALITY AS u(id, vol, host_id, reserved_until, deadline_seconds, spot, ord)
				JOIN volunteers dv ON dv.id = u.vol
				JOIN work_units du ON du.id = u.id
			) vd
			WHERE vd.rn_unit_subj = 1
			  AND vd.rn_corr_subj = 1
			  AND vd.rn_corr_host = 1
		) AS v
		JOIN work_units wu ON wu.id = v.id AND wu.state = 'QUEUED'
		JOIN leafs l ON l.id = wu.leaf_id
		JOIN volunteers vv ON vv.id = v.vol
		`+programJoinSQL+`
		WHERE `+countableCoverageSQL("v.id")+` < `+effTargetWuL+`
		  -- Recheck a cached sampling decision in the post-lock snapshot,
		  -- before creating either a reservation or a spot-check stamp.
		  -- Ordinary batches omit the flags and unnest pads them with NULL.
		  AND (v.spot IS NOT TRUE OR `+spotCheckAllowedSQL("$10")+`)
		  -- Copy budget not exhausted (capsNotExhaustedSQL — TB-35): the landing twin of the
		  -- refill gates. A stale staged candidate whose budget was exhausted after refill
		  -- must not land one more row past the ceiling; the refused hold is voided.
		  AND `+capsNotExhaustedWuL+`
		  -- Redundancy headroom counts only COUNTABLE coverage (countableCoverageSQL —
		  -- account standing, BG-24b): a copy held or a result submitted by a non-OK account
		  -- does not cover redundancy, so a landing that fills the last COUNTABLE slot is
		  -- what closes the unit. Reduces to the raw live+pending count for an all-OK
		  -- population.
		  -- Subject-distinct already-contributed guard: refuse the hold when a volunteer
		  -- sharing this requester's trust subject already authored a PENDING result for
		  -- the unit, so each of the N redundant results comes from a DISTINCT principal.
		  -- Lifted from res2.volunteer_id = v.vol to subject equality (two devices of one
		  -- live DID count as one).
		  AND NOT EXISTS (
		    SELECT 1 FROM results res2
		    JOIN volunteers rv2 ON rv2.id = res2.volunteer_id
		    WHERE res2.work_unit_id = v.id
		      AND res2.validation_status = 'PENDING'
		      AND `+subjectExprSQL("rv2")+` = `+subjectExprSQL("vv")+`
		  )
		  -- Subject-distinct self-copy guard (NEW): refuse the hold when a LIVE copy of the
		  -- unit is already held by any volunteer sharing this requester's subject — its own
		  -- device OR a sibling device bound to the same live DID. The per-(unit,volunteer)
		  -- ON CONFLICT below only covers the EXACT same volunteer; this closes the second-
		  -- device-of-one-DID case that would otherwise land a redundant same-subject copy.
		  AND NOT EXISTS (
		    SELECT 1 FROM work_unit_assignment_history lc
		    JOIN volunteers lv ON lv.id = lc.volunteer_id
		    WHERE lc.work_unit_id = v.id
		      AND lc.outcome IS NULL
		      AND `+subjectExprSQL("lv")+` = `+subjectExprSQL("vv")+`
		  )
		  -- Cross-unit correlation_group separation (landing twin of FindNextAssignable):
		  -- refuse when this principal OR effective host holds an active or completed copy
		  -- (or pending/agreed result) on another unit in the same correlation_group.
		  AND `+reserveCorrelationSQL("wu", "v.vol", subjectExprSQL("vv"), "COALESCE(v.host_id, v.vol)")+`
		  -- BENCHED reserver (account standing, BG-24b): a benched account's reservation must
		  -- NOT land — the landing-side twin of the FindNextAssignable BENCHED gate, enforced
		  -- here beside the cooldown because both refuse a copy this reserver may not hold
		  -- right now. Reads the reserver's CURRENT effective standing (standingExprSQL over
		  -- vv): only a live bench refuses; an expired bench resolves to PROBATION and a
		  -- PROBATION account still lands copies (its results just never corroborate). Inert
		  -- when every account is OK.
		  AND `+standingExprSQL("vv")+` <> 'BENCHED'
		  -- Cooldown (cooldownGuardSQL, incl. the PB-9 pool-exhausted fallback) stays
		  -- keyed on volunteer_id (per-account reliability signal), NOT the subject, BY
		  -- DESIGN: one device's timeout does not bench its siblings.
		  AND `+cooldownGuardSQL("v.id", "v.vol", "wu")+`
		  -- Feasibility-at-dispatch (authoritative landing): refuse to create a copy this
		  -- volunteer's stored benchmark says it cannot finish before the unit's deadline,
		  -- so even a stale/raced in-memory hand-out never run-starts an over-deadline copy.
		  -- Skipped when benchmark / rsc_fpops_est / deadline is unknown. Mirrors
		  -- workunit.FeasibleByDeadline and the FindNextAssignable / ReserveCopy gates.
		  AND (
		    COALESCE((vv.hardware_capabilities->>'benchmark_fpops')::float8, 0) <= 0
		    OR COALESCE((program.config->>'rsc_fpops_est')::float8, 0) <= 0
		    OR wu.deadline_seconds <= 0
		    OR (COALESCE((program.config->>'rsc_fpops_est')::float8, 0)
		        / NULLIF((vv.hardware_capabilities->>'benchmark_fpops')::float8, 0)) <= wu.deadline_seconds
		  )
		  -- Trusted-corroborator reservation (trust gate): the authoritative LANDING-side twin
		  -- of the FindNextAssignable reservation (full rationale, and the two deliberate
		  -- simplifications, documented there). When this leaf resolves K > 0, the unit's last
		  -- slots stay reserved for TRUSTED subjects, so an untrusted requester's hold lands
		  -- only when it would not consume a slot a trusted corroborator still needs to reach
		  -- K. Land iff ANY of: K = 0 (gate off -> the clause collapses to TRUE, provably
		  -- inert), OR this requester's subject is itself TRUSTED (volunteer_trust score at or
		  -- above the resolved floor), OR headroom remains after reserving the still-unfilled
		  -- trusted slots GREATEST(0, K - trusted_present). trusted_present is the DISTINCT
		  -- trusted subjects already covering the unit (live holders by CURRENT score, PENDING
		  -- authors by the SUBMIT-TIME stamp). Intra-batch snapshot races are accepted here,
		  -- the same class as the redundancy headroom snapshot above (the in-memory layer
		  -- budgets slots sequentially under its lock before this batched flush runs).
		  AND (
		    `+effTrustKSQL("wu", "l", "$6", "$7")+` = 0
		    OR EXISTS (
		      SELECT 1 FROM volunteer_trust fvt
		      WHERE fvt.subject = `+subjectExprSQL("vv")+`
		        AND fvt.score >= `+effTrustFloorSQL("l", "$8")+`
		    )
		    OR (
		      (
		        `+countableCoverageSQL("v.id")+`
		        + 1
		        + GREATEST(0, `+effTrustKSQL("wu", "l", "$6", "$7")+`
		                      - `+trustedPresentCountSQL("v.id", effTrustFloorSQL("l", "$8"))+`)
		      ) <= `+effTargetWuL+`
		    )
		  )
		ON CONFLICT (work_unit_id, volunteer_id) WHERE outcome IS NULL DO NOTHING
		RETURNING work_unit_id, volunteer_id`,
		ids, vols, untils, deadlines, hosts,
		// $6-$8: the head trust-gate policy (TrustDispatchPolicy) feeding the resolved
		// (K, floor) of the landing-side reservation. The zero policy resolves K = 0, so the
		// reservation clause is inert and every hold lands exactly as before the gate existed.
		r.trustDispatch.GateEnabled,
		r.trustDispatch.DefaultMinCorroborators,
		r.trustDispatch.DefaultFloor,
		spotChecks, leaf.ComparisonNone,
	)
	if err != nil {
		return nil, apierror.Internal("failed to flush reservations", err)
	}
	defer rows.Close()

	var landed []FlushedCopy
	for rows.Next() {
		var fc FlushedCopy
		if err := rows.Scan(&fc.WorkUnitID, &fc.VolunteerID); err != nil {
			return nil, apierror.Internal("failed to scan flushed copy", err)
		}
		landed = append(landed, fc)
	}
	if err := rows.Err(); err != nil {
		return nil, apierror.Internal("failed to iterate flushed copies", err)
	}

	// Layer 3: renew this head's dispatch claim on the batch's units (off the hot
	// path), so a held-but-unflushed unit's claim never expires under it. Gated on
	// dispatch_claimed_by = headID so it can never touch another replica's claim;
	// headID == zero (single-replica) disables renewal.
	if headID != (types.ID{}) {
		leaseSecs := claimLease.Seconds()
		if leaseSecs <= 0 {
			leaseSecs = float64(defaultClaimLeaseSeconds)
		}
		if _, err := r.db.Exec(ctx, `
			UPDATE work_units SET dispatch_claim_expires_at = NOW() + make_interval(secs => $2)
			WHERE id = ANY($1::uuid[]) AND dispatch_claimed_by = $3`,
			ids, leaseSecs, headID,
		); err != nil {
			// Non-fatal: the claim simply lapses and the unit becomes re-claimable.
			return landed, nil
		}
	}
	return landed, nil
}

// CountActiveByVolunteer returns the authoritative per-volunteer inflight count
// (active history rows + live reservations) for every volunteer that currently
// holds any, keyed by volunteer id. The dispatch cache reconciles its in-memory
// inflight counters against this so crash/drift can never cause permanent
// over-admission.
func (r *PgxWorkUnitRepository) CountActiveByVolunteer(ctx context.Context) (map[types.ID]int, error) {
	// A volunteer's inflight count is its live copies (RESERVED + RUNNING history
	// rows). With per-copy dispatch this single source covers both buffered and
	// run-started work — there are no separate per-unit reservations to add.
	rows, err := r.db.Query(ctx, `
		SELECT volunteer_id, COUNT(*)::bigint
		FROM work_unit_assignment_history
		WHERE outcome IS NULL AND volunteer_id IS NOT NULL
		GROUP BY volunteer_id`)
	if err != nil {
		return nil, apierror.Internal("failed to count active by volunteer", err)
	}
	defer rows.Close()

	out := make(map[types.ID]int)
	for rows.Next() {
		var vol types.ID
		var cnt int64
		if err := rows.Scan(&vol, &cnt); err != nil {
			return nil, apierror.Internal("failed to scan active-by-volunteer row", err)
		}
		out[vol] = int(cnt)
	}
	if err := rows.Err(); err != nil {
		return nil, apierror.Internal("failed to iterate active-by-volunteer rows", err)
	}
	return out, nil
}

// CountActiveByHost returns the authoritative per-MACHINE inflight count (live copies)
// keyed by effective host id (TODO #19). It groups on COALESCE(host_id, volunteer_id)
// so a copy from a volunteer that reported no host (NULL host_id) counts under its
// account id — exactly the per-account fallback the dispatch cache's meterID uses — so
// the keys match the per-host inflight map with no special-casing. Pre-migration copies
// (NULL host_id) therefore fold into the account's key, identical to the fallback.
func (r *PgxWorkUnitRepository) CountActiveByHost(ctx context.Context) (map[types.ID]int, error) {
	rows, err := r.db.Query(ctx, `
		SELECT COALESCE(host_id, volunteer_id) AS host, COUNT(*)::bigint
		FROM work_unit_assignment_history
		WHERE outcome IS NULL AND volunteer_id IS NOT NULL
		GROUP BY COALESCE(host_id, volunteer_id)`)
	if err != nil {
		return nil, apierror.Internal("failed to count active by host", err)
	}
	defer rows.Close()

	out := make(map[types.ID]int)
	for rows.Next() {
		var host types.ID
		var cnt int64
		if err := rows.Scan(&host, &cnt); err != nil {
			return nil, apierror.Internal("failed to scan active-by-host row", err)
		}
		out[host] = int(cnt)
	}
	if err := rows.Err(); err != nil {
		return nil, apierror.Internal("failed to iterate active-by-host rows", err)
	}
	return out, nil
}

// ReleasedCopy is one copy closed by ReleaseStaleHeldCopies: the unit it belonged to
// and whether it had RUN-STARTED. Started separates wasted compute (a running copy the
// machine lost) from a returned buffer entry (never run, no reliability signal — #59),
// which is the only distinction the caller needs after the release.
type ReleasedCopy struct {
	WorkUnitID types.ID
	Started    bool
}

// ReleasedNotHeldReason is the outcome_reason ReleaseStaleHeldCopies records on each copy it
// closes, so the copy history tells the head's release apart from a give-back the client asked
// for (which records the client's own reason).
const ReleasedNotHeldReason = "not in the machine's held report"

// ReleaseStaleHeldCopies closes a machine's live copies that it no longer reports
// holding, per the held set the client sends on each request (its buffer plus its
// running slots). See the WorkUnitRepository interface for the full contract. The work
// unit stays QUEUED so it redispatches at once. The created_at < olderThan guard is the
// grace window that protects a copy handed out moments ago from being reaped before the
// machine's next report includes it — it is keyed on creation, not run-start, because
// the question is whether the copy already existed when the machine built that report.
//
// RUN-STARTED copies are in scope (TB-13): excluding them left a crashed holder's claim
// standing until the leaf's whole deadline elapsed, which locks a volunteer out of all
// work once its stale claims fill its in-flight quota.
//
// An UN-STARTED copy released here closes RETURNED, not ABANDONED (TB-35): it is the
// reaper-side twin of the client's explicit give-back — a buffered copy the machine
// dropped (or whose abandon RPC lost the flush race) never ran and says nothing about
// the unit, so it must not spend the unit's copy budget. A RUN-STARTED copy still
// closes ABANDONED (lost compute — a real signal, and it keeps the volunteer benched).
// Either way the row records ReleasedNotHeldReason as its outcome_reason.
func (r *PgxWorkUnitRepository) ReleaseStaleHeldCopies(ctx context.Context, hostID types.ID, heldWorkUnitIDs []types.ID, olderThan time.Time) ([]ReleasedCopy, error) {
	rows, err := r.db.Query(ctx, `
		UPDATE work_unit_assignment_history
		SET outcome = (CASE WHEN started_at IS NULL THEN 'RETURNED' ELSE 'ABANDONED' END)::assignment_outcome,
		    outcome_at = NOW(),
		    outcome_reason = $4
		-- Match by MACHINE (TODO #19): COALESCE(host_id, volunteer_id) = the reporting
		-- host's effective id, so only THIS machine's copies are reaped and host A's
		-- report never releases host B's. Equals volunteer_id for a no-host copy.
		WHERE COALESCE(host_id, volunteer_id) = $1
		  AND outcome IS NULL
		  AND created_at < $2
		  -- Held-set guard: an empty/absent set (the machine holds nothing) releases every
		  -- grace-aged copy; otherwise release only those NOT in the held set.
		  AND (array_length($3::uuid[], 1) IS NULL OR NOT (work_unit_id = ANY($3::uuid[])))
		RETURNING work_unit_id, (started_at IS NOT NULL)`,
		hostID, olderThan, heldWorkUnitIDs, ReleasedNotHeldReason,
	)
	if err != nil {
		return nil, apierror.Internal("failed to release stale held copies", err)
	}
	defer rows.Close()

	var released []ReleasedCopy
	for rows.Next() {
		var rc ReleasedCopy
		if err := rows.Scan(&rc.WorkUnitID, &rc.Started); err != nil {
			return nil, apierror.Internal("failed to scan released held copy", err)
		}
		released = append(released, rc)
	}
	if err := rows.Err(); err != nil {
		return nil, apierror.Internal("failed to iterate released held copies", err)
	}
	return released, nil
}

// ReserveNextAssignable is the batch-fill counterpart to FindNextAssignable: it
// finds the next assignable QUEUED unit for the volunteer (honoring every
// capability/redundancy/reservation/inflight predicate) and, instead of
// transitioning it to ASSIGNED, stamps a lease (reserved_until = NOW() + lease,
// reserved_volunteer_id = vol) while keeping state='QUEUED'. The row is held by
// the FOR UPDATE lock taken in FindNextAssignable for the life of the enclosing
// transaction, so the follow-up UPDATE cannot race another reserver. Returns
// (nil, nil) when no work is available.
//
// Because the reservation is written within the caller's transaction, a
// subsequent ReserveNextAssignable in the same tx sees the bumped live
// reservation count and the reservation guard, so the same unit is never
// reserved twice and the per-volunteer inflight cap is respected across the
// whole batch.
func (r *PgxWorkUnitRepository) ReserveNextAssignable(ctx context.Context, opts AssignmentOptions, lease time.Duration) (*WorkUnit, error) {
	wu, err := r.FindNextAssignable(ctx, opts)
	if err != nil {
		return nil, err
	}
	if wu == nil {
		return nil, nil
	}

	// Hold a buffered copy until its head-owned deadline, not a short liveness lease:
	// a volunteer keeps buffered work until the deadline lapses, and only a
	// deadline-miss reclaims the copy. The passed lease is a fallback for a unit with
	// no positive deadline.
	hold := lease
	if wu.DeadlineSeconds > 0 {
		hold = time.Duration(wu.DeadlineSeconds) * time.Second
	}
	reservedUntil := time.Now().UTC().Add(hold)
	if _, err := r.ReserveCopy(ctx, wu.ID, opts.VolunteerID, opts.HostID, reservedUntil, wu.DeadlineSeconds); err != nil {
		if e, ok := err.(*apierror.APIError); ok && e.Code == "CONFLICT" && wu.CorrelationGroup != nil {
			// Another replica won while this request was selecting its candidate.
			return nil, nil
		}
		return nil, err
	}
	// Echo the reservation window on the returned unit (transient, for the proto
	// reserved_until_unix). The unit row itself stays QUEUED.
	ru := reservedUntil
	vid := opts.VolunteerID
	wu.ReservedUntil = &ru
	wu.ReservedVolunteerID = &vid
	return wu, nil
}

// ReserveCopy inserts a RESERVED copy (a buffered work_unit_assignment_history row,
// outcome NULL / started_at NULL) for (workUnitID, volunteerID), held until
// reservedUntil. deadlineSeconds is snapshotted onto the copy so the expiry sweep
// needs no join.
//
// This is the AUTHORITATIVE per-volunteer eligibility gate: it is the single point
// where a copy comes into existence, so it enforces every distinctness rule
// regardless of any optimization that decided to offer the unit. It returns
// apierror.Conflict (no copy created) when the unit is not QUEUED, OR a live copy is
// already held by a volunteer sharing this requester's trust SUBJECT — its own device
// (the live-copy partial unique) or a sibling device bound to the same live DID (two
// devices of one live DID are one principal) — OR a volunteer sharing its subject
// already authored a PENDING result for this unit (each redundant result must come from
// a DISTINCT principal), OR the volunteer's own recent copy of this unit timed out / was
// abandoned within the cooldown window (benched until a fresh volunteer gets first
// refusal; the cooldown stays per-account, not per-subject, by design). Enforcing these
// here means a hand-out raced by a concurrent submit is rejected BEFORE the volunteer
// ever run-starts, so no compute is wasted on a copy that could never be accepted.
func (r *PgxWorkUnitRepository) ReserveCopy(ctx context.Context, workUnitID, volunteerID types.ID, hostID *types.ID, reservedUntil time.Time, deadlineSeconds int) (*Copy, error) {
	row := r.db.QueryRow(ctx, `
		INSERT INTO work_unit_assignment_history
			(work_unit_id, volunteer_id, host_id, assigned_at, reserved_until, deadline_seconds)
		SELECT $1, $2, $5, NOW(), $3, $4
		FROM work_units wu
		JOIN leafs l ON l.id = wu.leaf_id
		JOIN volunteers vv ON vv.id = $2
		`+programJoinSQL+`
		WHERE wu.id = $1 AND wu.state = 'QUEUED'
		  -- Copy budget not exhausted (capsNotExhaustedSQL — TB-35): the spot-check landing
		  -- twin of the FlushReservations gate — never mint a copy row past the ceiling.
		  AND `+capsNotExhaustedWuL+`
		  -- No trusted-corroborator reservation re-check here, BY DESIGN — the same contract
		  -- ReserveCopy already has for the redundancy headroom. This is the spot-check landing
		  -- path; it trusts FindNextAssignable to have applied the reservation at read time and
		  -- does not re-derive the requester's trust subject vs. the resolved (K, floor). Like
		  -- the headroom, the reservation is owned by the read-side gate; the per-volunteer
		  -- distinctness / cooldown / feasibility guards below are the only invariants
		  -- ReserveCopy re-enforces authoritatively at the landing write.
		  -- Subject-distinct already-contributed: never reserve a unit for which a
		  -- volunteer sharing this requester's trust subject (its bound live DID, else the
		  -- "vol:<uuid>" sentinel — trust.SubjectForVolunteer's SQL twin) already authored a
		  -- PENDING result, so each of the N redundant results comes from a DISTINCT
		  -- principal (two devices of one live DID are one). Lifted from res.volunteer_id = $2.
		  AND NOT EXISTS (
		    SELECT 1 FROM results res
		    JOIN volunteers rv ON rv.id = res.volunteer_id
		    WHERE res.work_unit_id = $1
		      AND res.validation_status = 'PENDING'
		      AND `+subjectExprSQL("rv")+` = `+subjectExprSQL("vv")+`
		  )
		  -- Subject-distinct self-copy (NEW): never reserve a unit a LIVE copy of which is
		  -- already held by any volunteer sharing this requester's subject — its own device
		  -- OR a sibling device bound to the same live DID. The per-(unit,volunteer) ON
		  -- CONFLICT below covers only the EXACT same volunteer; this closes the second-
		  -- device-of-one-DID case that would otherwise land a redundant same-subject copy.
		  AND NOT EXISTS (
		    SELECT 1 FROM work_unit_assignment_history lc
		    JOIN volunteers lv ON lv.id = lc.volunteer_id
		    WHERE lc.work_unit_id = $1
		      AND lc.outcome IS NULL
		      AND `+subjectExprSQL("lv")+` = `+subjectExprSQL("vv")+`
		  )
		  -- Cross-unit correlation_group separation (single-copy / spot-check landing twin).
		  AND `+reserveCorrelationSQL("wu", "$2", subjectExprSQL("vv"), "COALESCE($5::uuid, $2)")+`
		  -- BENCHED reserver (account standing, BG-24b): a benched account may not create a
		  -- copy — the spot-check landing twin of the FindNextAssignable / FlushReservations
		  -- BENCHED gate, enforced beside the cooldown (both refuse a copy this reserver may
		  -- not hold right now). Reads the reserver's CURRENT effective standing
		  -- (standingExprSQL over vv): only a live bench refuses; an expired bench resolves to
		  -- PROBATION, which still lands copies. Unlike the redundancy headroom (owned by the
		  -- read-side gate and deliberately NOT re-checked here), the BENCHED refusal is a
		  -- per-reserver landing invariant this gate owns, so it IS re-checked. Inert when OK.
		  AND `+standingExprSQL("vv")+` <> 'BENCHED'
		  -- Cooldown (cooldownGuardSQL, incl. the PB-9 pool-exhausted fallback) stays
		  -- keyed on volunteer_id ($2, per-account), NOT the subject, BY DESIGN: one
		  -- device's timeout does not bench its siblings.
		  AND `+cooldownGuardSQL("$1", "$2", "wu")+`
		  -- Feasibility-at-dispatch (spot-check landing): refuse a copy this volunteer's
		  -- stored benchmark says it cannot finish before the unit's deadline. Skipped when
		  -- benchmark / rsc_fpops_est / deadline is unknown. Mirrors workunit.FeasibleByDeadline.
		  AND (
		    COALESCE((vv.hardware_capabilities->>'benchmark_fpops')::float8, 0) <= 0
		    OR COALESCE((program.config->>'rsc_fpops_est')::float8, 0) <= 0
		    OR wu.deadline_seconds <= 0
		    OR (COALESCE((program.config->>'rsc_fpops_est')::float8, 0)
		        / NULLIF((vv.hardware_capabilities->>'benchmark_fpops')::float8, 0)) <= wu.deadline_seconds
		  )
		ON CONFLICT (work_unit_id, volunteer_id) WHERE outcome IS NULL DO NOTHING
		RETURNING `+copyColumns,
		workUnitID, volunteerID, reservedUntil, deadlineSeconds, hostID,
	)
	cp, err := scanCopy(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, apierror.Conflict(
				"work unit not dispatchable for this volunteer (not QUEUED, a live copy is held by this account or a sibling device of the same DID, a result was already submitted by this subject, or in post-failure cooldown)",
				map[string]string{"code": "RESERVATION_CONFLICT"},
			)
		}
		return nil, apierror.Internal("failed to reserve copy", err)
	}
	return cp, nil
}

// Assign is the run-start of a volunteer's copy: it flips that volunteer's live
// RESERVED copy to RUNNING (started_at = NOW), which starts the per-copy deadline
// clock. The WORK UNIT stays QUEUED (a pure aggregate) so its other redundancy copies
// keep dispatching in parallel. If the volunteer has no live un-started copy (the
// reservation lapsed or was never flushed), it returns apierror.Conflict so StartWork
// reports Ok=false and the client drops the unit. The denormalized
// work_units.assigned_volunteer_id/assigned_at are updated best-effort to the most
// recent run-start for observability only.
func (r *PgxWorkUnitRepository) Assign(ctx context.Context, workUnitID types.ID, volunteerID types.ID) (*WorkUnit, error) {
	now := time.Now().UTC()
	// Idempotent: COALESCE keeps an already-started copy's started_at, and matches any
	// LIVE copy (reserved or running) so a retried StartWork after a lost response is a
	// no-op success. 0 rows affected means this volunteer holds no live copy.
	tag, err := r.db.Exec(ctx, `
		UPDATE work_unit_assignment_history
		SET started_at = COALESCE(started_at, $3)
		WHERE work_unit_id = $1 AND volunteer_id = $2 AND outcome IS NULL`,
		workUnitID, volunteerID, now,
	)
	if err != nil {
		return nil, apierror.Internal("failed to start work unit copy", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, apierror.Conflict(
			"no reserved copy to start for this volunteer",
			map[string]string{"code": "ASSIGNMENT_CONFLICT"},
		)
	}
	// Best-effort denormalized "most recent copy" pointer for observability.
	_, _ = r.db.Exec(ctx, `
		UPDATE work_units
		SET assigned_volunteer_id = $2, assigned_at = $3, last_heartbeat_at = $3,
		    started_at = COALESCE(started_at, $3)
		WHERE id = $1`,
		workUnitID, volunteerID, now,
	)
	return r.GetByID(ctx, workUnitID)
}

// CountByLeafAndState returns the count of work units for a project in a given state.
func (r *PgxWorkUnitRepository) CountByLeafAndState(ctx context.Context, projectID types.ID, state WorkUnitState) (int64, error) {
	var count int64
	err := r.db.QueryRow(ctx,
		`SELECT COUNT(*) FROM work_units WHERE leaf_id = $1 AND state = $2`,
		projectID, state,
	).Scan(&count)
	if err != nil {
		return 0, apierror.Internal("count work units by state", err)
	}
	return count, nil
}

// scanCopy scans a copy row (copyColumns order) into a Copy.
func scanCopy(row pgx.Row) (*Copy, error) {
	var c Copy
	err := row.Scan(
		&c.ID, &c.WorkUnitID, &c.VolunteerID, &c.HostID, &c.AssignedAt,
		&c.ReservedUntil, &c.StartedAt, &c.DeadlineSeconds, &c.Outcome, &c.OutcomeAt, &c.ResultID,
	)
	return &c, err
}

// FindExpiredCopies returns LIVE copies (outcome IS NULL) that have timed out — the
// per-copy replacement for the old unit-level deadline sweep. Two cases, both keyed
// on the deadline (property 5: the deadline is the only early-reclaim clock):
//   - RUNNING copy (started_at set) past started_at + deadline_seconds, or
//   - RESERVED copy (started_at NULL, buffered) past reserved_until — a holder that
//     vanished before run-start.
//
// deadline_seconds = 0 means "no deadline" and a RUNNING copy is never expired here.
func (r *PgxWorkUnitRepository) FindExpiredCopies(ctx context.Context, limit int) ([]*Copy, error) {
	rows, err := r.db.Query(ctx, `
		SELECT `+copyColumns+` FROM work_unit_assignment_history
		WHERE outcome IS NULL
		  AND (
		    (started_at IS NOT NULL AND deadline_seconds > 0
		       AND NOW() - started_at > deadline_seconds * INTERVAL '1 second')
		    OR (started_at IS NULL AND reserved_until IS NOT NULL AND reserved_until < NOW())
		  )
		ORDER BY assigned_at ASC
		LIMIT $1`, limit)
	if err != nil {
		return nil, apierror.Internal("failed to find expired copies", err)
	}
	defer rows.Close()

	var copies []*Copy
	for rows.Next() {
		cp, err := scanCopy(rows)
		if err != nil {
			return nil, apierror.Internal("failed to scan expired copy", err)
		}
		copies = append(copies, cp)
	}
	if err := rows.Err(); err != nil {
		return nil, apierror.Internal("failed to iterate expired copies", err)
	}
	return copies, nil
}

// FindStuckSpotCheckUnits returns QUEUED spot-check units that have sat for over an
// hour without a second corroborator. The caller clears spot_check so the single
// result validates (the spot-check-never-got-a-partner reclaim, unchanged in intent
// from the old unit sweep's QUEUED+spot_check arm).
func (r *PgxWorkUnitRepository) FindStuckSpotCheckUnits(ctx context.Context, limit int) ([]*WorkUnit, error) {
	rows, err := r.db.Query(ctx, `
		SELECT `+workUnitColumns+` FROM work_units
		WHERE state = 'QUEUED' AND spot_check = true
		  AND created_at < NOW() - INTERVAL '1 hour'
		ORDER BY created_at ASC
		LIMIT $1`, limit)
	if err != nil {
		return nil, apierror.Internal("failed to find stuck spot-check units", err)
	}
	defer rows.Close()

	var workUnits []*WorkUnit
	for rows.Next() {
		wu, err := scanWorkUnit(rows)
		if err != nil {
			return nil, apierror.Internal("failed to scan stuck spot-check unit", err)
		}
		workUnits = append(workUnits, wu)
	}
	if err := rows.Err(); err != nil {
		return nil, apierror.Internal("failed to iterate stuck spot-check units", err)
	}
	return workUnits, nil
}

// scanIDRows collects a single-column work-unit-id result set. errCtx names the query for the
// wrapped Internal error on a scan/iterate failure.
func scanIDRows(rows pgx.Rows, errCtx string) ([]types.ID, error) {
	defer rows.Close()
	var ids []types.ID
	for rows.Next() {
		var id types.ID
		if err := rows.Scan(&id); err != nil {
			return nil, apierror.Internal("failed to scan "+errCtx, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, apierror.Internal("failed to iterate "+errCtx, err)
	}
	return ids, nil
}

// FindStalledFinalizationUnits returns finalization-stalled COMPLETED/REJECTED units — the
// recovery sweep's shape-1 candidates (design §4.2). A unit qualifies when its finalization
// clock is aged past olderThan: completed_at for COMPLETED (stamped once per COMPLETED episode
// and re-stamped on a re-park after a reopen, so the clock restarts correctly), updated_at for
// REJECTED (a REJECTED unit is not QUEUED, so no dispatch machinery churns its updated_at). The
// pre-fix credit-residue shape — a COMPLETED unit with zero PENDING results and at least one
// AGREED result — is EXCLUDED: its marks committed without the state flip and credit, so
// re-Evaluate (which loads only PENDING results) cannot repair it; the sweeper reports it via
// FindFinalizationResidueUnits and skips. Oldest first, LIMIT. Rides idx_wu_stalled.
func (r *PgxWorkUnitRepository) FindStalledFinalizationUnits(ctx context.Context, olderThan time.Duration, limit int) ([]types.ID, error) {
	rows, err := r.db.Query(ctx, `
		SELECT wu.id FROM work_units wu
		WHERE wu.state IN ('COMPLETED', 'REJECTED')
		  AND (CASE WHEN wu.state = 'COMPLETED' THEN COALESCE(wu.completed_at, wu.updated_at)
		            ELSE wu.updated_at END) < now() - make_interval(secs => $1)
		  AND NOT (
		    wu.state = 'COMPLETED'
		    AND NOT EXISTS (SELECT 1 FROM results r
		                    WHERE r.work_unit_id = wu.id AND r.validation_status = 'PENDING')
		    AND EXISTS (SELECT 1 FROM results r
		                WHERE r.work_unit_id = wu.id AND r.validation_status = 'AGREED')
		  )
		ORDER BY (CASE WHEN wu.state = 'COMPLETED' THEN COALESCE(wu.completed_at, wu.updated_at)
		               ELSE wu.updated_at END) ASC
		LIMIT $2`,
		int(olderThan.Seconds()), limit)
	if err != nil {
		return nil, apierror.Internal("failed to find stalled finalization units", err)
	}
	return scanIDRows(rows, "stalled finalization unit")
}

// FindStalledQueuedAtQuorum returns QUEUED units already holding a quorum's worth of PENDING
// results whose newest PENDING result is aged past olderThan — the recovery sweep's shape-2
// candidates (design §4.2, reviews #3/#5). It is deliberately driven FROM the results side and
// ages on the EVIDENCE (MAX(created_at) of the PENDING results), NOT on work_units.updated_at:
// dispatch-claim stamping/renewal and expired-claim hygiene bump updated_at with zero progress
// on the unit, which would age-mask a dispatchable strand precisely in the quiet-pool regime
// the sweep exists for. The pending count is the VERSION-HOMOGENEOUS count against the shared
// quorum fragment (effQuorumWuL), mirroring Decide's attempt gate — Decide only ever sees the
// filtered count (validation.FilterPending), so a selector counting RAW rows would re-select a
// version-heterogeneous unit whose filtered count sits below quorum and re-drive it into WAIT
// every tick forever (★BG-21g); such a unit is not a strand — its filtered coverage leaves
// dispatch headroom, and dispatch (whose coverage count now agrees, countablePendingResultsSQL)
// supplies the missing corroborator. The sweep asks only "might Evaluate do something," and
// Evaluate recomputes the full countable/trust arithmetic. GROUP BY the wu/l primary keys so
// the quorum fragment's per-row column references are resolvable. Oldest evidence first,
// LIMIT. Rides idx_results_pending_by_unit.
func (r *PgxWorkUnitRepository) FindStalledQueuedAtQuorum(ctx context.Context, olderThan time.Duration, limit int) ([]types.ID, error) {
	rows, err := r.db.Query(ctx, `
		SELECT wu.id
		FROM results r
		JOIN work_units wu ON wu.id = r.work_unit_id
		JOIN leafs l ON l.id = wu.leaf_id
		WHERE r.validation_status = 'PENDING' AND wu.state = 'QUEUED'
		GROUP BY wu.id, l.id
		HAVING MAX(r.created_at) < now() - make_interval(secs => $1)
		   AND `+versionHomogeneousPendingSQL("wu.id")+` >= `+effQuorumWuL+`
		ORDER BY MAX(r.created_at) ASC
		LIMIT $2`,
		int(olderThan.Seconds()), limit)
	if err != nil {
		return nil, apierror.Internal("failed to find stalled queued-at-quorum units", err)
	}
	return scanIDRows(rows, "stalled queued-at-quorum unit")
}

// FindFinalizationResidueUnits returns the pre-fix finalization-residue shape excluded by
// FindStalledFinalizationUnits: COMPLETED units whose results were adjudicated (zero PENDING,
// at least one AGREED) but whose state flip and credit never landed (a crash between the marks
// and the flip in the non-atomic pre-fix accept path, design §4.2/★E1-1). Re-Evaluate cannot
// repair these — the sweeper WARNs one line per unit for operator adjudication (E1 closeout
// census) and never re-drives them. Oldest first, LIMIT.
func (r *PgxWorkUnitRepository) FindFinalizationResidueUnits(ctx context.Context, limit int) ([]types.ID, error) {
	rows, err := r.db.Query(ctx, `
		SELECT wu.id FROM work_units wu
		WHERE wu.state = 'COMPLETED'
		  AND NOT EXISTS (SELECT 1 FROM results r
		                  WHERE r.work_unit_id = wu.id AND r.validation_status = 'PENDING')
		  AND EXISTS (SELECT 1 FROM results r
		              WHERE r.work_unit_id = wu.id AND r.validation_status = 'AGREED')
		ORDER BY COALESCE(wu.completed_at, wu.updated_at) ASC
		LIMIT $1`, limit)
	if err != nil {
		return nil, apierror.Internal("failed to find finalization residue units", err)
	}
	return scanIDRows(rows, "finalization residue unit")
}

// CloseCopy closes a copy by id with the given outcome (e.g. EXPIRED, ABANDONED),
// stamping outcome_at = NOW(). Idempotent: only a still-live copy is closed.
func (r *PgxWorkUnitRepository) CloseCopy(ctx context.Context, copyID types.ID, outcome string) error {
	_, err := r.db.Exec(ctx, `
		UPDATE work_unit_assignment_history
		SET outcome = $2, outcome_at = NOW()
		WHERE id = $1 AND outcome IS NULL`,
		copyID, outcome,
	)
	if err != nil {
		return apierror.Internal("failed to close copy", err)
	}
	return nil
}

// CloseCopyByVolunteer closes a volunteer's live copy of a unit with the given
// outcome (used by submit/abandon). resultID may be nil. reason is the client's
// failure text, persisted on the row (TB-27) so "what failed?" survives log rotation;
// empty stores NULL. Bounded here — the single write point — because the wire imposes
// no length and a self-compiled client could send anything. Returns apierror.Conflict
// if the volunteer has no live copy of the unit.
//
// RETURNED (the budget-neutral un-run give-back, TB-35) is verified here, at the same
// single write point: a caller asking for RETURNED gets it only when the copy really
// never started (started_at IS NULL); a STARTED copy closes ABANDONED instead, so a
// client's give-back flag can never whitewash work it actually began and dropped.
// The RETURNING clause reports the honored outcome back to the caller (TB-40) — the
// fact the cooldown gate benches on, from the same write — and the machine the copy
// was charged to (host_id), so an ABANDONED close can be recorded against that
// machine's reliability (TB-81).
func (r *PgxWorkUnitRepository) CloseCopyByVolunteer(ctx context.Context, workUnitID, volunteerID types.ID, outcome string, resultID *types.ID, reason string) (ClosedCopy, error) {
	var closed ClosedCopy
	err := r.db.QueryRow(ctx, `
		UPDATE work_unit_assignment_history
		SET outcome = (CASE WHEN $3 = 'RETURNED' AND started_at IS NOT NULL
		                    THEN 'ABANDONED' ELSE $3 END)::assignment_outcome,
		    outcome_at = NOW(), result_id = COALESCE($4, result_id),
		    outcome_reason = $5
		WHERE work_unit_id = $1 AND volunteer_id = $2 AND outcome IS NULL
		RETURNING outcome, host_id`,
		workUnitID, volunteerID, outcome, resultID, boundedOutcomeReason(reason),
	).Scan(&closed.Outcome, &closed.HostID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ClosedCopy{}, apierror.Conflict(
				"no live copy for this volunteer to close",
				map[string]string{"code": "COPY_CONFLICT"},
			)
		}
		return ClosedCopy{}, apierror.Internal("failed to close copy by volunteer", err)
	}
	return closed, nil
}

// maxOutcomeReasonBytes bounds the persisted outcome reason. The shipped client sends
// a short prefix plus a 500-byte execution-log tail, so 2 KB never truncates an honest
// reason; the bound guards the table against an arbitrary self-compiled client.
const maxOutcomeReasonBytes = 2048

// boundedOutcomeReason maps a client reason to its stored form: nil (SQL NULL) when
// empty, truncated to maxOutcomeReasonBytes on a rune boundary otherwise.
func boundedOutcomeReason(reason string) *string {
	if reason == "" {
		return nil
	}
	if len(reason) > maxOutcomeReasonBytes {
		cut := maxOutcomeReasonBytes
		for cut > 0 && !utf8.RuneStart(reason[cut]) {
			cut--
		}
		reason = reason[:cut]
	}
	return &reason
}

// ExpireLiveCopies closes ALL live copies of a unit with the given outcome (used by
// the operator manual-requeue: abandon every in-flight copy so fresh ones dispatch).
// Returns how many copies were closed.
func (r *PgxWorkUnitRepository) ExpireLiveCopies(ctx context.Context, workUnitID types.ID, outcome string) (int, error) {
	tag, err := r.db.Exec(ctx, `
		UPDATE work_unit_assignment_history
		SET outcome = $2, outcome_at = NOW()
		WHERE work_unit_id = $1 AND outcome IS NULL`,
		workUnitID, outcome,
	)
	if err != nil {
		return 0, apierror.Internal("failed to expire live copies", err)
	}
	return int(tag.RowsAffected()), nil
}

// CountLiveCopies returns the number of live (RESERVED + RUNNING) copies of a unit.
func (r *PgxWorkUnitRepository) CountLiveCopies(ctx context.Context, workUnitID types.ID) (int, error) {
	var n int
	if err := r.db.QueryRow(ctx,
		`SELECT COUNT(*) FROM work_unit_assignment_history WHERE work_unit_id = $1 AND outcome IS NULL`,
		workUnitID,
	).Scan(&n); err != nil {
		return 0, apierror.Internal("failed to count live copies", err)
	}
	return n, nil
}

// CountTotalCopies returns the number of BUDGET-COUNTING copies ever created for a unit
// — the dead-letter ceiling probe (property 6). Since TB-35 this embeds budgetCopiesSQL,
// which excludes RETURNED give-backs (a copy returned un-run by a full buffer says nothing
// about the unit and must not spend its budget); every other row, live or closed, counts.
// The transitioner's UnitSnapshot.TotalCopies and RefundCopyBudget's rebase both read this
// same definition, so the decider, the executor, and the refund can never disagree about
// how much budget a unit has spent.
func (r *PgxWorkUnitRepository) CountTotalCopies(ctx context.Context, workUnitID types.ID) (int, error) {
	var n int
	if err := r.db.QueryRow(ctx,
		`SELECT `+budgetCopiesSQL("$1"),
		workUnitID,
	).Scan(&n); err != nil {
		return 0, apierror.Internal("failed to count total copies", err)
	}
	return n, nil
}

// MarkCompleted transitions a unit QUEUED/ASSIGNED/RUNNING -> COMPLETED — the pre-validation
// state once a quorum's worth of results is in. Idempotent: an already-COMPLETED or terminal
// unit is untouched (0 rows). This is the inline UPDATE SubmitResult used before the
// transitioner, extracted so the transitioner is the sole caller of the COMPLETED mark.
func (r *PgxWorkUnitRepository) MarkCompleted(ctx context.Context, id types.ID) error {
	_, err := r.db.Exec(ctx, `
		UPDATE work_units SET
			state = 'COMPLETED',
			started_at = COALESCE(started_at, NOW()),
			completed_at = NOW()
		WHERE id = $1 AND state IN ('QUEUED', 'ASSIGNED', 'RUNNING')`, id)
	if err != nil {
		return apierror.Internal("failed to mark work unit completed", err)
	}
	return nil
}

// CountErrorCopies returns the unit's wasted-work tally: copies that ended EXPIRED or ABANDONED
// plus DISAGREED results — the max_error_copies cap probe (TODO #50). It embeds the shared
// errorCopiesSQL fragment so the count has exactly one definition, the same one the
// dead-letter executor and RefundCopyBudget use.
func (r *PgxWorkUnitRepository) CountErrorCopies(ctx context.Context, workUnitID types.ID) (int, error) {
	var n int
	if err := r.db.QueryRow(ctx, `SELECT `+errorCopiesSQL("$1"),
		workUnitID,
	).Scan(&n); err != nil {
		return 0, apierror.Internal("failed to count error copies", err)
	}
	return n, nil
}

// DeadLetterIfExhausted parks a unit FAILED + flagged-for-review iff it is QUEUED, COMPLETED,
// or REJECTED, has NO live copy outstanding, its redundancy is still unmet (version-homogeneous
// PENDING results < quorum), AND its copy budget is spent: EITHER the budget-counting copies
// (every history row except RETURNED give-backs — budgetCopiesSQL, TB-35) have reached its
// dead-letter ceiling (max_total_copies, defaulting to target + a margin) OR —
// when the owner configured an error cap — the error copies (EXPIRED/ABANDONED + DISAGREED)
// have reached max_error_copies. In the SAME transaction, every surviving PENDING result of the
// failed unit is disposed to SUPERSEDED (★BG-21i): a below-quorum PENDING row that outlived the
// terminal flip would sit PENDING under FAILED forever — invisible to every recovery shape,
// never adjudicated, the exact orphan class the E1-S invariant forbids. SUPERSEDED, not
// DISAGREED: the row was never compared against anything, so it is not an error signal — it
// feeds neither errorCopiesSQL nor any reliability penalty; the unit's fate simply overtook it
// (the result-status analogue of a copy's SUPERSEDED outcome). Returns whether the unit was
// failed.
//
// The transaction takes the work_units row lock BEFORE the guarded flip — the same
// lock-then-read discipline as the finalization tx and the submit/promote doors — so the
// guard's pending count and the disposal sweep are evaluated on a snapshot taken UNDER the
// serializer: a submit racing this dead-letter either commits first (and the fresh post-lock
// count sees its row — quorum met means the guard refuses) or queues behind the lock (and the
// door then refuses against the committed FAILED state). A single unlocked statement would
// re-check its WHERE on the new row version after a lock wait but re-run its count subqueries
// against the ORIGINAL snapshot — the ★E1-6 window shape, reopened through the one writer that
// skipped the discipline.
//
// The ceiling disjunct MIRRORS transition.capsExhausted (decide.go) field-for-field:
// `total >= effMaxTotal OR (effMaxError > 0 AND errors >= effMaxError)`, built from the shared
// effMaxErrorWuL / errorCopiesSQL fragments so the SQL executor and the Go decider can never
// resolve a different cap or count a different error tally. Wiring this disjunct is BG-27
// (design §4.9): before it, MaxErrorCopies was resolved and decided in Go but executed by no
// SQL, so `Decide` said ActionDeadLetter while this executor matched 0 rows and the poison unit
// stayed QUEUED and dispatchable until the (much larger) total ceiling. The `effMaxError > 0`
// guard is load-bearing: 0 = unlimited, and a raw `errors >= 0` would dead-letter every unit.
//
// The pending probe embeds versionHomogeneousPendingSQL, NOT a raw COUNT (★BG-21g): Decide's
// dead-letter gate reads the version-FILTERED pending count, so a raw probe reads HIGHER on a
// version-heterogeneous set and refuses the exact unit Decide told it to fail — the BG-27
// decider-says/executor-noops pathology recreated through the count instead of the cap. The
// same divergence gated BOTH ceiling disjuncts (hardening note (f)); one shared count closes
// both.
//
// The state guard is `IN ('QUEUED','COMPLETED','REJECTED')`: COMPLETED for the unit whose
// version-filtered PENDING set drops below quorum with the copy budget exhausted (the
// version-heterogeneous edge, design §4.2), REJECTED for pre-fix stranded-REJECTED residue
// whose budget is already spent (★BG-21f) — Decide routes that snapshot to ActionDeadLetter
// (reopen requires headroom), and a QUEUED/COMPLETED-only executor matched 0 rows, so the
// shape-1 sweep re-selected the unit every tick forever (REJECTED ages on updated_at, which
// nothing bumps). validTransitions has always declared REJECTED -> FAILED. The semantic
// guards below — no live copy, PENDING < quorum, and a spent budget — carry the meaning; the
// state list is belt.
//
// Adversarial trade-off armed by the error disjunct (design §4.9, review #4): errorCopiesSQL
// counts ABANDONED history rows, and abandon is a free authenticated call that closes the
// caller's own live copy, so an owner-set small cap becomes an abandon-driven unit-kill lever —
// an attacker whose accounts receive copies and abandon them can drive a unit to FAILED at cost
// ≈ reservations. Bounded by dispatch randomness (volunteers cannot choose which unit they get,
// so only randomly-landed units are killable); the kill is FAILED + flagged_for_review, so it
// is operator-visible by construction (the tripwire); and it is recoverable — RefundCopyBudget
// rematerializes a fresh budget and requeues. The validation floor (leaf/validation.go refuses
// 0 < max_error_copies < target_copies) keeps an honest owner from setting a cap that honest
// churn alone could trip.
func (r *PgxWorkUnitRepository) DeadLetterIfExhausted(ctx context.Context, workUnitID types.ID) (bool, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return false, apierror.Internal("failed to begin dead-letter transaction", err)
	}
	// No-op after Commit; on any early return it releases the row lock.
	defer func() { _ = tx.Rollback(context.Background()) }()

	// The hard serializer, taken BEFORE the guard snapshot (see the doc comment above).
	if _, err := tx.Exec(ctx, `SELECT 1 FROM work_units WHERE id = $1 FOR UPDATE`, workUnitID); err != nil {
		return false, apierror.Internal("failed to lock work unit for dead-letter", err)
	}

	// Flip + disposal as one data-modifying-CTE statement on the post-lock snapshot: the flip
	// and the SUPERSEDED sweep commit or vanish together, and no PENDING row can survive the
	// terminal transition.
	var failed, superseded int
	if err := tx.QueryRow(ctx, `
		WITH failed AS (
			UPDATE work_units wu SET state = 'FAILED', flagged_for_review = true
			FROM leafs l
			WHERE wu.id = $1 AND l.id = wu.leaf_id AND wu.state IN ('QUEUED', 'COMPLETED', 'REJECTED')
			  AND NOT EXISTS (
			    SELECT 1 FROM work_unit_assignment_history h
			    WHERE h.work_unit_id = wu.id AND h.outcome IS NULL
			  )
			  AND `+versionHomogeneousPendingSQL("wu.id")+` < `+effQuorumWuL+`
			  AND (
			    `+budgetCopiesSQL("wu.id")+` >= `+effMaxTotalWuL+`
			    OR (
			      `+effMaxErrorWuL+` > 0 AND `+errorCopiesSQL("wu.id")+` >= `+effMaxErrorWuL+`
			    )
			  )
			RETURNING wu.id
		), disposed AS (
			UPDATE results res SET validation_status = 'SUPERSEDED', updated_at = now()
			FROM failed f
			WHERE res.work_unit_id = f.id AND res.validation_status = 'PENDING'
			RETURNING res.id
		)
		SELECT (SELECT COUNT(*) FROM failed), (SELECT COUNT(*) FROM disposed)`,
		workUnitID,
	).Scan(&failed, &superseded); err != nil {
		return false, apierror.Internal("failed to dead-letter work unit", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, apierror.Internal("failed to commit dead-letter transaction", err)
	}
	return failed > 0, nil
}

// Reassign returns an EXPIRED or REJECTED work unit to QUEUED for further
// corroboration. Property 6: there is NO per-reassignment cap — a unit is requeued as
// many times as needed; the dead-letter ceiling (DeadLetterIfExhausted) is the only
// terminal stop. Always returns requeued=true on success.
func (r *PgxWorkUnitRepository) Reassign(ctx context.Context, id types.ID) (*WorkUnit, bool, error) {
	wu, err := r.GetByID(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if wu.State != WorkUnitStateExpired && wu.State != WorkUnitStateRejected {
		return nil, false, apierror.Conflict(
			fmt.Sprintf("cannot reassign work unit in state %s: must be EXPIRED or REJECTED", wu.State),
			map[string]string{"code": "INVALID_REASSIGNMENT_STATE"},
		)
	}
	updated, err := r.UpdateState(ctx, id, wu.State, WorkUnitStateQueued)
	if err != nil {
		return nil, false, fmt.Errorf("reassign to QUEUED: %w", err)
	}
	return updated, true, nil
}

// RefundCopyBudget rematerializes a fresh copy budget on a demoted (REJECTED) unit so it
// can requeue and revalidate without immediately dead-lettering (design doc §9.7, audit
// H3). The naive `max_total_copies += <fresh ceiling>` is WRONG: max_total_copies
// defaults to 0 = "derive target+margin at resolve time", so a += would MATERIALIZE an
// absolute ceiling below the copies already consumed and the requeued unit would park
// FAILED before drawing one fresh copy. Instead this writes an ABSOLUTE ceiling on top of
// everything already consumed:
//
//	max_total_copies = <copies ever created> + maxTotal
//	max_error_copies = <error copies so far> + maxError   (only when maxError > 0)
//
// The copy count embeds the shared budgetCopiesSQL fragment (the same one CountTotalCopies
// and the dead-letter probe use — RETURNED give-backs excluded, TB-35) and the error count
// embeds the shared errorCopiesSQL fragment (the same one CountErrorCopies and the
// dead-letter probe use), so the refund reads exactly the tallies the dead-letter probe reads. maxError == 0 means the
// resolved error ceiling is unlimited (0 = unlimited): the CASE leaves max_error_copies
// untouched, because materializing count+0 would CREATE a finite error ceiling that never
// existed.
//
// Guarded WHERE state = 'REJECTED': it runs only on the demotion / resume path before the
// unit is requeued, never after it is QUEUED, so a leadership-failover double-sweep cannot
// double-refund (once QUEUED the guard misses). Because it is an absolute write keyed off
// the copy count — stable while the unit is REJECTED (nothing dispatches) — re-running it
// on a resume pass is idempotent in value. Returns true iff a row moved (RowsAffected == 1);
// false means the unit was no longer REJECTED (a prior pass already refunded + requeued),
// which the demoter treats as success.
func (r *PgxWorkUnitRepository) RefundCopyBudget(ctx context.Context, id types.ID, maxTotal, maxError int) (bool, error) {
	tag, err := r.db.Exec(ctx, `
		UPDATE work_units SET
			max_total_copies = `+budgetCopiesSQL("$1")+` + $2,
			max_error_copies = CASE WHEN $3 > 0 THEN `+errorCopiesSQL("$1")+` + $3 ELSE max_error_copies END,
			updated_at = now()
		WHERE id = $1 AND state = 'REJECTED'`,
		id, maxTotal, maxError,
	)
	if err != nil {
		return false, apierror.Internal("failed to refund work unit copy budget", err)
	}
	return tag.RowsAffected() == 1, nil
}

// MarkSpotCheck rechecks the current policy. A dispatch replica can
// still have an earlier comparison mode cached when a new batch arrives.
func (r *PgxWorkUnitRepository) MarkSpotCheck(ctx context.Context, id types.ID) error {
	tag, err := r.db.Exec(ctx, `
		UPDATE work_units wu SET spot_check = true
		FROM leafs l WHERE wu.id = $1 AND wu.leaf_id = l.id AND wu.state = 'QUEUED'
			AND `+spotCheckAllowedSQL("$2"), id, leaf.ComparisonNone)
	if err != nil {
		return apierror.Internal("failed to mark work unit for spot-check", err)
	}
	if tag.RowsAffected() == 0 {
		return apierror.NotFound("work unit eligible for spot checks", id.String())
	}
	return nil
}

// EnsureWorkUnitHRClass stamps the homogeneous-redundancy hardware class first-writer-wins
// and returns the effective (post-COALESCE) class. The UPDATE is a no-op once a class is
// set, so concurrent first hand-outs converge on whichever landed first. Mirrors the
// artifact-version pin (EnsureWorkUnitPin) but for the hardware class.
func (r *PgxWorkUnitRepository) EnsureWorkUnitHRClass(ctx context.Context, workUnitID types.ID, class string) (string, error) {
	var effective string
	err := r.db.QueryRow(ctx,
		`UPDATE work_units SET hr_class = COALESCE(hr_class, $2) WHERE id = $1 RETURNING hr_class`,
		workUnitID, class,
	).Scan(&effective)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", apierror.NotFound("work_unit", workUnitID.String())
		}
		return "", apierror.Internal("failed to ensure work unit hr_class", err)
	}
	return effective, nil
}

// ClearSpotCheck sets spot_check = false for a work unit, allowing it to complete
// with single-result validation. Used when a spot-check times out (no second volunteer).
func (r *PgxWorkUnitRepository) ClearSpotCheck(ctx context.Context, id types.ID) error {
	tag, err := r.db.Exec(ctx,
		"UPDATE work_units SET spot_check = false WHERE id = $1 AND spot_check = true", id)
	if err != nil {
		return apierror.Internal("failed to clear spot-check", err)
	}
	if tag.RowsAffected() == 0 {
		return apierror.NotFound("work_unit", id.String())
	}
	return nil
}

// FindRunningWithStaleCheckpoints returns running work units with checkpointing enabled
// whose last checkpoint is older than 2× the configured checkpoint interval.
func (r *PgxWorkUnitRepository) FindRunningWithStaleCheckpoints(ctx context.Context, limit int) ([]StaleCheckpointInfo, error) {
	rows, err := r.db.Query(ctx, `
		SELECT wu.id, wu.last_checkpoint_at,
			COALESCE((l.fault_tolerance_config->>'checkpoint_interval_seconds')::int, 300) AS interval_seconds,
			EXTRACT(EPOCH FROM NOW() - wu.last_checkpoint_at)::bigint AS age_seconds
		FROM work_units wu
		JOIN leafs l ON wu.leaf_id = l.id
		WHERE EXISTS (
		    SELECT 1 FROM work_unit_assignment_history h
		    WHERE h.work_unit_id = wu.id AND h.outcome IS NULL AND h.started_at IS NOT NULL
		  )
		  AND wu.last_checkpoint_at IS NOT NULL
		  AND COALESCE((l.fault_tolerance_config->>'checkpointing_enabled')::boolean, false) = true
		  AND NOW() - wu.last_checkpoint_at >
		      2 * COALESCE((l.fault_tolerance_config->>'checkpoint_interval_seconds')::int, 300) * INTERVAL '1 second'
		LIMIT $1`, limit)
	if err != nil {
		return nil, apierror.Internal("failed to find stale checkpoints", err)
	}
	defer rows.Close()

	var results []StaleCheckpointInfo
	for rows.Next() {
		var info StaleCheckpointInfo
		if err := rows.Scan(&info.WorkUnitID, &info.LastCheckpointAt, &info.CheckpointIntervalSeconds, &info.AgeSeconds); err != nil {
			return nil, apierror.Internal("failed to scan stale checkpoint info", err)
		}
		results = append(results, info)
	}
	if err := rows.Err(); err != nil {
		return nil, apierror.Internal("failed to iterate stale checkpoints", err)
	}
	return results, nil
}

// CountTrustStarvedUnits reports how many QUEUED units are TRUST-STARVED — the
// trusted-corroborator reservation is withholding ALL of their remaining redundancy
// headroom for trusted subjects, and no trusted volunteer has taken a slot — plus a small
// id sample for the log line. This is the observability half of the reservation: a unit in
// this state is NOT stuck by a bug, it is waiting exactly as designed (an untrusted copy in
// its last slots could never validate the unit — only trigger a reject round that penalizes
// the agreeing volunteers), but a POPULATION of them sitting for over an hour is the
// operator signal that trusted capacity is missing: seed or verify trusted subjects
// (POST /api/v1/admin/trust), or lower the leaf's min_trusted_corroborators.
//
// A unit counts when, under the repository's trust-dispatch policy: resolved K > 0, fewer
// than K trusted subjects already cover it, headroom remains (live + pending < target — a
// FULL unit is merely corroborating, not starved), that headroom is entirely reserved
// (live + pending + still-missing trusted >= target), and the unit is over an hour old
// (created_at — the same fixed age FindStuckSpotCheckUnits uses; a per-round clock does not
// exist and precision is not needed for a WARN). Gate off short-circuits to zero without a
// query, so the fault-monitor sweep costs nothing on a head that never enabled the gate.
func (r *PgxWorkUnitRepository) CountTrustStarvedUnits(ctx context.Context, sampleLimit int) (int, []types.ID, error) {
	if !r.trustDispatch.GateEnabled {
		return 0, nil, nil
	}
	kExpr := effTrustKSQL("wu", "l", "$1", "$2")
	floorExpr := effTrustFloorSQL("l", "$3")
	presentExpr := trustedPresentCountSQL("wu.id", floorExpr)
	coveredExpr := `(
		(SELECT COUNT(*) FROM work_unit_assignment_history ts_wuah
		 WHERE ts_wuah.work_unit_id = wu.id AND ts_wuah.outcome IS NULL)
		+ (SELECT COUNT(*) FROM results ts_res
		   WHERE ts_res.work_unit_id = wu.id AND ts_res.validation_status = 'PENDING')
	)`
	var count int
	var sampleTexts []string
	err := r.db.QueryRow(ctx, `
		WITH starved AS (
			SELECT wu.id
			FROM work_units wu
			JOIN leafs l ON wu.leaf_id = l.id
			WHERE wu.state = 'QUEUED'
			  AND l.state = 'ACTIVE'
			  AND wu.created_at < NOW() - INTERVAL '1 hour'
			  AND `+kExpr+` > 0
			  AND `+presentExpr+` < `+kExpr+`
			  AND `+coveredExpr+` < `+effTargetWuL+`
			  AND `+coveredExpr+` + (`+kExpr+` - `+presentExpr+`) >= `+effTargetWuL+`
		)
		SELECT (SELECT COUNT(*) FROM starved),
		       ARRAY(SELECT id::text FROM starved LIMIT $4)`,
		r.trustDispatch.GateEnabled,
		r.trustDispatch.DefaultMinCorroborators,
		r.trustDispatch.DefaultFloor,
		sampleLimit,
	).Scan(&count, &sampleTexts)
	if err != nil {
		return 0, nil, apierror.Internal("failed to count trust-starved units", err)
	}
	return count, parseIDTexts(sampleTexts), nil
}

// --- PgxBatchRepository ---

// PgxBatchRepository implements BatchRepository using pgx.
type PgxBatchRepository struct {
	db DBTX
}

// NewPgxBatchRepository creates a new PgxBatchRepository.
// Accepts *pgxpool.Pool for normal use or pgx.Tx for transactional use (the
// generation BatchSink persists a batch row, its work units, and the lazy
// cursor advance in one transaction).
func NewPgxBatchRepository(db DBTX) *PgxBatchRepository {
	return &PgxBatchRepository{db: db}
}

// Create inserts a new batch. On return, b is populated with DB-generated
// id and timestamps.
func (r *PgxBatchRepository) Create(ctx context.Context, b *Batch) error {
	row := r.db.QueryRow(ctx, `
		INSERT INTO batches (
			leaf_id, sequence_number, total_work_units, completed_work_units
		) VALUES ($1, $2, $3, $4)
		RETURNING `+batchColumns,
		b.LeafID, b.SequenceNumber, b.TotalWorkUnits, b.CompletedWorkUnits,
	)

	result, err := scanBatch(row)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			if pgErr.Code == "23505" {
				return apierror.Conflict(
					"batch sequence number already exists for this project",
					map[string]string{"constraint": pgErr.ConstraintName},
				)
			}
			if pgErr.Code == "23503" {
				return apierror.Conflict(
					"referenced project does not exist",
					map[string]string{"constraint": pgErr.ConstraintName},
				)
			}
		}
		return apierror.Internal("failed to create batch", err)
	}
	*b = *result
	return nil
}

// GetByID retrieves a batch by its UUID.
func (r *PgxBatchRepository) GetByID(ctx context.Context, id types.ID) (*Batch, error) {
	row := r.db.QueryRow(ctx,
		"SELECT "+batchColumns+" FROM batches WHERE id = $1", id)

	b, err := scanBatch(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, apierror.NotFound("batch", id.String())
		}
		return nil, apierror.Internal("failed to get batch", err)
	}
	return b, nil
}

// ListByLeaf retrieves batches for a project ordered by sequence_number,
// with cursor-based pagination. The cursor encodes (created_at, id) and the
// ordering uses (created_at ASC, id ASC) to match, which is equivalent to
// sequence_number ordering since batches are created in sequence order.
func (r *PgxBatchRepository) ListByLeaf(ctx context.Context, projectID types.ID, page types.PaginationRequest) ([]*Batch, types.PaginationResponse, error) {
	pageSize := page.ClampPageSize()

	var conditions []string
	var args []any
	argIdx := 1

	conditions = append(conditions, fmt.Sprintf("leaf_id = $%d", argIdx))
	args = append(args, projectID)
	argIdx++

	if page.Cursor != "" {
		cursorTime, cursorID, err := types.DecodeCursor(page.Cursor)
		if err != nil {
			return nil, types.PaginationResponse{}, apierror.ValidationError("invalid cursor", nil)
		}
		conditions = append(conditions, fmt.Sprintf("(created_at, id) > ($%d, $%d)", argIdx, argIdx+1))
		args = append(args, cursorTime, cursorID)
		argIdx += 2
	}

	where := "WHERE " + strings.Join(conditions, " AND ")

	query := fmt.Sprintf("SELECT %s FROM batches %s ORDER BY created_at ASC, id ASC LIMIT $%d",
		batchColumns, where, argIdx)
	args = append(args, pageSize+1)

	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, types.PaginationResponse{}, apierror.Internal("failed to list batches", err)
	}
	defer rows.Close()

	var batches []*Batch
	for rows.Next() {
		b, err := scanBatch(rows)
		if err != nil {
			return nil, types.PaginationResponse{}, apierror.Internal("failed to scan batch", err)
		}
		batches = append(batches, b)
	}
	if err := rows.Err(); err != nil {
		return nil, types.PaginationResponse{}, apierror.Internal("failed to iterate batches", err)
	}

	pagination := types.PaginationResponse{}
	if len(batches) > pageSize {
		batches = batches[:pageSize]
		last := batches[pageSize-1]
		pagination.HasMore = true
		pagination.NextCursor = types.EncodeCursor(last.CreatedAt, last.ID)
	}

	return batches, pagination, nil
}

// IncrementCompleted atomically increments a batch's completed_work_units by 1.
func (r *PgxBatchRepository) IncrementCompleted(ctx context.Context, batchID types.ID) error {
	tag, err := r.db.Exec(ctx,
		"UPDATE batches SET completed_work_units = completed_work_units + 1 WHERE id = $1",
		batchID,
	)
	if err != nil {
		return apierror.Internal("failed to increment batch completed count", err)
	}
	if tag.RowsAffected() == 0 {
		return apierror.NotFound("batch", batchID.String())
	}
	return nil
}
