package restoreevidence

import (
	"fmt"
	"reflect"
	"testing"
)

func TestInspectMixedHistoryTracksExplicitConsentPerOwner(t *testing.T) {
	revoked := mixedFixture()
	revoked[0].V1.Kind = "consent_withdrawn"
	if _, err := InspectMixedHistory(sealMixed(revoked), revoked, []string{mixedOwner}); err == nil {
		t.Fatal("send after explicit withdrawal accepted")
	}
	regranted := mixedFixture()
	regranted[0].V1.Kind = "consent_withdrawn"
	regrant := *regranted[0].V1
	regrant.Kind = "consent_granted"
	regrant.OperationID = "ffffffffffffffffffffffffffffffff"
	regranted = append(regranted[:1], append([]MixedRecord{{Version: 1, V1: &regrant}}, regranted[1:]...)...)
	if _, err := InspectMixedHistory(sealMixed(regranted), regranted, []string{mixedOwner}); err != nil {
		t.Fatalf("send after explicit regrant rejected: %v", err)
	}
	other := mixedFixture()
	other[0].V1.Kind = "consent_withdrawn"
	other[1].V1.OwnerID, other[2].V1.OwnerID = mixedOther, mixedOther
	if _, err := InspectMixedHistory(sealMixed(other), other, []string{mixedOwner, mixedOther}); err != nil {
		t.Fatalf("another owner's send rejected: %v", err)
	}
	differentVersion := mixedFixture()
	differentVersion[0].V1.Kind = "consent_withdrawn"
	differentVersion[1].V1.PolicyVersion, differentVersion[2].V1.PolicyVersion = "v2", "v2"
	if _, err := InspectMixedHistory(sealMixed(differentVersion), differentVersion, []string{mixedOwner}); err == nil {
		t.Fatal("withdrawal did not invalidate other versions")
	}
	wrongGrant := mixedFixture()
	wrongGrant[1].V1.PolicyVersion, wrongGrant[2].V1.PolicyVersion = "v2", "v2"
	if _, err := InspectMixedHistory(sealMixed(wrongGrant), wrongGrant, []string{mixedOwner}); err == nil {
		t.Fatal("send did not match the known granted version")
	}
	newGrant := mixedFixture()
	newGrant[0].V1.Kind = "consent_withdrawn"
	newGrantRecord := *newGrant[0].V1
	newGrantRecord.Kind, newGrantRecord.PolicyVersion = "consent_granted", "v2"
	newGrantRecord.OperationID = "ffffffffffffffffffffffffffffffff"
	newGrant[1].V1.PolicyVersion, newGrant[2].V1.PolicyVersion = "v2", "v2"
	newGrant = append(newGrant[:1], append([]MixedRecord{{Version: 1, V1: &newGrantRecord}}, newGrant[1:]...)...)
	if _, err := InspectMixedHistory(sealMixed(newGrant), newGrant, []string{mixedOwner}); err != nil {
		t.Fatalf("send after grant of another version rejected: %v", err)
	}
	unknownBaseline := mixedFixture()
	unknownBaseline = unknownBaseline[1:]
	if _, err := InspectMixedHistory(sealMixed(unknownBaseline), unknownBaseline, []string{mixedOwner}); err != nil {
		t.Fatalf("unknown baseline must not be invented: %v", err)
	}
}

func TestInspectMixedHistoryRegrantWaitsForOwnerSend(t *testing.T) {
	fixture := mixedFixture()
	withdraw := *fixture[0].V1
	withdraw.Kind = "consent_withdrawn"
	regrant := withdraw
	regrant.Kind = "consent_granted"
	regrant.OperationID = "ffffffffffffffffffffffffffffffff"
	bad := []MixedRecord{fixture[1], {Version: 1, V1: &withdraw}, {Version: 1, V1: &regrant}, fixture[2]}
	if _, err := InspectMixedHistory(sealMixed(bad), bad, []string{mixedOwner}); err == nil {
		t.Fatal("regrant before the owner's send completed was accepted")
	}
	completed := []MixedRecord{fixture[1], {Version: 1, V1: &withdraw}, fixture[2], {Version: 1, V1: &regrant}}
	if _, err := InspectMixedHistory(sealMixed(completed), completed, []string{mixedOwner}); err != nil {
		t.Fatalf("regrant after the owner's send completed rejected: %v", err)
	}
	other := mixedFixture()
	other[1].V1.OwnerID, other[2].V1.OwnerID = mixedOther, mixedOther
	otherOwnerPending := []MixedRecord{other[1], {Version: 1, V1: &withdraw}, {Version: 1, V1: &regrant}, other[2]}
	if _, err := InspectMixedHistory(sealMixed(otherOwnerPending), otherOwnerPending, []string{mixedOwner, mixedOther}); err != nil {
		t.Fatalf("another owner's pending send blocked regrant: %v", err)
	}
}

