package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
)

type eventTriggerDeliveryIngressService interface {
	Accept(context.Context, string, app.ReceiveEventTriggerDeliveryCommand) (app.EventTriggerDeliveryReceipt, error)
}

type eventTriggerDeliveryReceiptResponse struct {
	ReceiptID  string    `json:"receipt_id"`
	Status     string    `json:"status"`
	Duplicate  bool      `json:"duplicate"`
	ReceivedAt time.Time `json:"received_at"`
}

// RegisterEventTriggerIngressRoute mounts the signed public webhook endpoint.
// It intentionally does not use the Portal session or CSRF middleware.
func RegisterEventTriggerIngressRoute(engine *gin.Engine, service eventTriggerDeliveryIngressService) {
	engine.POST("/hooks/:trigger_id", func(c *gin.Context) {
		if service == nil {
			writePublicWebhookUnavailable(c)
			return
		}
		if mediaType, _, err := mime.ParseMediaType(c.GetHeader("Content-Type")); err != nil || mediaType != "application/json" {
			writePublicWebhookError(c, http.StatusUnsupportedMediaType, "invalid_content_type", "content type must be application/json")
			return
		}
		protocol, timestamp, deliveryID, eventType, signature, ok := eventTriggerWebhookHeaders(c)
		if !ok {
			writePublicWebhookError(c, http.StatusBadRequest, "invalid_request", "webhook signature headers are incomplete or ambiguous")
			return
		}

		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, app.EventTriggerWebhookMaxBodyBytes)
		body, err := io.ReadAll(c.Request.Body)
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				writePublicWebhookError(c, http.StatusRequestEntityTooLarge, string(domain.CodeRequestTooLarge), "webhook body exceeds the size limit")
				return
			}
			writePublicWebhookUnavailable(c)
			return
		}
		if protocol == eventtrigger.WebhookProtocolGeneric {
			eventType, err = signedWebhookEventType(body)
			if err != nil {
				writePublicWebhookError(c, http.StatusBadRequest, "invalid_request", "webhook JSON must contain one event_type string")
				return
			}
		}
		receipt, err := service.Accept(c.Request.Context(), c.Param("trigger_id"), app.ReceiveEventTriggerDeliveryCommand{
			Protocol: protocol, EventType: eventType, Timestamp: timestamp, DeliveryID: deliveryID, Signature: signature, Body: body,
		})
		if err != nil {
			writeEventTriggerDeliveryIngressError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusAccepted, eventTriggerDeliveryReceiptResponse{
			ReceiptID: receipt.ReceiptID, Status: string(receipt.Status), Duplicate: receipt.Duplicate, ReceivedAt: receipt.ReceivedAt,
		})
	})
}

func eventTriggerWebhookHeaders(c *gin.Context) (eventtrigger.WebhookProtocol, string, string, string, string, bool) {
	genericHeaders := []string{"X-Morde-Webhook-Timestamp", "X-Morde-Webhook-Delivery-ID", "X-Morde-Webhook-Signature"}
	githubHeaders := []string{"X-GitHub-Delivery", "X-GitHub-Event", "X-Hub-Signature-256"}
	hasGeneric, hasGitHub := false, false
	for _, name := range genericHeaders {
		hasGeneric = hasGeneric || len(c.Request.Header.Values(name)) > 0
	}
	for _, name := range githubHeaders {
		hasGitHub = hasGitHub || len(c.Request.Header.Values(name)) > 0
	}
	if hasGeneric == hasGitHub {
		return "", "", "", "", "", false
	}
	if hasGitHub {
		deliveryID, deliveryOK := oneWebhookHeader(c, "X-GitHub-Delivery")
		eventType, eventOK := oneWebhookHeader(c, "X-GitHub-Event")
		signature, signatureOK := oneWebhookHeader(c, "X-Hub-Signature-256")
		if !deliveryOK || !eventOK || !signatureOK || !eventtrigger.ValidEventType(eventType) {
			return "", "", "", "", "", false
		}
		return eventtrigger.WebhookProtocolGitHub, "", deliveryID, eventType, signature, true
	}
	timestamp, timestampOK := oneWebhookHeader(c, "X-Morde-Webhook-Timestamp")
	deliveryID, deliveryOK := oneWebhookHeader(c, "X-Morde-Webhook-Delivery-ID")
	signature, signatureOK := oneWebhookHeader(c, "X-Morde-Webhook-Signature")
	if !timestampOK || !deliveryOK || !signatureOK {
		return "", "", "", "", "", false
	}
	return eventtrigger.WebhookProtocolGeneric, timestamp, deliveryID, "", signature, true
}

