package restoreevidence

import (
	"errors"
	"fmt"
	"time"
)

// MixedRecord is an offline envelope, not a persisted format. Version 1 must
// contain only V1; version 2 must contain only V2. The trusted event source and
// the mapping of existing unversioned v1 records to this envelope are not yet
// implemented.
type MixedRecord struct {
	Version uint32
	V1      *Entry
	V2      *WithdrawalV2
	V3      *AdmissionV3
	V4      *CompletionV4
}

type UntrustedWithdrawal struct {
	OwnerID, RequestOperationID, RequestedAt string
	Completed                                bool
}

// UntrustedMixedInspection contains only facts extracted from the supplied
// records. It must not be used to authorize DB changes, withdrawal acceptance,
// or publication: head freshness, the event source, owner identity, candidate
// snapshot, and external send completion have not been independently verified.
// Consent events are returned in order; no consent baseline is inferred.
type UntrustedMixedInspection struct {
	Withdrawals   []UntrustedWithdrawal
	ConsentEvents []Entry
	Admissions    []AdmissionV3
	Completions   []CompletionV4
}

// InspectMixedHistory performs a structural, offline inspection only. Owners
// are checked one way: every event owner must occur exactly once in the supplied
// list; a candidate-only owner is not reconciled. The input head is untrusted.
// No partial inspection is returned on error.
func InspectMixedHistory(head Head, records []MixedRecord, candidateOwners []string) (UntrustedMixedInspection, error) {
	var result UntrustedMixedInspection
	if !validID(head.LedgerID) || head.Generation == 0 || !validDigest(head.Digest) || uint64(len(records)) != head.Generation {
		return UntrustedMixedInspection{}, errors.New("invalid or incomplete mixed head")
	}
	owners := make(map[string]bool, len(candidateOwners))
	for _, owner := range candidateOwners {
		if !validID(owner) || owners[owner] {
			return UntrustedMixedInspection{}, errors.New("invalid or duplicate candidate owner")
		}
		owners[owner] = true
	}
	type sendStart struct{ owner, policy string }
	starts := make(map[string]sendStart)
	finished := make(map[string]bool)
	unfinishedByOwner := make(map[string]int)
	// An absent owner has an unknown baseline; an empty version is an explicit
	// withdrawal. The real consent record has one granted version per owner.
	consentVersion := make(map[string]string)
	operations := make(map[string]bool, len(records))
	requests := make(map[string]int)
	ownerRequests := make(map[string]bool)
	admissions := make(map[string]bool)
	previous := ""
	for i, record := range records {
		var ledger, owner, operation, prior, digest string
		var generation uint64
		switch {
		case record.Version == 1 && record.V1 != nil && record.V2 == nil && record.V3 == nil && record.V4 == nil:
			e := *record.V1
			ledger, owner, operation, prior, digest, generation = e.LedgerID, e.OwnerID, e.OperationID, e.Previous, e.Digest, e.Generation
			if !validDigest(digest) || Digest(e) != digest {
				return UntrustedMixedInspection{}, fmt.Errorf("invalid v1 digest at %d", i+1)
			}
		case record.Version == 2 && record.V1 == nil && record.V2 != nil && record.V3 == nil && record.V4 == nil && record.V2.Version == 2:
			e := *record.V2
			ledger, owner, operation, prior, digest, generation = e.LedgerID, e.OwnerID, e.OperationID, e.Previous, e.Digest, e.Generation
			if !validDigest(digest) || WithdrawalV2Digest(e) != digest {
				return UntrustedMixedInspection{}, fmt.Errorf("invalid v2 digest at %d", i+1)
			}
		case record.Version == 3 && record.V1 == nil && record.V2 == nil && record.V3 != nil && record.V4 == nil:
			e := *record.V3
			ledger, owner, operation, prior, digest, generation = e.LedgerID, e.OwnerID, e.OperationID, e.Previous, e.Digest, e.Generation
			if !validAdmissionV3(e) {
				return UntrustedMixedInspection{}, fmt.Errorf("invalid v3 event at %d", i+1)
			}
		case record.Version == 4 && record.V1 == nil && record.V2 == nil && record.V3 == nil && record.V4 != nil:
			e := *record.V4
			ledger, owner, operation, prior, digest, generation = e.LedgerID, e.OwnerID, e.OperationID, e.Previous, e.Digest, e.Generation
			if !validCompletionV4(e) {
				return UntrustedMixedInspection{}, fmt.Errorf("invalid v4 event at %d", i+1)
			}
		default:
			return UntrustedMixedInspection{}, fmt.Errorf("invalid mixed version or payload at %d", i+1)
		}
		if ledger != head.LedgerID || generation != uint64(i)+1 || prior != previous || !validID(owner) || !owners[owner] || !validID(operation) || operations[operation] {
			return UntrustedMixedInspection{}, fmt.Errorf("invalid mixed identity or sequence at %d", i+1)
		}
		operations[operation] = true
		if record.Version == 1 {
			e := *record.V1
			switch e.Kind {
			case "consent_granted", "consent_withdrawn":
				if e.PolicyVersion == "" || e.RelatedOperationID != "" || (e.Kind == "consent_granted" && ownerRequests[owner]) {
					return UntrustedMixedInspection{}, errors.New("unsupported consent event or ordering")
				}
				version, known := consentVersion[owner]
				if e.Kind == "consent_granted" && known && version == "" && unfinishedByOwner[owner] != 0 {
					return UntrustedMixedInspection{}, errors.New("regrant precedes completion of a send after withdrawal")
				}
				if e.Kind == "consent_withdrawn" {
					consentVersion[owner] = ""
				} else {
					consentVersion[owner] = e.PolicyVersion
				}
				result.ConsentEvents = append(result.ConsentEvents, e)
			case "send_started":
				version, known := consentVersion[owner]
				if e.PolicyVersion == "" || e.RelatedOperationID != "" || ownerRequests[owner] || (known && version != e.PolicyVersion) {
					return UntrustedMixedInspection{}, errors.New("invalid send start or withdrawal ordering")
				}
				starts[operation] = sendStart{owner, e.PolicyVersion}
				unfinishedByOwner[owner]++
			case "send_completed":
				if !validID(e.RelatedOperationID) || e.PolicyVersion == "" || starts[e.RelatedOperationID] != (sendStart{owner, e.PolicyVersion}) || finished[e.RelatedOperationID] {
					return UntrustedMixedInspection{}, errors.New("send completion lacks a unique matching start")
				}
				finished[e.RelatedOperationID] = true
				unfinishedByOwner[owner]--
			case "withdrawal_requested", "withdrawal_completed":
				return UntrustedMixedInspection{}, errors.New("v1 withdrawal lacks request time")
			default:
				return UntrustedMixedInspection{}, errors.New("unknown v1 event")
			}
		} else if record.Version == 2 {
			e := *record.V2
			timestamp, err := time.Parse(time.RFC3339Nano, e.RequestedAt)
			if err != nil || timestamp.IsZero() || timestamp.Location() != time.UTC || timestamp.Format(time.RFC3339Nano) != e.RequestedAt {
				return UntrustedMixedInspection{}, errors.New("invalid canonical UTC request time")
			}
			switch e.Kind {
			case "withdrawal_requested":
				if e.RequestOperationID != "" || ownerRequests[owner] {
					return UntrustedMixedInspection{}, errors.New("duplicate withdrawal or unexpected request reference")
				}
				if unfinishedByOwner[owner] != 0 {
					return UntrustedMixedInspection{}, errors.New("withdrawal precedes completion of a send")
				}
				ownerRequests[owner] = true
				requests[operation] = len(result.Withdrawals)
				result.Withdrawals = append(result.Withdrawals, UntrustedWithdrawal{OwnerID: owner, RequestOperationID: operation, RequestedAt: e.RequestedAt})
			case "withdrawal_completed":
				index, ok := requests[e.RequestOperationID]
				if !validID(e.RequestOperationID) || !ok || admissions[e.RequestOperationID] || e.RequestOperationID == operation || result.Withdrawals[index].OwnerID != owner || result.Withdrawals[index].RequestedAt != e.RequestedAt || result.Withdrawals[index].Completed {
					return UntrustedMixedInspection{}, errors.New("completion lacks a unique matching withdrawal request")
				}
				result.Withdrawals[index].Completed = true
			default:
				return UntrustedMixedInspection{}, errors.New("unknown v2 event")
			}
		} else if record.Version == 3 {
			e := *record.V3
			index, ok := requests[e.PreparationOperationID]
			if !ok || result.Withdrawals[index].OwnerID != owner || result.Withdrawals[index].Completed || admissions[e.PreparationOperationID] {
				return UntrustedMixedInspection{}, errors.New("admission lacks an active matching preparation")
			}
			parent := records[e.PreparationGeneration-1]
			if parent.Version != 2 || parent.V2 == nil || parent.V2.Kind != "withdrawal_requested" || parent.V2.OperationID != e.PreparationOperationID || parent.V2.OwnerID != owner || parent.V2.Digest != e.PreparationDigest {
				return UntrustedMixedInspection{}, errors.New("admission parent mismatch")
			}
			preparedAt, _ := time.Parse(time.RFC3339Nano, parent.V2.RequestedAt)
			logicalAt, _ := time.Parse(time.RFC3339Nano, e.LogicalAt)
			if logicalAt.Before(preparedAt) {
				return UntrustedMixedInspection{}, errors.New("admission precedes preparation")
			}
			admissions[e.PreparationOperationID] = true
			result.Admissions = append(result.Admissions, e)
		} else {
			e := *record.V4
			index, ok := requests[e.RequestOperationID]
			if !ok || result.Withdrawals[index].OwnerID != owner || result.Withdrawals[index].Completed || !admissions[e.RequestOperationID] {
				return UntrustedMixedInspection{}, errors.New("completion lacks admitted withdrawal")
			}
			parent := records[e.AdmissionGeneration-1]
			if parent.Version != 3 || parent.V3 == nil || parent.V3.OwnerID != owner || parent.V3.OperationID != e.AdmissionOperationID || parent.V3.PreparationOperationID != e.RequestOperationID || parent.V3.Digest != e.AdmissionDigest {
				return UntrustedMixedInspection{}, errors.New("completion admission mismatch")
			}
			logical, _ := time.Parse(time.RFC3339Nano, parent.V3.LogicalAt)
			eligible, _ := time.Parse(time.RFC3339Nano, e.EligibleAt)
			if !eligible.After(logical) {
				return UntrustedMixedInspection{}, errors.New("completion eligibility precedes admission")
			}
			result.Withdrawals[index].Completed = true
			result.Completions = append(result.Completions, e)
		}
		previous = digest
	}
	for id := range starts {
		if !finished[id] {
			return UntrustedMixedInspection{}, errors.New("send outcome remains unresolved")
		}
	}
	if previous != head.Digest {
		return UntrustedMixedInspection{}, errors.New("mixed history head mismatch")
	}
	return result, nil
}
