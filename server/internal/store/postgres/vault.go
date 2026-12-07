package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/vault"
)

const vaultSecretMetadataColumns = `id,name,target_kind,target_id,capability,purpose,version,
CASE WHEN revoked_at IS NULL THEN 'active' ELSE 'revoked' END,created_at,updated_at,revoked_at`

const vaultSecretRecordColumns = `id,owner_id,name,target_kind,target_id,capability,purpose,version,
secret_ciphertext,fingerprint_key_ciphertext,created_at,updated_at,revoked_at`

type vaultScanner interface {
	Scan(...any) error
}

type vaultQueryRower interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func scanVaultSecret(row vaultScanner) (app.VaultSecretRecord, error) {
	var record app.VaultSecretRecord
	var targetKind, capability, purpose string
	if err := row.Scan(
		&record.Metadata.ID, &record.OwnerID, &record.Metadata.Name,
		&targetKind, &record.Metadata.Scope.TargetID, &capability, &purpose, &record.Metadata.Version,
		&record.Ciphertext, &record.FingerprintKeyCiphertext,
		&record.Metadata.CreatedAt, &record.Metadata.UpdatedAt, &record.Metadata.RevokedAt,
	); err != nil {
		return app.VaultSecretRecord{}, err
	}
	record.Metadata.Scope.TargetKind = vault.TargetKind(targetKind)
	record.Metadata.Scope.Capability = vault.Capability(capability)
	record.Metadata.Scope.Purpose = vault.Purpose(purpose)
	if record.Metadata.RevokedAt == nil {
		record.Metadata.Status = vault.StatusActive
	} else {
		record.Metadata.Status = vault.StatusRevoked
	}
	return record, nil
}

func scanVaultMetadata(row vaultScanner) (vault.Metadata, error) {
	var metadata vault.Metadata
	var targetKind, capability, purpose, status string
	if err := row.Scan(&metadata.ID, &metadata.Name, &targetKind, &metadata.Scope.TargetID,
		&capability, &purpose, &metadata.Version, &status,
		&metadata.CreatedAt, &metadata.UpdatedAt, &metadata.RevokedAt); err != nil {
		return vault.Metadata{}, err
	}
	metadata.Scope.TargetKind = vault.TargetKind(targetKind)
	metadata.Scope.Capability = vault.Capability(capability)
	metadata.Scope.Purpose = vault.Purpose(purpose)
	metadata.Status = vault.Status(status)
	return metadata, nil
}

