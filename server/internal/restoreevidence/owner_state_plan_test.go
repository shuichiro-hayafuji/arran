package restoreevidence

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestPlanOwnerStatesRequiresCompleteExplicitState(t *testing.T) {
	records := mixedFixture()
	head := sealMixed(records)
	plan, err := PlanOwnerStates(head, records, []string{mixedOwner})
	if err != nil {
		t.Fatal(err)
	}
	want := UntrustedOwnerStatePlan{Head: head, Owners: []UntrustedOwnerState{{OwnerID: mixedOwner, ConsentVersion: "v1", WithdrawalRequested: true, WithdrawalCompleted: true, RequestOperationID: records[3].V2.OperationID, RequestedAt: records[3].V2.RequestedAt}}}
	if !reflect.DeepEqual(plan, want) {
		t.Fatalf("unexpected plan: %+v", plan)
	}

	pending := records[:4]
	plan, err = PlanOwnerStates(sealMixed(pending), pending, []string{mixedOwner})
	if err != nil || len(plan.Owners) != 1 || !plan.Owners[0].WithdrawalRequested || plan.Owners[0].WithdrawalCompleted {
		t.Fatalf("pending withdrawal: %+v %v", plan, err)
	}
	onlyConsent := mixedFixture()[:1]
	plan, err = PlanOwnerStates(sealMixed(onlyConsent), onlyConsent, []string{mixedOwner})
	if err != nil || plan.Owners[0].WithdrawalRequested || plan.Owners[0].ConsentVersion != "v1" {
		t.Fatalf("active plan: %+v %v", plan, err)
	}
	onlyConsent[0].V1.Kind = "consent_withdrawn"
	plan, err = PlanOwnerStates(sealMixed(onlyConsent), onlyConsent, []string{mixedOwner})
	if err != nil || plan.Owners[0].ConsentVersion != "" {
		t.Fatalf("explicit withdrawal: %+v %v", plan, err)
	}
}

func TestPlanOwnerStatesRejectsGrantWhileSendPending(t *testing.T) {
	f := mixedFixture()
	grant := *f[0].V1
	grant.OperationID = "ffffffffffffffffffffffffffffffff"
	grant.PolicyVersion = "v2"
	r := []MixedRecord{f[0], f[1], {Version: 1, V1: &grant}, f[2]}
	got, err := PlanOwnerStates(sealMixed(r), r, []string{mixedOwner})
	if err == nil || !reflect.DeepEqual(got, UntrustedOwnerStatePlan{}) {
		t.Fatalf("grant during send accepted: %+v %v", got, err)
	}
}

func TestPlanOwnerStatesEnforcesBudgets(t *testing.T) {
	r := mixedFixture()[:1]
	r[0].V1.PolicyVersion = "v"
	head := sealMixed(r)
	used, err := countMixedRecordBytes(0, r[0])
	if err != nil {
		t.Fatal(err)
	}
	r[0].V1.PolicyVersion += strings.Repeat("x", maxMixedHistoryBytes-used)
	head = sealMixed(r)
	if _, err := PlanOwnerStates(head, r, []string{mixedOwner}); err != nil {
		t.Fatalf("within byte budget rejected: %v", err)
	}
	r[0].V1.PolicyVersion += "x"
	head = sealMixed(r)
	if got, err := PlanOwnerStates(head, r, []string{mixedOwner}); err == nil || !reflect.DeepEqual(got, UntrustedOwnerStatePlan{}) {
		t.Fatal("byte budget exceeded")
	}
	r = mixedFixture()[:1]
	head = sealMixed(r)
	owners := make([]string, 0, maxMixedReadEvents+1)
	records := make([]MixedRecord, 0, maxMixedReadEvents+1)
	for i := 0; i < maxMixedReadEvents; i++ {
		owner := fmt.Sprintf("%032x", i+1)
		owners = append(owners, owner)
		records = append(records, MixedRecord{Version: 1, V1: &Entry{LedgerID: mixedLedger, OwnerID: owner, OperationID: owner, Kind: "consent_granted", PolicyVersion: "v1"}})
	}
	head = sealMixed(records)
	if got, err := PlanOwnerStates(head, records, owners); err != nil || len(got.Owners) != maxMixedReadEvents {
		t.Fatalf("count boundary rejected: %v", err)
	}
	extraOwners := append(append([]string(nil), owners...), fmt.Sprintf("%032x", maxMixedReadEvents+1))
	if got, err := PlanOwnerStates(head, records, extraOwners); err == nil || err.Error() != "candidate count exceeds inspection budget" || !reflect.DeepEqual(got, UntrustedOwnerStatePlan{}) {
		t.Fatalf("candidate limit: %v", err)
	}
	extra := Entry{LedgerID: mixedLedger, OwnerID: owners[0], OperationID: fmt.Sprintf("%032x", maxMixedReadEvents+1), Kind: "consent_granted", PolicyVersion: "v1"}
	records = append(records, MixedRecord{Version: 1, V1: &extra})
	head = sealMixed(records)
	if got, err := PlanOwnerStates(head, records, owners); err == nil || err.Error() != "history count exceeds inspection budget" || !reflect.DeepEqual(got, UntrustedOwnerStatePlan{}) {
		t.Fatalf("history limit: %v", err)
	}
}

