package postgres

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

type admissionFake struct {
	head   restoreevidence.Head
	parent restoreevidence.WithdrawalV2
	event  *restoreevidence.AdmissionV3
	writes int
	lose   bool
}

func (a *admissionFake) Valid(context.Context) error { return nil }
func (a *admissionFake) ConfirmWithdrawal(_ context.Context, p restoreevidence.WithdrawalV2) error {
	if p != a.parent {
		return errors.New("parent mismatch")
	}
	return nil
}
func (a *admissionFake) LookupAdmission(_ context.Context, _ restoreevidence.AdmissionV3, attempt *restoreevidence.AdmissionV3, _ restoreevidence.WithdrawalV2) (evidenceflow.Lookup, error) {
	if a.event == nil {
		return evidenceflow.Absent, nil
	}
	if attempt == nil || *attempt != *a.event {
		return evidenceflow.Unknown, errors.New("mismatch")
	}
	return evidenceflow.Found, nil
}
func (a *admissionFake) HeadWithdrawal(context.Context) (restoreevidence.Head, error) {
	return a.head, nil
}
func (a *admissionFake) AppendAdmission(_ context.Context, h restoreevidence.Head, p restoreevidence.WithdrawalV2, e restoreevidence.AdmissionV3) error {
	if h != a.head || p != a.parent || a.event != nil {
		return errors.New("conflict")
	}
	a.writes++
	a.event = &e
	a.head.Generation = e.Generation
	a.head.Digest = e.Digest
	if a.lose {
		return errors.New("unknown")
	}
	return nil
}

type lostAdmissionBind struct{ evidenceflow.AdmissionJournal }

func (j lostAdmissionBind) BindAdmission(ctx context.Context, in evidenceflow.AdmissionIntent, e restoreevidence.AdmissionV3) error {
	if err := j.AdmissionJournal.BindAdmission(ctx, in, e); err != nil {
		return err
	}
	return errors.New("db response lost")
}

func TestAdmissionV3JournalResume(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := context.Background()
	a := identity.WithUser(ctx, 701)
	b := identity.WithUser(ctx, 702)
	ledger, op, confirm := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if err := r.RefreshWithdrawalBatchHealth(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := r.prepareWithdrawalV2Admission(a, 701, ledger, op)
	if err != nil {
		t.Fatal(err)
	}
	parent := restoreevidence.WithdrawalV2{Version: 2, LedgerID: ledger, OwnerID: p.OwnerID, OperationID: op, Kind: p.Kind, RequestedAt: p.RequestedAt, Generation: 1}
	parent.Digest = restoreevidence.WithdrawalV2Digest(parent)
	if err = r.bindWithdrawalV2Attempt(a, p, parent); err != nil {
		t.Fatal(err)
	}
	if _, err = r.reserveWithdrawalAdmissionCandidate(a, p, parent, confirm, candidateObservation{}); err != nil {
		t.Fatal(err)
	}
	j := r.AdmissionJournal()
	authority := &admissionFake{head: restoreevidence.Head{LedgerID: ledger, Generation: 1, Digest: parent.Digest}, parent: parent}
	var originalTime time.Time
	if err := r.db.DB.QueryRowContext(ctx, `SELECT logical_at FROM withdrawal_admission_candidates WHERE user_id=701 AND request_operation_id=$1`, op).Scan(&originalTime); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.DB.ExecContext(ctx, `ALTER TABLE withdrawal_admission_candidates DISABLE TRIGGER withdrawal_admission_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.DB.ExecContext(ctx, `UPDATE withdrawal_admission_candidates SET logical_at=$1 WHERE user_id=701 AND request_operation_id=$2`, originalTime.Add(-24*time.Hour), op); err != nil {
		t.Fatal(err)
	}
	if err := evidenceflow.ReconcileAdmission(a, j, authority, p.OwnerID, op); err == nil || authority.writes != 0 {
		t.Fatal("backwards DB time sent")
	}
	if _, err := r.db.DB.ExecContext(ctx, `UPDATE withdrawal_admission_candidates SET logical_at=$1 WHERE user_id=701 AND request_operation_id=$2`, originalTime, op); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.DB.ExecContext(ctx, `ALTER TABLE withdrawal_admission_candidates ENABLE TRIGGER withdrawal_admission_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = j.LoadAdmission(b, p.OwnerID, op); err == nil {
		t.Fatal("other owner loaded")
	}
	if err = evidenceflow.ReconcileAdmission(a, lostAdmissionBind{j}, authority, p.OwnerID, op); err == nil || authority.writes != 0 {
		t.Fatal("lost DB bind was sent externally")
	}
	authority.lose = true
	if err = evidenceflow.ReconcileAdmission(a, r.AdmissionJournal(), authority, p.OwnerID, op); err == nil || authority.writes != 1 {
		t.Fatal("lost external response accepted")
	}
	authority.lose = false
	if err = evidenceflow.ReconcileAdmission(a, r.AdmissionJournal(), authority, p.OwnerID, op); err != nil || authority.writes != 1 {
		t.Fatalf("retry failed or duplicated: %v", err)
	}
	current, err := j.LoadAdmission(a, p.OwnerID, op)
	if err != nil || current.Attempt == nil {
		t.Fatal("attempt not persisted")
	}
	different := *current.Attempt
	different.Generation++
	different.Digest = restoreevidence.AdmissionV3Digest(different)
	if err = j.BindAdmission(a, current, different); err == nil {
		t.Fatal("changed attempt accepted")
	}
	var count int
	if err = r.db.DB.QueryRowContext(ctx, `SELECT count(*) FROM withdrawal_requests WHERE user_id=701`).Scan(&count); err != nil || count != 0 {
		t.Fatal("candidate accepted withdrawal")
	}
}

func TestAdmissionV3HeadAdvancedAfterBind(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := openReconciliationRepository(t)
	ctx := identity.WithUser(context.Background(), 701)
	ledger, op, confirm := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if err := r.RefreshWithdrawalBatchHealth(ctx); err != nil {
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
	if _, err = r.reserveWithdrawalAdmissionCandidate(ctx, p, parent, confirm, candidateObservation{}); err != nil {
		t.Fatal(err)
	}
	j := r.AdmissionJournal()
	authority := &admissionFake{head: restoreevidence.Head{LedgerID: ledger, Generation: 1, Digest: parent.Digest}, parent: parent}
	if err = evidenceflow.ReconcileAdmission(ctx, lostAdmissionBind{j}, authority, p.OwnerID, op); err == nil || authority.writes != 0 {
		t.Fatal("ambiguous bind accepted")
	}
	authority.head.Generation = 2
	authority.head.Digest = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	if err = evidenceflow.ReconcileAdmission(ctx, r.AdmissionJournal(), authority, p.OwnerID, op); !errors.Is(err, evidenceflow.ErrManualHold) || authority.writes != 0 {
		t.Fatalf("head conflict not held %v writes=%d", err, authority.writes)
	}
}
