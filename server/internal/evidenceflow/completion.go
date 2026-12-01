package evidenceflow

import (
	"context"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

// CompletionIntent is an internal worker candidate, not user authentication or
// proof the DB and ledger are genuine. Parent records must be fully fixed.
type CompletionIntent struct {
	Expected    restoreevidence.CompletionV4
	Attempt     *restoreevidence.CompletionV4
	Preparation restoreevidence.WithdrawalV2
	Admission   restoreevidence.AdmissionV3
}
type CompletionJournal interface {
	LoadCompletion(context.Context, string, string) (CompletionIntent, error)
	BindCompletion(context.Context, CompletionIntent, restoreevidence.CompletionV4) error
}
type CompletionAuthority interface {
	Valid(context.Context) error
	ConfirmAdmission(context.Context, restoreevidence.AdmissionV3, restoreevidence.WithdrawalV2) error
	LookupCompletion(context.Context, restoreevidence.CompletionV4, *restoreevidence.CompletionV4, restoreevidence.WithdrawalV2, restoreevidence.AdmissionV3) (Lookup, error)
	HeadWithdrawal(context.Context) (restoreevidence.Head, error)
	AppendCompletion(context.Context, restoreevidence.Head, restoreevidence.WithdrawalV2, restoreevidence.AdmissionV3, restoreevidence.CompletionV4) error
}

func sameCompletion(a, b restoreevidence.CompletionV4) bool {
	a.Generation = 0
	a.Previous = ""
	a.Digest = ""
	b.Generation = 0
	b.Previous = ""
	b.Digest = ""
	return a == b
}

// ReconcileCompletion can bind an immutable DB attempt and append an external
// completion. Success does not prove external authority, release a lease,
// authorize restore/publication, or confirm production completion.
func ReconcileCompletion(ctx context.Context, j CompletionJournal, a CompletionAuthority, owner, request string) error {
	if j == nil || a == nil || owner == "" || request == "" {
		return ErrUnconfirmed
	}
	in, err := j.LoadCompletion(ctx, owner, request)
	e, p, ad := in.Expected, in.Preparation, in.Admission
	if err != nil || e.Version != 4 || e.OwnerID != owner || e.RequestOperationID != request || e.Generation != 0 || e.Previous != "" || e.Digest != "" || p.OwnerID != owner || p.OperationID != request || p.Digest != restoreevidence.WithdrawalV2Digest(p) || ad.OwnerID != owner || ad.PreparationOperationID != request || ad.Digest != restoreevidence.AdmissionV3Digest(ad) || e.LedgerID != p.LedgerID || e.LedgerID != ad.LedgerID || e.AdmissionOperationID != ad.OperationID || e.AdmissionGeneration != ad.Generation || e.AdmissionDigest != ad.Digest {
		return ErrUnconfirmed
	}
	probe := e
	probe.Generation = ad.Generation + 1
	probe.Previous = ad.Digest
	probe.Digest = restoreevidence.CompletionV4Digest(probe)
	if !restoreevidence.ValidCompletionV4(probe) || (in.Attempt != nil && (!sameCompletion(e, *in.Attempt) || !restoreevidence.ValidCompletionV4(*in.Attempt))) {
		return ErrUnconfirmed
	}
	if a.Valid(ctx) != nil || a.ConfirmAdmission(ctx, ad, p) != nil || a.Valid(ctx) != nil {
		return ErrUnconfirmed
	}
	state, err := a.LookupCompletion(ctx, e, in.Attempt, p, ad)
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
	next.Digest = restoreevidence.CompletionV4Digest(next)
	if !restoreevidence.ValidCompletionV4(next) {
		return ErrUnconfirmed
	}
	if in.Attempt != nil && *in.Attempt != next {
		if a.Valid(ctx) != nil {
			return ErrUnconfirmed
		}
		state, err = a.LookupCompletion(ctx, e, in.Attempt, p, ad)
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
		if j.BindCompletion(ctx, in, next) != nil {
			return ErrUnconfirmed
		}
		in.Attempt = &next
	}
	if a.Valid(ctx) != nil || a.AppendCompletion(ctx, h, p, ad, next) != nil {
		return ErrUnconfirmed
	}
	state, err = a.LookupCompletion(ctx, e, in.Attempt, p, ad)
	if err != nil || state != Found || a.Valid(ctx) != nil {
		return ErrUnconfirmed
	}
	return nil
}
