package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
)

func TestWithdrawalPreparingHTTPIsUnconfirmed(t *testing.T) {
	// Any application operation receiving the wrapped repository error must
	// report an unconfirmed outcome, not accepted or a definite rejection.
	w := httptest.NewRecorder()
	writeServiceError(w, fmt.Errorf("repository: %w", identity.ErrWithdrawalPreparing))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"error":"withdrawal_preparation_unconfirmed"`) || strings.Contains(w.Body.String(), `"requested":true`) {
		t.Fatalf("operation: %d %s", w.Code, w.Body.String())
	}

	h := NewWithConsent(nil, &consentFake{err: identity.ErrWithdrawalPreparing})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/ai-consent", strings.NewReader(`{"version":"v1","generation":0}`)))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"error":"withdrawal_preparation_unconfirmed"`) || strings.Contains(w.Body.String(), `"status":"granted"`) {
		t.Fatalf("consent: %d %s", w.Code, w.Body.String())
	}

	store := &withdrawalFake{records: map[int64]bool{}, requestErr: identity.ErrWithdrawalPreparing}
	h = NewWithServices(nil, nil, store)
	w = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/account-deletion-request", nil)
	req = req.WithContext(identity.WithUser(req.Context(), 701))
	h.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"error":"withdrawal_preparation_unconfirmed"`) || strings.Contains(w.Body.String(), `"requested":true`) {
		t.Fatalf("withdrawal: %d %s", w.Code, w.Body.String())
	}
}
