package postgres

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/skillimport"
)

type skillImportQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (s *Store) CreateSkillImportPreview(ctx context.Context, value skillimport.Preview) (skillimport.Preview, bool, error) {
	if s == nil || s.pool == nil || ctx == nil || skillimport.ValidatePreview(value) != nil || value.State != skillimport.PreviewPending {
		return skillimport.Preview{}, false, domain.InvalidArgument("skill_import_preview", "personal Skill preview is invalid")
	}
	digest, _ := hex.DecodeString(value.ManifestSHA256)
	fileManifest, err := json.Marshal(value.Files)
	if err != nil {
		return skillimport.Preview{}, false, fmt.Errorf("encode personal Skill preview file manifest: %w", err)
	}
	var result skillimport.Preview
	replayed := false
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		instanceID, err := personalServiceInstanceIDInTx(ctx, tx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE personal_skill_import_previews SET state='expired',package_ciphertext=NULL,updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND state='pending' AND expires_at<=clock_timestamp()`, instanceID, value.OwnerID); err != nil {
			return fmt.Errorf("expire old personal Skill previews: %w", err)
		}
		tag, err := tx.Exec(ctx, `INSERT INTO personal_skill_import_previews
(service_instance_id,owner_id,preview_id,idempotency_key,manifest_sha256,file_manifest,file_count,total_bytes,
 package_ciphertext,state,expires_at,created_at,updated_at)
VALUES ($1::uuid,$2,$3,$4,$5,$6::jsonb,$7,$8,$9,'pending',$10,$11,$12)
ON CONFLICT DO NOTHING`,
			instanceID, value.OwnerID, string(value.ID), value.IdempotencyKey, digest, fileManifest, value.FileCount,
			value.TotalBytes, value.Ciphertext, value.ExpiresAt, value.CreatedAt, value.UpdatedAt)
		if err != nil {
			return fmt.Errorf("create personal Skill preview: %w", err)
		}
		if tag.RowsAffected() == 1 {
			result, err = loadSkillImportPreview(ctx, tx, instanceID, value.OwnerID, string(value.ID), true)
			return err
		}
		result, err = loadSkillImportPreviewByIdempotency(ctx, tx, instanceID, value.OwnerID, value.IdempotencyKey, true)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "personal Skill preview ID collided; retry with a new request key")
		}
		if err != nil {
			return fmt.Errorf("read personal Skill preview replay: %w", err)
		}
		if result.ManifestSHA256 != value.ManifestSHA256 || !sameSkillImportFiles(result.Files, value.Files) {
			return domain.NewError(domain.CodeConflict, "personal Skill preview idempotency key has different contents")
		}
		replayed = true
		return nil
	})
	if err != nil {
		return skillimport.Preview{}, false, err
	}
	if skillimport.ValidatePreview(result) != nil {
		return skillimport.Preview{}, false, domain.NewError(domain.CodeInternal, "stored personal Skill preview is invalid")
	}
	return result, replayed, nil
}

func (s *Store) GetSkillImportPreview(ctx context.Context, ownerID, previewID string) (skillimport.Preview, error) {
	if s == nil || s.pool == nil || ctx == nil || skillimport.ValidateOwner(ownerID) != nil || !skillimport.ValidPreviewID(previewID) {
		return skillimport.Preview{}, domain.InvalidArgument("skill_import_preview", "personal Skill preview identity is invalid")
	}
	var result skillimport.Preview
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		instanceID, err := personalServiceInstanceIDInTx(ctx, tx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE personal_skill_import_previews SET state='expired',package_ciphertext=NULL,updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND preview_id=$3 AND state='pending' AND expires_at<=clock_timestamp()`,
			instanceID, ownerID, previewID); err != nil {
			return fmt.Errorf("expire personal Skill preview: %w", err)
		}
		result, err = loadSkillImportPreview(ctx, tx, instanceID, ownerID, previewID, true)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "personal Skill preview not found")
		}
		if err != nil {
			return fmt.Errorf("read personal Skill preview: %w", err)
		}
		return nil
	})
	if err != nil {
		return skillimport.Preview{}, err
	}
	if skillimport.ValidatePreview(result) != nil {
		return skillimport.Preview{}, domain.NewError(domain.CodeInternal, "stored personal Skill preview is invalid")
	}
	return result, nil
}

