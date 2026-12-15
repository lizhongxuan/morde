package app

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/vault"
)

type memoryVaultStore struct {
	mu        sync.Mutex
	secrets   map[string]VaultSecretRecord
	mutations map[string]VaultMutationRecord
}

func newMemoryVaultStore() *memoryVaultStore {
	return &memoryVaultStore{secrets: make(map[string]VaultSecretRecord), mutations: make(map[string]VaultMutationRecord)}
}

func (store *memoryVaultStore) CreateVaultSecret(_ context.Context, record VaultSecretRecord,
	mutation VaultMutationRecord) (VaultMutationOutcome, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	key := record.OwnerID + "\x00" + mutation.IdempotencyKey
	if prior, ok := store.mutations[key]; ok {
		return VaultMutationOutcome{Secret: cloneVaultRecord(store.secrets[prior.SecretID]), Mutation: cloneVaultMutation(prior), Replayed: true}, nil
	}
	if _, ok := store.secrets[record.Metadata.ID]; ok {
		return VaultMutationOutcome{}, domain.NewError(domain.CodeConflict, "secret ID collision")
	}
	if record.Metadata.CreatedAt.IsZero() {
		record.Metadata.CreatedAt = time.Now().UTC()
		record.Metadata.UpdatedAt = record.Metadata.CreatedAt
	}
	store.secrets[record.Metadata.ID] = cloneVaultRecord(record)
	store.mutations[key] = cloneVaultMutation(mutation)
	return VaultMutationOutcome{Secret: cloneVaultRecord(record), Mutation: cloneVaultMutation(mutation)}, nil
}

func (store *memoryVaultStore) ListVaultSecrets(_ context.Context, ownerID string) ([]vault.Metadata, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	items := make([]vault.Metadata, 0)
	for _, record := range store.secrets {
		if record.OwnerID == ownerID {
			items = append(items, record.Metadata)
		}
	}
	return items, nil
}

func (store *memoryVaultStore) GetVaultSecretForMutation(_ context.Context, ownerID, id string) (VaultSecretRecord, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	record, ok := store.secrets[id]
	if !ok || record.OwnerID != ownerID {
		return VaultSecretRecord{}, domain.NewError(domain.CodeNotFound, "vault secret not found")
	}
	return cloneVaultRecord(record), nil
}

func (store *memoryVaultStore) GetVaultSecretForUse(_ context.Context, ownerID, id string,
	expectedScope vault.Scope) (VaultSecretRecord, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	record, ok := store.secrets[id]
	if !ok || record.OwnerID != ownerID || record.Metadata.Status != vault.StatusActive || record.Metadata.Scope != expectedScope {
		return VaultSecretRecord{}, domain.NewError(domain.CodeNotFound, "vault secret not found")
	}
	return cloneVaultRecord(record), nil
}

func (store *memoryVaultStore) RotateVaultSecret(_ context.Context, ownerID, id string, expectedVersion int64,
	ciphertext []byte, mutation VaultMutationRecord) (VaultMutationOutcome, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	key := ownerID + "\x00" + mutation.IdempotencyKey
	current, ok := store.secrets[id]
	if !ok || current.OwnerID != ownerID {
		return VaultMutationOutcome{}, domain.NewError(domain.CodeNotFound, "vault secret not found")
	}
	if prior, ok := store.mutations[key]; ok {
		return VaultMutationOutcome{Secret: cloneVaultRecord(current), Mutation: cloneVaultMutation(prior), Replayed: true}, nil
	}
	if current.Metadata.Status != vault.StatusActive || current.Metadata.Version != expectedVersion {
		return VaultMutationOutcome{}, domain.NewError(domain.CodeConflict, "vault secret version changed")
	}
	current.Metadata.Version++
	current.Metadata.UpdatedAt = time.Now().UTC()
	current.Ciphertext = append([]byte(nil), ciphertext...)
	store.secrets[id] = cloneVaultRecord(current)
	store.mutations[key] = cloneVaultMutation(mutation)
	return VaultMutationOutcome{Secret: cloneVaultRecord(current), Mutation: cloneVaultMutation(mutation)}, nil
}

