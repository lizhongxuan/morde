package app

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/identity"
)

type EventTriggerDeliveryPolicy struct {
	MaxPendingTotal               int
	MaxPendingPerTrigger          int
	MaxDeliveriesPerTriggerMinute int
	PayloadRetention              time.Duration
	IdentityRetention             time.Duration
	FingerprintReviewWindow       time.Duration
	LeaseDuration                 time.Duration
	MaxAttempts                   int
	MaxBatchSize                  int
}

func DefaultEventTriggerDeliveryPolicy() EventTriggerDeliveryPolicy {
	return EventTriggerDeliveryPolicy{
		MaxPendingTotal: 10_000, MaxPendingPerTrigger: 1_000, MaxDeliveriesPerTriggerMinute: 60,
		PayloadRetention: 24 * time.Hour, IdentityRetention: 7 * 24 * time.Hour,
		FingerprintReviewWindow: 5 * time.Minute, LeaseDuration: time.Minute, MaxAttempts: 5, MaxBatchSize: 50,
	}
}

func (policy EventTriggerDeliveryPolicy) Validate() error {
	if policy.MaxPendingTotal < 1 || policy.MaxPendingTotal > 1_000_000 ||
		policy.MaxPendingPerTrigger < 1 || policy.MaxPendingPerTrigger > policy.MaxPendingTotal ||
		policy.MaxDeliveriesPerTriggerMinute < 1 || policy.MaxDeliveriesPerTriggerMinute > 100_000 ||
		policy.PayloadRetention != 24*time.Hour || policy.IdentityRetention < 7*24*time.Hour ||
		policy.FingerprintReviewWindow < time.Second || policy.FingerprintReviewWindow > time.Hour ||
		policy.LeaseDuration < 5*time.Second || policy.LeaseDuration > 15*time.Minute ||
		policy.MaxAttempts < 1 || policy.MaxAttempts > 20 || policy.MaxBatchSize < 1 || policy.MaxBatchSize > 100 {
		return fmt.Errorf("event trigger delivery policy is invalid")
	}
	return nil
}

type EventTriggerDeliveryRecord struct {
	Delivery        eventtrigger.Delivery
	PayloadCipher   []byte
	ResultMessageID string
}

type EventTriggerPostOnlyParams struct {
	Trigger  eventtrigger.Trigger
	Delivery eventtrigger.Delivery
	Content  string
}

type EventTriggerPostOnlyStore interface {
	CommitEventTriggerPostOnly(context.Context, EventTriggerPostOnlyParams) (string, error)
}

type EventTriggerDeliveryPostOnlyWriter interface {
	PostOnly(context.Context, eventtrigger.Trigger, eventtrigger.Delivery, string) error
}

// EventTriggerDeliveryView is the owner-visible delivery receipt. It excludes
// payload bytes, signatures, webhook secrets and payload digests.
type EventTriggerDeliveryView struct {
	ReceiptID    string
	EventType    string
	Status       eventtrigger.DeliveryStatus
	Attempts     int
	ErrorCode    string
	ReceivedAt   time.Time
	UpdatedAt    time.Time
	DispatchedAt *time.Time
}

type AcceptEventTriggerDeliveryParams struct {
	Record EventTriggerDeliveryRecord
	Policy EventTriggerDeliveryPolicy
}

type EventTriggerDeliveryClaimParams struct {
	WorkerID string
	Limit    int
	Policy   EventTriggerDeliveryPolicy
}

type EventTriggerDeliveryCompletion struct {
	ReceiptID    string
	WorkerID     string
	LeaseVersion int64
	Status       eventtrigger.DeliveryStatus
	ErrorCode    string
	RetryAt      *time.Time
}

type EventTriggerDeliveryStore interface {
	GetEventTrigger(context.Context, string, string) (EventTriggerRecord, error)
	GetEventTriggerForVerification(context.Context, string) (EventTriggerRecord, error)
	ListEventTriggerDeliveries(context.Context, string, string, int) ([]eventtrigger.Delivery, error)
	AcceptEventTriggerDelivery(context.Context, AcceptEventTriggerDeliveryParams) (EventTriggerDeliveryRecord, bool, error)
	ClaimEventTriggerDeliveries(context.Context, EventTriggerDeliveryClaimParams) ([]EventTriggerDeliveryRecord, error)
	CompleteEventTriggerDelivery(context.Context, EventTriggerDeliveryCompletion, EventTriggerDeliveryPolicy) (eventtrigger.Delivery, error)
	PurgeExpiredEventTriggerDeliveryPayloads(context.Context, int) (int64, error)
	PurgeExpiredEventTriggerDeliveryIdentities(context.Context, int) (int64, error)
}

