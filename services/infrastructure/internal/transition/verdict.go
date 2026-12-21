package transition

import (
	"github.com/lettuce-compute/infrastructure/internal/leaf"
	"github.com/lettuce-compute/infrastructure/internal/result"
	"github.com/lettuce-compute/infrastructure/internal/trust"
	"github.com/lettuce-compute/infrastructure/internal/types"
	"github.com/lettuce-compute/infrastructure/internal/volunteer"
)

// SubjectForResult returns the account-level trust subject a result is attributed to: the
// subject stamped at submit time when present, else the per-keypair sentinel derived from
// the volunteer id. The fallback is what makes a legacy result (created before the trust
// feature, so TrustSubject is nil) behave as its own distinct per-volunteer subject with
// score 0 — exactly as if every account were unbound and untrusted, which is the
// behavior-preserving default. Exported so the validation engine's accrual path applies the
// SAME subject fallback the verdict builder does (one rule, one place; internal/trust is a
// frozen dependency here, so the fallback lives with its consumers).
func SubjectForResult(r *result.Result) string {
	if r.TrustSubject != nil && *r.TrustSubject != "" {
		return *r.TrustSubject
	}
	return trust.SubjectForVolunteerID(r.VolunteerID)
}

// ScoreForResult returns the submission-time snapshot score for a result (nil -> 0). The
// snapshot, not a live re-read, is authoritative: acceptance must use the score the subject
// had WHEN IT SUBMITTED, so a later slash or accrual cannot retroactively change a decision.
func ScoreForResult(r *result.Result) int {
	if r.TrustScoreAtSubmit != nil {
		return *r.TrustScoreAtSubmit
	}
	return 0
}

// StandingCountable reports whether a result counts toward quorum and redundancy coverage: it
// does iff the submitter's EFFECTIVE account standing at submission was OK (BG-24b). The
// STAMP (result.StandingAtSubmit), not a live re-read of the account's standing, is
// authoritative — the same as-of-submission rule TrustScoreAtSubmit follows: a bench applied
// after submit cannot retroactively strike a result that was OK when it landed, and a legacy
// row (nil stamp, created before the standing feature) counts as OK.
func StandingCountable(r *result.Result) bool {
	return r.StandingAtSubmit == nil || *r.StandingAtSubmit == volunteer.StandingOK
}

// DecisionResults selects the rows that enter the verdict and its winning set.
// NONE accepts one eligible result. Other attempts, including a late return,
// never count against it and are superseded atomically on acceptance. Keep
// the complete pending set when there is no winner so coverage and retries
// still follow the normal standing and copy-budget rules.
func DecisionResults(mode string, policy RedundancyPolicy, pending, matched []*result.Result) ([]*result.Result, []*result.Result) {
	if mode != leaf.ComparisonNone {
		return pending, matched
	}
	var first *result.Result
	for _, r := range matched {
		if !StandingCountable(r) || (policy.MinTrustedCorroborators > 0 && ScoreForResult(r) < policy.TrustFloor) {
			continue
		}
		if first == nil || r.SubmittedAt.Before(first.SubmittedAt) ||
			(r.SubmittedAt.Equal(first.SubmittedAt) && r.ID.String() < first.ID.String()) {
			first = r
		}
	}
	if first == nil {
		return pending, nil
	}
	selected := []*result.Result{first}
	return selected, selected
}

// BuildComparisonVerdict computes the subject-level comparison verdict from the compared
// pending set and the comparator's majority (result-level) group. It is a pure function:
// the same inputs always yield the same verdict, with no I/O.
//
// It collapses raw results to DISTINCT SUBJECTS (see ComparisonVerdict) and applies the
// coherence rule — a subject corroborates the majority only when EVERY one of its pending
// results is in the majority group, so a principal that contradicts itself across its
// devices counts toward the total but never toward the agreeing (or trusted) group. This is
// the account-level Sybil accounting the trust gate rests on.
//
// trustFloor is the resolved score at or above which an agreeing subject counts as trusted;
// TrustedMajorityCount is the number of coherent agreeing subjects whose max snapshot score
// meets it. A nil or empty majority yields MajorityCount == 0 and TrustedMajorityCount == 0
// (the tie-decides-nothing rule): with no majority group, every subject has a result outside
// it and none can be coherent-agreeing.
//
// Non-countable results (a submitter whose EFFECTIVE standing at submission was not OK — see
// StandingCountable) are skipped ENTIRELY: they contribute to neither Total, MajorityCount,
// nor TrustedMajorityCount, exactly as if never submitted. They are still adjudicated and
// credited by the executor's accept path (results accepted, never counted) — only the verdict
// treats them as invisible. Excluding them from Total as well as the agreeing group is the
// point: dropping a probation result only from the majority would drag Ratio and the
// strict-majority gate down and hand a probation account a VETO over its unit — the opposite
// of the invisible-but-neutralizing intent, which is that a probation account can neither help
// nor block corroboration.
func BuildComparisonVerdict(pending, majority []*result.Result, trustFloor int) *ComparisonVerdict {
	majorityIDs := make(map[types.ID]bool, len(majority))
	for _, r := range majority {
		majorityIDs[r.ID] = true
	}

	// Per-subject accumulation across the pending set: whether the subject has any result
	// OUTSIDE the majority group (which makes it incoherent / disagreeing), and the max
	// snapshot score over its results (they should be equal per subject, but max is
	// defensive against a stale straggler).
	type subjectAgg struct {
		outOfMajority bool
		maxScore      int
	}
	subjects := make(map[string]*subjectAgg)
	for _, r := range pending {
		if !StandingCountable(r) {
			continue // invisible to the verdict; skipped BEFORE subject aggregation so a
			// probation result on a mixed subject neither breaks its coherence nor adds score
		}
		subj := SubjectForResult(r)
		agg := subjects[subj]
		if agg == nil {
			agg = &subjectAgg{}
			subjects[subj] = agg
		}
		if !majorityIDs[r.ID] {
			agg.outOfMajority = true
		}
		if sc := ScoreForResult(r); sc > agg.maxScore {
			agg.maxScore = sc
		}
	}

	total := len(subjects)
	majorityCount := 0
	trustedMajorityCount := 0
	for _, agg := range subjects {
		if agg.outOfMajority {
			continue // incoherent or disagreeing testimony never corroborates
		}
		majorityCount++
		if agg.maxScore >= trustFloor {
			trustedMajorityCount++
		}
	}

	ratio := 0.0
	if total > 0 {
		ratio = float64(majorityCount) / float64(total)
	}

	return &ComparisonVerdict{
		MajorityCount:        majorityCount,
		Total:                total,
		Ratio:                ratio,
		TrustedMajorityCount: trustedMajorityCount,
	}
}
