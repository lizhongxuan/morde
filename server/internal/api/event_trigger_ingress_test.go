package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
)

type eventTriggerIngressFake struct {
	command  app.ReceiveEventTriggerDeliveryCommand
	trigger  string
	called   bool
	response app.EventTriggerDeliveryReceipt
	err      error
}

func (fake *eventTriggerIngressFake) Accept(_ context.Context, triggerID string,
	command app.ReceiveEventTriggerDeliveryCommand) (app.EventTriggerDeliveryReceipt, error) {
	fake.called, fake.trigger, fake.command = true, triggerID, command
	if fake.err != nil {
		return app.EventTriggerDeliveryReceipt{}, fake.err
	}
	return fake.response, nil
}

func TestEventTriggerIngressVerifiesRawBodyContractAndReturnsDurableReceipt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := []byte(strings.Repeat("s", app.EventTriggerWebhookMinSecretBytes))
	body := []byte(`{"event_type":"build.failed","data":{"build":42}}`)
	timestamp := fmt.Sprint(time.Now().Unix())
	deliveryID := "delivery-42"
	signature, err := app.SignEventTriggerWebhook(app.EventTriggerWebhookSigningInput{
		Secret: secret, Timestamp: timestamp, DeliveryID: deliveryID, Body: body,
	})
	if err != nil {
		t.Fatal(err)
	}
	fake := &eventTriggerIngressFake{response: app.EventTriggerDeliveryReceipt{
		ReceiptID: "o1234567", Status: eventtrigger.DeliveryPending, ReceivedAt: time.Now().UTC(),
	}}
	router := gin.New()
	RegisterEventTriggerIngressRoute(router, fake)
	request := httptest.NewRequest(http.MethodPost, "/hooks/e1234567", strings.NewReader(string(body)))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Morde-Webhook-Timestamp", timestamp)
	request.Header.Set("X-Morde-Webhook-Delivery-ID", deliveryID)
	request.Header.Set("X-Morde-Webhook-Signature", signature)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("ingress status/cache = %d/%q, body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	if !fake.called || fake.trigger != "e1234567" || fake.command.EventType != "build.failed" ||
		fake.command.DeliveryID != deliveryID || string(fake.command.Body) != string(body) {
		t.Fatalf("service was not given the exact authenticated request: %#v", fake)
	}
	if !strings.Contains(response.Body.String(), `"receipt_id":"o1234567"`) {
		t.Fatalf("receipt identity missing from 202 response: %s", response.Body.String())
	}
}