func oneWebhookHeader(c *gin.Context, name string) (string, bool) {
	values := c.Request.Header.Values(name)
	if len(values) != 1 || values[0] == "" {
		return "", false
	}
	return values[0], true
}

// signedWebhookEventType reads only the top-level event_type field from the
// signed raw JSON. It rejects duplicate keys and trailing JSON values so a
// filter cannot be selected by an unsigned header or parser ambiguity.
func signedWebhookEventType(body []byte) (string, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return "", errors.New("webhook body is not a JSON object")
	}
	var eventType string
	seen := false
	for decoder.More() {
		keyToken, err := decoder.Token()
		key, ok := keyToken.(string)
		if err != nil || !ok {
			return "", errors.New("webhook JSON object key is invalid")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return "", errors.New("webhook JSON value is invalid")
		}
		if key != "event_type" {
			continue
		}
		if seen {
			return "", errors.New("webhook event_type is duplicated")
		}
		seen = true
		if err := json.Unmarshal(value, &eventType); err != nil || eventType == "" {
			return "", errors.New("webhook event_type must be a non-empty string")
		}
	}
	if _, err := decoder.Token(); err != nil {
		return "", errors.New("webhook JSON object is incomplete")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return "", errors.New("webhook body has trailing JSON")
	}
	if !seen {
		return "", errors.New("webhook event_type is missing")
	}
	return eventType, nil
}

func writeEventTriggerDeliveryIngressError(c *gin.Context, err error) {
	var signatureError *app.EventTriggerWebhookSignatureError
	if errors.As(err, &signatureError) {
		switch signatureError.Code {
		case app.EventTriggerWebhookSignatureInvalidInput, app.EventTriggerWebhookSignatureInvalidTime, app.EventTriggerWebhookSignatureInvalidID:
			writePublicWebhookError(c, http.StatusBadRequest, "invalid_request", "webhook signature parameters are invalid")
		case app.EventTriggerWebhookSignatureBodyTooLarge:
			writePublicWebhookError(c, http.StatusRequestEntityTooLarge, string(domain.CodeRequestTooLarge), "webhook body exceeds the size limit")
		default:
			writePublicWebhookError(c, http.StatusUnauthorized, string(domain.CodeUnauthenticated), "webhook authentication failed")
		}
		return
	}
	var appError *domain.Error
	if errors.As(err, &appError) && appError != nil {
		switch appError.Code {
		case domain.CodeUnauthenticated:
			writePublicWebhookError(c, http.StatusUnauthorized, string(domain.CodeUnauthenticated), "webhook authentication failed")
		case domain.CodeRequestTooLarge:
			writePublicWebhookError(c, http.StatusRequestEntityTooLarge, string(domain.CodeRequestTooLarge), "webhook body exceeds the size limit")
		case domain.CodeRateLimited:
			if appError.RetryAfter > 0 {
				seconds := int(appError.RetryAfter.Seconds())
				if seconds < 1 {
					seconds = 1
				}
				c.Header("Retry-After", fmt.Sprintf("%d", seconds))
			}
			writePublicWebhookError(c, http.StatusTooManyRequests, string(domain.CodeRateLimited), "webhook delivery limit was reached")
		case domain.CodeConflict, domain.CodeIdempotencyConflict, domain.CodeQuotaExceeded:
			writePublicWebhookError(c, http.StatusConflict, string(appError.Code), "webhook delivery conflicts with an earlier request")
		case domain.CodeInvalidArgument:
			writePublicWebhookError(c, http.StatusBadRequest, string(domain.CodeInvalidArgument), "webhook request is invalid")
		default:
			writePublicWebhookUnavailable(c)
		}
		return
	}
	writePublicWebhookUnavailable(c)
}

func writePublicWebhookUnavailable(c *gin.Context) {
	writePublicWebhookError(c, http.StatusServiceUnavailable, "unavailable", "webhook could not be durably accepted")
}

func writePublicWebhookError(c *gin.Context, status int, code, message string) {
	c.Header("Cache-Control", "no-store")
	c.JSON(status, gin.H{"error": gin.H{"code": code, "message": message, "details": gin.H{}}})
}