func (s *Store) CreateVaultSecret(ctx context.Context, record app.VaultSecretRecord,
	mutation app.VaultMutationRecord) (app.VaultMutationOutcome, error) {
	if err := validateVaultSecretRecord(record, true); err != nil {
		return app.VaultMutationOutcome{}, err
	}
	if err := validateVaultMutation(mutation, record.OwnerID, record.Metadata.ID, app.VaultMutationCreate, 0, 1, true); err != nil {
		return app.VaultMutationOutcome{}, err
	}
	var outcome app.VaultMutationOutcome
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var ownerID string
		if err := tx.QueryRow(ctx, `SELECT id FROM users WHERE id=$1 FOR UPDATE`, record.OwnerID).Scan(&ownerID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeNotFound, "vault owner not found")
			}
			return fmt.Errorf("lock vault owner: %w", err)
		}
		if replay, found, err := loadVaultMutationOutcome(ctx, tx, record.OwnerID, mutation.IdempotencyKey, false); err != nil {
			return err
		} else if found {
			outcome = replay
			return nil
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM personal_secrets WHERE owner_id=$1`, record.OwnerID).Scan(&count); err != nil {
			return fmt.Errorf("count personal vault secrets: %w", err)
		}
		if count >= app.MaxPersonalVaultSecrets {
			if replay, found, err := loadVaultMutationOutcome(ctx, tx, record.OwnerID, mutation.IdempotencyKey, false); err != nil {
				return err
			} else if found {
				outcome = replay
				return nil
			}
			return domain.NewError(domain.CodeQuotaExceeded, "personal vault secret limit reached")
		}
		if err := validateVaultSecretTarget(ctx, tx, record.OwnerID, record.Metadata.Scope, true); err != nil {
			return err
		}
		created, err := scanVaultSecret(tx.QueryRow(ctx, `INSERT INTO personal_secrets
(id,owner_id,name,target_kind,target_id,capability,purpose,version,secret_ciphertext,fingerprint_key_ciphertext)
VALUES ($1,$2,$3,$4,$5,$6,$7,1,$8,$9)
RETURNING `+vaultSecretRecordColumns,
			record.Metadata.ID, record.OwnerID, record.Metadata.Name, string(record.Metadata.Scope.TargetKind),
			record.Metadata.Scope.TargetID, string(record.Metadata.Scope.Capability), string(record.Metadata.Scope.Purpose),
			record.Ciphertext, record.FingerprintKeyCiphertext))
		if err != nil {
			return fmt.Errorf("insert personal vault secret: %w", err)
		}
		insertedOwner := ""
		err = tx.QueryRow(ctx, `INSERT INTO personal_secret_mutations
(owner_id,idempotency_key,secret_id,mutation_kind,expected_version,result_version,request_fingerprint)
VALUES ($1,$2,$3,'create',0,1,$4)
ON CONFLICT (owner_id,idempotency_key) DO NOTHING
RETURNING owner_id`, record.OwnerID, mutation.IdempotencyKey, record.Metadata.ID, mutation.RequestFingerprint).Scan(&insertedOwner)
		if errors.Is(err, pgx.ErrNoRows) {
			if _, err := tx.Exec(ctx, `DELETE FROM personal_secrets WHERE owner_id=$1 AND id=$2`, record.OwnerID, record.Metadata.ID); err != nil {
				return fmt.Errorf("discard duplicate vault secret candidate: %w", err)
			}
			replay, found, err := loadVaultMutationOutcome(ctx, tx, record.OwnerID, mutation.IdempotencyKey, false)
			if err != nil {
				return err
			}
			if !found {
				return domain.NewError(domain.CodeConflict, "vault idempotency record changed")
			}
			outcome = replay
			return nil
		}
		if err != nil {
			return fmt.Errorf("record personal vault creation: %w", err)
		}
		if err := insertVaultEvent(ctx, tx, created, mutation); err != nil {
			return err
		}
		outcome = app.VaultMutationOutcome{Secret: created, Mutation: mutation}
		return nil
	})
	if err != nil {
		var postgresErr *pgconn.PgError
		if errors.As(err, &postgresErr) && postgresErr.Code == "23505" {
			return app.VaultMutationOutcome{}, domain.NewError(domain.CodeConflict, "vault secret identity already exists")
		}
		return app.VaultMutationOutcome{}, err
	}
	return outcome, nil
}

func (s *Store) ListVaultSecrets(ctx context.Context, ownerID string) ([]vault.Metadata, error) {
	if !domain.ValidUserID(ownerID) {
		return nil, domain.InvalidArgument("owner_id", "vault owner is invalid")
	}
	rows, err := s.pool.Query(ctx, `SELECT `+vaultSecretMetadataColumns+`
FROM personal_secrets WHERE owner_id=$1 ORDER BY created_at DESC,id LIMIT $2`, ownerID, app.MaxPersonalVaultSecrets)
	if err != nil {
		return nil, fmt.Errorf("list personal vault secrets: %w", err)
	}
	defer rows.Close()
	items := make([]vault.Metadata, 0)
	for rows.Next() {
		metadata, err := scanVaultMetadata(rows)
		if err != nil {
			return nil, fmt.Errorf("scan personal vault metadata: %w", err)
		}
		items = append(items, metadata)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate personal vault metadata: %w", err)
	}
	return items, nil
}

func (s *Store) GetVaultSecretForMutation(ctx context.Context, ownerID, id string) (app.VaultSecretRecord, error) {
	if !domain.ValidUserID(ownerID) || !vault.ValidID(id) {
		return app.VaultSecretRecord{}, domain.NewError(domain.CodeNotFound, "vault secret not found")
	}
	value, err := scanVaultSecret(s.pool.QueryRow(ctx, `SELECT `+vaultSecretRecordColumns+
		` FROM personal_secrets WHERE owner_id=$1 AND id=$2`, ownerID, id))
	if err != nil {
		return app.VaultSecretRecord{}, storeError("get vault secret", "vault secret", err)
	}
	return value, nil
}

// GetVaultSecretForUse performs a read-only lookup in a transaction because
// target authorization must remain locked while the active secret is checked.
// validateVaultSecretTarget takes a shared row lock; the transaction makes
// target revocation/deletion serialize after this exact-scope lookup.
func (s *Store) GetVaultSecretForUse(ctx context.Context, ownerID, id string, expectedScope vault.Scope) (app.VaultSecretRecord, error) {
	if !domain.ValidUserID(ownerID) || !vault.ValidID(id) || expectedScope.Validate() != nil {
		return app.VaultSecretRecord{}, domain.NewError(domain.CodeNotFound, "vault secret not found")
	}
	var value app.VaultSecretRecord
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := validateVaultSecretTarget(ctx, tx, ownerID, expectedScope, true); err != nil {
			return err
		}
		current, err := scanVaultSecret(tx.QueryRow(ctx, `SELECT `+vaultSecretRecordColumns+
			` FROM personal_secrets WHERE owner_id=$1 AND id=$2 AND target_kind=$3 AND target_id=$4 AND capability=$5 AND purpose=$6 AND revoked_at IS NULL`,
			ownerID, id, string(expectedScope.TargetKind), expectedScope.TargetID, string(expectedScope.Capability), string(expectedScope.Purpose)))
		if err != nil {
			return storeError("get active vault secret", "vault secret", err)
		}
		value = current
		return nil
	})
	if err != nil {
		return app.VaultSecretRecord{}, err
	}
	return value, nil
}

func (s *Store) RotateVaultSecret(ctx context.Context, ownerID, id string, expectedVersion int64, ciphertext []byte,
	mutation app.VaultMutationRecord) (app.VaultMutationOutcome, error) {
	if !domain.ValidUserID(ownerID) || !vault.ValidID(id) || expectedVersion < 1 || expectedVersion == int64(^uint64(0)>>1) ||
		len(ciphertext) < 29 || len(ciphertext) > vault.MaxSecretBytes+28 {
		return app.VaultMutationOutcome{}, domain.InvalidArgument("vault_secret", "vault rotation fields are invalid")
	}
	if err := validateVaultMutation(mutation, ownerID, id, app.VaultMutationRotate, expectedVersion, expectedVersion+1, true); err != nil {
		return app.VaultMutationOutcome{}, err
	}
	var outcome app.VaultMutationOutcome
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		current, err := scanVaultSecret(tx.QueryRow(ctx, `SELECT `+vaultSecretRecordColumns+
			` FROM personal_secrets WHERE owner_id=$1 AND id=$2 FOR UPDATE`, ownerID, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "vault secret not found")
		}
		if err != nil {
			return fmt.Errorf("lock vault secret for rotation: %w", err)
		}
		if replay, found, err := insertOrLoadVaultMutation(ctx, tx, mutation); err != nil {
			return err
		} else if found {
			outcome = app.VaultMutationOutcome{Secret: current, Mutation: replay, Replayed: true}
			return nil
		}
		if current.Metadata.Status != vault.StatusActive || current.Metadata.Version != expectedVersion {
			return domain.NewError(domain.CodeConflict, "vault secret changed before rotation")
		}
		if err := validateVaultSecretTarget(ctx, tx, ownerID, current.Metadata.Scope, true); err != nil {
			return err
		}
		updated, err := scanVaultSecret(tx.QueryRow(ctx, `UPDATE personal_secrets
SET version=$4,secret_ciphertext=$5,updated_at=clock_timestamp()
WHERE owner_id=$1 AND id=$2 AND version=$3 AND revoked_at IS NULL
RETURNING `+vaultSecretRecordColumns,
			ownerID, id, expectedVersion, expectedVersion+1, ciphertext))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeConflict, "vault secret changed before rotation")
			}
			return fmt.Errorf("rotate personal vault secret: %w", err)
		}
		if err := insertVaultEvent(ctx, tx, updated, mutation); err != nil {
			return err
		}
		outcome = app.VaultMutationOutcome{Secret: updated, Mutation: mutation}
		return nil
	})
	return outcome, err
}

func (s *Store) RevokeVaultSecret(ctx context.Context, ownerID, id string, expectedVersion int64,
	mutation app.VaultMutationRecord) (app.VaultMutationOutcome, error) {
	if !domain.ValidUserID(ownerID) || !vault.ValidID(id) || expectedVersion < 1 || expectedVersion == int64(^uint64(0)>>1) {
		return app.VaultMutationOutcome{}, domain.InvalidArgument("vault_secret", "vault revocation fields are invalid")
	}
	if err := validateVaultMutation(mutation, ownerID, id, app.VaultMutationRevoke, expectedVersion, expectedVersion+1, false); err != nil {
		return app.VaultMutationOutcome{}, err
	}
	var outcome app.VaultMutationOutcome
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		current, err := scanVaultSecret(tx.QueryRow(ctx, `SELECT `+vaultSecretRecordColumns+
			` FROM personal_secrets WHERE owner_id=$1 AND id=$2 FOR UPDATE`, ownerID, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "vault secret not found")
		}
		if err != nil {
			return fmt.Errorf("lock vault secret for revocation: %w", err)
		}
		if replay, found, err := insertOrLoadVaultMutation(ctx, tx, mutation); err != nil {
			return err
		} else if found {
			outcome = app.VaultMutationOutcome{Secret: current, Mutation: replay, Replayed: true}
			return nil
		}
		if current.Metadata.Status != vault.StatusActive || current.Metadata.Version != expectedVersion {
			return domain.NewError(domain.CodeConflict, "vault secret changed before revocation")
		}
		revoked, err := scanVaultSecret(tx.QueryRow(ctx, `UPDATE personal_secrets
SET version=$4,secret_ciphertext=NULL,fingerprint_key_ciphertext=NULL,revoked_at=clock_timestamp(),updated_at=clock_timestamp()
WHERE owner_id=$1 AND id=$2 AND version=$3 AND revoked_at IS NULL
RETURNING `+vaultSecretRecordColumns,
			ownerID, id, expectedVersion, expectedVersion+1))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeConflict, "vault secret changed before revocation")
			}
			return fmt.Errorf("revoke personal vault secret: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE personal_secret_mutations SET request_fingerprint=NULL
WHERE owner_id=$1 AND secret_id=$2`, ownerID, id); err != nil {
			return fmt.Errorf("clear vault retry fingerprints after revocation: %w", err)
		}
		if err := insertVaultEvent(ctx, tx, revoked, mutation); err != nil {
			return err
		}
		outcome = app.VaultMutationOutcome{Secret: revoked, Mutation: mutation}
		return nil
	})
	return outcome, err
}