func TestEventTriggerIngressParsesGitHubDeliveryHeadersWithoutChangingRawBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"action":"finish-build","client_payload":{"task_id":"q1234567","task_revision":4,"wait_sequence":2}}`)
	fake := &eventTriggerIngressFake{response: app.EventTriggerDeliveryReceipt{
		ReceiptID: "o1234567", Status: eventtrigger.DeliveryPending, ReceivedAt: time.Now().UTC(),
	}}
	router := gin.New()
	RegisterEventTriggerIngressRoute(router, fake)
	request := httptest.NewRequest(http.MethodPost, "/hooks/e1234567", strings.NewReader(string(body)))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-GitHub-Delivery", "72d3162e-cc78-11e3-81ab-4c9367dc0958")
	request.Header.Set("X-GitHub-Event", "repository_dispatch")
	request.Header.Set("X-Hub-Signature-256", "sha256="+strings.Repeat("a", 64))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("GitHub ingress status = %d: %s", response.Code, response.Body.String())
	}
	if !fake.called || fake.command.Protocol != eventtrigger.WebhookProtocolGitHub || fake.command.EventType != "repository_dispatch" ||
		fake.command.DeliveryID != "72d3162e-cc78-11e3-81ab-4c9367dc0958" || fake.command.Timestamp != "" || string(fake.command.Body) != string(body) {
		t.Fatalf("GitHub headers/raw body not passed to service: %#v", fake.command)
	}
}

func TestEventTriggerIngressRejectsPartialOrMixedSignatureProtocols(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name    string
		prepare func(*http.Request)
	}{
		{
			name: "partial GitHub headers",
			prepare: func(request *http.Request) {
				request.Header.Set("X-GitHub-Delivery", "72d3162e-cc78-11e3-81ab-4c9367dc0958")
			},
		},
		{
			name: "mixed protocols",
			prepare: func(request *http.Request) {
				request.Header.Set("X-GitHub-Delivery", "72d3162e-cc78-11e3-81ab-4c9367dc0958")
				request.Header.Set("X-GitHub-Event", "repository_dispatch")
				request.Header.Set("X-Hub-Signature-256", "sha256="+strings.Repeat("a", 64))
				request.Header.Set("X-Morde-Webhook-Timestamp", "2000000000")
			},
		},
		{
			name: "duplicate GitHub delivery header",
			prepare: func(request *http.Request) {
				request.Header.Add("X-GitHub-Delivery", "72d3162e-cc78-11e3-81ab-4c9367dc0958")
				request.Header.Add("X-GitHub-Delivery", "72d3162e-cc78-11e3-81ab-4c9367dc0959")
				request.Header.Set("X-GitHub-Event", "repository_dispatch")
				request.Header.Set("X-Hub-Signature-256", "sha256="+strings.Repeat("a", 64))
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &eventTriggerIngressFake{}
			router := gin.New()
			RegisterEventTriggerIngressRoute(router, fake)
			request := httptest.NewRequest(http.MethodPost, "/hooks/e1234567", strings.NewReader(`{"action":"x"}`))
			request.Header.Set("Content-Type", "application/json")
			test.prepare(request)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || fake.called {
				t.Fatalf("ambiguous/incomplete headers accepted: status=%d called=%t body=%s", response.Code, fake.called, response.Body.String())
			}
		})
	}
}

func TestEventTriggerIngressRejectsAmbiguousOrUnsignedEventTypeBeforeAccept(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fake := &eventTriggerIngressFake{}
	router := gin.New()
	RegisterEventTriggerIngressRoute(router, fake)
	for _, body := range []string{
		`{"event_type":"build.failed","event_type":"build.started"}`,
		`{"data":{"event_type":"build.failed"}}`,
		`{"event_type":42}`,
		`{"event_type":"build.failed"} {}`,
	} {
		request := httptest.NewRequest(http.MethodPost, "/hooks/e1234567", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Morde-Webhook-Timestamp", "1")
		request.Header.Set("X-Morde-Webhook-Delivery-ID", "delivery-42")
		request.Header.Set("X-Morde-Webhook-Signature", "sha256="+strings.Repeat("0", 64))
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || fake.called {
			t.Fatalf("body %s accepted or returned unexpected status %d: %s", body, response.Code, response.Body.String())
		}
	}
}

func TestEventTriggerIngressMapsAuthenticationConflictAndOversize(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name string
		err  error
		want int
	}{
		{name: "signature", err: &app.EventTriggerWebhookSignatureError{Code: app.EventTriggerWebhookSignatureMismatch}, want: http.StatusUnauthorized},
		{name: "conflict", err: domain.NewError(domain.CodeIdempotencyConflict, "conflict"), want: http.StatusConflict},
		{name: "rate limited", err: domain.NewError(domain.CodeRateLimited, "limited"), want: http.StatusTooManyRequests},
		{name: "unavailable", err: fmt.Errorf("database unavailable"), want: http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &eventTriggerIngressFake{err: tc.err}
			router := gin.New()
			RegisterEventTriggerIngressRoute(router, fake)
			body := []byte(`{"event_type":"build.failed"}`)
			timestamp := fmt.Sprint(time.Now().Unix())
			deliveryID := "delivery-42"
			signature, err := app.SignEventTriggerWebhook(app.EventTriggerWebhookSigningInput{
				Secret: []byte(strings.Repeat("s", app.EventTriggerWebhookMinSecretBytes)), Timestamp: timestamp,
				DeliveryID: deliveryID, Body: body,
			})
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodPost, "/hooks/e1234567", strings.NewReader(string(body)))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("X-Morde-Webhook-Timestamp", timestamp)
			request.Header.Set("X-Morde-Webhook-Delivery-ID", deliveryID)
			request.Header.Set("X-Morde-Webhook-Signature", signature)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", response.Code, tc.want, response.Body.String())
			}
		})
	}

	fake := &eventTriggerIngressFake{}
	router := gin.New()
	RegisterEventTriggerIngressRoute(router, fake)
	body := strings.Repeat("x", app.EventTriggerWebhookMaxBodyBytes+1)
	request := httptest.NewRequest(http.MethodPost, "/hooks/e1234567", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Morde-Webhook-Timestamp", fmt.Sprint(time.Now().Unix()))
	request.Header.Set("X-Morde-Webhook-Delivery-ID", "delivery-42")
	request.Header.Set("X-Morde-Webhook-Signature", "sha256="+strings.Repeat("0", 64))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge || fake.called {
		t.Fatalf("oversized request status/called = %d/%t: %s", response.Code, fake.called, response.Body.String())
	}
}
