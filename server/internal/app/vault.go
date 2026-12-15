package app

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"math"
	"strconv"
	"strings"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/vault"
)

const MaxPersonalVaultSecrets = 500

type SecretView = vault.Metadata

type CreateSecretCommand struct {
	Name           string
	Scope          vault.Scope
	Value          []byte
	IdempotencyKey string
}

type RotateSecretCommand struct {
	ExpectedVersion int64
	Value           []byte
	IdempotencyKey  string
}

type RevokeSecretCommand struct {
	ExpectedVersion int64
	IdempotencyKey  string
}

type VaultSecretRecord struct {
	OwnerID                  string
	Metadata                 vault.Metadata
	Ciphertext               []byte `json:"-"`
	FingerprintKeyCiphertext []byte `json:"-"`
}

type VaultMutationKind string

const (
	VaultMutationCreate VaultMutationKind = "create"
	VaultMutationRotate VaultMutationKind = "rotate"
	VaultMutationRevoke VaultMutationKind = "revoke"
)

type VaultMutationRecord struct {
	OwnerID            string
	IdempotencyKey     string
	SecretID           string
	Kind               VaultMutationKind
	ExpectedVersion    int64
	ResultVersion      int64
	RequestFingerprint []byte `json:"-"`
}

type VaultMutationOutcome struct {
	Secret   VaultSecretRecord
	Mutation VaultMutationRecord
	Replayed bool
}

type VaultStore interface {
	CreateVaultSecret(context.Context, VaultSecretRecord, VaultMutationRecord) (VaultMutationOutcome, error)
	ListVaultSecrets(context.Context, string) ([]vault.Metadata, error)
	GetVaultSecretForMutation(context.Context, string, string) (VaultSecretRecord, error)
	GetVaultSecretForUse(context.Context, string, string, vault.Scope) (VaultSecretRecord, error)
	RotateVaultSecret(context.Context, string, string, int64, []byte, VaultMutationRecord) (VaultMutationOutcome, error)
	RevokeVaultSecret(context.Context, string, string, int64, VaultMutationRecord) (VaultMutationOutcome, error)
}

type VaultSecretTargetValidator interface {
	ValidateVaultSecretTarget(context.Context, string, vault.Scope) error
}

type VaultService struct {
	store   VaultStore
	targets VaultSecretTargetValidator
	sealer  *Sealer
}

func NewVaultService(store VaultStore, sealer *Sealer, targets VaultSecretTargetValidator) (*VaultService, error) {
	if store == nil || sealer == nil || targets == nil {
		return nil, domain.NewError(domain.CodeInvalidArgument, "vault dependencies are required")
	}
	return &VaultService{store: store, sealer: sealer, targets: targets}, nil
}

