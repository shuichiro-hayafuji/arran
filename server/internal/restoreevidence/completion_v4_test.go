package restoreevidence

import "testing"

func TestCompletionV4MixedHistory(t *testing.T) {
	ledger, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	p := WithdrawalV2{Version: 2, LedgerID: ledger, OwnerID: owner, OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: "withdrawal_requested", Generation: 1, RequestedAt: "2026-11-28T14:59:00Z"}
	p.Digest = WithdrawalV2Digest(p)
	a := AdmissionV3{Version: 3, LedgerID: ledger, OwnerID: owner, OperationID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Generation: 2, PreparationOperationID: p.OperationID, PreparationGeneration: 1, PreparationDigest: p.Digest, LogicalAt: "2026-11-28T14:59:30Z", Previous: p.Digest}
	a.Digest = AdmissionV3Digest(a)
	c := CompletionV4{Version: 4, LedgerID: ledger, OwnerID: owner, OperationID: "cccccccccccccccccccccccccccccccc", RequestOperationID: p.OperationID, AdmissionOperationID: a.OperationID, Generation: 3, AdmissionGeneration: 2, AdmissionDigest: a.Digest, EligibleAt: "2026-11-28T15:00:00Z", ProcessedAt: "2026-11-28T15:00:01Z", Previous: a.Digest}
	c.Digest = CompletionV4Digest(c)
	history := []MixedRecord{{Version: 2, V2: &p}, {Version: 3, V3: &a}, {Version: 4, V4: &c}}
	head := Head{LedgerID: ledger, Generation: 3, Digest: c.Digest}
	got, err := InspectMixedHistory(head, history, []string{owner})
	if err != nil || len(got.Completions) != 1 || !got.Withdrawals[0].Completed {
		t.Fatalf("valid history: %+v %v", got, err)
	}
	spoof := append([]MixedRecord(nil), history...)
	spoof[0].V4 = &c
	if _, err = InspectMixedHistory(head, spoof, []string{owner}); err == nil {
		t.Fatal("mixed payload accepted")
	}
	legacy := WithdrawalV2{Version: 2, LedgerID: ledger, OwnerID: owner, OperationID: c.OperationID, Kind: "withdrawal_completed", RequestOperationID: p.OperationID, RequestedAt: p.RequestedAt, Generation: 3, Previous: a.Digest}
	legacy.Digest = WithdrawalV2Digest(legacy)
	legacyHistory := []MixedRecord{{Version: 2, V2: &p}, {Version: 3, V3: &a}, {Version: 2, V2: &legacy}}
	if _, err = InspectMixedHistory(Head{LedgerID: ledger, Generation: 3, Digest: legacy.Digest}, legacyHistory, []string{owner}); err == nil {
		t.Fatal("legacy completion after admission accepted")
	}
	legacy.Generation = 2
	legacy.Previous = p.Digest
	legacy.Digest = WithdrawalV2Digest(legacy)
	if _, err = InspectMixedHistory(Head{LedgerID: ledger, Generation: 2, Digest: legacy.Digest}, []MixedRecord{{Version: 2, V2: &p}, {Version: 2, V2: &legacy}}, []string{owner}); err != nil {
		t.Fatal("legacy history rejected", err)
	}
	bad := c
	bad.ProcessedAt = "2026-11-28T14:59:59Z"
	bad.Digest = CompletionV4Digest(bad)
	history[2].V4 = &bad
	head.Digest = bad.Digest
	if _, err = InspectMixedHistory(head, history, []string{owner}); err == nil {
		t.Fatal("early completion accepted")
	}
}