func (s *Store) CommitSkillImport(ctx context.Context, value skillimport.Confirmation) (skillimport.Skill, bool, error) {
	if s == nil || s.pool == nil || ctx == nil || skillimport.ValidateConfirmation(value) != nil {
		return skillimport.Skill{}, false, domain.InvalidArgument("skill_import_confirmation", "personal Skill confirmation is invalid")
	}
	manifestDigest, _ := hex.DecodeString(value.ManifestSHA256)
	var result skillimport.Skill
	replayed, expired := false, false
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		instanceID, err := personalServiceInstanceIDInTx(ctx, tx)
		if err != nil {
			return err
		}
		preview, err := loadSkillImportPreview(ctx, tx, instanceID, value.OwnerID, value.PreviewID, true)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "personal Skill preview not found")
		}
		if err != nil {
			return fmt.Errorf("lock personal Skill preview for confirmation: %w", err)
		}
		if preview.ManifestSHA256 != value.ManifestSHA256 {
			return domain.NewError(domain.CodeConflict, "personal Skill preview digest changed")
		}
		if preview.State == skillimport.PreviewConfirmed {
			if preview.ConfirmKey != value.IdempotencyKey {
				return domain.NewError(domain.CodeConflict, "personal Skill preview was already confirmed")
			}
			result, err = loadSkillImport(ctx, tx, instanceID, value.OwnerID, string(preview.SkillID), true)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeInvalidState, "confirmed personal Skill is missing")
			}
			if err != nil {
				return fmt.Errorf("read confirmed personal Skill: %w", err)
			}
			replayed = true
			return nil
		}
		if preview.State == skillimport.PreviewPending {
			tag, err := tx.Exec(ctx, `UPDATE personal_skill_import_previews SET state='expired',package_ciphertext=NULL,updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND preview_id=$3 AND state='pending' AND expires_at<=clock_timestamp()`,
				instanceID, value.OwnerID, value.PreviewID)
			if err != nil {
				return fmt.Errorf("expire personal Skill preview during confirmation: %w", err)
			}
			if tag.RowsAffected() == 1 {
				expired = true
				return nil
			}
		}
		if preview.State == skillimport.PreviewExpired {
			expired = true
			return nil
		}
		if preview.State != skillimport.PreviewPending || preview.Ciphertext == nil || value.Skill.ID == "" || value.Version.SkillID == "" {
			return domain.NewError(domain.CodeConflict, "personal Skill preview is not available for confirmation")
		}
		if skillimport.ValidateSkill(value.Skill) != nil || skillimport.ValidateVersionContent(value.Version) != nil ||
			value.Skill.OwnerID != value.OwnerID || value.Version.OwnerID != value.OwnerID ||
			value.Skill.ID != value.Version.SkillID || value.Skill.Version != 1 || value.Version.Version != 1 ||
			value.Skill.Digest != value.ManifestSHA256 || value.Version.Digest != value.ManifestSHA256 ||
			value.Skill.Name != value.Version.Name || value.Skill.Description != value.Version.Description || value.Skill.Enabled {
			return domain.InvalidArgument("skill_import_confirmation", "personal Skill version content is invalid")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO personal_skills
(service_instance_id,owner_id,skill_id,current_version,enabled,revision,name,description,created_at,updated_at)
VALUES ($1::uuid,$2,$3,1,false,$4,$5,$6,$7,$8)`, instanceID, value.OwnerID, string(value.Skill.ID),
			value.Skill.Revision, value.Skill.Name, value.Skill.Description, value.Skill.CreatedAt, value.Skill.UpdatedAt); err != nil {
			return fmt.Errorf("create personal Skill identity: %w", err)
		}
		versionDigest, _ := hex.DecodeString(value.Version.Digest)
		if _, err := tx.Exec(ctx, `INSERT INTO personal_skill_versions
(service_instance_id,owner_id,skill_id,version,manifest_sha256,package_ciphertext,name,description,created_at)
VALUES ($1::uuid,$2,$3,1,$4,$5,$6,$7,$8)`, instanceID, value.OwnerID, string(value.Skill.ID), versionDigest,
			value.Version.Ciphertext, value.Version.Name, value.Version.Description, value.Version.CreatedAt); err != nil {
			return fmt.Errorf("persist immutable personal Skill version: %w", err)
		}
		tag, err := tx.Exec(ctx, `UPDATE personal_skill_import_previews SET state='confirmed',package_ciphertext=NULL,
confirm_key=$4,skill_id=$5,skill_version=1,updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND preview_id=$3 AND state='pending' AND manifest_sha256=$6`,
			instanceID, value.OwnerID, value.PreviewID, value.IdempotencyKey, string(value.Skill.ID), manifestDigest)
		if err != nil {
			return fmt.Errorf("consume personal Skill preview: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "personal Skill preview changed during confirmation")
		}
		result = value.Skill
		return nil
	})
	if err != nil {
		return skillimport.Skill{}, false, err
	}
	if expired {
		return skillimport.Skill{}, false, domain.NewError(domain.CodeTransferExpired, "personal Skill preview has expired")
	}
	if skillimport.ValidateSkill(result) != nil {
		return skillimport.Skill{}, false, domain.NewError(domain.CodeInternal, "stored personal Skill is invalid")
	}
	return result, replayed, nil
}

func (s *Store) ListActiveSkillImports(ctx context.Context, ownerID string) ([]skillimport.Skill, error) {
	if s == nil || s.pool == nil || ctx == nil || skillimport.ValidateOwner(ownerID) != nil {
		return nil, domain.InvalidArgument("owner_id", "personal Skill owner is invalid")
	}
	values := make([]skillimport.Skill, 0)
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		instanceID, err := personalServiceInstanceIDInTx(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT skill.skill_id,skill.owner_id,version.version,version.manifest_sha256,
skill.name,skill.description,skill.enabled,skill.revision,skill.created_at,skill.updated_at
FROM personal_skills skill JOIN personal_skill_versions version
  ON version.service_instance_id=skill.service_instance_id AND version.owner_id=skill.owner_id
  AND version.skill_id=skill.skill_id AND version.version=skill.current_version
WHERE skill.service_instance_id=$1::uuid AND skill.owner_id=$2 AND skill.enabled=true
ORDER BY skill.name,skill.skill_id`, instanceID, ownerID)
		if err != nil {
			return fmt.Errorf("list active personal Skills: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			value, err := scanSkill(rows)
			if err != nil {
				return fmt.Errorf("scan active personal Skill: %w", err)
			}
			values = append(values, value)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate active personal Skills: %w", err)
		}
		return nil
	})
	return values, err
}