func (service *VaultService) Create(ctx context.Context, principal identity.Principal, command CreateSecretCommand) (SecretView, bool, error) {
	if err := validateVaultPrincipal(principal); err != nil {
		return SecretView{}, false, err
	}
	if err := vault.ValidateName(command.Name); err != nil {
		return SecretView{}, false, domain.InvalidArgument("name", err.Error())
	}
	if err := command.Scope.Validate(); err != nil {
		return SecretView{}, false, domain.InvalidArgument("scope", err.Error())
	}
	if err := vault.ValidateValue(command.Value); err != nil {
		return SecretView{}, false, domain.InvalidArgument("value", err.Error())
	}
	if err := validateIdempotencyKey(command.IdempotencyKey); err != nil {
		return SecretView{}, false, err
	}
	if err := service.targets.ValidateVaultSecretTarget(ctx, principal.UserID, command.Scope); err != nil {
		return SecretView{}, false, err
	}
	secretID, err := vault.NewID()
	if err != nil {
		return SecretView{}, false, err
	}
	fingerprintKey := make([]byte, sha256.Size)
	if _, err := rand.Read(fingerprintKey); err != nil {
		return SecretView{}, false, fmt.Errorf("generate secret idempotency key: %w", err)
	}
	defer clear(fingerprintKey)
	valueCiphertext, err := service.sealer.SealWithAAD(command.Value,
		vaultSecretValueAAD(principal.UserID, secretID, 1, command.Scope))
	if err != nil {
		return SecretView{}, false, fmt.Errorf("encrypt vault secret: %w", err)
	}
	fingerprintCiphertext, err := service.sealer.SealWithAAD(fingerprintKey,
		vaultFingerprintKeyAAD(principal.UserID, secretID, command.Scope))
	if err != nil {
		return SecretView{}, false, fmt.Errorf("encrypt vault idempotency key: %w", err)
	}
	requestFingerprint := vaultRequestFingerprint(fingerprintKey, VaultMutationCreate, command.IdempotencyKey,
		"", command.Name, command.Scope, 0, command.Value)
	record := VaultSecretRecord{
		OwnerID: principal.UserID,
		Metadata: vault.Metadata{
			ID: secretID, Name: command.Name, Scope: command.Scope, Version: 1, Status: vault.StatusActive,
		},
		Ciphertext: valueCiphertext, FingerprintKeyCiphertext: fingerprintCiphertext,
	}
	mutation := VaultMutationRecord{
		OwnerID: principal.UserID, IdempotencyKey: command.IdempotencyKey, SecretID: secretID,
		Kind: VaultMutationCreate, ResultVersion: 1, RequestFingerprint: requestFingerprint,
	}
	outcome, err := service.store.CreateVaultSecret(ctx, record, mutation)
	if err != nil {
		return SecretView{}, false, err
	}
	if outcome.Replayed {
		if outcome.Mutation.Kind != VaultMutationCreate || outcome.Mutation.ExpectedVersion != 0 ||
			outcome.Mutation.ResultVersion != 1 || len(outcome.Mutation.RequestFingerprint) != sha256.Size {
			return SecretView{}, false, domain.NewError(domain.CodeIdempotencyConflict, "vault idempotency key was used for another operation")
		}
		storedKey, err := service.openFingerprintKey(outcome.Secret)
		if err != nil {
			return SecretView{}, false, domain.NewError(domain.CodeIdempotencyConflict, "vault secret was revoked or its retry identity is unavailable")
		}
		defer clear(storedKey)
		expected := vaultRequestFingerprint(storedKey, VaultMutationCreate, command.IdempotencyKey,
			"", command.Name, command.Scope, 0, command.Value)
		if !hmac.Equal(outcome.Mutation.RequestFingerprint, expected) {
			return SecretView{}, false, domain.NewError(domain.CodeIdempotencyConflict, "vault idempotency key was reused with different secret data")
		}
	}
	return outcome.Secret.Metadata, outcome.Replayed, nil
}

func (service *VaultService) List(ctx context.Context, principal identity.Principal) ([]SecretView, error) {
	if err := validateVaultPrincipal(principal); err != nil {
		return nil, err
	}
	return service.store.ListVaultSecrets(ctx, principal.UserID)
}

// WithSecretForAuthorizedTarget makes one active secret available to an
// already-authorized internal caller for the exact owner and target scope.
// Callers must derive ownerID from the authenticated Task and complete their
// Task/target authorization before invoking this method. The service repeats
// owner-to-target validation, requires a byte-for-byte scope match, and clears
// its plaintext buffer immediately after use returns. The callback must not
// retain the provided slice or include it in logs/errors. The authorization
// linearization point is the target lock and active-secret lookup in the
// Store's read transaction. Revocation after that point does not cancel this
// in-flight use; callers must invoke this immediately before dispatching the
// authorized target action and must not fetch a secret early and queue it.
func (service *VaultService) WithSecretForAuthorizedTarget(ctx context.Context, ownerID, id string,
	expectedScope vault.Scope, use func([]byte) error) error {
	if service == nil || service.store == nil || service.targets == nil || service.sealer == nil ||
		ctx == nil || ctx.Err() != nil || !domain.ValidUserID(ownerID) || !vault.ValidID(id) || use == nil {
		return domain.NewError(domain.CodeNotFound, "vault secret is unavailable")
	}
	if err := expectedScope.Validate(); err != nil {
		return domain.NewError(domain.CodeForbidden, "vault secret target scope is unavailable")
	}
	if err := service.targets.ValidateVaultSecretTarget(ctx, ownerID, expectedScope); err != nil {
		return err
	}
	record, err := service.store.GetVaultSecretForUse(ctx, ownerID, id, expectedScope)
	if err != nil {
		return err
	}
	defer clear(record.Ciphertext)
	defer clear(record.FingerprintKeyCiphertext)
	if record.OwnerID != ownerID || record.Metadata.ID != id || record.Metadata.Status != vault.StatusActive ||
		record.Metadata.Version < 1 || record.Metadata.Scope != expectedScope || vault.ValidateName(record.Metadata.Name) != nil ||
		record.Metadata.Scope.Validate() != nil || len(record.Ciphertext) < 29 || len(record.Ciphertext) > vault.MaxSecretBytes+28 {
		return domain.NewError(domain.CodeNotFound, "vault secret is unavailable")
	}
	plaintext, err := service.sealer.OpenWithAAD(record.Ciphertext,
		vaultSecretValueAAD(ownerID, id, record.Metadata.Version, expectedScope))
	if err != nil || vault.ValidateValue(plaintext) != nil {
		clear(plaintext)
		return domain.NewError(domain.CodeInvalidState, "vault secret authentication failed")
	}
	defer clear(plaintext)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := use(plaintext); err != nil {
		return domain.NewError(domain.CodeUpstreamError, "authorized target rejected the vault secret")
	}
	return nil
}

