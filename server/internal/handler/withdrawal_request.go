package handler

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"

	"github.com/shuichirohayafuji/spendable-today/server/internal/application"
	"github.com/shuichirohayafuji/spendable-today/server/internal/consultation"
)

type WithdrawalRequestStore interface {
	WithdrawalStatus(context.Context) (bool, string, error)
	RequestAccountDeletion(context.Context) (string, error)
	DeletionCompleted(context.Context, string) (bool, error)
	WithdrawalAcceptanceEnabled(context.Context) bool
}

func (h *handler) getWithdrawalRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.withdrawalRequests == nil {
		writeError(w, 503, "unavailable", "申し込み状況を確認できません。")
		return
	}
	requested, receipt, err := h.withdrawalRequests.WithdrawalStatus(r.Context())
	if err != nil {
		writeError(w, 503, "unavailable", "申し込み状況を確認できません。")
		return
	}
	enabled := h.withdrawalRequests.WithdrawalAcceptanceEnabled(r.Context())
	response := map[string]any{"requested": requested, "deletion_requested": receipt != "", "accepting": enabled, "deletion_supported": enabled}
	if receipt != "" {
		response["receipt"] = receipt
	}
	writeJSON(w, http.StatusOK, response)
}
func (h *handler) putAccountDeletionRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.withdrawalRequests == nil {
		writeError(w, 503, "unavailable", "申し込み結果を確認できません。")
		return
	}
	receipt, err := h.withdrawalRequests.RequestAccountDeletion(r.Context())
	if err != nil || receipt == "" {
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
	writeJSON(w, http.StatusOK, map[string]any{"requested": true, "deletion_requested": true, "receipt": receipt})
}

// Accept exactly one JSON field. Do not accept duplicate keys, a query
// parameter, a numeric value, embedded whitespace or trailing JSON.
var receiptBody = regexp.MustCompile(`^[ \t\r\n]*\{[ \t\r\n]*"receipt"[ \t\r\n]*:[ \t\r\n]*"([0-9a-f]{64})"[ \t\r\n]*\}[ \t\r\n]*$`)

func (h *handler) checkAccountDeletion(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || r.URL.EscapedPath() != "/account-deletion-status" || media != "application/json" || r.URL.RawQuery != "" || r.URL.ForceQuery {
		writeError(w, 400, "invalid_request", "受付番号を確認してください。")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256))
	match := receiptBody.FindSubmatch(raw)
	if err != nil || match == nil {
		writeError(w, 400, "invalid_request", "受付番号を確認してください。")
		return
	}
	if h.withdrawalRequests != nil {
		completed, err := h.withdrawalRequests.DeletionCompleted(r.Context(), string(match[1]))
		if err == nil {
			writeJSON(w, http.StatusOK, map[string]bool{"completed": completed})
			return
		}
	}
	writeError(w, 503, "unavailable", "削除の完了を確認できません。")
}
