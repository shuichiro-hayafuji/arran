package handler

import (
	"context"
	"errors"
	"net/http"

	"github.com/shuichirohayafuji/spendable-today/server/internal/application"
	"github.com/shuichirohayafuji/spendable-today/server/internal/consultation"
)

type WithdrawalRequestStore interface {
	WithdrawalStatus(context.Context) (bool, bool, error)
	RequestAccountDeletion(context.Context) error
	WithdrawalAcceptanceEnabled(context.Context) bool
}

func (h *handler) getWithdrawalRequest(w http.ResponseWriter, r *http.Request) {
	if h.withdrawalRequests == nil {
		writeError(w, 503, "unavailable", "申し込み状況を確認できません。")
		return
	}
	requested, deletion, err := h.withdrawalRequests.WithdrawalStatus(r.Context())
	if err != nil {
		writeError(w, 503, "unavailable", "申し込み状況を確認できません。")
		return
	}
	enabled := h.withdrawalRequests.WithdrawalAcceptanceEnabled(r.Context())
	writeJSON(w, http.StatusOK, map[string]bool{"requested": requested, "deletion_requested": deletion, "accepting": enabled, "deletion_supported": enabled})
}
func (h *handler) putAccountDeletionRequest(w http.ResponseWriter, r *http.Request) {
	if h.withdrawalRequests == nil {
		writeError(w, 503, "unavailable", "申し込み結果を確認できません。")
		return
	}
	if err := h.withdrawalRequests.RequestAccountDeletion(r.Context()); err != nil {
		if application.IsWithdrawalPreparing(err) {
			writeError(w, http.StatusServiceUnavailable, "withdrawal_preparation_unconfirmed", "退会申し込みの状況を確認できません。サポートへお問い合わせください。")
			return
		}
		if errors.Is(err, consultation.ErrRequestBusy) {
			writeError(w, 409, "withdrawal_blocked", "現在の状態では退会を申し込めません。処理中の相談や再有効化済みの会員についてはお問い合わせください。")
			return
		}
		writeError(w, 503, "unavailable", "申し込み結果を確認できません。状況を確認してください。")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"requested": true, "deletion_requested": true})
}