func TestInspectMixedHistoryManyIndependentOwners(t *testing.T) {
	const count = 500
	owners := make([]string, 0, count)
	records := make([]MixedRecord, 0, count*3)
	for i := 0; i < count; i++ {
		owner := fmt.Sprintf("%032x", i+1)
		startID := fmt.Sprintf("%032x", i*3+1)
		finishID := fmt.Sprintf("%032x", i*3+2)
		requestID := fmt.Sprintf("%032x", i*3+3)
		owners = append(owners, owner)
		records = append(records,
			MixedRecord{Version: 1, V1: &Entry{LedgerID: mixedLedger, OwnerID: owner, OperationID: startID, Kind: "send_started", PolicyVersion: "v1"}},
			MixedRecord{Version: 1, V1: &Entry{LedgerID: mixedLedger, OwnerID: owner, OperationID: finishID, Kind: "send_completed", PolicyVersion: "v1", RelatedOperationID: startID}},
			MixedRecord{Version: 2, V2: &WithdrawalV2{Version: 2, LedgerID: mixedLedger, OwnerID: owner, OperationID: requestID, Kind: "withdrawal_requested", RequestedAt: "2026-11-24T15:00:00Z"}},
		)
	}
	got, err := InspectMixedHistory(sealMixed(records), records, owners)
	if err != nil || len(got.Withdrawals) != count {
		t.Fatalf("independent owner histories failed: %d, %v", len(got.Withdrawals), err)
	}
}

const mixedLedger = "0123456789abcdef0123456789abcdef"
const mixedOwner = "fedcba9876543210fedcba9876543210"
const mixedOther = "11111111111111111111111111111111"

