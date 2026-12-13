package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shuichirohayafuji/spendable-today/server/internal/application"
	"github.com/shuichirohayafuji/spendable-today/server/internal/consultation"
	"github.com/shuichirohayafuji/spendable-today/server/internal/domain"
)

const maxBodySize = 20 << 20

type handler struct {
	application        *application.Application
	consent            ConsentService
	withdrawalTimeout  time.Duration
	withdrawalRequests WithdrawalRequestStore
}

type ConsentService interface {
	Status(context.Context) (any, error)
	Grant(context.Context, string, int64) error
	Withdraw(context.Context) error
}

func New(apiApplication *application.Application) http.Handler {
	return newHandler(apiApplication, nil)
}

func NewWithConsent(apiApplication *application.Application, gate ConsentService) http.Handler {
	return newHandler(apiApplication, gate)
}

func NewWithServices(apiApplication *application.Application, gate ConsentService, requests WithdrawalRequestStore) http.Handler {
	h := newHandlerConfig(apiApplication, gate, requests)
	return h
}

func newHandler(apiApplication *application.Application, gate ConsentService) http.Handler {
	return newHandlerConfig(apiApplication, gate, nil)
}

func newHandlerConfig(apiApplication *application.Application, gate ConsentService, requests WithdrawalRequestStore) http.Handler {
	handler := &handler{application: apiApplication, consent: gate, withdrawalTimeout: 20 * time.Second, withdrawalRequests: requests}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", handler.health)
	mux.HandleFunc("GET /healthz", handler.health)
	mux.HandleFunc("GET /withdrawal-request", handler.getWithdrawalRequest)
	mux.HandleFunc("PUT /withdrawal-request", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "旧バージョンからは退会を申し込めません。")
	})
	mux.HandleFunc("PUT /account-deletion-request", handler.putAccountDeletionRequest)
	mux.HandleFunc("POST /account-deletion-status", handler.checkAccountDeletion)
	mux.HandleFunc("GET /ai-consent", handler.getAIConsent)
	mux.HandleFunc("PUT /ai-consent", handler.grantAIConsent)
	mux.HandleFunc("DELETE /ai-consent", handler.withdrawAIConsent)
	mux.HandleFunc("GET /profile", handler.getProfile)
	mux.HandleFunc("PUT /profile", handler.putProfile)
	mux.HandleFunc("POST /transactions/import/preview", handler.previewImport)
	mux.HandleFunc("POST /transactions/import/commit", handler.commitImport)
	mux.HandleFunc("GET /expenses/count", handler.expenseCount)
	mux.HandleFunc("POST /purchases/{id}/csv-distinct", handler.distinctPurchaseCSV)
	mux.HandleFunc("GET /purchases/{id}/csv-candidates", handler.purchaseCSVCandidates)
	mux.HandleFunc("POST /transactions/{id}/reconciliation", handler.resolvePurchaseCSV)
	mux.HandleFunc("GET /imports", handler.importHistory)
	mux.HandleFunc("GET /imports/{id}", handler.importDetails)
	mux.HandleFunc("POST /imports/{id}/cancel-preview", handler.importDetails)
	mux.HandleFunc("POST /imports/{id}/{action}", handler.mutateImport)
	mux.HandleFunc("GET /mutations/{id}", handler.csvMutation)
	mux.HandleFunc("GET /changes/{id}", handler.changeAudit)
	mux.HandleFunc("GET /transactions", handler.listTransactions)
	mux.HandleFunc("GET /transactions/{id}", handler.transactionDetails)
	mux.HandleFunc("PATCH /transactions/{id}", handler.updateTransaction)
	mux.HandleFunc("GET /dashboard/monthly", handler.dashboard)
	mux.HandleFunc("POST /consultation-requests/{request_id}", handler.submitChatRequest)
	mux.HandleFunc("GET /consultation-requests/{request_id}", handler.getChatRequest)
	mux.HandleFunc("DELETE /consultation-requests/{request_id}", handler.cancelChatRequest)
	mux.HandleFunc("POST /consultations", handler.startConsultation)
	mux.HandleFunc("POST /consultations/{id}/messages", handler.continueConsultation)
	mux.HandleFunc("PATCH /consultations/{id}/result", handler.updateConsultationResult)
	mux.HandleFunc("GET /consultations", handler.listConsultations)
	mux.HandleFunc("GET /consultations/{id}", handler.getConsultation)
	mux.HandleFunc("POST /reviews/monthly", handler.createReview)
	mux.HandleFunc("GET /reviews/latest", handler.latestReview)
	mux.HandleFunc("GET /memories", handler.listMemories)
	mux.HandleFunc("POST /memories", handler.createMemory)
	mux.HandleFunc("PATCH /memories/{id}", handler.updateMemory)
	mux.HandleFunc("DELETE /memories/{id}", handler.deleteMemory)
	return recoverMiddleware(logMiddleware(corsMiddleware(mux)))
}

