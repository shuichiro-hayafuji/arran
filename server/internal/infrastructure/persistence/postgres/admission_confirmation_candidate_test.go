package postgres

import (
	"context"
	"errors"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
	"os"
	"sync"
	"testing"
	"time"
)

type admissionConfirmationFake struct {
	authority *admissionFake
	fail      bool
	calls     int
}

func (a *admissionConfirmationFake) Valid(context.Context) error {
	a.calls++
	if a.fail {
		return errors.New("unknown")
	}
	return nil
}
func (a *admissionConfirmationFake) ConfirmAdmission(_ context.Context, e restoreevidence.AdmissionV3, p restoreevidence.WithdrawalV2) error {
	a.calls++
	if a.fail || a.authority.event == nil || *a.authority.event != e || a.authority.parent != p {
		return errors.New("mismatch")
	}
	return nil
}
func TestAdmissionConfirmationCutoff(t *testing.T) {
	for _, tc := range []struct{ input, want string }{{"2026-11-29T14:59:59Z", "2026-11-29T15:00:00Z"}, {"2026-11-29T15:00:00Z", "2026-11-30T15:00:00Z"}, {"2026-11-29T15:00:01Z", "2026-11-30T15:00:00Z"}} {
		in, _ := time.Parse(time.RFC3339, tc.input)
		want, _ := time.Parse(time.RFC3339, tc.want)
		if got := admissionNextCutoff(in); !got.Equal(want) {
			t.Fatalf("%v != %v", got, want)
		}
	}
}
func TestAdmissionConfirmationCandidate(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	base := context.Background()
	ctx := identity.WithUser(base, 701)
	other := identity.WithUser(base, 702)
	ledger, op, confirmation := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if err := r.RefreshWithdrawalBatchHealth(base); err != nil {
		t.Fatal(err)
	}
	p, err := r.prepareWithdrawalV2Admission(ctx, 701, ledger, op)
	if err != nil {
		t.Fatal(err)
	}
	parent := restoreevidence.WithdrawalV2{Version: 2, LedgerID: ledger, OwnerID: p.OwnerID, OperationID: op, Kind: p.Kind, RequestedAt: p.RequestedAt, Generation: 1}
	parent.Digest = restoreevidence.WithdrawalV2Digest(parent)
	if err = r.bindWithdrawalV2Attempt(ctx, p, parent); err != nil {
		t.Fatal(err)
	}
	if _, err = r.reserveWithdrawalAdmissionCandidate(ctx, p, parent, confirmation, candidateObservation{}); err != nil {
		t.Fatal(err)
	}
	a := &admissionFake{head: restoreevidence.Head{LedgerID: ledger, Generation: 1, Digest: parent.Digest}, parent: parent}
	if err = evidenceflow.ReconcileAdmission(ctx, r.AdmissionJournal(), a, p.OwnerID, op); err != nil {
		t.Fatal(err)
	}
	fake := &admissionConfirmationFake{authority: a}
	if _, err = r.recordAdmissionConfirmationCandidate(other, p.OwnerID, op, fake); err == nil || fake.calls != 0 {
		t.Fatal("other owner disclosed")
	}
	fake.fail = true
	if _, err = r.recordAdmissionConfirmationCandidate(ctx, p.OwnerID, op, fake); err == nil {
		t.Fatal("unknown accepted")
	}
	fake.fail = false
	if _, err = r.db.DB.ExecContext(base, `CREATE FUNCTION suppress_v3_confirmation() RETURNS trigger AS $$ BEGIN RETURN NULL; END $$ LANGUAGE plpgsql; CREATE TRIGGER suppress_v3_confirmation BEFORE INSERT ON withdrawal_admission_confirmations FOR EACH ROW EXECUTE FUNCTION suppress_v3_confirmation()`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.recordAdmissionConfirmationCandidate(ctx, p.OwnerID, op, fake); err == nil {
		t.Fatal("suppressed insert accepted")
	}
	if _, err = r.db.DB.ExecContext(base, `DROP TRIGGER suppress_v3_confirmation ON withdrawal_admission_confirmations; DROP FUNCTION suppress_v3_confirmation()`); err != nil {
		t.Fatal(err)
	}
	var beforeCount int
	if err = r.db.DB.QueryRowContext(base, `SELECT count(*) FROM withdrawal_admission_confirmations WHERE user_id=701`).Scan(&beforeCount); err != nil || beforeCount != 0 {
		t.Fatal("suppressed insert left candidate")
	}
	var wg sync.WaitGroup
	out := make([]admissionConfirmationCandidate, 2)
	errs := make([]error, 2)
	for i := range out {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			local := &admissionConfirmationFake{authority: a}
			out[i], errs[i] = r.recordAdmissionConfirmationCandidate(ctx, p.OwnerID, op, local)
		}(i)
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || !out[0].ConfirmedAt.Equal(out[1].ConfirmedAt) || !out[0].EligibleAt.Equal(out[1].EligibleAt) {
		t.Fatalf("retry mismatch %v %v", errs[0], errs[1])
	}
	again, err := r.recordAdmissionConfirmationCandidate(ctx, p.OwnerID, op, fake)
	if err != nil || !again.ConfirmedAt.Equal(out[0].ConfirmedAt) || !again.EligibleAt.Equal(admissionNextCutoff(again.ConfirmedAt)) {
		t.Fatalf("readback %v", err)
	}
	var count int
	if err = r.db.DB.QueryRowContext(base, `SELECT count(*) FROM withdrawal_requests WHERE user_id=701`).Scan(&count); err != nil || count != 0 {
		t.Fatal("candidate accepted withdrawal")
	}
	gate, err := r.db.DB.BeginTx(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := lockActiveWithdrawalUser(base, gate, 701); !errors.Is(err, identity.ErrWithdrawalPreparing) {
		gate.Rollback()
		t.Fatalf("prepared owner gate opened: %v", err)
	}
	gate.Rollback()
	// An old writer may append a request after candidate creation. This is a
	// contradiction, not a successful candidate readback.
	if _, err = r.db.DB.ExecContext(base, `INSERT INTO withdrawal_requests(user_id) VALUES(701)`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.recordAdmissionConfirmationCandidate(ctx, p.OwnerID, op, fake); err == nil {
		t.Fatal("old request coexistence accepted")
	}
	if _, err = r.db.DB.ExecContext(base, `DELETE FROM withdrawal_requests WHERE user_id=701`); err != nil {
		t.Fatal(err)
	}
	child := withdrawalV2Payload{OwnerID: p.OwnerID, LedgerID: p.LedgerID, OperationID: "cccccccccccccccccccccccccccccccc", RequestOperationID: p.OperationID, Kind: "withdrawal_completed", RequestedAt: p.RequestedAt}
	if err = r.prepareWithdrawalV2(ctx, child); err != nil {
		t.Fatal(err)
	}
	if _, err = r.recordAdmissionConfirmationCandidate(ctx, p.OwnerID, op, fake); err == nil {
		t.Fatal("completion intent accepted before admission")
	}
}

func TestAdmissionConfirmationCandidateCrossesJSTMidnight(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	base := context.Background()
	ctx := identity.WithUser(base, 701)
	ledger, op, confirmation := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if err := r.RefreshWithdrawalBatchHealth(base); err != nil {
		t.Fatal(err)
	}
	p, err := r.prepareWithdrawalV2Admission(ctx, 701, ledger, op)
	if err != nil {
		t.Fatal(err)
	}
	// Seed a prior-day preparation using the same database clock used to confirm.
	var previousDay time.Time
	if err = r.db.DB.QueryRowContext(base, `SELECT date_trunc('day', clock_timestamp() AT TIME ZONE 'Asia/Tokyo') AT TIME ZONE 'Asia/Tokyo' - interval '1 minute'`).Scan(&previousDay); err != nil {
		t.Fatal(err)
	}
	p.RequestedAt = previousDay.Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err = r.db.DB.ExecContext(base, `UPDATE evidence_intents SET request_time_utc=$1 WHERE user_id=701 AND operation_id=$2`, p.RequestedAt, op); err != nil {
		t.Fatal(err)
	}
	parent := restoreevidence.WithdrawalV2{Version: 2, LedgerID: ledger, OwnerID: p.OwnerID, OperationID: op, Kind: p.Kind, RequestedAt: p.RequestedAt, Generation: 1}
	parent.Digest = restoreevidence.WithdrawalV2Digest(parent)
	if err = r.bindWithdrawalV2Attempt(ctx, p, parent); err != nil {
		t.Fatal(err)
	}
	if _, err = r.reserveWithdrawalAdmissionCandidate(ctx, p, parent, confirmation, candidateObservation{}); err != nil {
		t.Fatal(err)
	}
	// The candidate is immutable in normal operation. This owner-only fixture
	// emulates an accepted preparation from the previous JST day.
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_admission_candidates DISABLE TRIGGER withdrawal_admission_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `UPDATE withdrawal_admission_candidates SET logical_at=$1 WHERE user_id=701 AND request_operation_id=$2`, previousDay, op); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(base, `ALTER TABLE withdrawal_admission_candidates ENABLE TRIGGER withdrawal_admission_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	authority := &admissionFake{head: restoreevidence.Head{LedgerID: ledger, Generation: 1, Digest: parent.Digest}, parent: parent}
	if err = evidenceflow.ReconcileAdmission(ctx, r.AdmissionJournal(), authority, p.OwnerID, op); err != nil {
		t.Fatal(err)
	}
	observed := &admissionConfirmationFake{authority: authority}
	out, err := r.recordAdmissionConfirmationCandidate(ctx, p.OwnerID, op, observed)
	if err != nil {
		t.Fatal(err)
	}
	jst := time.FixedZone("JST", 9*60*60)
	preparedDay := previousDay.In(jst)
	confirmedDay := out.ConfirmedAt.In(jst)
	if preparedDay.Year() == confirmedDay.Year() && preparedDay.YearDay() == confirmedDay.YearDay() {
		t.Fatal("fixture did not cross JST midnight")
	}
	want := admissionNextCutoff(out.ConfirmedAt)
	if !out.EligibleAt.Equal(want) || !out.EligibleAt.After(out.ConfirmedAt) {
		t.Fatal("eligible cutoff used preparation day")
	}
	var savedConfirmed, savedEligible time.Time
	if err = r.db.DB.QueryRowContext(base, `SELECT confirmed_at,eligible_at FROM withdrawal_admission_confirmations WHERE user_id=701 AND request_operation_id=$1`, op).Scan(&savedConfirmed, &savedEligible); err != nil || !savedConfirmed.Equal(out.ConfirmedAt) || !savedEligible.Equal(want) {
		t.Fatalf("DB receipt cutoff mismatch %v", err)
	}
}