func (s *Store) ListSkillImports(ctx context.Context, ownerID string) ([]skillimport.Skill, error) {
	if s == nil || s.pool == nil || ctx == nil || skillimport.ValidateOwner(ownerID) != nil {
		return nil, domain.InvalidArgument("owner_id", "personal Skill owner is invalid")
	}
	values := make([]skillimport.Skill, 0)
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		instanceID, err := personalServiceInstanceIDInTx(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT skill.skill_id,skill.owner_id,version.version,version.manifest_sha256,
skill.name,skill.description,skill.enabled,skill.revision,skill.created_at,skill.updated_at
FROM personal_skills skill JOIN personal_skill_versions version
  ON version.service_instance_id=skill.service_instance_id AND version.owner_id=skill.owner_id
  AND version.skill_id=skill.skill_id AND version.version=skill.current_version
WHERE skill.service_instance_id=$1::uuid AND skill.owner_id=$2
ORDER BY skill.name,skill.skill_id`, instanceID, ownerID)
		if err != nil {
			return fmt.Errorf("list personal Skills: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			value, err := scanSkill(rows)
			if err != nil {
				return fmt.Errorf("scan personal Skill: %w", err)
			}
			values = append(values, value)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate personal Skills: %w", err)
		}
		return nil
	})
	return values, err
}

func (s *Store) GetActiveSkillImportContent(ctx context.Context, ownerID, skillID string, version int64) (skillimport.VersionContent, error) {
	if s == nil || s.pool == nil || ctx == nil || skillimport.ValidateOwner(ownerID) != nil || !skillimport.ValidSkillID(skillID) || version < 1 {
		return skillimport.VersionContent{}, domain.InvalidArgument("personal_skill", "personal Skill version identity is invalid")
	}
	var value skillimport.VersionContent
	var digest []byte
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		instanceID, err := personalServiceInstanceIDInTx(ctx, tx)
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `SELECT version.owner_id,version.skill_id,version.version,version.manifest_sha256,
version.package_ciphertext,version.name,version.description,version.created_at
FROM personal_skills skill JOIN personal_skill_versions version
  ON version.service_instance_id=skill.service_instance_id AND version.owner_id=skill.owner_id
  AND version.skill_id=skill.skill_id AND version.version=skill.current_version
WHERE skill.service_instance_id=$1::uuid AND skill.owner_id=$2 AND skill.skill_id=$3
  AND skill.enabled=true AND skill.current_version=$4`, instanceID, ownerID, skillID, version).
			Scan(&value.OwnerID, &value.SkillID, &value.Version, &digest, &value.Ciphertext, &value.Name, &value.Description, &value.CreatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "active personal Skill version not found")
		}
		if err != nil {
			return fmt.Errorf("read active personal Skill version: %w", err)
		}
		value.Digest = hex.EncodeToString(digest)
		if skillimport.ValidateVersionContent(value) != nil {
			return domain.NewError(domain.CodeInvalidState, "stored personal Skill version is invalid")
		}
		return nil
	})
	if err != nil {
		return skillimport.VersionContent{}, err
	}
	return value, nil
}

func (s *Store) SetSkillImportEnabled(ctx context.Context, ownerID, skillID string,
	expectedRevision int64, enabled bool) (skillimport.Skill, error) {
	if s == nil || s.pool == nil || ctx == nil || skillimport.ValidateActivation(ownerID, skillID, expectedRevision) != nil {
		return skillimport.Skill{}, domain.InvalidArgument("personal_skill", "personal Skill activation request is invalid")
	}
	var result skillimport.Skill
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		instanceID, err := personalServiceInstanceIDInTx(ctx, tx)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE personal_skills SET enabled=$5,revision=revision+1,updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND skill_id=$3 AND revision=$4 AND enabled IS DISTINCT FROM $5`,
			instanceID, ownerID, skillID, expectedRevision, enabled)
		if err != nil {
			return fmt.Errorf("update personal Skill activation: %w", err)
		}
		if tag.RowsAffected() == 0 {
			current, err := loadSkillImport(ctx, tx, instanceID, ownerID, skillID, true)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeNotFound, "personal Skill not found")
			}
			if err != nil {
				return fmt.Errorf("read personal Skill activation state: %w", err)
			}
			if current.Revision != expectedRevision {
				return domain.NewError(domain.CodeConflict, "personal Skill revision changed")
			}
			if current.Enabled != enabled {
				return domain.NewError(domain.CodeConflict, "personal Skill activation state changed")
			}
			result = current
			return nil
		}
		result, err = loadSkillImport(ctx, tx, instanceID, ownerID, skillID, true)
		if err != nil {
			return fmt.Errorf("read updated personal Skill: %w", err)
		}
		return nil
	})
	if err != nil {
		return skillimport.Skill{}, err
	}
	if skillimport.ValidateSkill(result) != nil {
		return skillimport.Skill{}, domain.NewError(domain.CodeInternal, "stored personal Skill activation result is invalid")
	}
	return result, nil
}