func (h *handler) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *handler) getProfile(w http.ResponseWriter, r *http.Request) {
	profile, err := h.application.GetProfile(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, profile)
}

func (h *handler) putProfile(w http.ResponseWriter, r *http.Request) {
	var profile domain.Profile
	if !decodeJSON(w, r, &profile) {
		return
	}
	profile, err := h.application.PutProfile(r.Context(), profile)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, profile)
}

func (h *handler) previewImport(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	if err := r.ParseMultipartForm(maxBodySize); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_csv", "CSVファイルを読み取れません。")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "file_required", "CSVファイルを選択してください。")
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxBodySize))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_csv", "CSVファイルを読み取れません。")
		return
	}
	var mapping domain.CSVMapping
	if mappingJSON := r.FormValue("mapping"); mappingJSON != "" {
		if err := json.Unmarshal([]byte(mappingJSON), &mapping); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_mapping", "列マッピングが不正です。")
			return
		}
	}
	var decisions []domain.ImportIdentityDecision
	if encoded := r.FormValue("identity_decisions"); encoded != "" {
		if err := json.Unmarshal([]byte(encoded), &decisions); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_identity_decisions", "明細の確認指定が不正です。")
			return
		}
	}
	var reconciliationDecisions []domain.ReconciliationDecision
	if encoded := r.FormValue("reconciliation_decisions"); encoded != "" {
		if err := json.Unmarshal([]byte(encoded), &reconciliationDecisions); err != nil {
			writeError(w, 400, "invalid_reconciliation", "購入照合の指定が不正です")
			return
		}
	}
	preview, err := h.application.PreviewReconciledImport(
		r.Context(),
		data,
		mapping,
		r.FormValue("source"),
		r.FormValue("source_account_name"),
		decisions, reconciliationDecisions, domain.ImportPreviewOptions{FileName: header.Filename, ConfirmReactivation: r.FormValue("confirm_reactivation") == "true"},
	)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func (h *handler) commitImport(w http.ResponseWriter, r *http.Request) {
	var request struct {
		PreviewID string `json:"preview_id"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	result, err := h.application.CommitImport(r.Context(), request.PreviewID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *handler) listTransactions(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := h.application.ListTransactions(
		r.Context(),
		r.URL.Query().Get("month"),
		limit,
	)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":      items,
		"categories": domain.Categories,
	})
}

func (h *handler) updateTransaction(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	var request domain.MutationInput
	if !decodeJSON(w, r, &request) {
		return
	}
	if request.ID == "" && request.Amount == nil && request.Date == nil && request.Category != nil {
		out, err := h.application.UpdateTransactionCategory(r.Context(), id, *request.Category, request.Remember)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, 200, out)
		return
	}
	request.Action = "correct"
	out, err := h.application.MutateCSV(r.Context(), strconv.FormatInt(id, 10), request)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, 200, out)
}

func (h *handler) dashboard(w http.ResponseWriter, r *http.Request) {
	dashboard, err := h.application.Dashboard(
		r.Context(),
		r.URL.Query().Get("month"),
	)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dashboard)
}

func (h *handler) startConsultation(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Message       string `json:"message"`
		PlannedAmount *int64 `json:"planned_amount"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	consultation, err := h.application.SendChat(
		r.Context(),
		0,
		request.Message,
		request.PlannedAmount,
	)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, consultation)
}

