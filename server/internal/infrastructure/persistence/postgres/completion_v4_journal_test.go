package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

type completionFake struct {
	head      restoreevidence.Head
	prep      restoreevidence.WithdrawalV2
	admission restoreevidence.AdmissionV3
	event     *restoreevidence.CompletionV4
	writes    int
	checks    int
	lose      bool
}

func (a *completionFake) Valid(context.Context) error { a.checks++; return nil }
func (a *completionFake) ConfirmAdmission(_ context.Context, e restoreevidence.AdmissionV3, p restoreevidence.WithdrawalV2) error {
	if e != a.admission || p != a.prep {
		return errors.New("parent mismatch")
	}
	return nil
}
func (a *completionFake) LookupCompletion(_ context.Context, _ restoreevidence.CompletionV4, attempt *restoreevidence.CompletionV4, _ restoreevidence.WithdrawalV2, _ restoreevidence.AdmissionV3) (evidenceflow.Lookup, error) {
	if a.event == nil {
		return evidenceflow.Absent, nil
	}
	if attempt == nil || *attempt != *a.event {
		return evidenceflow.Unknown, errors.New("mismatch")
	}
	return evidenceflow.Found, nil
}
func (a *completionFake) HeadWithdrawal(context.Context) (restoreevidence.Head, error) {
	return a.head, nil
}
func (a *completionFake) AppendCompletion(_ context.Context, h restoreevidence.Head, p restoreevidence.WithdrawalV2, ad restoreevidence.AdmissionV3, e restoreevidence.CompletionV4) error {
	if h != a.head || p != a.prep || ad != a.admission || a.event != nil {
		return errors.New("conflict")
	}
	a.event = &e
	a.writes++
	a.head.Generation = e.Generation
	a.head.Digest = e.Digest
	if a.lose {
		return errors.New("response lost")
	}
	return nil
}

type lostCompletionBind struct{ evidenceflow.CompletionJournal }

func (j lostCompletionBind) BindCompletion(ctx context.Context, in evidenceflow.CompletionIntent, e restoreevidence.CompletionV4) error {
	if err := j.CompletionJournal.BindCompletion(ctx, in, e); err != nil {
		return err
	}
	return errors.New("db response lost")
}
func checkCompletionJournal(t *testing.T, ctx, other context.Context, r *Repository, owner, request string) {
	t.Helper()
	j := r.CompletionJournal()
	in, err := j.LoadCompletion(ctx, owner, request)
	if err != nil {
		t.Fatal("load completed receipt", err)
	}
	// A future timestamp can arise from an inconsistent restore or clock reversal.
	var processed time.Time
	if err = r.db.DB.QueryRowContext(ctx, `SELECT processed_at FROM withdrawal_completion_candidates WHERE user_id=701`).Scan(&processed); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `ALTER TABLE withdrawal_completion_candidates DISABLE TRIGGER withdrawal_completion_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `UPDATE withdrawal_completion_candidates SET processed_at=clock_timestamp()+interval '1 day' WHERE user_id=701`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `UPDATE withdrawal_requests SET completed_at=(SELECT processed_at FROM withdrawal_completion_candidates WHERE user_id=701) WHERE user_id=701`); err != nil {
		t.Fatal(err)
	}
	if _, err = j.LoadCompletion(ctx, owner, request); err == nil {
		t.Fatal("future completion loaded")
	}
	probe := in.Expected
	probe.Generation, probe.Previous = in.Admission.Generation+1, in.Admission.Digest
	probe.Digest = restoreevidence.CompletionV4Digest(probe)
	if err = j.BindCompletion(ctx, in, probe); err == nil {
		t.Fatal("future completion bound")
	}
	futureAuthority := &completionFake{}
	if err = evidenceflow.ReconcileCompletion(ctx, j, futureAuthority, owner, request); err == nil || futureAuthority.checks != 0 || futureAuthority.writes != 0 {
		t.Fatal("future completion reached external authority")
	}
	if _, err = r.db.DB.ExecContext(ctx, `UPDATE withdrawal_completion_candidates SET processed_at=$1 WHERE user_id=701`, processed); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `UPDATE withdrawal_requests SET completed_at=$1 WHERE user_id=701`, processed); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `ALTER TABLE withdrawal_completion_candidates ENABLE TRIGGER withdrawal_completion_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = j.LoadCompletion(other, owner, request); err == nil {
		t.Fatal("other owner loaded completion")
	}
	a := &completionFake{head: restoreevidence.Head{LedgerID: in.Expected.LedgerID, Generation: in.Admission.Generation, Digest: in.Admission.Digest}, prep: in.Preparation, admission: in.Admission}
	if err = evidenceflow.ReconcileCompletion(ctx, lostCompletionBind{j}, a, owner, request); err == nil || a.writes != 0 {
		t.Fatal("lost bind sent externally", err)
	}
	a.lose = true
	if err = evidenceflow.ReconcileCompletion(ctx, j, a, owner, request); err == nil || a.writes != 1 {
		t.Fatal("lost external response accepted", err)
	}
	a.lose = false
	if err = evidenceflow.ReconcileCompletion(ctx, j, a, owner, request); err != nil || a.writes != 1 {
		t.Fatal("retry failed or duplicated", err)
	}
	current, err := j.LoadCompletion(ctx, owner, request)
	if err != nil || current.Attempt == nil {
		t.Fatal("missing attempt", err)
	}
	changed := *current.Attempt
	changed.Generation++
	changed.Digest = restoreevidence.CompletionV4Digest(changed)
	if j.BindCompletion(ctx, current, changed) == nil {
		t.Fatal("changed attempt accepted")
	}
}
