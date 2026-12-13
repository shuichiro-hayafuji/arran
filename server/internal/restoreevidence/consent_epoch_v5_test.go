package restoreevidence

import (
	"fmt"
	"testing"
)

func TestConsentEpochV5ReceiptAfterLaterWithdrawal(t *testing.T) {
	ledger := "0123456789abcdef0123456789abcdef"
	a := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	b := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	var history []ConsentEpochV5
	add := func(owner, kind, policy, related string, epoch uint64) ConsentEpochV5 {
		e := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: fmt.Sprintf("%032x", len(history)+1), Kind: kind, PolicyVersion: policy, RelatedOperationID: related, ExpectedEpoch: epoch, Generation: uint64(len(history) + 1)}
		if len(history) > 0 {
			e.Previous = history[len(history)-1].Digest
		}
		e.Digest = ConsentEpochV5Digest(e)
		history = append(history, e)
		return e
	}
	add(a, "consent_granted", "v1", "", 0)
	start := add(a, "send_started", "v1", "", 1)
	add(a, "consent_withdrawn", "v1", "", 1)
	add(b, "consent_granted", "v1", "", 0)
	add(a, "send_completed", "v1", start.OperationID, 1)
	granted := add(a, "consent_granted", "v1", "", 2)
	add(a, "consent_withdrawn", "v1", "", 3)
	head := Head{LedgerID: ledger, Generation: uint64(len(history)), Digest: history[len(history)-1].Digest}
	if err := ConfirmConsentEpochV5(head, history, granted); err != nil {
		t.Fatalf("prior receipt after later withdrawal: %v", err)
	}
	wrong := granted
	wrong.OwnerID = b
	if ConfirmConsentEpochV5(head, history, wrong) == nil {
		t.Fatal("wrong owner accepted")
	}
	if ConfirmConsentEpochV5(head, history[:len(history)-1], granted) == nil {
		t.Fatal("incomplete history accepted")
	}
	tampered := append([]ConsentEpochV5(nil), history...)
	tampered[1].Version = 1
	if ConfirmConsentEpochV5(head, tampered, granted) == nil {
		t.Fatal("mixed version accepted")
	}
}

func TestConsentEpochV5RejectsOldPreparedRequests(t *testing.T) {
	ledger := "0123456789abcdef0123456789abcdef"
	owner := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	first := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: fmt.Sprintf("%032x", 1), Kind: "consent_granted", PolicyVersion: "v1", Generation: 1}
	first.Digest = ConsentEpochV5Digest(first)
	revoke := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: fmt.Sprintf("%032x", 2), Kind: "consent_withdrawn", PolicyVersion: "v1", Generation: 2, ExpectedEpoch: 1, Previous: first.Digest}
	revoke.Digest = ConsentEpochV5Digest(revoke)
	for _, kind := range []string{"consent_granted", "send_started"} {
		old := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: fmt.Sprintf("%032x", 3), Kind: kind, PolicyVersion: "v1", Generation: 3, ExpectedEpoch: 1, Previous: revoke.Digest}
		old.Digest = ConsentEpochV5Digest(old)
		history := []ConsentEpochV5{first, revoke, old}
		head := Head{LedgerID: ledger, Generation: 3, Digest: old.Digest}
		if ConfirmConsentEpochV5(head, history, old) == nil {
			t.Fatalf("old %s accepted", kind)
		}
	}
	regrant := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: fmt.Sprintf("%032x", 4), Kind: "consent_granted", PolicyVersion: "v1", Generation: 3, ExpectedEpoch: 2, Previous: revoke.Digest}
	regrant.Digest = ConsentEpochV5Digest(regrant)
	stale := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: fmt.Sprintf("%032x", 5), Kind: "send_started", PolicyVersion: "v1", Generation: 4, ExpectedEpoch: 1, Previous: regrant.Digest}
	stale.Digest = ConsentEpochV5Digest(stale)
	if ConfirmConsentEpochV5(Head{LedgerID: ledger, Generation: 4, Digest: stale.Digest}, []ConsentEpochV5{first, revoke, regrant, stale}, stale) == nil {
		t.Fatal("old send accepted after reconsent")
	}

}

