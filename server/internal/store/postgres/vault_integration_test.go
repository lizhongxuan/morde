package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/vault"
)

type vaultTargetValidatorFunc func(context.Context, string, vault.Scope) error

func (validator vaultTargetValidatorFunc) ValidateVaultSecretTarget(ctx context.Context, ownerID string, scope vault.Scope) error {
	return validator(ctx, ownerID, scope)
}

func TestPostgresPersonalVaultLifecycleIsOwnerScopedEncryptedAndIrreversible(t *testing.T) {
	store, pool := newTemporaryStore(t)
	owner := createTestUser(t, store, 3, 10_000, 20_000)
	other := createTestUser(t, store, 3, 10_000, 20_000)
	ctx := context.Background()
	const deviceID = "i1234567"
	if _, err := pool.Exec(ctx, `INSERT INTO client_installations
(id,owner_id,display_name,platform,expires_at) VALUES ($1,$2,'Vault Test PC','desktop',clock_timestamp()+interval '1 day')`,
		deviceID, owner.ID); err != nil {
		t.Fatal(err)
	}
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x37}, 32))
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewVaultService(store, sealer, store)
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{UserID: owner.ID, Role: owner.Role, Kind: identity.KindSession, TokenID: "t1234567"}
	deviceScope := vault.Scope{TargetKind: vault.TargetDevice, TargetID: deviceID,
		Capability: vault.CapabilityComputerOperate, Purpose: vault.PurposeAccessToken}
	secretValue := []byte("morde-vault-private-test-token")
	created, replayed, err := service.Create(ctx, principal, app.CreateSecretCommand{
		Name: "Test machine token", Scope: deviceScope, Value: secretValue, IdempotencyKey: "vault-create-pg-001",
	})
	if err != nil || replayed || created.Version != 1 || created.Status != vault.StatusActive {
		t.Fatalf("Create() = %#v replayed=%t err=%v", created, replayed, err)
	}
	var secretDuringUse []byte
	if err := service.WithSecretForAuthorizedTarget(ctx, owner.ID, created.ID, deviceScope, func(value []byte) error {
		secretDuringUse = value
		if !bytes.Equal(value, secretValue) {
			t.Fatalf("authorized target received %q, want stored value", value)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithSecretForAuthorizedTarget() = %v", err)
	}
	for _, value := range secretDuringUse {
		if value != 0 {
			t.Fatal("internal secret-use callback buffer was not cleared")
		}
	}
	if err := service.WithSecretForAuthorizedTarget(ctx, other.ID, created.ID, deviceScope, func([]byte) error {
		return errors.New("cross-owner callback must not run")
	}); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("cross-owner secret use = %v", err)
	}
	wrongScope := deviceScope
	wrongScope.Purpose = vault.PurposePassword
	if err := service.WithSecretForAuthorizedTarget(ctx, owner.ID, created.ID, wrongScope, func([]byte) error {
		return errors.New("scope-mismatch callback must not run")
	}); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("scope-mismatch secret use = %v", err)
	}

	var storedCipher, storedFingerprintKey []byte
	if err := pool.QueryRow(ctx, `SELECT secret_ciphertext,fingerprint_key_ciphertext FROM personal_secrets WHERE owner_id=$1 AND id=$2`,
		owner.ID, created.ID).Scan(&storedCipher, &storedFingerprintKey); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE personal_secrets SET capability='computer.observe' WHERE owner_id=$1 AND id=$2`, owner.ID, created.ID); err == nil {
		t.Fatal("database allowed a secret's target scope to change")
	}
	if bytes.Contains(storedCipher, secretValue) || bytes.Contains(storedFingerprintKey, secretValue) || len(storedCipher) < 29 || len(storedFingerprintKey) != 60 {
		t.Fatal("vault value or its request fingerprint key is not stored as authenticated ciphertext")
	}
	var requestFingerprint []byte
	if err := pool.QueryRow(ctx, `SELECT request_fingerprint FROM personal_secret_mutations
