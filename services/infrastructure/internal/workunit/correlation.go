package workunit

import (
	"context"

	"github.com/lettuce-compute/infrastructure/internal/types"
)

// CorrelationParticipant describes a live assignment or durable contribution.
// The representative ID identifies the group being refreshed, not necessarily
// the unit on which the participant worked.
type CorrelationParticipant struct {
	Representative types.ID
	CorrelationLiveCopy
	Live bool
}

// CorrelationParticipants refreshes many groups in one snapshot. Pass one
// representative work unit per group. A null target includes the representative
// itself so a close handled by another replica can also retire a local hold.
func (r *PgxWorkUnitRepository) CorrelationParticipants(ctx context.Context, ids []types.ID) ([]CorrelationParticipant, error) {
	rows, err := r.db.Query(ctx, `
		SELECT wu.id, p.unit_id, p.account_id, p.host_key, p.principal, p.live
		FROM work_units wu
		CROSS JOIN LATERAL correlation_participants(
			NULL::uuid, correlation_owner(wu.leaf_id), wu.correlation_campaign, wu.correlation_group
		) p
		WHERE wu.id = ANY($1::uuid[]) AND wu.correlation_group IS NOT NULL`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var participants []CorrelationParticipant
	for rows.Next() {
		var p CorrelationParticipant
		if err := rows.Scan(&p.Representative, &p.WorkUnitID, &p.VolunteerID, &p.HostKey, &p.Subject, &p.Live); err != nil {
			return nil, err
		}
		participants = append(participants, p)
	}
	return participants, rows.Err()
}