func TestConsentEpochV5WithdrawalBeforeGrantAndAllVersions(t *testing.T) {
	ledger := "0123456789abcdef0123456789abcdef"
	owner := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var history []ConsentEpochV5
	add := func(kind, policy string, epoch uint64) ConsentEpochV5 {
		e := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: fmt.Sprintf("%032x", len(history)+1), Kind: kind, PolicyVersion: policy, ExpectedEpoch: epoch, Generation: uint64(len(history) + 1)}
		if len(history) > 0 {
			e.Previous = history[len(history)-1].Digest
		}
		e.Digest = ConsentEpochV5Digest(e)
		history = append(history, e)
		return e
	}
	add("consent_withdrawn", "v0", 0)
	add("consent_granted", "v1", 1)
	add("consent_granted", "v2", 2)
	last := add("consent_withdrawn", "old-description", 3)
	h := Head{LedgerID: ledger, Generation: uint64(len(history)), Digest: last.Digest}
	if ConfirmConsentEpochV5(h, history, last) != nil {
		t.Fatal("ungranted withdrawal, policy update or cross-version withdrawal rejected")
	}
}

func TestConsentEpochV5RejectsSendWithoutMatchingConsentAtCurrentEpoch(t *testing.T) {
	ledger := "0123456789abcdef0123456789abcdef"
	owner := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, scenario := range []struct {
		name   string
		prefix []struct {
			kind, policy string
			epoch        uint64
		}
		sendEpoch  uint64
		sendPolicy string
	}{
		{name: "never consented", sendEpoch: 0, sendPolicy: "v1"},
		{name: "withdrawn", prefix: []struct {
			kind, policy string
			epoch        uint64
		}{{"consent_granted", "v1", 0}, {"consent_withdrawn", "v1", 1}}, sendEpoch: 2, sendPolicy: "v1"},
		{name: "different policy", prefix: []struct {
			kind, policy string
			epoch        uint64
		}{{"consent_granted", "v1", 0}}, sendEpoch: 1, sendPolicy: "v2"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var history []ConsentEpochV5
			add := func(kind, policy string, epoch uint64) ConsentEpochV5 {
				e := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: fmt.Sprintf("%032x", len(history)+1), Kind: kind, PolicyVersion: policy, ExpectedEpoch: epoch, Generation: uint64(len(history) + 1)}
				if len(history) > 0 {
					e.Previous = history[len(history)-1].Digest
				}
				e.Digest = ConsentEpochV5Digest(e)
				history = append(history, e)
				return e
			}
			for _, p := range scenario.prefix {
				add(p.kind, p.policy, p.epoch)
			}
			send := add("send_started", scenario.sendPolicy, scenario.sendEpoch)
			if ConfirmConsentEpochV5(Head{LedgerID: ledger, Generation: uint64(len(history)), Digest: send.Digest}, history, send) == nil {
				t.Fatal("send without current matching consent accepted")
			}
		})
	}
}

func TestConsentEpochV5ReplayPreservesLastCompletionSlot(t *testing.T) {
	const ledger = "0123456789abcdef0123456789abcdef"
	const a = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const b = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const c = "cccccccccccccccccccccccccccccccc"
	history := make([]ConsentEpochV5, 0, maxConsentEpochV5History)
	add := func(owner, kind, related string, epoch uint64) ConsentEpochV5 {
		generation := uint64(len(history)) + 1
		e := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: fmt.Sprintf("%032x", generation), Kind: kind, PolicyVersion: "v1", RelatedOperationID: related, ExpectedEpoch: epoch, Generation: generation}
		if len(history) != 0 {
			e.Previous = history[len(history)-1].Digest
		}
		e.Digest = ConsentEpochV5Digest(e)
		history = append(history, e)
		return e
	}
	add(a, "consent_granted", "", 0)
	add(b, "consent_granted", "", 0)
	for epoch := uint64(0); uint64(len(history)) < maxConsentEpochV5History-3; epoch++ {
		add(c, "consent_withdrawn", "", epoch)
	}
	start := add(a, "send_started", "", 1)
	if err := ConfirmConsentEpochV5(Head{LedgerID: ledger, Generation: start.Generation, Digest: start.Digest}, history, start); err != nil {
		t.Fatalf("start with a reserved completion slot rejected: %v", err)
	}
	blocked := add(b, "send_started", "", 1)
	if ConfirmConsentEpochV5(Head{LedgerID: ledger, Generation: blocked.Generation, Digest: blocked.Digest}, history, blocked) == nil {
		t.Fatal("replay accepted a start that consumed another owner's reserved slot")
	}
	history = history[:len(history)-1]
	add(b, "consent_withdrawn", "", 1)
	last := add(a, "send_completed", start.OperationID, 1)
	if err := ConfirmConsentEpochV5(Head{LedgerID: ledger, Generation: last.Generation, Digest: last.Digest}, history, last); err != nil {
		t.Fatalf("replay rejected completion in its reserved slot: %v", err)
	}
}

