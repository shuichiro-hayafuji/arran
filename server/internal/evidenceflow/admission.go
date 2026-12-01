package evidenceflow

import (
	"context"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
	"time"
)

type AdmissionIntent struct {
	Expected restoreevidence.AdmissionV3
	Attempt  *restoreevidence.AdmissionV3
	Parent   restoreevidence.WithdrawalV2
}
type AdmissionJournal interface {
	LoadAdmission(context.Context, string, string) (AdmissionIntent, error)
	BindAdmission(context.Context, AdmissionIntent, restoreevidence.AdmissionV3) error
}
type AdmissionAuthority interface {
	Valid(context.Context) error
	ConfirmWithdrawal(context.Context, restoreevidence.WithdrawalV2) error
	LookupAdmission(context.Context, restoreevidence.AdmissionV3, *restoreevidence.AdmissionV3, restoreevidence.WithdrawalV2) (Lookup, error)
	HeadWithdrawal(context.Context) (restoreevidence.Head, error)
	AppendAdmission(context.Context, restoreevidence.Head, restoreevidence.WithdrawalV2, restoreevidence.AdmissionV3) error
}

func sameAdmission(a, b restoreevidence.AdmissionV3) bool {
	return a.Version == b.Version && a.LedgerID == b.LedgerID && a.OwnerID == b.OwnerID && a.OperationID == b.OperationID && a.PreparationOperationID == b.PreparationOperationID && a.PreparationGeneration == b.PreparationGeneration && a.PreparationDigest == b.PreparationDigest && a.LogicalAt == b.LogicalAt
}

// ReconcileAdmission may bind a DB attempt and append to the external ledger.
// It never witnesses the DB, releases a lease or accepts a withdrawal.
func ReconcileAdmission(ctx context.Context, j AdmissionJournal, a AdmissionAuthority, owner, request string) error {
	if j == nil || a == nil || owner == "" || request == "" {
		return ErrUnconfirmed
	}
	in, err := j.LoadAdmission(ctx, owner, request)
	e, p := in.Expected, in.Parent
	if err != nil || e.Version != 3 || e.OwnerID != owner || e.PreparationOperationID != request || e.Generation != 0 || e.Previous != "" || e.Digest != "" || p.Version != 2 || p.Kind != "withdrawal_requested" || p.OwnerID != owner || p.OperationID != request || p.LedgerID != e.LedgerID || p.Generation != e.PreparationGeneration || p.Digest != e.PreparationDigest || p.Digest != restoreevidence.WithdrawalV2Digest(p) {
		return ErrUnconfirmed
	}
	logical, err := time.Parse(time.RFC3339Nano, e.LogicalAt)
	prepared, parentErr := time.Parse(time.RFC3339Nano, p.RequestedAt)
	if err != nil || parentErr != nil || logical.Before(prepared) || logical.Location() != time.UTC || logical.Format(time.RFC3339Nano) != e.LogicalAt || logical.Nanosecond()%1000 != 0 {
		return ErrUnconfirmed
	}
	if in.Attempt != nil && (!sameAdmission(e, *in.Attempt) || in.Attempt.Generation == 0 || in.Attempt.Digest != restoreevidence.AdmissionV3Digest(*in.Attempt)) {
		return ErrUnconfirmed
	}
	if a.Valid(ctx) != nil || a.ConfirmWithdrawal(ctx, p) != nil || a.Valid(ctx) != nil {
		return ErrUnconfirmed
	}
	state, err := a.LookupAdmission(ctx, e, in.Attempt, p)
	if err != nil || state == Unknown {
		return ErrUnconfirmed
	}
	if state == Found {
		if in.Attempt == nil || a.Valid(ctx) != nil {
			return ErrUnconfirmed
		}
		return nil
	}
	if state != Absent || a.Valid(ctx) != nil {
		return ErrUnconfirmed
	}
	h, err := a.HeadWithdrawal(ctx)
	if err != nil || h.LedgerID != e.LedgerID || h.Generation == ^uint64(0) {
		return ErrUnconfirmed
	}
	next := e
	next.Generation = h.Generation + 1
	next.Previous = h.Digest
	next.Digest = restoreevidence.AdmissionV3Digest(next)
	if next.Generation <= p.Generation || (next.Generation == p.Generation+1 && next.Previous != p.Digest) {
		return ErrUnconfirmed
	}
	if in.Attempt != nil && *in.Attempt != next {
		if a.Valid(ctx) != nil {
			return ErrUnconfirmed
		}
		state, err := a.LookupAdmission(ctx, e, in.Attempt, p)
		if err != nil || state == Unknown || a.Valid(ctx) != nil {
			return ErrUnconfirmed
		}
		if state == Found {
			return nil
		}
		if state == Absent {
			return ErrManualHold
		}
		return ErrUnconfirmed
	}
	if in.Attempt == nil {
		if j.BindAdmission(ctx, in, next) != nil {
			return ErrUnconfirmed
		}
		in.Attempt = &next
	}
	if a.Valid(ctx) != nil || a.AppendAdmission(ctx, h, p, next) != nil {
		return ErrUnconfirmed
	}
	state, err = a.LookupAdmission(ctx, e, in.Attempt, p)
	if err != nil || state != Found || a.Valid(ctx) != nil {
		return ErrUnconfirmed
	}
	return nil
}