type ReceiveEventTriggerDeliveryCommand struct {
	Protocol   eventtrigger.WebhookProtocol
	EventType  string
	Timestamp  string
	DeliveryID string
	Signature  string
	Body       []byte
	Now        time.Time
}

type EventTriggerDeliveryReceipt struct {
	ReceiptID  string
	Status     eventtrigger.DeliveryStatus
	Duplicate  bool
	ReceivedAt time.Time
}

type EventTriggerDeliveryService struct {
	store  EventTriggerDeliveryStore
	sealer *Sealer
	policy EventTriggerDeliveryPolicy
	now    func() time.Time
}

func (s *EventTriggerDeliveryService) PostOnly(ctx context.Context, trigger eventtrigger.Trigger,
	delivery eventtrigger.Delivery, content string) error {
	if s == nil || s.store == nil {
		return domain.NewError(domain.CodeUnsupported, "event trigger post_only is unavailable")
	}
	store, ok := s.store.(EventTriggerPostOnlyStore)
	if !ok {
		return domain.NewError(domain.CodeUnsupported, "event trigger post_only storage is unavailable")
	}
	if _, err := store.CommitEventTriggerPostOnly(ctx, EventTriggerPostOnlyParams{
		Trigger: trigger, Delivery: delivery, Content: content,
	}); err != nil {
		return err
	}
	return nil
}

func NewEventTriggerDeliveryService(store EventTriggerDeliveryStore, sealer *Sealer, policy EventTriggerDeliveryPolicy) (*EventTriggerDeliveryService, error) {
	if store == nil || sealer == nil || policy.Validate() != nil {
		return nil, domain.NewError(domain.CodeInvalidArgument, "event trigger delivery dependencies or policy are invalid")
	}
	return &EventTriggerDeliveryService{store: store, sealer: sealer, policy: policy, now: time.Now}, nil
}

// Accept verifies the exact signed body and creates its receipt/outbox atomically.
// eventType must be parsed into its canonical provider value by the trusted HTTP adapter.
func (s *EventTriggerDeliveryService) Accept(ctx context.Context, triggerID string, command ReceiveEventTriggerDeliveryCommand) (EventTriggerDeliveryReceipt, error) {
	if s == nil || s.store == nil || s.sealer == nil {
		return EventTriggerDeliveryReceipt{}, domain.NewError(domain.CodeUnsupported, "event trigger delivery is unavailable")
	}
	protocol := command.Protocol
	if !protocol.Valid() || !eventtrigger.ValidID(triggerID) || !eventtrigger.ValidExternalDeliveryID(command.DeliveryID) || !eventtrigger.ValidEventType(command.EventType) {
		return EventTriggerDeliveryReceipt{}, domain.InvalidArgument("delivery", "webhook delivery identity or event type is invalid")
	}
	now := command.Now
	if now.IsZero() {
		now = s.now()
	}
	trigger, err := s.store.GetEventTriggerForVerification(ctx, triggerID)
	if err != nil {
		if domain.CodeOf(err) == domain.CodeNotFound {
			return EventTriggerDeliveryReceipt{}, domain.NewError(domain.CodeUnauthenticated, "webhook authentication failed")
		}
		return EventTriggerDeliveryReceipt{}, err
	}
	config := trigger.Config
	if config.DeletedAt != nil || !config.Enabled || !config.Protocol.Valid() || !config.HasSecret ||
		config.ExpiresAt != nil && !config.ExpiresAt.After(now) {
		return EventTriggerDeliveryReceipt{}, domain.NewError(domain.CodeUnauthenticated, "webhook authentication failed")
	}
	if string(config.Protocol) != string(protocol) {
		return EventTriggerDeliveryReceipt{}, domain.NewError(domain.CodeUnauthenticated, "webhook authentication failed")
	}
	secret, err := s.sealer.OpenWithAAD(trigger.SecretCipher, eventTriggerSecretAAD(config.OwnerID, triggerID, config.SecretVersion))
	if err != nil {
		return EventTriggerDeliveryReceipt{}, domain.NewError(domain.CodeInvalidState, "event trigger secret integrity check failed")
	}
	defer clear(secret)
	switch protocol {
	case eventtrigger.WebhookProtocolGeneric:
		if err := VerifyEventTriggerWebhook(EventTriggerWebhookVerificationInput{
			EventTriggerWebhookSigningInput: EventTriggerWebhookSigningInput{
				Secret: secret, Timestamp: command.Timestamp, DeliveryID: command.DeliveryID, Body: command.Body,
			},
			Signature: command.Signature, Now: now,
		}); err != nil {
			return EventTriggerDeliveryReceipt{}, err
		}
	case eventtrigger.WebhookProtocolGitHub:
		// The one-time secret is displayed as base64url text. GitHub treats its
		// configured secret as UTF-8 text, so verify using those displayed bytes.
		githubSecret := []byte(base64.RawURLEncoding.EncodeToString(secret))
		if err := VerifyGitHubWebhookPayload(GitHubWebhookVerificationInput{
			Secret: githubSecret, Body: command.Body, Signature: command.Signature,
		}); err != nil {
			return EventTriggerDeliveryReceipt{}, err
		}
	}
	receiptID, err := domain.NewOperationID()
	if err != nil {
		return EventTriggerDeliveryReceipt{}, fmt.Errorf("generate webhook receipt ID: %w", err)
	}
	payloadDigest := sha256.Sum256(command.Body)
	filtered := !containsEventType(config.EventTypes, command.EventType)
	status := eventtrigger.DeliveryPending
	var payloadCipher []byte
	if filtered {
		status = eventtrigger.DeliveryIgnored
	} else {
		payloadCipher, err = s.sealer.SealWithAAD(command.Body, eventTriggerDeliveryPayloadAAD(config.OwnerID, triggerID, receiptID, config.Revision, config.SecretVersion))
		if err != nil {
			return EventTriggerDeliveryReceipt{}, fmt.Errorf("encrypt webhook delivery payload: %w", err)
		}
	}
	delivery := eventtrigger.Delivery{
		ReceiptID: receiptID, OwnerID: config.OwnerID, TriggerID: config.ID, Protocol: protocol, ExternalDeliveryID: command.DeliveryID,
		PayloadSHA256: payloadDigest[:], TriggerRevision: config.Revision, SecretVersion: config.SecretVersion,
		EventType: command.EventType, Status: status, AvailableAt: now.UTC(),
	}
	if err := delivery.Validate(); err != nil {
		return EventTriggerDeliveryReceipt{}, domain.InvalidArgument("delivery", "webhook delivery is invalid")
	}
	stored, inserted, err := s.store.AcceptEventTriggerDelivery(ctx, AcceptEventTriggerDeliveryParams{
		Record: EventTriggerDeliveryRecord{Delivery: delivery, PayloadCipher: payloadCipher}, Policy: s.policy,
	})
	if err != nil {
		return EventTriggerDeliveryReceipt{}, err
	}
	return EventTriggerDeliveryReceipt{
		ReceiptID: stored.Delivery.ReceiptID, Status: stored.Delivery.Status, Duplicate: !inserted,
		ReceivedAt: stored.Delivery.ReceivedAt,
	}, nil
}