func (s *Store) ValidateVaultSecretTarget(ctx context.Context, ownerID string, scope vault.Scope) error {
	return validateVaultSecretTarget(ctx, s.pool, ownerID, scope, false)
}

func validateVaultSecretTarget(ctx context.Context, queryer vaultQueryRower, ownerID string, scope vault.Scope, lock bool) error {
	if !domain.ValidUserID(ownerID) || scope.Validate() != nil {
		return domain.InvalidArgument("scope", "vault target scope is invalid")
	}
	lockClause := ""
	if lock {
		lockClause = " FOR SHARE"
	}
	var targetID string
	var err error
	switch scope.TargetKind {
	case vault.TargetHost:
		err = queryer.QueryRow(ctx, `SELECT id FROM hosts
WHERE id=$1 AND owner_id=$2 AND deleted_at IS NULL AND state NOT IN ('deleting','deleted')`+lockClause,
			scope.TargetID, ownerID).Scan(&targetID)
	case vault.TargetDevice:
		err = queryer.QueryRow(ctx, `SELECT id FROM client_installations
WHERE id=$1 AND owner_id=$2 AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at>clock_timestamp())`+lockClause,
			scope.TargetID, ownerID).Scan(&targetID)
	case vault.TargetWorkspace:
		err = queryer.QueryRow(ctx, `SELECT id FROM workspaces
WHERE id=$1 AND owner_id=$2 AND deleted_at IS NULL AND state='ready'`+lockClause,
			scope.TargetID, ownerID).Scan(&targetID)
	default:
		return domain.InvalidArgument("scope.target_kind", "vault target kind is not supported")
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeNotFound, "vault target is unavailable")
	}
	if err != nil {
		return fmt.Errorf("validate vault target owner: %w", err)
	}
	return nil
}

