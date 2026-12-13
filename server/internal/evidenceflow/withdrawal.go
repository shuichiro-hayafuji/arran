package evidenceflow

import (
	"context"

	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

// WithdrawalIntent is a prepared DB record, not an accepted withdrawal.
type WithdrawalIntent struct {
	Expected restoreevidence.WithdrawalV2
	Attempt  *restoreevidence.WithdrawalV2
	// Request is the fixed DB attempt for a completion's parent, obtained in
	// the same DB snapshot as Expected and Attempt.
	Request *restoreevidence.WithdrawalV2
}

type WithdrawalJournal interface {
	LoadWithdrawal(context.Context, string, string) (WithdrawalIntent, error)
	BindWithdrawal(context.Context, WithdrawalIntent, restoreevidence.WithdrawalV2) error
}

// WithdrawalAuthority represents one already-held lease. Its caller owns the
// lease lifetime, including any recovery after an unknown result. A successful
// reconciliation does not authorize releasing the lease or mutating the DB.
type WithdrawalAuthority interface {
	Valid(context.Context) error
	ConfirmWithdrawal(context.Context, restoreevidence.WithdrawalV2) error
	LookupWithdrawal(context.Context, restoreevidence.WithdrawalV2, *restoreevidence.WithdrawalV2) (Lookup, error)
	HeadWithdrawal(context.Context) (restoreevidence.Head, error)
	AppendWithdrawal(context.Context, restoreevidence.Head, restoreevidence.WithdrawalV2) error
}

func sameWithdrawal(a, b restoreevidence.WithdrawalV2) bool {
	return a.Version == b.Version && a.LedgerID == b.LedgerID && a.OwnerID == b.OwnerID && a.OperationID == b.OperationID && a.RequestOperationID == b.RequestOperationID && a.Kind == b.Kind && a.RequestedAt == b.RequestedAt
}

// ReconcileWithdrawal confirms an existing exact external record or binds an
// attempt and appends it, changing both DB and external owner state. It never
// marks a DB row witnessed, releases the lease, accepts a withdrawal or permits
// replay. Call only in an isolated candidate environment with a held lease.
func ReconcileWithdrawal(ctx context.Context, j WithdrawalJournal, a WithdrawalAuthority, owner, operation string) error {
	if j == nil || a == nil || owner == "" || operation == "" {
		return ErrUnconfirmed
	}
	in, err := j.LoadWithdrawal(ctx, owner, operation)
	if err != nil || in.Expected.Version != 2 || in.Expected.OwnerID != owner || in.Expected.OperationID != operation || in.Expected.Generation != 0 || in.Expected.Previous != "" || in.Expected.Digest != "" {
		return ErrUnconfirmed
	}
	if in.Attempt != nil && (!sameWithdrawal(in.Expected, *in.Attempt) || in.Attempt.Generation == 0 || in.Attempt.Digest != restoreevidence.WithdrawalV2Digest(*in.Attempt)) {
		return ErrUnconfirmed
	}
	if in.Expected.Kind == "withdrawal_completed" {
		r := in.Request
		if r == nil || r.Version != 2 || r.Kind != "withdrawal_requested" || r.RequestOperationID != "" || r.OwnerID != owner || r.LedgerID != in.Expected.LedgerID || r.OperationID != in.Expected.RequestOperationID || r.RequestedAt != in.Expected.RequestedAt || r.Generation == 0 || r.Digest != restoreevidence.WithdrawalV2Digest(*r) {
			return ErrUnconfirmed
		}
		if in.Attempt != nil && (in.Attempt.Generation <= r.Generation || (in.Attempt.Generation == r.Generation+1 && in.Attempt.Previous != r.Digest)) {
			return ErrUnconfirmed
		}
	} else if in.Expected.Kind != "withdrawal_requested" || in.Request != nil {
		return ErrUnconfirmed
	}
	if a.Valid(ctx) != nil {
		return ErrUnconfirmed
	}
	if in.Request != nil && (a.ConfirmWithdrawal(ctx, *in.Request) != nil || a.Valid(ctx) != nil) {
		return ErrUnconfirmed
	}
	state, err := a.LookupWithdrawal(ctx, in.Expected, in.Attempt)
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
	if err != nil || h.LedgerID != in.Expected.LedgerID || h.Generation == ^uint64(0) {
		return ErrUnconfirmed
	}
	next := in.Expected
	next.Generation, next.Previous = h.Generation+1, h.Digest
	next.Digest = restoreevidence.WithdrawalV2Digest(next)
	if in.Request != nil && (next.Generation <= in.Request.Generation || (next.Generation == in.Request.Generation+1 && next.Previous != in.Request.Digest)) {
		return ErrUnconfirmed
	}
	if in.Attempt != nil && *in.Attempt != next {
		return ErrManualHold
	}
	if in.Attempt == nil {
		if j.BindWithdrawal(ctx, in, next) != nil {
			return ErrUnconfirmed
		}
		in.Attempt = &next
	}
	if a.Valid(ctx) != nil || a.AppendWithdrawal(ctx, h, next) != nil {
		return ErrUnconfirmed
	}
	state, err = a.LookupWithdrawal(ctx, in.Expected, in.Attempt)
	if err != nil || state != Found || a.Valid(ctx) != nil {
		return ErrUnconfirmed
	}
	return nil
}