func TestPlanOwnerStatesRejectsUnknownWithoutPartialResult(t *testing.T) {
	t.Run("candidate-only owner", func(t *testing.T) {
		r := mixedFixture()
		got, err := PlanOwnerStates(sealMixed(r), r, []string{mixedOwner, mixedOther})
		if err == nil || !reflect.DeepEqual(got, UntrustedOwnerStatePlan{}) {
			t.Fatalf("partial result: %+v %v", got, err)
		}
	})
	t.Run("history-only owner", func(t *testing.T) {
		r := mixedFixture()
		got, err := PlanOwnerStates(sealMixed(r), r, []string{mixedOther})
		if err == nil || !reflect.DeepEqual(got, UntrustedOwnerStatePlan{}) {
			t.Fatalf("partial result: %+v %v", got, err)
		}
	})
	t.Run("duplicate owner", func(t *testing.T) {
		r := mixedFixture()
		got, err := PlanOwnerStates(sealMixed(r), r, []string{mixedOwner, mixedOwner})
		if err == nil || !reflect.DeepEqual(got, UntrustedOwnerStatePlan{}) {
			t.Fatalf("partial result: %+v %v", got, err)
		}
	})
	t.Run("unknown consent baseline", func(t *testing.T) {
		r := mixedFixture()[1:]
		got, err := PlanOwnerStates(sealMixed(r), r, []string{mixedOwner})
		if err == nil || !reflect.DeepEqual(got, UntrustedOwnerStatePlan{}) {
			t.Fatalf("unknown consent accepted: %+v %v", got, err)
		}
	})
	t.Run("unknown consent before later grant", func(t *testing.T) {
		f := mixedFixture()
		r := []MixedRecord{f[1], f[2], f[0]}
		got, err := PlanOwnerStates(sealMixed(r), r, []string{mixedOwner})
		if err == nil || !reflect.DeepEqual(got, UntrustedOwnerStatePlan{}) {
			t.Fatalf("unknown earlier consent accepted: %+v %v", got, err)
		}
	})
	t.Run("unfinished send", func(t *testing.T) {
		r := mixedFixture()[:2]
		got, err := PlanOwnerStates(sealMixed(r), r, []string{mixedOwner})
		if err == nil || !reflect.DeepEqual(got, UntrustedOwnerStatePlan{}) {
			t.Fatalf("unfinished accepted: %+v %v", got, err)
		}
	})
	t.Run("legacy withdrawal", func(t *testing.T) {
		r := mixedFixture()[:1]
		r[0].V1.Kind = "withdrawal_requested"
		got, err := PlanOwnerStates(sealMixed(r), r, []string{mixedOwner})
		if err == nil || !reflect.DeepEqual(got, UntrustedOwnerStatePlan{}) {
			t.Fatalf("untimed accepted: %+v %v", got, err)
		}
	})
	t.Run("tampered chain", func(t *testing.T) {
		r := mixedFixture()
		head := sealMixed(r)
		r[0].V1.PolicyVersion = "v2"
		got, err := PlanOwnerStates(head, r, []string{mixedOwner})
		if err == nil || !reflect.DeepEqual(got, UntrustedOwnerStatePlan{}) {
			t.Fatalf("tampering accepted: %+v %v", got, err)
		}
	})
	t.Run("empty candidates", func(t *testing.T) {
		r := mixedFixture()
		got, err := PlanOwnerStates(sealMixed(r), r, nil)
		if err == nil || !reflect.DeepEqual(got, UntrustedOwnerStatePlan{}) {
			t.Fatalf("empty plan: %+v %v", got, err)
		}
	})
}

func TestPlanOwnerStatesRetainsPerOwnerConsent(t *testing.T) {
	records := mixedFixture()[:1]
	other := *records[0].V1
	other.OwnerID = mixedOther
	other.OperationID = "ffffffffffffffffffffffffffffffff"
	other.Kind = "consent_withdrawn"
	records = append(records, MixedRecord{Version: 1, V1: &other})
	head := sealMixed(records)
	plan, err := PlanOwnerStates(head, records, []string{mixedOther, mixedOwner})
	if err != nil || len(plan.Owners) != 2 || plan.Owners[0].OwnerID != mixedOther || plan.Owners[0].ConsentVersion != "" || plan.Owners[1].OwnerID != mixedOwner || plan.Owners[1].ConsentVersion != "v1" {
		t.Fatalf("mixed owners: %+v %v", plan, err)
	}
}
