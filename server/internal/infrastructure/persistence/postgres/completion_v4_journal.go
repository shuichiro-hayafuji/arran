package postgres

import (
	"context"
	"database/sql"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

type completionV4Journal struct{ repo *Repository }

// CompletionJournal is an unconnected candidate and does not enable restoration.
func (r *Repository) CompletionJournal() evidenceflow.CompletionJournal {
	return completionV4Journal{repo: r}
}

func loadCompletionV4(ctx context.Context, tx *sql.Tx, user int64, owner, request string) (evidenceflow.CompletionIntent, error) {
	return loadCompletionV4Candidate(ctx, tx, user, owner, request, true)
}

func loadCompletionV4Candidate(ctx context.Context, tx *sql.Tx, user int64, owner, request string, requireNoSessions bool) (evidenceflow.CompletionIntent, error) {
	var op, confirmation, ledger, digest string
	var gen int64
	var requested, logical, materialized, eligible, processed, confirmed, confirmationEligible, now time.Time
	var valid bool
	err := tx.QueryRowContext(ctx, `SELECT c.completion_operation_id,c.confirmation_operation_id,c.ledger_id,c.admission_generation,c.admission_digest,r.requested_at,m.logical_at,m.materialized_at,m.eligible_at,c.processed_at,a.confirmed_at,a.eligible_at,clock_timestamp(),NOT EXISTS(SELECT 1 FROM auth_sessions s WHERE s.user_id=c.user_id) FROM withdrawal_completion_candidates c JOIN withdrawal_materialization_candidates m ON m.user_id=c.user_id AND m.request_operation_id=c.request_operation_id AND m.confirmation_operation_id=c.confirmation_operation_id AND m.owner_id=c.owner_id AND m.ledger_id=c.ledger_id AND m.generation=c.admission_generation AND m.digest=c.admission_digest JOIN withdrawal_requests r ON r.user_id=c.user_id AND r.completed_at=c.processed_at JOIN withdrawal_admission_confirmations a ON a.user_id=c.user_id AND a.request_operation_id=c.request_operation_id AND a.confirmation_operation_id=c.confirmation_operation_id AND a.generation=c.admission_generation AND a.digest=c.admission_digest JOIN evidence_operation_namespace n ON n.operation_id=c.completion_operation_id AND n.owner_user_id=c.user_id AND n.source='withdrawal_completion' AND n.request_operation_id=c.request_operation_id WHERE c.user_id=$1 AND c.owner_id=$2 AND c.request_operation_id=$3`, user, owner, request).Scan(&op, &confirmation, &ledger, &gen, &digest, &requested, &logical, &materialized, &eligible, &processed, &confirmed, &confirmationEligible, &now, &valid)
	if err != nil || (requireNoSessions && !valid) || gen <= 0 || !evidenceIDPattern.MatchString(op) || !requested.Equal(logical) || confirmed.Before(logical) || confirmed.After(materialized) || !confirmationEligible.Equal(admissionNextCutoff(confirmed)) || !eligible.Equal(admissionNextCutoff(materialized)) || processed.Before(eligible) || processed.After(now) {
		return evidenceflow.CompletionIntent{}, errEvidenceIntentUnknown
	}
	ad, err := loadAdmissionV3(ctx, tx, user, owner, request)
	if err != nil || ad.Attempt == nil || ad.Expected.OperationID != confirmation || ad.Expected.LedgerID != ledger || ad.Attempt.Generation != uint64(gen) || ad.Attempt.Digest != digest || ad.Expected.LogicalAt != logical.UTC().Format(time.RFC3339Nano) {
		return evidenceflow.CompletionIntent{}, errEvidenceIntentUnknown
	}
	e := restoreevidence.CompletionV4{Version: 4, LedgerID: ledger, OwnerID: owner, OperationID: op, RequestOperationID: request, AdmissionOperationID: confirmation, AdmissionGeneration: uint64(gen), AdmissionDigest: digest, EligibleAt: eligible.UTC().Format(time.RFC3339Nano), ProcessedAt: processed.UTC().Format(time.RFC3339Nano)}
	var attemptOp, previous, attemptDigest string
	var attemptGen int64
	err = tx.QueryRowContext(ctx, `SELECT completion_operation_id,generation,previous,digest FROM withdrawal_completion_attempts WHERE user_id=$1`, user).Scan(&attemptOp, &attemptGen, &previous, &attemptDigest)
	var attempt *restoreevidence.CompletionV4
	if err == nil {
		a := e
		if attemptOp != op || attemptGen <= 0 {
			return evidenceflow.CompletionIntent{}, errEvidenceIntentUnknown
		}
		a.Generation = uint64(attemptGen)
		a.Previous = previous
		a.Digest = attemptDigest
		if !restoreevidence.ValidCompletionV4(a) {
			return evidenceflow.CompletionIntent{}, errEvidenceIntentUnknown
		}
		attempt = &a
	} else if err != sql.ErrNoRows {
		return evidenceflow.CompletionIntent{}, errEvidenceIntentUnknown
	}
	return evidenceflow.CompletionIntent{Expected: e, Attempt: attempt, Preparation: ad.Parent, Admission: *ad.Attempt}, nil
}
func (j completionV4Journal) LoadCompletion(ctx context.Context, owner, request string) (evidenceflow.CompletionIntent, error) {
	user := identity.UserID(ctx)
	if j.repo == nil || user <= 0 || !evidenceIDPattern.MatchString(owner) || !evidenceIDPattern.MatchString(request) {
		return evidenceflow.CompletionIntent{}, errEvidenceIntentUnknown
	}
	tx, err := j.repo.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return evidenceflow.CompletionIntent{}, errEvidenceIntentUnknown
	}
	defer tx.Rollback()
	var actual string
	var active bool
	if tx.QueryRowContext(ctx, `SELECT evidence_owner_id,is_active FROM users WHERE id=$1`, user).Scan(&actual, &active) != nil || actual != owner || active {
		return evidenceflow.CompletionIntent{}, errEvidenceIntentUnknown
	}
	in, err := loadCompletionV4(ctx, tx, user, owner, request)
	if err != nil || tx.Commit() != nil {
		return evidenceflow.CompletionIntent{}, errEvidenceIntentUnknown
	}
	return in, nil
}
func (j completionV4Journal) BindCompletion(ctx context.Context, in evidenceflow.CompletionIntent, e restoreevidence.CompletionV4) error {
	user := identity.UserID(ctx)
	if j.repo == nil || user <= 0 || e.Generation > uint64(^uint64(0)>>1) || !restoreevidence.ValidCompletionV4(e) {
		return errEvidenceIntentUnknown
	}
	tx, err := j.repo.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return errEvidenceIntentUnknown
	}
	defer tx.Rollback()
	var owner string
	var active bool
	if tx.QueryRowContext(ctx, `SELECT evidence_owner_id,is_active FROM users WHERE id=$1 FOR NO KEY UPDATE`, user).Scan(&owner, &active) != nil || owner != e.OwnerID || active {
		return errEvidenceIntentUnknown
	}
	current, err := loadCompletionV4(ctx, tx, user, owner, e.RequestOperationID)
	if err != nil || current.Expected != in.Expected || current.Preparation != in.Preparation || current.Admission != in.Admission {
		return errEvidenceIntentUnknown
	}
	expected := current.Expected
	expected.Generation = e.Generation
	expected.Previous = e.Previous
	expected.Digest = e.Digest
	if expected != e {
		return errEvidenceIntentUnknown
	}
	if current.Attempt != nil {
		if *current.Attempt != e {
			return errEvidenceIntentUnknown
		}
	} else {
		result, err := tx.ExecContext(ctx, `INSERT INTO withdrawal_completion_attempts(user_id,completion_operation_id,generation,previous,digest) VALUES($1,$2,$3,$4,$5)`, user, e.OperationID, int64(e.Generation), e.Previous, e.Digest)
		if err != nil {
			return errEvidenceIntentUnknown
		}
		n, err := result.RowsAffected()
		if err != nil || n != 1 {
			return errEvidenceIntentUnknown
		}
		reread, err := loadCompletionV4(ctx, tx, user, owner, e.RequestOperationID)
		if err != nil || reread.Attempt == nil || *reread.Attempt != e {
			return errEvidenceIntentUnknown
		}
	}
	if tx.Commit() != nil {
		return errEvidenceIntentUnknown
	}
	return nil
}