func (store *memoryVaultStore) RevokeVaultSecret(_ context.Context, ownerID, id string, expectedVersion int64,
	mutation VaultMutationRecord) (VaultMutationOutcome, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	key := ownerID + "\x00" + mutation.IdempotencyKey
	current, ok := store.secrets[id]
	if !ok || current.OwnerID != ownerID {
		return VaultMutationOutcome{}, domain.NewError(domain.CodeNotFound, "vault secret not found")
	}
	if prior, ok := store.mutations[key]; ok {
		return VaultMutationOutcome{Secret: cloneVaultRecord(current), Mutation: cloneVaultMutation(prior), Replayed: true}, nil
	}
	if current.Metadata.Status != vault.StatusActive || current.Metadata.Version != expectedVersion {
		return VaultMutationOutcome{}, domain.NewError(domain.CodeConflict, "vault secret version changed")
	}
	current.Metadata.Version++
	now := time.Now().UTC()
	current.Metadata.UpdatedAt = now
	current.Metadata.RevokedAt = &now
	current.Metadata.Status = vault.StatusRevoked
	current.Ciphertext = nil
	current.FingerprintKeyCiphertext = nil
	store.secrets[id] = cloneVaultRecord(current)
	for mutationKey, prior := range store.mutations {
		if prior.SecretID == id && prior.OwnerID == ownerID {
			prior.RequestFingerprint = nil
			store.mutations[mutationKey] = prior
		}
	}
	mutation.RequestFingerprint = nil
	store.mutations[key] = cloneVaultMutation(mutation)
	return VaultMutationOutcome{Secret: cloneVaultRecord(current), Mutation: cloneVaultMutation(mutation)}, nil
}

type vaultTargetStub struct {
	owners map[string]string
}

func (targets vaultTargetStub) ValidateVaultSecretTarget(_ context.Context, ownerID string, scope vault.Scope) error {
	if err := scope.Validate(); err != nil {
		return domain.InvalidArgument("scope", err.Error())
	}
	if targets.owners[string(scope.TargetKind)+":"+scope.TargetID] != ownerID {
		return domain.NewError(domain.CodeNotFound, "vault target is unavailable")
	}
	return nil
}

type vaultSecretReadStoreHook struct {
	VaultStore
	afterRead func()
}

func (store vaultSecretReadStoreHook) GetVaultSecretForUse(ctx context.Context, ownerID, id string,
	expectedScope vault.Scope) (VaultSecretRecord, error) {
	record, err := store.VaultStore.GetVaultSecretForUse(ctx, ownerID, id, expectedScope)
	if err == nil && store.afterRead != nil {
		store.afterRead()
	}
	return record, err
}

func cloneVaultRecord(value VaultSecretRecord) VaultSecretRecord {
	value.Ciphertext = append([]byte(nil), value.Ciphertext...)
	value.FingerprintKeyCiphertext = append([]byte(nil), value.FingerprintKeyCiphertext...)
	if value.Metadata.RevokedAt != nil {
		copy := *value.Metadata.RevokedAt
		value.Metadata.RevokedAt = &copy
	}
	return value
}

func cloneVaultMutation(value VaultMutationRecord) VaultMutationRecord {
	value.RequestFingerprint = append([]byte(nil), value.RequestFingerprint...)
	return value
}

