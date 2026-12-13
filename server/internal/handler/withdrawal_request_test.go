package handler

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
)

type withdrawalFake struct {
	records    map[int64]bool
	fail       bool
	requestErr error
}

func (s *withdrawalFake) WithdrawalAcceptanceEnabled(context.Context) bool { return false }

func (s *withdrawalFake) WithdrawalStatus(ctx context.Context) (bool, string, error) {
	if s.fail {
		return false, "", errors.New("db")
	}
	if s.records[identity.UserID(ctx)] {
		return true, strings.Repeat("a", 64), nil
	}
	return false, "", nil
}
func (s *withdrawalFake) RequestAccountDeletion(ctx context.Context) (string, error) {
	if s.requestErr != nil {
		return "", s.requestErr
	}
	if s.fail {
		return "", errors.New("db")
	}
	s.records[identity.UserID(ctx)] = true
	return strings.Repeat("a", 64), nil
}
func (s *withdrawalFake) DeletionCompleted(_ context.Context, receipt string) (bool, error) {
	if s.fail {
		return false, errors.New("db")
	}
	return receipt == strings.Repeat("a", 64), nil
}
func TestWithdrawalRequestOwnerRetryAndFailure(t *testing.T) {
	store := &withdrawalFake{records: map[int64]bool{}}
	h := NewWithServices(nil, nil, store)
	call := func(method string, user int64) *httptest.ResponseRecorder {
		path := "/withdrawal-request"
		if method == http.MethodPut {
			path = "/account-deletion-request"
		}
		r := httptest.NewRequest(method, path, nil)
		if user > 0 {
			r = r.WithContext(identity.WithUser(r.Context(), user))
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("withdrawal response may be cached")
		}
		return w
	}
	for i := 0; i < 2; i++ {
		if w := call(http.MethodPut, 1); w.Code != 200 || !strings.Contains(w.Body.String(), `"deletion_requested":true`) || !strings.Contains(w.Body.String(), `"requested":true`) {
			t.Fatalf("retry %d %s", w.Code, w.Body)
		}
	}
	if w := call(http.MethodGet, 2); w.Code != 200 || !strings.Contains(w.Body.String(), `"requested":false`) {
		t.Fatalf("owner isolation %d %s", w.Code, w.Body)
	}
	if w := call(http.MethodGet, 2); !strings.Contains(w.Body.String(), `"accepting":false`) {
		t.Fatalf("unexpected acceptance status: %s", w.Body)
	}
	store.fail = true
	if w := call(http.MethodPut, 2); w.Code != 503 || strings.Contains(w.Body.String(), `"requested":true`) {
		t.Fatalf("error %d %s", w.Code, w.Body)
	}
}

func TestPublicReceiptOnlyAcceptsOneBoundedBodyField(t *testing.T) {
	store := &withdrawalFake{}
	h := NewWithServices(nil, nil, store)
	receipt := strings.Repeat("a", 64)
	body := `{"receipt":"` + receipt + `"}`
	post := func(query, media, input string) int {
		r := httptest.NewRequest("POST", "/account-deletion-status"+query, strings.NewReader(input))
		r.Header.Set("Content-Type", media)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if strings.Contains(w.Body.String(), receipt) || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("receipt exposed")
		}
		return w.Code
	}
	for _, bad := range []string{"", "{}", body + "{}", body + strings.Repeat(" ", 257), body[:len(body)-1] + "," + body[1:], strings.ToUpper(body), `{"receipt":12}`, `{"receipt":"short"}`} {
		if post("", "application/json", bad) != 400 {
			t.Fatal("invalid receipt accepted")
		}
	}
	if post("?receipt="+receipt, "application/json", body) != 400 || post("", "text/plain", body) != 400 {
		t.Fatal("wrong transport")
	}
	if post("", "application/json; charset=utf-8", body) != 200 {
		t.Fatal("valid request refused")
	}
	store.fail = true
	if post("", "application/json", body) != 503 {
		t.Fatal("unknown treated as success")
	}
}

func TestReceiptNotInAccessLog(t *testing.T) {
	var output strings.Builder
	defer log.SetOutput(log.Writer())
	log.SetOutput(&output)
	h := NewWithServices(nil, nil, &withdrawalFake{})
	code := strings.Repeat("a", 64)
	for path, want := range map[string]int{
		"/account-deletion-status":                 200,
		"/account-deletion-status/" + code:         404,
		"/account-deletion-status?receipt=" + code: 400,
		"/account-deletion-%73tatus":               400,
	} {
		r := httptest.NewRequest("POST", path, strings.NewReader(`{"receipt":"`+code+`"}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want || strings.Contains(output.String(), code) {
			t.Fatalf("unsafe lookup response or log, status %d", w.Code)
		}
	}
}
