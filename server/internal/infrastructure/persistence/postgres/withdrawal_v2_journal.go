package postgres

import (
	"context"
	"database/sql"

	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

// withdrawalV2Journal is unconnected: it neither witnesses nor applies a row.
type withdrawalV2Journal struct{ repo *Repository }

// WithdrawalJournal constructs an unconnected evidence adapter. It does not
// prepare requests, grant privileges, witness receipts or enable intake.
func (r *Repository) WithdrawalJournal() evidenceflow.WithdrawalJournal {
	return withdrawalV2Journal{repo: r}
}

func (j withdrawalV2Journal) LoadWithdrawal(ctx context.Context, owner, operation string) (evidenceflow.WithdrawalIntent, error) {
	user := identity.UserID(ctx)
	if j.repo == nil || user <= 0 || !evidenceIDPattern.MatchString(owner) || !evidenceIDPattern.MatchString(operation) {
		return evidenceflow.WithdrawalIntent{}, errEvidenceIntentUnknown
	}
	tx, err := j.repo.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return evidenceflow.WithdrawalIntent{}, errEvidenceIntentUnknown
	}
	defer tx.Rollback()
	p, attempt, err := readWithdrawalV2Attempt(ctx, tx, user, owner, operation, false)
	if err != nil {
		return evidenceflow.WithdrawalIntent{}, errEvidenceIntentUnknown
	}
	var request *restoreevidence.WithdrawalV2
	if p.Kind == "withdrawal_completed" {
		parent, fixed, readErr := readWithdrawalV2Attempt(ctx, tx, user, owner, p.RequestOperationID, false)
		if readErr != nil || fixed == nil || parent.OwnerID != p.OwnerID || parent.LedgerID != p.LedgerID || parent.OperationID != p.RequestOperationID || parent.Kind != "withdrawal_requested" || parent.RequestedAt != p.RequestedAt {
			return evidenceflow.WithdrawalIntent{}, errEvidenceIntentUnknown
		}
		request = fixed
	}
	if tx.Commit() != nil {
		return evidenceflow.WithdrawalIntent{}, errEvidenceIntentUnknown
	}
	e := restoreevidence.WithdrawalV2{Version: 2, LedgerID: p.LedgerID, OwnerID: p.OwnerID, OperationID: p.OperationID, RequestOperationID: p.RequestOperationID, Kind: p.Kind, RequestedAt: p.RequestedAt}
	return evidenceflow.WithdrawalIntent{Expected: e, Attempt: attempt, Request: request}, nil
}

func (j withdrawalV2Journal) BindWithdrawal(ctx context.Context, in evidenceflow.WithdrawalIntent, event restoreevidence.WithdrawalV2) error {
	if j.repo == nil {
		return errEvidenceIntentUnknown
	}
	e := in.Expected
	p := withdrawalV2Payload{OwnerID: e.OwnerID, LedgerID: e.LedgerID, OperationID: e.OperationID, RequestOperationID: e.RequestOperationID, Kind: e.Kind, RequestedAt: e.RequestedAt}
	return j.repo.bindWithdrawalV2Attempt(ctx, p, event)
}