func TestCheckConsentEpochV5Snapshot(t *testing.T) {
	const ledger = "0123456789abcdef0123456789abcdef"
	const a = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const b = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const c = "cccccccccccccccccccccccccccccccc"
	var history []ConsentEpochV5
	add := func(owner, kind, policy, related string, epoch uint64) ConsentEpochV5 {
		generation := uint64(len(history)) + 1
		e := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: fmt.Sprintf("%032x", generation), Kind: kind, PolicyVersion: policy, RelatedOperationID: related, ExpectedEpoch: epoch, Generation: generation}
		if len(history) > 0 {
			e.Previous = history[len(history)-1].Digest
		}
		e.Digest = ConsentEpochV5Digest(e)
		history = append(history, e)
		return e
	}
	add(a, "consent_granted", "v1", "", 0)
	start := add(a, "send_started", "v1", "", 1)
	add(a, "consent_withdrawn", "v1", "", 1)
	add(b, "consent_granted", "v2", "", 0)
	last := history[len(history)-1]
	head := Head{LedgerID: ledger, Generation: last.Generation, Digest: last.Digest}
	ok := ConsentEpochV5Snapshot{
		Head: head, PendingTotal: 1,
		Owners: []ConsentEpochV5OwnerState{
			{OwnerID: b, ConsentVersion: "v2", Epoch: 1},
			{OwnerID: a, Epoch: 2, Pending: 1},
		},
	}
	if err := CheckConsentEpochV5Snapshot(head, history, ok); err != nil {
		t.Fatalf("consistent snapshot with a still-open send rejected: %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*ConsentEpochV5Snapshot)
	}{
		{"different head", func(s *ConsentEpochV5Snapshot) { s.Head.Digest = start.Digest }},
		{"missing owner", func(s *ConsentEpochV5Snapshot) { s.Owners = s.Owners[:1] }},
		{"extra owner", func(s *ConsentEpochV5Snapshot) { s.Owners = append(s.Owners, ConsentEpochV5OwnerState{OwnerID: c}) }},
		{"unknown owner", func(s *ConsentEpochV5Snapshot) { s.Owners[1].OwnerID = c }},
		{"duplicate owner", func(s *ConsentEpochV5Snapshot) { s.Owners[1] = s.Owners[0] }},
		{"old consent after withdrawal", func(s *ConsentEpochV5Snapshot) { s.Owners[1].ConsentVersion = "v1" }},
		{"wrong granted version", func(s *ConsentEpochV5Snapshot) { s.Owners[0].ConsentVersion = "v1" }},
		{"wrong epoch", func(s *ConsentEpochV5Snapshot) { s.Owners[0].Epoch = 2 }},
		{"owner counts swapped", func(s *ConsentEpochV5Snapshot) { s.Owners[0].Pending, s.Owners[1].Pending = 1, 0 }},
		{"wrong aggregate", func(s *ConsentEpochV5Snapshot) { s.PendingTotal = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := ok
			s.Owners = append([]ConsentEpochV5OwnerState(nil), ok.Owners...)
			tc.mutate(&s)
			if CheckConsentEpochV5Snapshot(head, history, s) == nil {
				t.Fatal("inconsistent snapshot accepted")
			}
		})
	}
	if CheckConsentEpochV5Snapshot(head, history[:len(history)-1], ok) == nil {
		t.Fatal("truncated history accepted")
	}
	last = add(a, "send_completed", "v1", start.OperationID, 1)
	ok.Head = Head{LedgerID: ledger, Generation: last.Generation, Digest: last.Digest}
	ok.PendingTotal = 0
	ok.Owners[1].Pending = 0
	if err := CheckConsentEpochV5Snapshot(ok.Head, history, ok); err != nil {
		t.Fatalf("snapshot at completed head rejected: %v", err)
	}
}