func vaultTestService(t *testing.T) (*VaultService, *memoryVaultStore, identity.Principal, vault.Scope) {
	t.Helper()
	store := newMemoryVaultStore()
	sealer, err := NewSealer(bytes.Repeat([]byte{0x5a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ownerID := "u1234567"
	scope := vault.Scope{TargetKind: vault.TargetHost, TargetID: "h1234567", Capability: vault.CapabilityHostCommand, Purpose: vault.PurposeAPIKey}
	targets := vaultTargetStub{owners: map[string]string{"host:h1234567": ownerID}}
	service, err := NewVaultService(store, sealer, targets)
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{UserID: ownerID, Kind: identity.KindSession, Role: identity.RoleUser, TokenID: "t1234567"}
	return service, store, principal, scope
}

func TestVaultCreateRotateRevokeAreOwnerScopedAndIdempotent(t *testing.T) {
	ctx := context.Background()
	service, store, principal, scope := vaultTestService(t)
	value := []byte("private-value-never-returned")
	created, replayed, err := service.Create(ctx, principal, CreateSecretCommand{
		Name: "Deploy key", Scope: scope, Value: value, IdempotencyKey: "vault-create-0001",
	})
	if err != nil || replayed || created.Version != 1 || created.Status != vault.StatusActive || !vault.ValidID(created.ID) {
		t.Fatalf("Create() = %#v, replayed=%t, err=%v", created, replayed, err)
	}
	stored, err := store.GetVaultSecretForMutation(ctx, principal.UserID, created.ID)
	if err != nil || bytes.Contains(stored.Ciphertext, value) || bytes.Contains(stored.FingerprintKeyCiphertext, value) {
		t.Fatalf("stored secret was not encrypted: record=%#v err=%v", stored, err)
	}
	encodedRecord, err := json.Marshal(stored)
	if err != nil || bytes.Contains(encodedRecord, value) || strings.Contains(string(encodedRecord), "Ciphertext") {
		t.Fatalf("internal storage record can expose ciphertext through JSON: %s err=%v", encodedRecord, err)
	}
	if _, err := service.sealer.OpenWithAAD(stored.Ciphertext,
		vaultSecretValueAAD(principal.UserID, created.ID, 1, scope)); err != nil {
		t.Fatalf("open secret with exact scope: %v", err)
	}
	wrongScopes := []vault.Scope{
		{TargetKind: scope.TargetKind, TargetID: "h7654321", Capability: scope.Capability, Purpose: scope.Purpose},
		{TargetKind: scope.TargetKind, TargetID: scope.TargetID, Capability: vault.CapabilityComputerObserve, Purpose: scope.Purpose},
		{TargetKind: scope.TargetKind, TargetID: scope.TargetID, Capability: scope.Capability, Purpose: vault.PurposePassword},
	}
	for _, wrongScope := range wrongScopes {
		if _, err := service.sealer.OpenWithAAD(stored.Ciphertext,
			vaultSecretValueAAD(principal.UserID, created.ID, 1, wrongScope)); err == nil {
			t.Errorf("secret opened under wrong scope %#v", wrongScope)
		}
	}
	if _, err := service.sealer.OpenWithAAD(stored.Ciphertext,
		vaultSecretValueAAD("u7654321", created.ID, 1, scope)); err == nil {
		t.Fatal("secret opened for another owner")
	}
	if _, err := service.sealer.OpenWithAAD(stored.Ciphertext,
		vaultSecretValueAAD(principal.UserID, created.ID, 2, scope)); err == nil {
		t.Fatal("secret opened under another version")
	}

	list, err := service.List(ctx, principal)
	if err != nil || len(list) != 1 || list[0].ID != created.ID {
		t.Fatalf("List() = %#v, %v", list, err)
	}
	encoded, err := json.Marshal(list)
	if err != nil || bytes.Contains(encoded, value) || strings.Contains(string(encoded), "Ciphertext") {
		t.Fatalf("List() exposed secret material: %s, err=%v", encoded, err)
	}
	other := principal
	other.UserID = "u7654321"
	otherList, err := service.List(ctx, other)
	if err != nil || len(otherList) != 0 {
		t.Fatalf("cross-owner List() = %#v, %v", otherList, err)
	}
	if _, _, err := service.Rotate(ctx, other, created.ID, RotateSecretCommand{
		ExpectedVersion: 1, Value: []byte("stolen"), IdempotencyKey: "vault-rotate-oth1",
	}); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("cross-owner Rotate() = %v", err)
	}

	createdReplay, replayed, err := service.Create(ctx, principal, CreateSecretCommand{
		Name: "Deploy key", Scope: scope, Value: value, IdempotencyKey: "vault-create-0001",
	})
	if err != nil || !replayed || createdReplay.ID != created.ID {
		t.Fatalf("Create() replay = %#v, replayed=%t err=%v", createdReplay, replayed, err)
	}
	if _, _, err := service.Create(ctx, principal, CreateSecretCommand{
		Name: "Deploy key", Scope: scope, Value: []byte("different-value"), IdempotencyKey: "vault-create-0001",
	}); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("Create() with reused key and changed value = %v", err)
	}

	rotatedValue := []byte("rotated-private-value")
	rotated, replayed, err := service.Rotate(ctx, principal, created.ID, RotateSecretCommand{
		ExpectedVersion: 1, Value: rotatedValue, IdempotencyKey: "vault-rotate-0001",
	})
	if err != nil || replayed || rotated.Version != 2 || rotated.Status != vault.StatusActive {
		t.Fatalf("Rotate() = %#v, replayed=%t err=%v", rotated, replayed, err)
	}
	rotatedReplay, replayed, err := service.Rotate(ctx, principal, created.ID, RotateSecretCommand{
		ExpectedVersion: 1, Value: rotatedValue, IdempotencyKey: "vault-rotate-0001",
	})
	if err != nil || !replayed || rotatedReplay.Version != 2 {
		t.Fatalf("Rotate() replay = %#v, replayed=%t err=%v", rotatedReplay, replayed, err)
	}
	if _, _, err := service.Rotate(ctx, principal, created.ID, RotateSecretCommand{
		ExpectedVersion: 1, Value: []byte("different-rotated-value"), IdempotencyKey: "vault-rotate-0001",
	}); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("Rotate() with reused key and changed value = %v", err)
	}
	rotatedRecord, err := store.GetVaultSecretForMutation(ctx, principal.UserID, created.ID)
	if err != nil || bytes.Contains(rotatedRecord.Ciphertext, value) || bytes.Contains(rotatedRecord.Ciphertext, rotatedValue) {
		t.Fatalf("rotated secret ciphertext contains input: %v", err)
	}
	opened, err := service.sealer.OpenWithAAD(rotatedRecord.Ciphertext,
		vaultSecretValueAAD(principal.UserID, created.ID, 2, scope))
	if err != nil || !bytes.Equal(opened, rotatedValue) {
		t.Fatalf("rotated secret open = %q, %v", opened, err)
	}
	if _, _, err := service.Rotate(ctx, principal, created.ID, RotateSecretCommand{
		ExpectedVersion: 1, Value: []byte("stale"), IdempotencyKey: "vault-rotate-stale1",
	}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("stale expected version rotation = %v", err)
	}

	revoked, replayed, err := service.Revoke(ctx, principal, created.ID, RevokeSecretCommand{
		ExpectedVersion: 2, IdempotencyKey: "vault-revoke-0001",
	})
	if err != nil || replayed || revoked.Status != vault.StatusRevoked || revoked.Version != 3 || revoked.RevokedAt == nil {
		t.Fatalf("Revoke() = %#v, replayed=%t err=%v", revoked, replayed, err)
	}
	revokedReplay, replayed, err := service.Revoke(ctx, principal, created.ID, RevokeSecretCommand{
		ExpectedVersion: 2, IdempotencyKey: "vault-revoke-0001",
	})
	if err != nil || !replayed || revokedReplay.Status != vault.StatusRevoked || revokedReplay.Version != 3 {
		t.Fatalf("Revoke() replay = %#v replayed=%t err=%v", revokedReplay, replayed, err)
	}
	finalRecord, err := store.GetVaultSecretForMutation(ctx, principal.UserID, created.ID)
	if err != nil || finalRecord.Ciphertext != nil || finalRecord.FingerprintKeyCiphertext != nil {
		t.Fatalf("revocation did not destroy encrypted values: %#v err=%v", finalRecord, err)
	}
	if _, _, err := service.Rotate(ctx, principal, created.ID, RotateSecretCommand{
		ExpectedVersion: 3, Value: []byte("resurrect"), IdempotencyKey: "vault-rotate-resur1",
	}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("rotation restored a revoked secret: %v", err)
	}
	if _, _, err := service.Create(ctx, principal, CreateSecretCommand{
		Name: "Deploy key", Scope: scope, Value: value, IdempotencyKey: "vault-create-0001",
	}); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("create replay restored a revoked secret: %v", err)
	}
}

