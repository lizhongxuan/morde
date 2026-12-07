package eventtrigger

import (
	"errors"
	"regexp"
	"time"

	"morde/server/internal/domain"
)

type DeliveryStatus string

// WebhookProtocol identifies the signing and payload contract used at intake.
// Empty values from pre-protocol callers are treated as the generic Morde contract.
type WebhookProtocol string

const (
	WebhookProtocolGeneric WebhookProtocol = "generic"
	WebhookProtocolGitHub  WebhookProtocol = "github"
)

func (protocol WebhookProtocol) Normalize() WebhookProtocol {
	if protocol == "" {
		return WebhookProtocolGeneric
	}
	return protocol
}

func (protocol WebhookProtocol) Valid() bool {
	switch protocol.Normalize() {
	case WebhookProtocolGeneric, WebhookProtocolGitHub:
		return true
	default:
		return false
	}
}

const (
	DeliveryPending       DeliveryStatus = "pending"
	DeliveryIgnored       DeliveryStatus = "ignored"
	DeliveryPendingReview DeliveryStatus = "pending_review"
	DeliveryProcessing    DeliveryStatus = "processing"
	DeliveryDispatched    DeliveryStatus = "dispatched"
	DeliveryFailed        DeliveryStatus = "failed"
	DeliveryUnknown       DeliveryStatus = "unknown"
)

var deliveryIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/-]{0,127}$`)
var deliveryErrorCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func (status DeliveryStatus) Valid() bool {
	switch status {
	case DeliveryPending, DeliveryIgnored, DeliveryPendingReview, DeliveryProcessing, DeliveryDispatched, DeliveryFailed, DeliveryUnknown:
		return true
	default:
		return false
	}
}

func ValidExternalDeliveryID(value string) bool { return deliveryIDPattern.MatchString(value) }

func ValidEventType(value string) bool { return eventTypePattern.MatchString(value) }

func ValidDeliveryErrorCode(value string) bool { return deliveryErrorCodePattern.MatchString(value) }

// Delivery is the durable receipt and outbox identity; it never contains payload plaintext.
type Delivery struct {
	ReceiptID          string
	OwnerID            string
	TriggerID          ID
	Protocol           WebhookProtocol
	ExternalDeliveryID string
	PayloadSHA256      []byte
	TriggerRevision    int64
	SecretVersion      int64
	EventType          string
	Status             DeliveryStatus
	Attempts           int
	LeaseOwner         string
	LeaseVersion       int64
	LeaseUntil         *time.Time
	AvailableAt        time.Time
	PayloadExpiresAt   *time.Time
	ErrorCode          string
	ReceivedAt         time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
	DispatchedAt       *time.Time
}

func (value Delivery) Validate() error {
	if !domain.ValidOperationID(value.ReceiptID) || !domain.ValidUserID(value.OwnerID) || !ValidID(string(value.TriggerID)) ||
		!value.Protocol.Valid() || !ValidExternalDeliveryID(value.ExternalDeliveryID) || len(value.PayloadSHA256) != 32 ||
		value.TriggerRevision < 1 || value.SecretVersion < 1 || !eventTypePattern.MatchString(value.EventType) ||
		!value.Status.Valid() || value.Attempts < 0 || value.LeaseVersion < 0 ||
		(value.ErrorCode != "" && !deliveryErrorCodePattern.MatchString(value.ErrorCode)) {
		return errors.New("event trigger delivery identity is invalid")
	}
	if value.Status == DeliveryProcessing {
		if value.Attempts < 1 || value.LeaseOwner == "" || value.LeaseVersion < 1 || value.LeaseUntil == nil || value.LeaseUntil.IsZero() {
			return errors.New("event trigger delivery lease is invalid")
		}
	} else if value.LeaseOwner != "" || value.LeaseUntil != nil {
		return errors.New("inactive event trigger delivery retains a lease")
	}
	if value.Status == DeliveryDispatched {
		if value.DispatchedAt == nil || value.DispatchedAt.IsZero() {
			return errors.New("dispatched event trigger delivery is missing its completion time")
		}
	} else if value.DispatchedAt != nil {
		return errors.New("non-dispatched event trigger delivery has a completion time")
	}
	if value.Status == DeliveryIgnored && value.PayloadExpiresAt != nil {
		return errors.New("ignored event trigger delivery retains a payload")
	}
	return nil
}
