package server

import (
	"context"

	"github.com/lettuce-compute/infrastructure/internal/types"
	"github.com/lettuce-compute/infrastructure/internal/workunit"
)

// confirmGrouped lands only the grouped portion of a hand-out. Normal
// reservations stay on the asynchronous path. A fallback has already
// returned only committed copies. No database work runs under c.mu.
func (c *dispatchCache) confirmGrouped(results []handOutResult, volunteer types.ID, host *types.ID) []handOutResult {
	var batch []workunit.FlushReservation
	for _, r := range results {
		if !r.confirmGroup {
			continue
		}
		batch = append(batch, workunit.FlushReservation{
			WorkUnitID: r.unit.ID, VolunteerID: volunteer, HostID: host,
			ReservedUntil: *r.unit.ReservedUntil, DeadlineSeconds: r.unit.DeadlineSeconds,
		})
	}
	if len(batch) == 0 {
		return results
	}
	landed := make(map[types.ID]bool, len(batch))
	if release, ok := c.tryAcquire(); ok {
		defer release()
		ctx, cancel := context.WithTimeout(context.Background(), dispatchDBTimeout)
		defer cancel()
		// The headroom check in FlushReservations needs the spot-check
		// flag before it can accept a second, independent copy.
		var err error
		for _, r := range results {
			if r.confirmGroup && r.unit.SpotCheck {
				if err = c.deps.wuRepo.MarkSpotCheck(ctx, r.unit.ID); err != nil {
					break
				}
			}
		}
		if err == nil {
			var copies []workunit.FlushedCopy
			copies, err = c.deps.wuRepo.FlushReservations(ctx, batch, c.cfg.headID, c.cfg.claimLease)
			for _, cp := range copies {
				if cp.VolunteerID == volunteer {
					landed[cp.WorkUnitID] = true
				}
			}
		}
		if err != nil {
			c.logger.Warn("dispatch cache: could not confirm grouped assignments", "error", err)
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	confirmed := results[:0]
	for _, r := range results {
		if r.confirmGroup {
			id := r.unit.ID
			h, ok := c.reservedInMem[id][volunteer]
			if !ok || !h.confirming || !h.reservedUntil.Equal(*r.unit.ReservedUntil) {
				continue // invalidated while the query was in progress
			}
			if !landed[id] {
				c.releaseInMemLocked(id, volunteer)
				continue
			}
			h.confirming = false
			c.reservedInMem[id][volunteer] = h
		}
		confirmed = append(confirmed, r)
	}
	return confirmed
}

// Invalidation can arrive after run-start removed the reservation. Drop
// its live hints from all staged siblings, even without a local holder.
// Completed contributions are preserved and rechecked at reservation.
func (c *dispatchCache) dropCorrelationUnitLocked(id types.ID) {
	if len(c.unitCorrGroup) == 0 {
		return
	}
	if group := c.unitCorrGroup[id]; group != "" {
		for k := range c.corrLive[group] {
			if k.unitID == id {
				delete(c.corrLive[group], k)
			}
		}
		if len(c.corrLive[group]) == 0 {
			delete(c.corrLive, group)
		}
		delete(c.unitCorrGroup, id)
	}
	for i := range c.ready {
		live := c.ready[i].corrLiveCopies
		kept := live[:0]
		for _, cp := range live {
			if cp.WorkUnitID != id {
				kept = append(kept, cp)
			}
		}
		c.ready[i].corrLiveCopies = kept
	}
}

type correlationReader interface {
	CorrelationParticipants(context.Context, []types.ID) ([]workunit.CorrelationParticipant, error)
}

// Refresh exclusion hints for groups that have participants. A closed copy
// can be missed locally when another replica handles the completion or expiry.
// Snapshot one representative ID per group and never hold mu across the read.
func (c *dispatchCache) reconcileCorrelationGroups(ctx context.Context) {
	reader, ok := c.deps.wuRepo.(correlationReader)
	if !ok {
		return
	}
	c.mu.Lock()
	representatives := make(map[string]types.ID)
	// Do not revoke a newly issued hold based on an older database read.
	sampled := make(map[corrCopyKey]heldCopy)
	for group, live := range c.corrLive {
		for k := range live {
			h := c.reservedInMem[k.unitID][k.volunteerID]
			if !h.confirming {
				representatives[group] = k.unitID
				sampled[k] = h
			}
		}
	}
	for _, cd := range c.ready {
		if cg := c.unitCorrGroup[cd.unit.ID]; cg != "" &&
			(len(cd.corrLiveCopies)+len(cd.corrDurableHosts)+len(cd.corrDurableSubjects) > 0 || c.corrCompleted[cg] != nil) {
			representatives[cg] = cd.unit.ID
		}
	}
	c.mu.Unlock()
	if len(representatives) == 0 {
		return
	}
	ids := make([]types.ID, 0, len(representatives))
	for _, id := range representatives {
		ids = append(ids, id)
	}
	rows, err := reader.CorrelationParticipants(ctx, ids)
	if err != nil {
		c.logger.Warn("dispatch cache: could not refresh related assignments", "error", err)
		return
	}
	byGroup := make(map[types.ID][]workunit.CorrelationParticipant)
	active := make(map[corrCopyKey]bool)
	for _, p := range rows {
		byGroup[p.Representative] = append(byGroup[p.Representative], p)
		if p.Live {
			active[corrCopyKey{p.WorkUnitID, p.VolunteerID}] = true
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	for group := range representatives {
		delete(c.corrCompleted, group)
		for k := range c.corrLive[group] {
			prev, sampledBefore := sampled[k]
			if active[k] || !sampledBefore || c.reservedInMem[k.unitID][k.volunteerID] != prev {
				continue
			}
			c.releaseInMemLocked(k.unitID, k.volunteerID)
			delete(c.corrLive[group], k)
		}
		if len(c.corrLive[group]) == 0 {
			delete(c.corrLive, group)
		}
	}
	for i := range c.ready {
		cd := &c.ready[i]
		id, ok := representatives[c.unitCorrGroup[cd.unit.ID]]
		if !ok {
			continue
		}
		cd.corrLiveCopies = nil
		cd.corrDurableHosts = nil
		cd.corrDurableSubjects = nil
		for _, p := range byGroup[id] {
			if p.WorkUnitID == cd.unit.ID {
				continue
			}
			if p.Live {
				cd.corrLiveCopies = append(cd.corrLiveCopies, p.CorrelationLiveCopy)
				continue
			}
			if cd.corrDurableSubjects == nil {
				cd.corrDurableSubjects = make(map[string]struct{})
				cd.corrDurableHosts = make(map[types.ID]struct{})
			}
			cd.corrDurableSubjects[p.Subject] = struct{}{}
			cd.corrDurableHosts[p.HostKey] = struct{}{}
		}
	}
}