func mixedFixture() []MixedRecord {
	v1 := func(id, kind, policy, related string) MixedRecord {
		return MixedRecord{Version: 1, V1: &Entry{LedgerID: mixedLedger, OwnerID: mixedOwner, OperationID: id, Kind: kind, PolicyVersion: policy, RelatedOperationID: related}}
	}
	v2 := func(id, kind, request string) MixedRecord {
		return MixedRecord{Version: 2, V2: &WithdrawalV2{Version: 2, LedgerID: mixedLedger, OwnerID: mixedOwner, OperationID: id, Kind: kind, RequestOperationID: request, RequestedAt: "2026-11-24T15:00:00Z"}}
	}
	return []MixedRecord{
		v1("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "consent_granted", "v1", ""),
		v1("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "send_started", "v1", ""),
		v1("cccccccccccccccccccccccccccccccc", "send_completed", "v1", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
		v2("dddddddddddddddddddddddddddddddd", "withdrawal_requested", ""),
		v2("eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "withdrawal_completed", "dddddddddddddddddddddddddddddddd"),
	}
}

func sealMixed(records []MixedRecord) Head {
	previous := ""
	for i := range records {
		if records[i].V1 != nil {
			e := records[i].V1
			e.Generation, e.Previous = uint64(i)+1, previous
			e.Digest = Digest(*e)
			previous = e.Digest
		} else if records[i].V2 != nil {
			e := records[i].V2
			e.Generation, e.Previous = uint64(i)+1, previous
			e.Digest = WithdrawalV2Digest(*e)
			previous = e.Digest
		}
	}
	return Head{LedgerID: mixedLedger, Generation: uint64(len(records)), Digest: previous}
}

func TestInspectMixedHistoryExtractsOnlyUntrustedEvidence(t *testing.T) {
	records := mixedFixture()
	head := sealMixed(records)
	got, err := InspectMixedHistory(head, records, []string{mixedOwner, mixedOther})
	if err != nil {
		t.Fatal(err)
	}
	want := UntrustedMixedInspection{
		Withdrawals:   []UntrustedWithdrawal{{OwnerID: mixedOwner, RequestOperationID: records[3].V2.OperationID, RequestedAt: records[3].V2.RequestedAt, Completed: true}},
		ConsentEvents: []Entry{*records[0].V1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected inspection: %#v", got)
	}
	pending := records[:4]
	got, err = InspectMixedHistory(sealMixed(pending), pending, []string{mixedOwner})
	if err != nil || len(got.Withdrawals) != 1 || got.Withdrawals[0].Completed {
		t.Fatalf("pending withdrawal was not retained: %#v, %v", got, err)
	}
}

func TestInspectMixedHistoryRejectsInvalidEvidenceWithoutPartialResults(t *testing.T) {
	cases := map[string]func([]MixedRecord) []MixedRecord{
		"unknown envelope version":          func(r []MixedRecord) []MixedRecord { r[1].Version = 3; return r },
		"v2 inside v1 envelope":             func(r []MixedRecord) []MixedRecord { r[3].Version = 1; return r },
		"both payloads":                     func(r []MixedRecord) []MixedRecord { r[0].V2 = r[3].V2; return r },
		"unknown inner version":             func(r []MixedRecord) []MixedRecord { r[3].V2.Version = 3; return r },
		"v1 and v2 operation collision":     func(r []MixedRecord) []MixedRecord { r[3].V2.OperationID = r[0].V1.OperationID; return r },
		"completion points to v1 operation": func(r []MixedRecord) []MixedRecord { r[4].V2.RequestOperationID = r[0].V1.OperationID; return r },
		"unmatched send":                    func(r []MixedRecord) []MixedRecord { return append(r[:2], r[3:]...) },
		"unmatched last send":               func(r []MixedRecord) []MixedRecord { return r[:2] },
		"send after withdrawal":             func(r []MixedRecord) []MixedRecord { return []MixedRecord{r[3], r[1], r[2], r[4]} },
		"completion before request":         func(r []MixedRecord) []MixedRecord { return []MixedRecord{r[0], r[1], r[2], r[4], r[3]} },
		"send completion used as request":   func(r []MixedRecord) []MixedRecord { r[4].V2.RequestOperationID = r[2].V1.OperationID; return r },
		"unknown v1 event":                  func(r []MixedRecord) []MixedRecord { r[0].V1.Kind = "unknown"; return r },
		"untimed v1 withdrawal":             func(r []MixedRecord) []MixedRecord { r[0].V1.Kind = "withdrawal_requested"; return r },
		"unknown v2 event":                  func(r []MixedRecord) []MixedRecord { r[3].V2.Kind = "unknown"; return r },
		"invalid time":                      func(r []MixedRecord) []MixedRecord { r[3].V2.RequestedAt = "2026-11-25T00:00:00+09:00"; return r },
		"different completion time":         func(r []MixedRecord) []MixedRecord { r[4].V2.RequestedAt = "2026-11-24T15:00:01Z"; return r },
		"wrong completion owner":            func(r []MixedRecord) []MixedRecord { r[4].V2.OwnerID = mixedOther; return r },
		"duplicate owner request": func(r []MixedRecord) []MixedRecord {
			r[4].V2.Kind = "withdrawal_requested"
			r[4].V2.RequestOperationID = ""
			return r
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			records := mutate(mixedFixture())
			head := sealMixed(records)
			got, err := InspectMixedHistory(head, records, []string{mixedOwner, mixedOther})
			if err == nil || !reflect.DeepEqual(got, UntrustedMixedInspection{}) {
				t.Fatalf("invalid history yielded output: %#v, %v", got, err)
			}
		})
	}
	records := mixedFixture()
	head := sealMixed(records)
	for name, tc := range map[string]struct {
		head    Head
		records []MixedRecord
		owners  []string
	}{
		"missing event":   {head, records[:4], []string{mixedOwner}},
		"empty history":   {Head{LedgerID: mixedLedger}, nil, []string{mixedOwner}},
		"missing owner":   {head, records, []string{mixedOther}},
		"duplicate owner": {head, records, []string{mixedOwner, mixedOwner}},
		"wrong head":      {Head{LedgerID: mixedLedger, Generation: 5, Digest: records[0].V1.Digest}, records, []string{mixedOwner}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := InspectMixedHistory(tc.head, tc.records, tc.owners)
			if err == nil || !reflect.DeepEqual(got, UntrustedMixedInspection{}) {
				t.Fatalf("invalid history yielded output: %#v, %v", got, err)
			}
		})
	}
	records[3].V2.RequestedAt = "2026-11-25T00:00:00Z"
	if _, err := InspectMixedHistory(head, records, []string{mixedOwner}); err == nil {
		t.Fatal("tampering accepted")
	}
	records = mixedFixture()
	head = sealMixed(records)
	records[3].V2.Previous = records[0].V1.Digest
	records[3].V2.Digest = WithdrawalV2Digest(*records[3].V2)
	records[4].V2.Previous = records[3].V2.Digest
	records[4].V2.Digest = WithdrawalV2Digest(*records[4].V2)
	head.Digest = records[4].V2.Digest
	if _, err := InspectMixedHistory(head, records, []string{mixedOwner}); err == nil {
		t.Fatal("rehashed mixed history with a broken previous link accepted")
	}
}
