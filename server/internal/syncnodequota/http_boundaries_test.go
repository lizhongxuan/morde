package syncnodequota

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"morde/server/internal/domain"
)

func TestQuotaHandlerReportsSafeServiceFailures(t *testing.T) {
	for _, scenario := range []struct {
		code   domain.ErrorCode
		status int
	}{
		{domain.CodeInvalidArgument, http.StatusBadRequest},
		{domain.CodeUnauthenticated, http.StatusUnauthorized},
		{domain.CodeForbidden, http.StatusForbidden},
		{domain.CodeNotFound, http.StatusNotFound},
		{domain.CodeRequestTooLarge, http.StatusRequestEntityTooLarge},
		{domain.CodeRateLimited, http.StatusTooManyRequests},
		{domain.CodeQuotaExceeded, http.StatusConflict},
		{domain.CodeCapacityExceeded, http.StatusConflict},
		{domain.CodeWorkspaceBusy, http.StatusConflict},
		{domain.CodeWorkspaceConflict, http.StatusConflict},
		{domain.CodeInvalidState, http.StatusConflict},
		{domain.CodeIdempotencyConflict, http.StatusConflict},
		{domain.CodeConflict, http.StatusConflict},
		{domain.CodeTransferExpired, http.StatusConflict},
		{domain.CodeInternal, http.StatusInternalServerError},
	} {
		t.Run(string(scenario.code), func(t *testing.T) {
			service := &fakeService{abortErr: domain.NewError(scenario.code, "private backend detail")}
			handler, err := NewHandler("u1234567", service)
			if err != nil {
				t.Fatal(err)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/reservations/r1234567/abort", nil))
			if response.Code != scenario.status || !strings.Contains(response.Body.String(), string(scenario.code)) ||
				strings.Contains(response.Body.String(), "private backend detail") || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("unsafe error response: status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
			}
		})
	}
}

func TestQuotaHandlerRejectsUnexpectedMethodBodyOrRoute(t *testing.T) {
	service := &fakeService{}
	handler, err := NewHandler("u1234567", service)
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodGet, "/v1/reservations", "", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/reservations/r1234567/settle", "", http.StatusMethodNotAllowed},
		{http.MethodDelete, "/v1/reservations/r1234567/abort", "", http.StatusMethodNotAllowed},
		{http.MethodPost, "/v1/reservations/r1234567/settle", "unexpected", http.StatusBadRequest},
		{http.MethodPost, "/v1/reservations/r1234567/abort", "unexpected", http.StatusBadRequest},
		{http.MethodPost, "/v1/reservations/r1234567/unknown", "", http.StatusNotFound},
		{http.MethodPost, "/v1/reservations/r1234567/abort?owner=other", "", http.StatusBadRequest},
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(scenario.method, scenario.path, strings.NewReader(scenario.body)))
		if response.Code != scenario.status || scenario.status == http.StatusMethodNotAllowed && response.Header().Get("Allow") != http.MethodPost {
			t.Errorf("%s %s: status=%d headers=%v", scenario.method, scenario.path, response.Code, response.Header())
		}
	}
	if service.reserveCall != 0 || service.settleCall != 0 || service.abortCall != 0 {
		t.Fatalf("invalid requests reached the service: %+v", service)
	}
}

type invalidQuotaReceiptService struct{}

func (invalidQuotaReceiptService) Reserve(context.Context, string, ReserveRequest) (Receipt, error) {
	return Receipt{ReservationID: "../invalid", State: "reserved"}, nil
}
func (invalidQuotaReceiptService) Settle(context.Context, string, string) (Receipt, error) {
	return Receipt{ReservationID: "../invalid", State: "settled"}, nil
}
func (invalidQuotaReceiptService) Abort(context.Context, string, string) (Receipt, error) {
	return Receipt{ReservationID: "../invalid", State: "aborted"}, nil
}

func TestQuotaHandlerRejectsInvalidServiceReceipts(t *testing.T) {
	handler, err := NewHandler("u1234567", invalidQuotaReceiptService{})
	if err != nil {
		t.Fatal(err)
	}
	reserve := httptest.NewRequest(http.MethodPost, "/v1/reservations", strings.NewReader(`{"workspace_id":"w1234567","folder_id":"morde-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","operation_id":"op-1","path":"file.txt","operation":"upsert","size_bytes":3}`))
	reserve.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, reserve)
	if response.Code != http.StatusInternalServerError || !strings.Contains(response.Body.String(), "invalid receipt") {
		t.Fatalf("invalid reserve receipt: status=%d body=%s", response.Code, response.Body.String())
	}
	for _, endpoint := range []string{"settle", "abort"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/reservations/r1234567/"+endpoint, nil))
		if response.Code != http.StatusInternalServerError || !strings.Contains(response.Body.String(), "invalid receipt") {
			t.Fatalf("invalid %s receipt: status=%d body=%s", endpoint, response.Code, response.Body.String())
		}
	}
}
