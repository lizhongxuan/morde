package eventtrigger

import (
	"bytes"
	"testing"
	"time"
)

func TestDeliveryStatusAndExternalDeliveryID(t *testing.T) {
	for _, status := range []DeliveryStatus{DeliveryPending, DeliveryIgnored, DeliveryPendingReview, DeliveryProcessing, DeliveryDispatched, DeliveryFailed, DeliveryUnknown} {
		if !status.Valid() {
			t.Errorf("status %q should be valid", status)
		}
	}
	if DeliveryStatus("retrying").Valid() {
		t.Fatal("unknown delivery status was accepted")
	}
	if !ValidExternalDeliveryID("delivery/one:2.3-4_A") || !ValidExternalDeliveryID("D") ||
		ValidExternalDeliveryID("") || ValidExternalDeliveryID(" leading") || ValidExternalDeliveryID("has space") ||
		ValidExternalDeliveryID("newline\n") || ValidExternalDeliveryID(string(bytes.Repeat([]byte{'a'}, 129))) {
		t.Fatal("external delivery ID validation accepted or rejected an unexpected value")
	}
}

func TestWebhookProtocolDefaultsToGenericAndRejectsUnknownValues(t *testing.T) {
	if (WebhookProtocol("")).Normalize() != WebhookProtocolGeneric || !WebhookProtocol("").Valid() ||
		!WebhookProtocolGitHub.Valid() || WebhookProtocol("custom").Valid() {
		t.Fatal("webhook protocol normalization or validation is incorrect")
	}
}

func TestDeliveryValidateStatusAndLeaseContracts(t *testing.T) {
	valid := validDelivery()
	if err := valid.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}

	leased := validDelivery()
	leaseUntil := time.Now().UTC().Add(time.Minute)
	leased.Status = DeliveryProcessing
	leased.Attempts = 1
	leased.LeaseOwner = "worker-a"
	leased.LeaseVersion = 1
	leased.LeaseUntil = &leaseUntil
	if err := leased.Validate(); err != nil {
		t.Fatalf("valid processing lease rejected: %v", err)
	}

	dispatched := validDelivery()
	dispatched.Status = DeliveryDispatched
	dispatchedAt := time.Now().UTC()
	dispatched.DispatchedAt = &dispatchedAt
	if err := dispatched.Validate(); err != nil {
		t.Fatalf("valid dispatched delivery rejected: %v", err)
	}

	cases := map[string]func(*Delivery){
		"receipt ID":               func(value *Delivery) { value.ReceiptID = "bad" },
		"owner ID":                 func(value *Delivery) { value.OwnerID = "bad" },
		"trigger ID":               func(value *Delivery) { value.TriggerID = "bad" },
		"external ID":              func(value *Delivery) { value.ExternalDeliveryID = "has space" },
		"digest":                   func(value *Delivery) { value.PayloadSHA256 = []byte("short") },
		"trigger revision":         func(value *Delivery) { value.TriggerRevision = 0 },
		"secret version":           func(value *Delivery) { value.SecretVersion = 0 },
		"event type":               func(value *Delivery) { value.EventType = "Push" },
		"status":                   func(value *Delivery) { value.Status = "unknown_status" },
		"protocol":                 func(value *Delivery) { value.Protocol = "custom" },
		"negative attempts":        func(value *Delivery) { value.Attempts = -1 },
		"negative lease":           func(value *Delivery) { value.LeaseVersion = -1 },
		"error code":               func(value *Delivery) { value.ErrorCode = "secret leaked" },
		"missing processing lease": func(value *Delivery) { value.Status = DeliveryProcessing },
		"pending with lease": func(value *Delivery) {
			value.LeaseOwner = "worker-a"
			value.LeaseVersion = 1
			now := time.Now()
			value.LeaseUntil = &now
		},
		"missing dispatched time":           func(value *Delivery) { value.Status = DeliveryDispatched },
		"other status with dispatched time": func(value *Delivery) { now := time.Now(); value.DispatchedAt = &now },
		"ignored payload": func(value *Delivery) {
			value.Status = DeliveryIgnored
			now := time.Now()
			value.PayloadExpiresAt = &now
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			value := validDelivery()
			mutate(&value)
			if err := value.Validate(); err == nil {
				t.Fatal("Validate() succeeded for invalid delivery")
			}
		})
	}
}

func validDelivery() Delivery {
	return Delivery{
		ReceiptID: "o1234567", OwnerID: "u1234567", TriggerID: "e1234567", ExternalDeliveryID: "delivery-123",
		PayloadSHA256: bytes.Repeat([]byte{0x42}, 32), TriggerRevision: 2, SecretVersion: 1,
		EventType: "build.completed", Status: DeliveryPending, AvailableAt: time.Now().UTC(),
	}
}