func (service *VaultService) Rotate(ctx context.Context, principal identity.Principal, id string,
	command RotateSecretCommand) (SecretView, bool, error) {
	if err := validateVaultPrincipal(principal); err != nil {
		return SecretView{}, false, err
	}
	if !vault.ValidID(id) {
		return SecretView{}, false, domain.NewError(domain.CodeNotFound, "vault secret not found")
	}
	if command.ExpectedVersion < 1 || command.ExpectedVersion == math.MaxInt64 {
		return SecretView{}, false, domain.InvalidArgument("expected_version", "a valid current secret version is required")
	}
	if err := vault.ValidateValue(command.Value); err != nil {
		return SecretView{}, false, domain.InvalidArgument("value", err.Error())
	}
	if err := validateIdempotencyKey(command.IdempotencyKey); err != nil {
		return SecretView{}, false, err
	}
	current, err := service.store.GetVaultSecretForMutation(ctx, principal.UserID, id)
	if err != nil {
		return SecretView{}, false, err
	}
	if current.Metadata.Status != vault.StatusActive {
		return SecretView{}, false, domain.NewError(domain.CodeConflict, "revoked vault secrets cannot be restored or rotated")
	}
	if err := current.Metadata.Scope.Validate(); err != nil {
		return SecretView{}, false, domain.NewError(domain.CodeInvalidState, "stored vault scope is invalid")
	}
	if err := service.targets.ValidateVaultSecretTarget(ctx, principal.UserID, current.Metadata.Scope); err != nil {
		return SecretView{}, false, err
	}
	fingerprintKey, err := service.openFingerprintKey(current)
	if err != nil {
		return SecretView{}, false, domain.NewError(domain.CodeInvalidState, "vault secret idempotency key is unavailable")
	}
	defer clear(fingerprintKey)
	nextVersion := command.ExpectedVersion + 1
	valueCiphertext, err := service.sealer.SealWithAAD(command.Value,
		vaultSecretValueAAD(principal.UserID, id, nextVersion, current.Metadata.Scope))
	if err != nil {
		return SecretView{}, false, fmt.Errorf("encrypt rotated vault secret: %w", err)
	}
	fingerprint := vaultRequestFingerprint(fingerprintKey, VaultMutationRotate, command.IdempotencyKey,
		id, current.Metadata.Name, current.Metadata.Scope, command.ExpectedVersion, command.Value)
	mutation := VaultMutationRecord{
		OwnerID: principal.UserID, IdempotencyKey: command.IdempotencyKey, SecretID: id,
		Kind: VaultMutationRotate, ExpectedVersion: command.ExpectedVersion,
		ResultVersion: nextVersion, RequestFingerprint: fingerprint,
	}
	outcome, err := service.store.RotateVaultSecret(ctx, principal.UserID, id, command.ExpectedVersion, valueCiphertext, mutation)
	if err != nil {
		return SecretView{}, false, err
	}
	if outcome.Replayed {
		if outcome.Mutation.Kind != VaultMutationRotate || outcome.Mutation.SecretID != id ||
			outcome.Mutation.ExpectedVersion != command.ExpectedVersion || len(outcome.Mutation.RequestFingerprint) != sha256.Size {
			return SecretView{}, false, domain.NewError(domain.CodeIdempotencyConflict, "vault idempotency key was used for another operation")
		}
		replayKey, err := service.openFingerprintKey(outcome.Secret)
		if err != nil {
			return SecretView{}, false, domain.NewError(domain.CodeIdempotencyConflict, "vault secret was revoked or its retry identity is unavailable")
		}
		defer clear(replayKey)
		expected := vaultRequestFingerprint(replayKey, VaultMutationRotate, command.IdempotencyKey,
			id, current.Metadata.Name, current.Metadata.Scope, command.ExpectedVersion, command.Value)
		if !hmac.Equal(outcome.Mutation.RequestFingerprint, expected) {
			return SecretView{}, false, domain.NewError(domain.CodeIdempotencyConflict, "vault idempotency key was reused with different secret data")
		}
	}
	return outcome.Secret.Metadata, outcome.Replayed, nil
}

