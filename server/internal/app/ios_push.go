package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/notification"
)

const (
	IOSPushSandbox    = "sandbox"
	IOSPushProduction = "production"
)

type IOSPushDevice struct {
	OwnerID, InstallationID, Environment string
	TokenHash, TokenCiphertext           []byte
}

type IOSPushWork struct {
	IOSPushDevice
	NotificationID         string
	Sequence, LeaseVersion int64
	Attempt                int
	ExpiresAt              time.Time
}

type IOSPushDisposition int

const (
	IOSPushAccepted IOSPushDisposition = iota + 1
	IOSPushRetry
	IOSPushDrop
	IOSPushInvalidToken
)

type IOSPushEnvelope struct {
	Token, ServiceInstanceID, OwnerID, NotificationID string
	ExpiresAt                                         time.Time
}

type IOSPushProvider interface {
	Send(context.Context, IOSPushEnvelope) IOSPushDisposition
}

type IOSPushStore interface {
	RegisterIOSPushDevice(context.Context, IOSPushDevice) error
	UnregisterIOSPushDevice(context.Context, string, string) error
	GetIOSPushNotification(context.Context, string, string, string) (notification.Notification, int64, error)
	ClaimIOSPush(context.Context, string) (IOSPushWork, bool, error)
	IOSPushStillEligible(context.Context, IOSPushWork) (bool, error)
	FinishIOSPush(context.Context, IOSPushWork, IOSPushDisposition) error
}

type IOSPushService struct {
	store                          IOSPushStore
	sealer                         *Sealer
	provider                       IOSPushProvider
	environment, serviceInstanceID string
}

func NewIOSPushService(store IOSPushStore, sealer *Sealer, provider IOSPushProvider, environment, serviceInstanceID string) (*IOSPushService, error) {
	if store == nil || sealer == nil || provider == nil || !ValidIOSPushEnvironment(environment) || !domain.ValidServiceInstanceID(serviceInstanceID) {
		return nil, errors.New("iOS push dependencies are invalid")
	}
	return &IOSPushService{store: store, sealer: sealer, provider: provider, environment: environment, serviceInstanceID: serviceInstanceID}, nil
}

func ValidIOSPushEnvironment(value string) bool {
	return value == IOSPushSandbox || value == IOSPushProduction
}

func ValidIOSPushToken(value string) bool {
	if len(value) < 64 || len(value) > 512 || len(value)%2 != 0 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func validateIOSPushPrincipal(principal identity.Principal) error {
	if principal.Kind != identity.KindClient || principal.MustChangePassword {
		return domain.NewError(domain.CodeForbidden, "an iOS client credential is required")
	}
	return validatePrincipal(principal)
}

func iosPushTokenAAD(value IOSPushDevice) []byte {
	return []byte("ios-push-v1\x00" + value.OwnerID + "\x00" + value.InstallationID + "\x00" + value.Environment)
}

// VerifyIOSPushDeviceKey authenticates a stored token without sending a push.
func VerifyIOSPushDeviceKey(sealer *Sealer, value IOSPushDevice) error {
	invalid := func() error { return domain.NewError(domain.CodeInvalidState, "historical iOS push device is invalid") }
	if sealer == nil || !domain.ValidUserID(value.OwnerID) || !domain.ValidClientInstallationID(value.InstallationID) ||
		!ValidIOSPushEnvironment(value.Environment) || len(value.TokenHash) != sha256.Size ||
		len(value.TokenCiphertext) < 92 || len(value.TokenCiphertext) > 540 {
		return invalid()
	}
	token, err := sealer.OpenWithAAD(value.TokenCiphertext, iosPushTokenAAD(value))
	if err != nil {
		return invalid()
	}
	defer clear(token)
	digest := sha256.Sum256(token)
	if !ValidIOSPushToken(string(token)) || !equalByteSlices(digest[:], value.TokenHash) {
		return invalid()
	}
	return nil
}

func (s *IOSPushService) Register(ctx context.Context, principal identity.Principal, token, environment string) error {
	if err := validateIOSPushPrincipal(principal); err != nil {
		return err
	}
	if !ValidIOSPushToken(token) {
		return domain.InvalidArgument("device_token", "device token must be lower-case hexadecimal")
	}
	if environment != s.environment {
		return domain.InvalidArgument("environment", "this service does not support the requested APNs environment")
	}
	digest := sha256.Sum256([]byte(token))
	device := IOSPushDevice{OwnerID: principal.UserID, InstallationID: principal.ClientInstallationID, Environment: environment, TokenHash: digest[:]}
	sealed, err := s.sealer.SealWithAAD([]byte(token), iosPushTokenAAD(device))
	if err != nil {
		return errors.New("cannot secure push registration")
	}
	device.TokenCiphertext = sealed
	return s.store.RegisterIOSPushDevice(ctx, device)
}

func (s *IOSPushService) Unregister(ctx context.Context, principal identity.Principal) error {
	if err := validateIOSPushPrincipal(principal); err != nil {
		return err
	}
	return s.store.UnregisterIOSPushDevice(ctx, principal.UserID, principal.ClientInstallationID)
}

func (s *IOSPushService) Notification(ctx context.Context, principal identity.Principal, id string) (notification.Notification, int64, error) {
	if err := validateIOSPushPrincipal(principal); err != nil {
		return notification.Notification{}, 0, err
	}
	return s.store.GetIOSPushNotification(ctx, principal.UserID, principal.ClientInstallationID, id)
}

// ProcessOne consumes the existing durable notification stream independently of
// its writer. Revalidate the authorization and revision just before crossing
// the provider boundary. Delivery already accepted by APNs cannot be recalled.
func (s *IOSPushService) ProcessOne(ctx context.Context) (bool, error) {
	value, found, err := s.store.ClaimIOSPush(ctx, s.environment)
	if err != nil || !found {
		return found, err
	}
	eligible, err := s.store.IOSPushStillEligible(ctx, value)
	if err != nil {
		return true, err
	}
	if !eligible {
		return true, s.store.FinishIOSPush(ctx, value, IOSPushDrop)
	}
	token, err := s.sealer.OpenWithAAD(value.TokenCiphertext, iosPushTokenAAD(value.IOSPushDevice))
	if err != nil || !ValidIOSPushToken(string(token)) {
		return true, s.store.FinishIOSPush(ctx, value, IOSPushInvalidToken)
	}
	disposition := s.provider.Send(ctx, IOSPushEnvelope{
		Token: string(token), ServiceInstanceID: s.serviceInstanceID, OwnerID: value.OwnerID,
		NotificationID: value.NotificationID, ExpiresAt: value.ExpiresAt,
	})
	return true, s.store.FinishIOSPush(ctx, value, disposition)
}