func loadSkillImportPreview(ctx context.Context, queryer skillImportQueryer, instanceID, ownerID, previewID string,
	forUpdate bool) (skillimport.Preview, error) {
	lock := ""
	if forUpdate {
		lock = " FOR UPDATE"
	}
	query := `SELECT preview_id,owner_id,idempotency_key,manifest_sha256,file_manifest,file_count,total_bytes,
COALESCE(package_ciphertext,''::bytea),state,expires_at,COALESCE(confirm_key,''),COALESCE(skill_id,''),
COALESCE(skill_version,0),created_at,updated_at
FROM personal_skill_import_previews WHERE service_instance_id=$1::uuid AND owner_id=$2 AND preview_id=$3` + lock
	return scanSkillImportPreview(queryer.QueryRow(ctx, query, instanceID, ownerID, previewID))
}

func loadSkillImportPreviewByIdempotency(ctx context.Context, queryer skillImportQueryer, instanceID, ownerID, idempotencyKey string,
	forUpdate bool) (skillimport.Preview, error) {
	lock := ""
	if forUpdate {
		lock = " FOR UPDATE"
	}
	query := `SELECT preview_id,owner_id,idempotency_key,manifest_sha256,file_manifest,file_count,total_bytes,
COALESCE(package_ciphertext,''::bytea),state,expires_at,COALESCE(confirm_key,''),COALESCE(skill_id,''),
COALESCE(skill_version,0),created_at,updated_at
FROM personal_skill_import_previews WHERE service_instance_id=$1::uuid AND owner_id=$2 AND idempotency_key=$3` + lock
	return scanSkillImportPreview(queryer.QueryRow(ctx, query, instanceID, ownerID, idempotencyKey))
}