WHERE owner_id=$1 AND idempotency_key='vault-create-pg-001'`, owner.ID).Scan(&requestFingerprint); err != nil ||
		len(requestFingerprint) != 32 || bytes.Contains(requestFingerprint, secretValue) {
		t.Fatalf("idempotency record was not a keyed digest: %x err=%v", requestFingerprint, err)
	}
	var eventText string
	if err := pool.QueryRow(ctx, `SELECT concat_ws('|',name,target_kind,target_id,capability,purpose,version)
FROM personal_secret_events WHERE owner_id=$1 AND idempotency_key='vault-create-pg-001'`, owner.ID).Scan(&eventText); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(eventText, string(secretValue)) {
		t.Fatal("metadata event contains secret value")
	}

	list, err := service.List(ctx, principal)
	if err != nil || len(list) != 1 || list[0].ID != created.ID {
		t.Fatalf("owner List() = %#v err=%v", list, err)
	}
	encodedList, err := json.Marshal(list)
	if err != nil || bytes.Contains(encodedList, secretValue) || strings.Contains(string(encodedList), "Ciphertext") {
		t.Fatalf("vault list exposed secret bytes: %s err=%v", encodedList, err)
	}
	otherPrincipal := identity.Principal{UserID: other.ID, Role: other.Role, Kind: identity.KindSession, TokenID: "t7654321"}
	otherList, err := service.List(ctx, otherPrincipal)
	if err != nil || len(otherList) != 0 {
		t.Fatalf("cross-owner List() = %#v err=%v", otherList, err)
	}
	if _, err := service.List(ctx, identity.Principal{UserID: "u1234567", Role: owner.Role, Kind: identity.KindSession, HostIDs: []string{"h1234567"}}); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("host-scoped caller reached personal vault: %v", err)
	}
	if _, err := store.GetVaultSecretForMutation(ctx, other.ID, created.ID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("cross-owner store read = %v", err)
	}
	if _, _, err := service.Create(ctx, otherPrincipal, app.CreateSecretCommand{
		Name: "Foreign target", Scope: deviceScope, Value: []byte("secret"), IdempotencyKey: "vault-create-fg-001",
	}); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("other owner used another user's device target: %v", err)
	}

	createdReplay, replayed, err := service.Create(ctx, principal, app.CreateSecretCommand{
		Name: "Test machine token", Scope: deviceScope, Value: secretValue, IdempotencyKey: "vault-create-pg-001",
	})
	if err != nil || !replayed || createdReplay.ID != created.ID {
		t.Fatalf("Create() replay = %#v replayed=%t err=%v", createdReplay, replayed, err)
	}
	if _, _, err := service.Create(ctx, principal, app.CreateSecretCommand{
		Name: "Test machine token", Scope: deviceScope, Value: []byte("changed"), IdempotencyKey: "vault-create-pg-001",
	}); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("same create idempotency key accepted different bytes: %v", err)
	}

	rotations := []struct {
		key   string
		value []byte
	}{
		{key: "vault-rotate-pg-001", value: []byte("rotated-value-one")},
		{key: "vault-rotate-pg-002", value: []byte("rotated-value-two")},
	}
	type rotateResult struct {
		index    int
		view     app.SecretView
		replayed bool
		err      error
	}
	results := make(chan rotateResult, len(rotations))
	var start sync.WaitGroup
	var ready sync.WaitGroup
	start.Add(1)
	ready.Add(len(rotations))
	for index, rotation := range rotations {
		go func(index int, rotation struct {
			key   string
			value []byte
		}) {
			ready.Done()
			start.Wait()
			view, replayed, err := service.Rotate(ctx, principal, created.ID, app.RotateSecretCommand{
				ExpectedVersion: 1, Value: rotation.value, IdempotencyKey: rotation.key,
			})
			results <- rotateResult{index: index, view: view, replayed: replayed, err: err}
		}(index, rotation)
	}
	ready.Wait()
	start.Done()
	var winner *rotateResult
	for range rotations {
		result := <-results
		if result.err == nil {
			if winner != nil || result.replayed || result.view.Version != 2 {
				t.Fatalf("rotation winner = %#v, previous=%#v", result, winner)
			}
			winner = &result
		} else if domain.CodeOf(result.err) != domain.CodeConflict {
			t.Fatalf("rotation loser returned unexpected error: %v", result.err)
		}
	}
	if winner == nil {
		t.Fatal("both rotations lost")
	}
	if err := pool.QueryRow(ctx, `SELECT secret_ciphertext FROM personal_secrets WHERE owner_id=$1 AND id=$2`, owner.ID, created.ID).Scan(&storedCipher); err != nil {
		t.Fatal(err)
	}
	winningValue := rotations[winner.index].value
	if bytes.Contains(storedCipher, winningValue) {
		t.Fatal("rotated plaintext was persisted in the secret table")
	}
	rotatedReplay, replayed, err := service.Rotate(ctx, principal, created.ID, app.RotateSecretCommand{
		ExpectedVersion: 1, Value: winningValue, IdempotencyKey: rotations[winner.index].key,
	})
	if err != nil || !replayed || rotatedReplay.Version != 2 {
		t.Fatalf("winning rotation replay = %#v replayed=%t err=%v", rotatedReplay, replayed, err)
	}

	if _, _, err := service.Revoke(ctx, otherPrincipal, created.ID, app.RevokeSecretCommand{
		ExpectedVersion: 2, IdempotencyKey: "vault-revoke-fg-001",
	}); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("cross-owner revoke = %v", err)
	}
	revoked, replayed, err := service.Revoke(ctx, principal, created.ID, app.RevokeSecretCommand{
		ExpectedVersion: 2, IdempotencyKey: "vault-revoke-pg-001",
	})
	if err != nil || replayed || revoked.Status != vault.StatusRevoked || revoked.Version != 3 {
		t.Fatalf("Revoke() = %#v replayed=%t err=%v", revoked, replayed, err)
	}
	if err := service.WithSecretForAuthorizedTarget(ctx, owner.ID, created.ID, deviceScope, func([]byte) error {
		return errors.New("revoked secret callback must not run")
	}); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("revoked secret use = %v", err)
	}
	revokedReplay, replayed, err := service.Revoke(ctx, principal, created.ID, app.RevokeSecretCommand{
		ExpectedVersion: 2, IdempotencyKey: "vault-revoke-pg-001",
	})
	if err != nil || !replayed || revokedReplay.Status != vault.StatusRevoked || revokedReplay.Version != 3 {
		t.Fatalf("Revoke() replay = %#v replayed=%t err=%v", revokedReplay, replayed, err)
	}
	var cipherAfterRevoke, fingerprintKeyAfterRevoke []byte
	if err := pool.QueryRow(ctx, `SELECT secret_ciphertext,fingerprint_key_ciphertext FROM personal_secrets