func (s *EventTriggerDeliveryService) List(ctx context.Context, principal identity.Principal, triggerID string, limit int) ([]EventTriggerDeliveryView, error) {
	if err := validateEventTriggerPrincipal(principal); err != nil {
		return nil, err
	}
	if s == nil || s.store == nil {
		return nil, domain.NewError(domain.CodeUnsupported, "event trigger deliveries are unavailable")
	}
	if !eventtrigger.ValidID(triggerID) {
		return nil, domain.NewError(domain.CodeNotFound, "event trigger not found")
	}
	if limit < 1 || limit > 100 {
		return nil, domain.InvalidArgument("limit", "delivery page size must be between 1 and 100")
	}
	if _, err := s.store.GetEventTrigger(ctx, principal.UserID, triggerID); err != nil {
		return nil, err
	}
	deliveries, err := s.store.ListEventTriggerDeliveries(ctx, principal.UserID, triggerID, limit)
	if err != nil {
		return nil, err
	}
	views := make([]EventTriggerDeliveryView, 0, len(deliveries))
	for _, delivery := range deliveries {
		view := EventTriggerDeliveryView{
			ReceiptID: delivery.ReceiptID, EventType: delivery.EventType, Status: delivery.Status,
			Attempts: delivery.Attempts, ErrorCode: delivery.ErrorCode,
			ReceivedAt: delivery.ReceivedAt, UpdatedAt: delivery.UpdatedAt,
		}
		if delivery.DispatchedAt != nil {
			dispatchedAt := *delivery.DispatchedAt
			view.DispatchedAt = &dispatchedAt
		}
		views = append(views, view)
	}
	return views, nil
}