func scanSkillImportPreview(row pgx.Row) (skillimport.Preview, error) {
	var value skillimport.Preview
	var id, state string
	var digest []byte
	var filesJSON []byte
	var confirmKey, skillID pgtype.Text
	var skillVersion pgtype.Int8
	err := row.Scan(&id, &value.OwnerID, &value.IdempotencyKey, &digest, &filesJSON, &value.FileCount, &value.TotalBytes,
		&value.Ciphertext, &state, &value.ExpiresAt, &confirmKey, &skillID, &skillVersion, &value.CreatedAt, &value.UpdatedAt)
	if err != nil {
		return skillimport.Preview{}, err
	}
	value.ID = skillimport.PreviewID(id)
	value.ManifestSHA256 = hex.EncodeToString(digest)
	value.State = skillimport.PreviewState(state)
	if err := json.Unmarshal(filesJSON, &value.Files); err != nil {
		return skillimport.Preview{}, fmt.Errorf("decode personal Skill preview file manifest: %w", err)
	}
	if confirmKey.Valid {
		value.ConfirmKey = confirmKey.String
	}
	if skillID.Valid {
		value.SkillID = skillimport.SkillID(skillID.String)
	}
	if skillVersion.Valid {
		value.SkillVersion = skillVersion.Int64
	}
	return value, nil
}

func loadSkillImport(ctx context.Context, queryer skillImportQueryer, instanceID, ownerID, skillID string,
	forUpdate bool) (skillimport.Skill, error) {
	lock := ""
	if forUpdate {
		lock = " FOR UPDATE OF skill"
	}
	query := `SELECT skill.skill_id,skill.owner_id,version.version,version.manifest_sha256,skill.name,skill.description,
skill.enabled,skill.revision,skill.created_at,skill.updated_at
FROM personal_skills skill JOIN personal_skill_versions version
  ON version.service_instance_id=skill.service_instance_id AND version.owner_id=skill.owner_id
  AND version.skill_id=skill.skill_id AND version.version=skill.current_version
WHERE skill.service_instance_id=$1::uuid AND skill.owner_id=$2 AND skill.skill_id=$3` + lock
	return scanSkill(queryer.QueryRow(ctx, query, instanceID, ownerID, skillID))
}

func scanSkill(row pgx.Row) (skillimport.Skill, error) {
	var value skillimport.Skill
	var id string
	var digest []byte
	err := row.Scan(&id, &value.OwnerID, &value.Version, &digest, &value.Name, &value.Description,
		&value.Enabled, &value.Revision, &value.CreatedAt, &value.UpdatedAt)
	if err != nil {
		return skillimport.Skill{}, err
	}
	value.ID = skillimport.SkillID(id)
	value.Digest = hex.EncodeToString(digest)
	return value, nil
}

func sameSkillImportFiles(first, second []skillimport.FileInfo) bool {
	if len(first) != len(second) {
		return false
	}
	for index := range first {
		if first[index] != second[index] {
			return false
		}
	}
	return true
}

var _ app.SkillImportStore = (*Store)(nil)