func validateVaultSecretRecord(record app.VaultSecretRecord, requireCiphertext bool) error {
	if !domain.ValidUserID(record.OwnerID) || !vault.ValidID(record.Metadata.ID) || vault.ValidateName(record.Metadata.Name) != nil ||
		record.Metadata.Version != 1 || record.Metadata.Status != vault.StatusActive || record.Metadata.RevokedAt != nil ||
		record.Metadata.Scope.Validate() != nil || !requireCiphertext ||
		len(record.Ciphertext) < 29 || len(record.Ciphertext) > vault.MaxSecretBytes+28 || len(record.FingerprintKeyCiphertext) != sha256.Size+28 {
		return domain.InvalidArgument("vault_secret", "vault secret fields are invalid")
	}
	return nil
}

func validateVaultMutation(mutation app.VaultMutationRecord, ownerID, secretID string, kind app.VaultMutationKind,
	expectedVersion, resultVersion int64, requireFingerprint bool) error {
	if !domain.ValidUserID(mutation.OwnerID) || mutation.OwnerID != ownerID || !vault.ValidID(mutation.SecretID) ||
		mutation.SecretID != secretID || mutation.IdempotencyKey == "" || mutation.Kind != kind ||
		mutation.ExpectedVersion != expectedVersion || mutation.ResultVersion != resultVersion ||
		(resultVersion < 1) || requireFingerprint && len(mutation.RequestFingerprint) != sha256.Size ||
		!requireFingerprint && len(mutation.RequestFingerprint) != 0 {
		return domain.InvalidArgument("vault_mutation", "vault mutation fields are invalid")
	}
	return nil
}