func (s *EventTriggerDeliveryService) Claim(ctx context.Context, workerID string, limit int) ([]EventTriggerDeliveryRecord, error) {
	if s == nil || s.store == nil {
		return nil, domain.NewError(domain.CodeUnsupported, "event trigger delivery is unavailable")
	}
	if !validDeliveryWorkerID(workerID) || limit < 1 || limit > s.policy.MaxBatchSize {
		return nil, domain.InvalidArgument("claim", "delivery claim is invalid")
	}
	return s.store.ClaimEventTriggerDeliveries(ctx, EventTriggerDeliveryClaimParams{WorkerID: workerID, Limit: limit, Policy: s.policy})
}

func (s *EventTriggerDeliveryService) OpenPayload(record EventTriggerDeliveryRecord) ([]byte, error) {
	if s == nil || s.sealer == nil || record.Delivery.Status != eventtrigger.DeliveryProcessing || len(record.PayloadCipher) < 28 ||
		record.Delivery.PayloadExpiresAt == nil || !record.Delivery.PayloadExpiresAt.After(s.now()) {
		return nil, domain.NewError(domain.CodeInvalidState, "event trigger delivery payload is unavailable")
	}
	return s.sealer.OpenWithAAD(record.PayloadCipher, eventTriggerDeliveryPayloadAAD(
		record.Delivery.OwnerID, string(record.Delivery.TriggerID), record.Delivery.ReceiptID,
		record.Delivery.TriggerRevision, record.Delivery.SecretVersion,
	))
}

func (s *EventTriggerDeliveryService) Complete(ctx context.Context, completion EventTriggerDeliveryCompletion) (eventtrigger.Delivery, error) {
	if s == nil || s.store == nil {
		return eventtrigger.Delivery{}, domain.NewError(domain.CodeUnsupported, "event trigger delivery is unavailable")
	}
	if !domain.ValidOperationID(completion.ReceiptID) || !validDeliveryWorkerID(completion.WorkerID) || completion.LeaseVersion < 1 ||
		(completion.Status != eventtrigger.DeliveryDispatched && completion.Status != eventtrigger.DeliveryFailed &&
			completion.Status != eventtrigger.DeliveryUnknown && completion.Status != eventtrigger.DeliveryPending) ||
		(completion.ErrorCode != "" && !eventtrigger.ValidDeliveryErrorCode(completion.ErrorCode)) ||
		((completion.Status == eventtrigger.DeliveryFailed || completion.Status == eventtrigger.DeliveryUnknown) && completion.ErrorCode == "") ||
		(completion.Status == eventtrigger.DeliveryDispatched && (completion.ErrorCode != "" || completion.RetryAt != nil)) ||
		(completion.Status == eventtrigger.DeliveryPending && (completion.ErrorCode == "" || completion.RetryAt == nil || !completion.RetryAt.After(s.now()))) ||
		(completion.Status != eventtrigger.DeliveryPending && completion.RetryAt != nil) {
		return eventtrigger.Delivery{}, domain.InvalidArgument("completion", "delivery completion is invalid")
	}
	return s.store.CompleteEventTriggerDelivery(ctx, completion, s.policy)
}

func (s *EventTriggerDeliveryService) PurgeExpiredPayloads(ctx context.Context, limit int) (int64, error) {
	if s == nil || s.store == nil {
		return 0, domain.NewError(domain.CodeUnsupported, "event trigger delivery is unavailable")
	}
	if limit < 1 || limit > 10_000 {
		return 0, domain.InvalidArgument("limit", "payload purge limit is invalid")
	}
	return s.store.PurgeExpiredEventTriggerDeliveryPayloads(ctx, limit)
}

func (s *EventTriggerDeliveryService) PurgeExpiredIdentities(ctx context.Context, limit int) (int64, error) {
	if s == nil || s.store == nil {
		return 0, domain.NewError(domain.CodeUnsupported, "event trigger delivery is unavailable")
	}
	if limit < 1 || limit > 10_000 {
		return 0, domain.InvalidArgument("limit", "delivery identity purge limit is invalid")
	}
	return s.store.PurgeExpiredEventTriggerDeliveryIdentities(ctx, limit)
}

func eventTriggerDeliveryPayloadAAD(ownerID, triggerID, receiptID string, triggerRevision, secretVersion int64) []byte {
	return []byte("morde:event-trigger-delivery-payload:v1\x00" + ownerID + "\x00" + triggerID + "\x00" + receiptID +
		"\x00" + fmt.Sprint(triggerRevision) + "\x00" + fmt.Sprint(secretVersion))
}

func containsEventType(values []string, eventType string) bool {
	for _, value := range values {
		if value == eventType {
			return true
		}
	}
	return false
}

func validDeliveryWorkerID(value string) bool {
	return len(value) > 0 && len(value) <= 128 && strings.TrimSpace(value) == value && !strings.ContainsAny(value, "\r\n\x00")
}