func (service *VaultService) Revoke(ctx context.Context, principal identity.Principal, id string,
	command RevokeSecretCommand) (SecretView, bool, error) {
	if err := validateVaultPrincipal(principal); err != nil {
		return SecretView{}, false, err
	}
	if !vault.ValidID(id) {
		return SecretView{}, false, domain.NewError(domain.CodeNotFound, "vault secret not found")
	}
	if command.ExpectedVersion < 1 || command.ExpectedVersion == math.MaxInt64 {
		return SecretView{}, false, domain.InvalidArgument("expected_version", "a valid current secret version is required")
	}
	if err := validateIdempotencyKey(command.IdempotencyKey); err != nil {
		return SecretView{}, false, err
	}
	mutation := VaultMutationRecord{
		OwnerID: principal.UserID, IdempotencyKey: command.IdempotencyKey, SecretID: id,
		Kind: VaultMutationRevoke, ExpectedVersion: command.ExpectedVersion,
		ResultVersion: command.ExpectedVersion + 1,
	}
	outcome, err := service.store.RevokeVaultSecret(ctx, principal.UserID, id, command.ExpectedVersion, mutation)
	if err != nil {
		return SecretView{}, false, err
	}
	if outcome.Replayed && (outcome.Mutation.Kind != VaultMutationRevoke || outcome.Mutation.SecretID != id ||
		outcome.Mutation.ExpectedVersion != command.ExpectedVersion) {
		return SecretView{}, false, domain.NewError(domain.CodeIdempotencyConflict, "vault idempotency key was used for another operation")
	}
	return outcome.Secret.Metadata, outcome.Replayed, nil
}

func validateVaultPrincipal(principal identity.Principal) error {
	if (principal.Kind != identity.KindSession && principal.Kind != identity.KindClient) ||
		principal.HostScope != "" || principal.ReplicaWorkspaceID != "" ||
		len(principal.HostIDs) != 0 || len(principal.WorkspaceIDs) != 0 || len(principal.Scopes) != 0 {
		return domain.NewError(domain.CodeForbidden, "portal session required")
	}
	return validatePrincipal(principal)
}

func (service *VaultService) openFingerprintKey(record VaultSecretRecord) ([]byte, error) {
	if record.OwnerID == "" || !vault.ValidID(record.Metadata.ID) || len(record.FingerprintKeyCiphertext) == 0 {
		return nil, errors.New("vault fingerprint key is unavailable")
	}
	key, err := service.sealer.OpenWithAAD(record.FingerprintKeyCiphertext,
		vaultFingerprintKeyAAD(record.OwnerID, record.Metadata.ID, record.Metadata.Scope))
	if err != nil || len(key) != sha256.Size {
		clear(key)
		return nil, errors.New("vault fingerprint key is invalid")
	}
	return key, nil
}

func vaultSecretValueAAD(ownerID, id string, version int64, scope vault.Scope) []byte {
	return []byte(strings.Join([]string{
		"morde:personal-secret:v1", ownerID, id, strconv.FormatInt(version, 10),
		string(scope.TargetKind), scope.TargetID, string(scope.Capability), string(scope.Purpose),
	}, "\x00"))
}

func vaultFingerprintKeyAAD(ownerID, id string, scope vault.Scope) []byte {
	return []byte(strings.Join([]string{
		"morde:personal-secret-fingerprint:v1", ownerID, id,
		string(scope.TargetKind), scope.TargetID, string(scope.Capability), string(scope.Purpose),
	}, "\x00"))
}

func vaultRequestFingerprint(key []byte, kind VaultMutationKind, idempotencyKey, secretID, name string,
	scope vault.Scope, expectedVersion int64, value []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte("morde:personal-secret-operation:v1"))
	writeVaultField(mac, []byte(kind))
	writeVaultField(mac, []byte(idempotencyKey))
	writeVaultField(mac, []byte(secretID))
	writeVaultField(mac, []byte(name))
	writeVaultField(mac, []byte(scope.TargetKind))
	writeVaultField(mac, []byte(scope.TargetID))
	writeVaultField(mac, []byte(scope.Capability))
	writeVaultField(mac, []byte(scope.Purpose))
	var version [8]byte
	binary.BigEndian.PutUint64(version[:], uint64(expectedVersion))
	writeVaultField(mac, version[:])
	writeVaultField(mac, value)
	return mac.Sum(nil)
}

func writeVaultField(target hash.Hash, value []byte) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = target.Write(length[:])
	_, _ = target.Write(value)
}
