package restoreevidence

import "errors"

// UntrustedOwnerState is a proposed state derived solely from the provided
// records. ConsentVersion is empty only after an explicit withdrawal event.
type UntrustedOwnerState struct {
	OwnerID, ConsentVersion, RequestOperationID, RequestedAt string
	WithdrawalRequested, WithdrawalCompleted                 bool
}

// UntrustedOwnerStatePlan is not permission to write or publish: even a
// structurally complete history does not prove the head is genuine or latest,
// the candidate IDs belong to the intended people, or that writers are fenced.
type UntrustedOwnerStatePlan struct {
	Head   Head
	Owners []UntrustedOwnerState
}

// PlanOwnerStates only derives a complete offline plan. Every candidate must
// occur in history and have an explicit consent event; every history owner must
// be present exactly once in candidates. InspectMixedHistory rejects incomplete
// chains, duplicates, old untimed withdrawals and unresolved sends. No partial
// plan is returned on any failure. This does not initialize AWS or a database.
func PlanOwnerStates(head Head, records []MixedRecord, candidates []string) (UntrustedOwnerStatePlan, error) {
	if len(candidates) == 0 {
		return UntrustedOwnerStatePlan{}, errors.New("no candidate owners")
	}
	if len(candidates) > maxMixedReadEvents {
		return UntrustedOwnerStatePlan{}, errors.New("candidate count exceeds inspection budget")
	}
	if len(records) > maxMixedReadEvents {
		return UntrustedOwnerStatePlan{}, errors.New("history count exceeds inspection budget")
	}
	used := 0
	for _, record := range records {
		// A v3 acceptance uses a distinct logical time. The current plan's
		// RequestedAt is the v2 preparation time and cannot represent it safely.
		if record.V3 != nil || record.V4 != nil {
			return UntrustedOwnerStatePlan{}, errors.New("v3 admission state requires reconciliation")
		}
		var err error
		used, err = countMixedRecordBytes(used, record)
		if err != nil {
			return UntrustedOwnerStatePlan{}, errors.New("history exceeds inspection budget")
		}
	}
	inspection, err := InspectMixedHistory(head, records, candidates)
	if err != nil {
		return UntrustedOwnerStatePlan{}, err
	}
	seen := make(map[string]bool, len(candidates))
	knownAtEvent := make(map[string]bool, len(candidates))
	unfinished := make(map[string]int, len(candidates))
	for _, record := range records {
		if record.V1 != nil {
			seen[record.V1.OwnerID] = true
			switch record.V1.Kind {
			case "consent_granted":
				if unfinished[record.V1.OwnerID] != 0 {
					return UntrustedOwnerStatePlan{}, errors.New("grant while send remains unfinished")
				}
				knownAtEvent[record.V1.OwnerID] = true
			case "consent_withdrawn":
				knownAtEvent[record.V1.OwnerID] = true
			case "send_started":
				if !knownAtEvent[record.V1.OwnerID] {
					return UntrustedOwnerStatePlan{}, errors.New("send has unknown consent baseline")
				}
				unfinished[record.V1.OwnerID]++
			case "send_completed":
				if !knownAtEvent[record.V1.OwnerID] {
					return UntrustedOwnerStatePlan{}, errors.New("send has unknown consent baseline")
				}
				unfinished[record.V1.OwnerID]--
			}
		} else if record.V2 != nil {
			seen[record.V2.OwnerID] = true
		}
	}
	consents := make(map[string]string, len(candidates))
	for _, event := range inspection.ConsentEvents {
		if event.Kind == "consent_withdrawn" {
			consents[event.OwnerID] = ""
		} else {
			consents[event.OwnerID] = event.PolicyVersion
		}
	}
	withdrawals := make(map[string]UntrustedWithdrawal, len(inspection.Withdrawals))
	for _, withdrawal := range inspection.Withdrawals {
		withdrawals[withdrawal.OwnerID] = withdrawal
	}
	plan := UntrustedOwnerStatePlan{Head: head, Owners: make([]UntrustedOwnerState, 0, len(candidates))}
	for _, owner := range candidates {
		consent, known := consents[owner]
		if !seen[owner] || !known {
			return UntrustedOwnerStatePlan{}, errors.New("candidate owner or consent baseline unknown")
		}
		state := UntrustedOwnerState{OwnerID: owner, ConsentVersion: consent}
		if withdrawal, ok := withdrawals[owner]; ok {
			state.WithdrawalRequested = true
			state.WithdrawalCompleted = withdrawal.Completed
			state.RequestOperationID = withdrawal.RequestOperationID
			state.RequestedAt = withdrawal.RequestedAt
		}
		plan.Owners = append(plan.Owners, state)
	}
	return plan, nil
}