WHERE owner_id=$1 AND id=$2`, owner.ID, created.ID).Scan(&cipherAfterRevoke, &fingerprintKeyAfterRevoke); err != nil {
		t.Fatal(err)
	}
	if cipherAfterRevoke != nil || fingerprintKeyAfterRevoke != nil {
		t.Fatal("revoke retained a recoverable secret or fingerprint key")
	}
	if _, err := pool.Exec(ctx, `UPDATE personal_secrets SET revoked_at=NULL WHERE owner_id=$1 AND id=$2`, owner.ID, created.ID); err == nil {
		t.Fatal("database allowed a revoked secret tombstone to be reactivated")
	}
	var retainedFingerprints int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM personal_secret_mutations
WHERE owner_id=$1 AND secret_id=$2 AND request_fingerprint IS NOT NULL`, owner.ID, created.ID).Scan(&retainedFingerprints); err != nil || retainedFingerprints != 0 {
		t.Fatalf("revoke retained keyed request fingerprints: count=%d err=%v", retainedFingerprints, err)
	}
	if _, _, err := service.Create(ctx, principal, app.CreateSecretCommand{
		Name: "Test machine token", Scope: deviceScope, Value: secretValue, IdempotencyKey: "vault-create-pg-001",
	}); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("replay after revoke restored or hid terminal secret: %v", err)
	}
	if _, _, err := service.Rotate(ctx, principal, created.ID, app.RotateSecretCommand{
		ExpectedVersion: 3, Value: []byte("resurrect"), IdempotencyKey: "vault-rotate-pg-003",
	}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("rotation restored revoked secret: %v", err)
	}
	finalList, err := service.List(ctx, principal)
	if err != nil || len(finalList) != 1 || finalList[0].Status != vault.StatusRevoked {
		t.Fatalf("final vault metadata = %#v err=%v", finalList, err)
	}
}