func insertOrLoadVaultMutation(ctx context.Context, tx pgx.Tx, mutation app.VaultMutationRecord) (app.VaultMutationRecord, bool, error) {
	var ownerID string
	err := tx.QueryRow(ctx, `INSERT INTO personal_secret_mutations
(owner_id,idempotency_key,secret_id,mutation_kind,expected_version,result_version,request_fingerprint)
VALUES ($1,$2,$3,$4,$5,$6,$7)
ON CONFLICT (owner_id,idempotency_key) DO NOTHING
RETURNING owner_id`, mutation.OwnerID, mutation.IdempotencyKey, mutation.SecretID, string(mutation.Kind),
		mutation.ExpectedVersion, mutation.ResultVersion, nullableFingerprint(mutation.RequestFingerprint)).Scan(&ownerID)
	if err == nil {
		return mutation, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return app.VaultMutationRecord{}, false, fmt.Errorf("record personal vault mutation: %w", err)
	}
	existing, err := readVaultMutation(ctx, tx, mutation.OwnerID, mutation.IdempotencyKey)
	if err != nil {
		return app.VaultMutationRecord{}, false, err
	}
	return existing, true, nil
}

func loadVaultMutationOutcome(ctx context.Context, tx pgx.Tx, ownerID, idempotencyKey string, forUpdate bool) (app.VaultMutationOutcome, bool, error) {
	mutation, err := readVaultMutation(ctx, tx, ownerID, idempotencyKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.VaultMutationOutcome{}, false, nil
	}
	if err != nil {
		return app.VaultMutationOutcome{}, false, err
	}
	lock := ""
	if forUpdate {
		lock = " FOR UPDATE"
	}
	secret, err := scanVaultSecret(tx.QueryRow(ctx, `SELECT `+vaultSecretRecordColumns+
		` FROM personal_secrets WHERE owner_id=$1 AND id=$2`+lock, ownerID, mutation.SecretID))
	if err != nil {
		return app.VaultMutationOutcome{}, false, fmt.Errorf("read personal vault secret for replay: %w", err)
	}
	return app.VaultMutationOutcome{Secret: secret, Mutation: mutation, Replayed: true}, true, nil
}

func readVaultMutation(ctx context.Context, tx pgx.Tx, ownerID, idempotencyKey string) (app.VaultMutationRecord, error) {
	var mutation app.VaultMutationRecord
	var kind string
	err := tx.QueryRow(ctx, `SELECT owner_id,idempotency_key,secret_id,mutation_kind,expected_version,result_version,request_fingerprint
FROM personal_secret_mutations WHERE owner_id=$1 AND idempotency_key=$2`, ownerID, idempotencyKey).Scan(
		&mutation.OwnerID, &mutation.IdempotencyKey, &mutation.SecretID, &kind,
		&mutation.ExpectedVersion, &mutation.ResultVersion, &mutation.RequestFingerprint)
	if err != nil {
		return app.VaultMutationRecord{}, err
	}
	mutation.Kind = app.VaultMutationKind(kind)
	return mutation, nil
}

func nullableFingerprint(value []byte) any {
	if len(value) == 0 {
		return nil
	}
	return value
}

func insertVaultEvent(ctx context.Context, tx pgx.Tx, record app.VaultSecretRecord, mutation app.VaultMutationRecord) error {
	if _, err := tx.Exec(ctx, `INSERT INTO personal_secret_events
(owner_id,idempotency_key,secret_id,action,name,target_kind,target_id,capability,purpose,version)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, record.OwnerID, mutation.IdempotencyKey, record.Metadata.ID,
		string(mutation.Kind), record.Metadata.Name, string(record.Metadata.Scope.TargetKind), record.Metadata.Scope.TargetID,
		string(record.Metadata.Scope.Capability), string(record.Metadata.Scope.Purpose), record.Metadata.Version); err != nil {
		return fmt.Errorf("write personal vault metadata event: %w", err)
	}
	return nil
}

var _ app.VaultStore = (*Store)(nil)
var _ app.VaultSecretTargetValidator = (*Store)(nil)