func (h *handler) continueConsultation(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	var request struct {
		Message       string `json:"message"`
		PlannedAmount *int64 `json:"planned_amount"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	consultation, err := h.application.SendChat(
		r.Context(),
		id,
		request.Message,
		request.PlannedAmount,
	)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, consultation)
}

func (h *handler) updateConsultationResult(
	w http.ResponseWriter,
	r *http.Request,
) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	var update domain.ConsultationResultUpdate
	if !decodeJSON(w, r, &update) {
		return
	}
	consultation, err := h.application.UpdateConsultationResult(
		r.Context(),
		id,
		update,
	)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, consultation)
}

func (h *handler) listConsultations(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := h.application.ListChats(r.Context(), limit)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *handler) getConsultation(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	consultation, err := h.application.GetChat(r.Context(), id)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, consultation)
}

func (h *handler) createReview(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Month string `json:"month"`
	}
	if !decodeOptionalJSON(w, r, &request) {
		return
	}
	review, err := h.application.CreateMonthlyReview(r.Context(), request.Month)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, review)
}

func (h *handler) latestReview(w http.ResponseWriter, r *http.Request) {
	review, err := h.application.LatestReview(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, review)
}

func (h *handler) listMemories(w http.ResponseWriter, r *http.Request) {
	items, err := h.application.ListMemories(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *handler) createMemory(w http.ResponseWriter, r *http.Request) {
	var item domain.MemoryItem
	if !decodeJSON(w, r, &item) {
		return
	}
	item.ID = 0
	saved, err := h.application.SaveMemory(r.Context(), item)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, saved)
}

func (h *handler) updateMemory(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	var item domain.MemoryItem
	if !decodeJSON(w, r, &item) {
		return
	}
	item.ID = id
	saved, err := h.application.SaveMemory(r.Context(), item)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

func (h *handler) deleteMemory(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	if err := h.application.DeleteMemory(r.Context(), id); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func parseID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_id", "IDが不正です。")
		return 0, false
	}
	return id, true
}

func decodeJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	defer r.Body.Close()
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "JSONリクエストを読み取れません。")
		return false
	}
	if err := ensureEOF(decoder); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "JSONは1つだけ送信してください。")
		return false
	}
	return true
}

func decodeOptionalJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	if r.Body == nil || r.ContentLength == 0 {
		return true
	}
	return decodeJSON(w, r, target)
}

func ensureEOF(decoder *json.Decoder) error {
	var extra any
	err := decoder.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("multiple JSON values")
	}
	return err
}

func writeServiceError(w http.ResponseWriter, err error) {
	switch {
	case application.IsWithdrawalPreparing(err):
		writeError(w, http.StatusServiceUnavailable, "withdrawal_preparation_unconfirmed", "退会申し込みの状況を確認できないため、現在この操作はできません。サポートへお問い合わせください。")
	case errors.Is(err, consultation.ErrConsentRequired):
		writeError(w, http.StatusForbidden, "consent_required", "外部AIへの送信には説明の確認と同意が必要です。")
	case errors.Is(err, consultation.ErrConsentUnavailable):
		writeError(w, http.StatusServiceUnavailable, "consent_unavailable", "外部AIへの送信許可を確認できません。")
	case errors.Is(err, consultation.ErrAIOutcomeUnknown):
		writeError(w, http.StatusServiceUnavailable, "ai_outcome_unknown", "外部AIへの送信の有無や終了状況を確認できません。送信された可能性があります。")
	case errors.Is(err, application.ErrRequestsStopping):
		writeError(w, http.StatusServiceUnavailable, "service_stopping", "処理を終了しています。保存結果は再起動後に同じ送信IDで確認してください。")
	case errors.Is(err, consultation.ErrRequestPayload):
		writeError(w, http.StatusConflict, "request_payload_changed", "同じ送信IDで相談内容は変更できません。")
	case errors.Is(err, consultation.ErrRequestBusy):
		writeError(w, http.StatusConflict, "request_processing", "別の相談を処理しています。結果を確認してから再送してください。")
	case errors.Is(err, consultation.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "対象データがありません。")
	case errors.Is(err, consultation.ErrConflict):
		writeError(w, http.StatusConflict, "conversation_changed", "会話が更新されました。読み直して再試行してください。")
	case application.IsNotFound(err):
		writeError(w, http.StatusNotFound, "not_found", "対象データがありません。")
	case isUserError(err):
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
	default:
		log.Printf("request failed: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "処理に失敗しました。再試行してください。")
	}
}

func isUserError(err error) bool {
	text := err.Error()
	keywords := []string{
		"入力", "必須", "不正", "選択", "指定", "CSV", "列", "日付", "金額",
		"プレビュー", "カテゴリ", "メッセージ", "相談内容", "評価",
	}
	for _, keyword := range keywords {
		if strings.Contains(text, keyword) {
			return true
		}
	}
	return false
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{
		"error":   code,
		"message": message,
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("response encoding failed: %v", err)
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func logMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		writer := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(writer, r)
		path := r.URL.Path
		// A misdirected receipt in a path suffix must not reach access logs.
		if strings.HasPrefix(path, "/account-deletion-status") {
			path = "/account-deletion-status"
		}
		log.Printf(
			"%s %s status=%d duration=%s",
			r.Method,
			path,
			writer.status,
			time.Since(start).Round(time.Millisecond),
		)
	})
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		w.Header().Set("Access-Control-Allow-Methods", "GET,POST,PUT,PATCH,DELETE,OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Printf("panic recovered: %v", recovered)
				writeError(w, http.StatusInternalServerError, "internal_error", "処理に失敗しました。")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (h *handler) submitChatRequest(w http.ResponseWriter, r *http.Request) {
	var input application.ChatRequestInput
	if !decodeJSON(w, r, &input) {
		return
	}
	receipt, err := h.application.SubmitChatRequest(r.Context(), r.PathValue("request_id"), input)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, receipt)
}
func (h *handler) getChatRequest(w http.ResponseWriter, r *http.Request) {
	receipt, err := h.application.GetChatRequest(r.Context(), r.PathValue("request_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, receipt)
}
func (h *handler) cancelChatRequest(w http.ResponseWriter, r *http.Request) {
	receipt, err := h.application.CancelChatRequest(r.Context(), r.PathValue("request_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, receipt)
}