func TestVaultWithSecretForAuthorizedTargetChecksExactGrantAndClearsPlaintext(t *testing.T) {
	ctx := context.Background()
	service, store, principal, scope := vaultTestService(t)
	secretBytes := []byte("authorized secret value")
	created, _, err := service.Create(ctx, principal, CreateSecretCommand{
		Name: "Host token", Scope: scope, Value: secretBytes, IdempotencyKey: "vault-read-create-0001",
	})
	if err != nil {
		t.Fatal(err)
	}

	var received []byte
	called := false
	if err := service.WithSecretForAuthorizedTarget(ctx, principal.UserID, created.ID, scope, func(value []byte) error {
		called = true
		received = value
		if !bytes.Equal(value, secretBytes) {
			t.Fatalf("callback received %q, want the stored secret", value)
		}
		return nil
	}); err != nil || !called {
		t.Fatalf("WithSecretForAuthorizedTarget() err=%v called=%t", err, called)
	}
	for _, value := range received {
		if value != 0 {
			t.Fatalf("plaintext callback buffer was not cleared after use: %x", received)
		}
	}

	called = false
	wrongTarget := scope
	wrongTarget.TargetID = "h7654321"
	if err := service.WithSecretForAuthorizedTarget(ctx, principal.UserID, created.ID, wrongTarget, func([]byte) error {
		called = true
		return nil
	}); domain.CodeOf(err) != domain.CodeNotFound || called {
		t.Fatalf("wrong target result err=%v callback_called=%t", err, called)
	}

	called = false
	wrongCapability := scope
	wrongCapability.Capability = vault.CapabilityComputerObserve
	if err := service.WithSecretForAuthorizedTarget(ctx, principal.UserID, created.ID, wrongCapability, func([]byte) error {
		called = true
		return nil
	}); domain.CodeOf(err) != domain.CodeNotFound || called {
		t.Fatalf("scope mismatch result err=%v callback_called=%t", err, called)
	}

	called = false
	if err := service.WithSecretForAuthorizedTarget(ctx, "u7654321", created.ID, scope, func([]byte) error {
		called = true
		return nil
	}); domain.CodeOf(err) != domain.CodeNotFound || called {
		t.Fatalf("cross-owner result err=%v callback_called=%t", err, called)
	}

	store.mu.Lock()
	corrupted := store.secrets[created.ID]
	corrupted.Ciphertext[len(corrupted.Ciphertext)-1] ^= 0xff
	store.secrets[created.ID] = corrupted
	store.mu.Unlock()
	called = false
	if err := service.WithSecretForAuthorizedTarget(ctx, principal.UserID, created.ID, scope, func([]byte) error {
		called = true
		return nil
	}); domain.CodeOf(err) != domain.CodeInvalidState || called {
		t.Fatalf("tampered AEAD result err=%v callback_called=%t", err, called)
	}

	created, _, err = service.Create(ctx, principal, CreateSecretCommand{
		Name: "Revocable token", Scope: scope, Value: secretBytes, IdempotencyKey: "vault-read-create-0002",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.Revoke(ctx, principal, created.ID, RevokeSecretCommand{
		ExpectedVersion: 1, IdempotencyKey: "vault-read-revoke-0001",
	}); err != nil {
		t.Fatalf("Revoke() = %v", err)
	}
	called = false
	if err := service.WithSecretForAuthorizedTarget(ctx, principal.UserID, created.ID, scope, func([]byte) error {
		called = true
		return nil
	}); domain.CodeOf(err) != domain.CodeNotFound || called {
		t.Fatalf("revoked secret result err=%v callback_called=%t", err, called)
	}
}

func TestVaultRevocationAfterAuthorizedReadDoesNotCancelInFlightUse(t *testing.T) {
	ctx := context.Background()
	baseService, store, principal, scope := vaultTestService(t)
	secretValue := []byte("in-flight use value")
	created, _, err := baseService.Create(ctx, principal, CreateSecretCommand{
		Name: "In-flight token", Scope: scope, Value: secretValue, IdempotencyKey: "vault-inflight-create1",
	})
	if err != nil {
		t.Fatal(err)
	}
	targets := vaultTargetStub{owners: map[string]string{"host:h1234567": principal.UserID}}
	service, err := NewVaultService(vaultSecretReadStoreHook{
		VaultStore: store,
		afterRead:  func() { delete(targets.owners, "host:h1234567") },
	}, baseService.sealer, targets)
	if err != nil {
		t.Fatal(err)
	}
	called := false
	if err := service.WithSecretForAuthorizedTarget(ctx, principal.UserID, created.ID, scope, func(value []byte) error {
		called = true
		if !bytes.Equal(value, secretValue) {
			t.Fatalf("in-flight callback received %q", value)
		}
		return nil
	}); err != nil || !called {
		t.Fatalf("in-flight use after authorized read err=%v callback=%t", err, called)
	}
}

func TestVaultRejectsUnknownTargetAndUnavailableTarget(t *testing.T) {
	ctx := context.Background()
	service, _, principal, scope := vaultTestService(t)
	scope.TargetID = "h7654321"
	if _, _, err := service.Create(ctx, principal, CreateSecretCommand{
		Name: "Unknown target", Scope: scope, Value: []byte("secret"), IdempotencyKey: "vault-create-unknown1",
	}); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("Create() with an unavailable target = %v", err)
	}
	for _, targetKind := range []vault.TargetKind{"vm", "mcp_connector"} {
		scope.TargetKind = targetKind
		if _, _, err := service.Create(ctx, principal, CreateSecretCommand{
			Name: "Unsupported target", Scope: scope, Value: []byte("secret"), IdempotencyKey: "vault-create-unknown2",
		}); domain.CodeOf(err) != domain.CodeInvalidArgument {
			t.Errorf("Create() with unsupported target kind %q = %v", targetKind, err)
		}
	}
}

func TestVaultConstructorRequiresEncryptionAndTargetValidation(t *testing.T) {
	store := newMemoryVaultStore()
	sealer, err := NewSealer(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewVaultService(nil, sealer, vaultTargetStub{}); err == nil {
		t.Fatal("constructor accepted nil store")
	}
	if _, err := NewVaultService(store, nil, vaultTargetStub{}); err == nil {
		t.Fatal("constructor accepted nil sealer")
	}
	if _, err := NewVaultService(store, sealer, nil); err == nil {
		t.Fatal("constructor accepted nil target validator")
	}
}

func TestVaultAllowsOwnerClientAndRejectsScopedPrincipals(t *testing.T) {
	ctx := context.Background()
	service, _, principal, scope := vaultTestService(t)
	client := principal
	client.Kind = identity.KindClient
	client.ClientInstallationID = "i1234567"
	created, _, err := service.Create(ctx, client, CreateSecretCommand{
		Name: "Client-owned secret", Scope: scope, Value: []byte("secret"), IdempotencyKey: "vault-client-0001",
	})
	if err != nil || created.Status != vault.StatusActive {
		t.Fatalf("client principal could not create its owner's secret: %#v err=%v", created, err)
	}
	if _, err := service.List(ctx, client); err != nil {
		t.Fatalf("client principal could not list its owner's metadata: %v", err)
	}
	invalid := []identity.Principal{
		{UserID: principal.UserID, Role: identity.RoleUser, Kind: identity.KindHostCookie, HostScope: "h1234567"},
		{UserID: principal.UserID, Role: identity.RoleUser, Kind: identity.KindSession, ReplicaWorkspaceID: "w1234567"},
		{UserID: principal.UserID, Role: identity.RoleUser, Kind: identity.KindSession, WorkspaceIDs: []string{"w1234567"}},
		{UserID: principal.UserID, Role: identity.RoleUser, Kind: identity.KindSession, HostIDs: []string{"h1234567"}},
		{UserID: principal.UserID, Role: identity.RoleUser, Kind: identity.KindClient, ClientInstallationID: "i1234567",
			Scopes: []identity.Scope{identity.ScopeTaskSubmit}},
		{UserID: principal.UserID, Role: identity.RoleUser, Kind: identity.KindClient},
	}
	for _, candidate := range invalid {
		if err := validateVaultPrincipal(candidate); domain.CodeOf(err) != domain.CodeForbidden && domain.CodeOf(err) != domain.CodeUnauthenticated {
			t.Errorf("scoped or incomplete principal accepted: %#v err=%v", candidate, err)
		}
	}
}

func TestVaultRequestFingerprintIsKeyed(t *testing.T) {
	value := []byte("low-entropy")
	fingerprint := vaultRequestFingerprint(bytes.Repeat([]byte{0x01}, 32), VaultMutationCreate,
		"vault-create-0001", "", "Name", vault.Scope{TargetKind: vault.TargetHost, TargetID: "h1234567",
			Capability: vault.CapabilityHostCommand, Purpose: vault.PurposeAPIKey}, 0, value)
	wrongKey := vaultRequestFingerprint(bytes.Repeat([]byte{0x02}, 32), VaultMutationCreate,
		"vault-create-0001", "", "Name", vault.Scope{TargetKind: vault.TargetHost, TargetID: "h1234567",
			Capability: vault.CapabilityHostCommand, Purpose: vault.PurposeAPIKey}, 0, value)
	if len(fingerprint) != 32 || bytes.Equal(fingerprint, wrongKey) || bytes.Contains(fingerprint, value) {
		t.Fatal("vault request fingerprint is not a keyed digest")
	}
}

func TestVaultAuditRepresentationDoesNotContainSecret(t *testing.T) {
	ctx := context.Background()
	service, store, principal, scope := vaultTestService(t)
	secret := []byte("audit-should-never-store-this")
	created, _, err := service.Create(ctx, principal, CreateSecretCommand{
		Name: "Audit test", Scope: scope, Value: secret, IdempotencyKey: "vault-audit-00001",
	})
	if err != nil {
		t.Fatal(err)
	}
	var metadata strings.Builder
	for _, record := range store.secrets {
		if record.Metadata.ID == created.ID {
			metadata.WriteString(record.Metadata.Name)
			metadata.WriteString(record.Metadata.Scope.TargetID)
		}
	}
	encoded, err := json.Marshal(store.mutations)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(metadata.String(), string(secret)) || bytes.Contains(encoded, secret) {
		t.Fatalf("vault audit/idempotency metadata contains clear secret: %q %s", metadata.String(), encoded)
	}
}