func TestPostgresPersonalVaultTargetValidationRejectsUnknownAndForeignTargets(t *testing.T) {
	store, pool := newTemporaryStore(t)
	owner := createTestUser(t, store, 3, 10_000, 20_000)
	other := createTestUser(t, store, 3, 10_000, 20_000)
	ctx := context.Background()
	const deviceID = "i7654321"
	if _, err := pool.Exec(ctx, `INSERT INTO client_installations
(id,owner_id,display_name,platform,expires_at) VALUES ($1,$2,'Vault Target','desktop',clock_timestamp()+interval '1 day')`,
		deviceID, owner.ID); err != nil {
		t.Fatal(err)
	}
	scope := vault.Scope{TargetKind: vault.TargetDevice, TargetID: deviceID,
		Capability: vault.CapabilityComputerObserve, Purpose: vault.PurposePassword}
	if err := store.ValidateVaultSecretTarget(ctx, owner.ID, scope); err != nil {
		t.Fatalf("owner target validation: %v", err)
	}
	if err := store.ValidateVaultSecretTarget(ctx, other.ID, scope); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("foreign target validation = %v", err)
	}
	if err := store.ValidateVaultSecretTarget(ctx, owner.ID, vault.Scope{TargetKind: vault.TargetDevice, TargetID: "i1234567",
		Capability: vault.CapabilityComputerObserve, Purpose: vault.PurposePassword}); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("missing target validation = %v", err)
	}
	if err := store.ValidateVaultSecretTarget(ctx, owner.ID, vault.Scope{
		TargetKind: "unknown", TargetID: deviceID, Capability: vault.CapabilityComputerObserve, Purpose: vault.PurposePassword,
	}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("unsupported target validation = %v", err)
	}
	if err := store.ValidateVaultSecretTarget(ctx, owner.ID, vault.Scope{
		TargetKind: "vm", TargetID: "h1234567", Capability: vault.CapabilityHostCommand, Purpose: vault.PurposePassword,
	}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("unregistered VM target validation = %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE client_installations SET revoked_at=clock_timestamp() WHERE id=$1 AND owner_id=$2`, deviceID, owner.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateVaultSecretTarget(ctx, owner.ID, scope); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("revoked device validation = %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE client_installations SET revoked_at=NULL,expires_at=clock_timestamp()-interval '1 second' WHERE id=$1 AND owner_id=$2`, deviceID, owner.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateVaultSecretTarget(ctx, owner.ID, scope); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("expired device validation = %v", err)
	}
}

func TestPostgresPersonalVaultUseRechecksTargetRevokedAfterApplicationPrecheck(t *testing.T) {
	store, pool := newTemporaryStore(t)
	owner := createTestUser(t, store, 3, 10_000, 20_000)
	ctx := context.Background()
	const deviceID = "i2468135"
	if _, err := pool.Exec(ctx, `INSERT INTO client_installations
(id,owner_id,display_name,platform,expires_at) VALUES ($1,$2,'Vault Race Test PC','desktop',clock_timestamp()+interval '1 day')`,
		deviceID, owner.ID); err != nil {
		t.Fatal(err)
	}
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x61}, 32))
	if err != nil {
		t.Fatal(err)
	}
	baseService, err := app.NewVaultService(store, sealer, store)
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{UserID: owner.ID, Role: owner.Role, Kind: identity.KindSession, TokenID: "t2468135"}
	scope := vault.Scope{TargetKind: vault.TargetDevice, TargetID: deviceID,
		Capability: vault.CapabilityComputerOperate, Purpose: vault.PurposeAccessToken}
	created, _, err := baseService.Create(ctx, principal, app.CreateSecretCommand{
		Name: "Race test token", Scope: scope, Value: []byte("do-not-leak"), IdempotencyKey: "vault-race-create-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	precheckCount := 0
	targets := vaultTargetValidatorFunc(func(ctx context.Context, ownerID string, scope vault.Scope) error {
		if err := store.ValidateVaultSecretTarget(ctx, ownerID, scope); err != nil {
			return err
		}
		precheckCount++
		if precheckCount == 1 {
			_, err := pool.Exec(ctx, `UPDATE client_installations SET revoked_at=clock_timestamp() WHERE id=$1 AND owner_id=$2`, deviceID, owner.ID)
			return err
		}
		return nil
	})
	useService, err := app.NewVaultService(store, sealer, targets)
	if err != nil {
		t.Fatal(err)
	}
	callbackRan := false
	err = useService.WithSecretForAuthorizedTarget(ctx, owner.ID, created.ID, scope, func([]byte) error {
		callbackRan = true
		return nil
	})
	if domain.CodeOf(err) != domain.CodeNotFound || callbackRan || precheckCount != 1 {
		t.Fatalf("target revoked after app precheck was not rechecked transactionally: err=%v callback=%t prechecks=%d", err, callbackRan, precheckCount)
	}
}

func TestPostgresVaultTargetSharedLockBlocksConcurrentRevocationUntilTransactionEnds(t *testing.T) {
	store, pool := newTemporaryStore(t)
	owner := createTestUser(t, store, 3, 10_000, 20_000)
	ctx := context.Background()
	const deviceID = "i1357924"
	if _, err := pool.Exec(ctx, `INSERT INTO client_installations
(id,owner_id,display_name,platform,expires_at) VALUES ($1,$2,'Vault Lock Test PC','desktop',clock_timestamp()+interval '1 day')`,
		deviceID, owner.ID); err != nil {
		t.Fatal(err)
	}
	scope := vault.Scope{TargetKind: vault.TargetDevice, TargetID: deviceID,
		Capability: vault.CapabilityComputerObserve, Purpose: vault.PurposePassword}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := validateVaultSecretTarget(ctx, tx, owner.ID, scope, true); err != nil {
		t.Fatal(err)
	}
	revokeConn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer revokeConn.Release()
	revokePID := revokeConn.Conn().PgConn().PID()
	revoked := make(chan error, 1)
	go func() {
		_, err := revokeConn.Exec(ctx, `UPDATE client_installations SET revoked_at=clock_timestamp() WHERE id=$1 AND owner_id=$2`, deviceID, owner.ID)
		revoked <- err
	}()
	lockDeadline := time.Now().Add(2 * time.Second)
	for {
		select {
		case err := <-revoked:
			t.Fatalf("target revoke bypassed the shared lock: %v", err)
		default:
		}
		var waitEventType string
		if err := pool.QueryRow(ctx, `SELECT coalesce(wait_event_type, '') FROM pg_stat_activity WHERE pid=$1`, revokePID).Scan(&waitEventType); err != nil {
			t.Fatalf("observe concurrent target revoke: %v", err)
		}
		if waitEventType == "Lock" {
			break
		}
		if time.Now().After(lockDeadline) {
			t.Fatal("target revoke did not wait for the shared-lock transaction")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-revoked:
		if err != nil {
			t.Fatalf("target revoke after transaction commit: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("target revoke remained blocked after shared-lock transaction committed")
	}
}
