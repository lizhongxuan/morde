package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/skillimport"
	"morde/server/internal/domain/task"
)

type skillShareQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (s *Store) CreateSkillImportShare(ctx context.Context, value skillimport.Share,
	expectedSkillRevision int64) (skillimport.Share, bool, error) {
	if s == nil || s.pool == nil || ctx == nil ||
		skillimport.ValidateShareCreate(value.OwnerID, string(value.SkillID), value.SkillVersion, expectedSkillRevision,
			value.ProjectID, value.MemberID, value.IdempotencyKey) != nil ||
		!skillimport.ValidShareID(string(value.ID)) || len(value.RequestDigest) != 32 ||
		value.State != skillimport.ShareActive || value.Revision != 1 {
		return skillimport.Share{}, false, domain.InvalidArgument("personal_skill_share", "personal Skill share is invalid")
	}
	var result skillimport.Share
	replayed := false
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		instanceID, err := personalServiceInstanceIDInTx(ctx, tx)
		if err != nil {
			return err
		}
		stored, err := loadSkillImportShareByIdempotency(ctx, tx, instanceID, value.OwnerID, value.IdempotencyKey, true)
		if err == nil {
			if stored.RequestDigest == nil || !bytes.Equal(stored.RequestDigest, value.RequestDigest) {
				return domain.NewError(domain.CodeIdempotencyConflict, "personal Skill share key was used for different access")
			}
			result, replayed = stored, true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read personal Skill share replay: %w", err)
		}

		// Lock the current actor membership before recording the target grant. A concurrent
		// project removal/role change cannot race through the share authorization check.
		var ownerJoined time.Time
		err = tx.QueryRow(ctx, `SELECT member.created_at
FROM project_members member JOIN projects project ON project.id=member.project_id
JOIN users actor ON actor.id=member.user_id AND actor.status='approved'
WHERE member.project_id=$1 AND member.user_id=$2 AND member.role IN ('owner','member')
FOR SHARE OF project,member,actor`, value.ProjectID, value.OwnerID).Scan(&ownerJoined)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "project not found")
		}
		if err != nil {
			return fmt.Errorf("authorize personal Skill share project: %w", err)
		}
		var memberJoined *time.Time
		if value.MemberID != "" {
			var joined time.Time
			err = tx.QueryRow(ctx, `SELECT member.created_at
FROM project_members member JOIN users target ON target.id=member.user_id AND target.status='approved'
WHERE member.project_id=$1 AND member.user_id=$2 AND member.role IN ('owner','member')
FOR SHARE OF member,target`, value.ProjectID, value.MemberID).Scan(&joined)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeNotFound, "project member not found")
			}
			if err != nil {
				return fmt.Errorf("authorize personal Skill share target: %w", err)
			}
			memberJoined = &joined
		}

		var currentVersion, currentRevision int64
		var enabled bool
		var currentDigest []byte
		err = tx.QueryRow(ctx, `SELECT skill.current_version,skill.revision,skill.enabled,version.manifest_sha256
FROM personal_skills skill JOIN personal_skill_versions version
  ON version.service_instance_id=skill.service_instance_id AND version.owner_id=skill.owner_id
 AND version.skill_id=skill.skill_id AND version.version=skill.current_version
WHERE skill.service_instance_id=$1::uuid AND skill.owner_id=$2 AND skill.skill_id=$3
FOR UPDATE OF skill,version`, instanceID, value.OwnerID, string(value.SkillID)).
			Scan(&currentVersion, &currentRevision, &enabled, &currentDigest)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "personal Skill not found")
		}
		if err != nil {
			return fmt.Errorf("lock personal Skill version for sharing: %w", err)
		}
		if !enabled || currentVersion != value.SkillVersion || currentRevision != expectedSkillRevision {
			return domain.NewError(domain.CodeConflict, "personal Skill changed or is disabled")
		}
		if len(currentDigest) != 32 {
			return domain.NewError(domain.CodeInvalidState, "personal Skill version digest is invalid")
		}

		joinedAt := value.CreatedAt.UTC()
		if joinedAt.IsZero() {
			joinedAt = time.Now().UTC()
		}
		var targetJoined any
		if memberJoined != nil {
			targetJoined = memberJoined.UTC()
		}
		tag, err := tx.Exec(ctx, `INSERT INTO personal_skill_shares
(service_instance_id,owner_id,share_id,skill_id,skill_version,manifest_sha256,project_id,
 owner_project_member_joined_at,target_member_id,target_member_joined_at,state,revision,idempotency_key,request_digest,created_at,updated_at)
VALUES ($1::uuid,$2,$3,$4,$5,$6,$7,$8,$9,$10,'active',1,$11,$12,$13,$13)
ON CONFLICT DO NOTHING`, instanceID, value.OwnerID, string(value.ID), string(value.SkillID), value.SkillVersion,
			currentDigest, value.ProjectID, ownerJoined.UTC(), nullableText(value.MemberID), targetJoined,
			value.IdempotencyKey, value.RequestDigest, joinedAt)
		if err != nil {
			return fmt.Errorf("create personal Skill share: %w", err)
		}
		if tag.RowsAffected() == 0 {
			result, err = loadSkillImportShareByIdempotency(ctx, tx, instanceID, value.OwnerID, value.IdempotencyKey, true)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeConflict, "this personal Skill version is already shared to that target")
			}
			if err != nil {
				return fmt.Errorf("read personal Skill share conflict: %w", err)
			}
			if !bytes.Equal(result.RequestDigest, value.RequestDigest) {
				return domain.NewError(domain.CodeIdempotencyConflict, "personal Skill share key was used for different access")
			}
			replayed = true
			return nil
		}
		result, err = loadSkillImportShare(ctx, tx, instanceID, value.OwnerID, string(value.ID), true)
		if errors.Is(err, pgx.ErrNoRows) {
			result, err = loadSkillImportShareByIdempotency(ctx, tx, instanceID, value.OwnerID, value.IdempotencyKey, true)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeConflict, "personal Skill share ID collided; retry with a new request key")
			}
			if err == nil {
				if !bytes.Equal(result.RequestDigest, value.RequestDigest) {
					return domain.NewError(domain.CodeIdempotencyConflict, "personal Skill share key was used for different access")
				}
				replayed = true
			}
		}
		return err
	})
	if err != nil {
		return skillimport.Share{}, false, err
	}
	if skillimport.ValidateShare(result) != nil {
		return skillimport.Share{}, false, domain.NewError(domain.CodeInternal, "stored personal Skill share is invalid")
	}
	return result, replayed, nil
}

func (s *Store) ListSkillImportShares(ctx context.Context, ownerID, skillID string) ([]skillimport.Share, error) {
	if s == nil || s.pool == nil || ctx == nil || skillimport.ValidateOwner(ownerID) != nil || !skillimport.ValidSkillID(skillID) {
		return nil, domain.InvalidArgument("personal_skill_share", "personal Skill share identity is invalid")
	}
	values := make([]skillimport.Share, 0)
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		instanceID, err := personalServiceInstanceIDInTx(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, skillImportShareSelect+`
WHERE share.service_instance_id=$1::uuid AND share.owner_id=$2 AND share.skill_id=$3
ORDER BY share.created_at DESC,share.share_id DESC`, instanceID, ownerID, skillID)
		if err != nil {
			return fmt.Errorf("list personal Skill shares: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			value, err := scanSkillImportShare(rows)
			if err != nil {
				return fmt.Errorf("scan personal Skill share: %w", err)
			}
			if skillimport.ValidateShare(value) != nil {
				return domain.NewError(domain.CodeInternal, "stored personal Skill share is invalid")
			}
			values = append(values, value)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return values, nil
}

func (s *Store) RevokeSkillImportShare(ctx context.Context, ownerID, skillID, shareID string,
	expectedRevision int64) (skillimport.Share, error) {
	if s == nil || s.pool == nil || ctx == nil || skillimport.ValidateShareRevoke(ownerID, skillID, shareID, expectedRevision) != nil {
		return skillimport.Share{}, domain.InvalidArgument("personal_skill_share", "personal Skill share revocation is invalid")
	}
	var result skillimport.Share
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		instanceID, err := personalServiceInstanceIDInTx(ctx, tx)
		if err != nil {
			return err
		}
		value, err := loadSkillImportShare(ctx, tx, instanceID, ownerID, shareID, true)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "personal Skill share not found")
		}
		if err != nil {
			return fmt.Errorf("lock personal Skill share for revocation: %w", err)
		}
		if string(value.SkillID) != skillID {
			return domain.NewError(domain.CodeNotFound, "personal Skill share not found")
		}
		if value.State == skillimport.ShareRevoked {
			result = value
			return nil
		}
		if value.Revision != expectedRevision {
			return domain.NewError(domain.CodeConflict, "personal Skill share revision changed")
		}
		_, err = tx.Exec(ctx, `UPDATE personal_skill_shares
SET state='revoked',revision=revision+1,revoked_at=clock_timestamp(),updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND share_id=$3 AND state='active' AND revision=$4`,
			instanceID, ownerID, shareID, expectedRevision)
		if err != nil {
			return fmt.Errorf("revoke personal Skill share: %w", err)
		}
		result, err = loadSkillImportShare(ctx, tx, instanceID, ownerID, shareID, true)
		return err
	})
	if err != nil {
		return skillimport.Share{}, err
	}
	if skillimport.ValidateShare(result) != nil || string(result.SkillID) != skillID {
		return skillimport.Share{}, domain.NewError(domain.CodeInternal, "personal Skill share revocation result is invalid")
	}
	return result, nil
}

func (s *Store) ListSharedSkillImportsForTask(ctx context.Context, taskID, ownerID, projectID, memberID string) ([]skillimport.Share, error) {
	if s == nil || s.pool == nil || ctx == nil || !validSharedSkillTaskIdentity(taskID, ownerID, projectID, memberID) {
		return nil, domain.InvalidArgument("shared_skill", "shared Skill task identity is invalid")
	}
	values := make([]skillimport.Share, 0)
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := verifySharedSkillTaskInTx(ctx, tx, taskID, ownerID, projectID, memberID); err != nil {
			return err
		}
		instanceID, err := personalServiceInstanceIDInTx(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, skillImportShareSelect+`
JOIN project_members consumer_member ON consumer_member.project_id=share.project_id AND consumer_member.user_id=$3
JOIN users consumer ON consumer.id=consumer_member.user_id AND consumer.status='approved'
JOIN personal_skills skill ON skill.service_instance_id=share.service_instance_id AND skill.owner_id=share.owner_id
 AND skill.skill_id=share.skill_id AND skill.enabled=true
WHERE share.service_instance_id=$1::uuid AND share.project_id=$2 AND share.state='active'
  AND owner_member.role IN ('owner','member') AND owner.status='approved'
  AND consumer_member.role IN ('owner','member')
  AND share.skill_id IS NOT NULL AND owner_member.created_at=share.owner_project_member_joined_at
  AND (share.target_member_id IS NULL OR
       (share.target_member_id=$3 AND consumer_member.created_at=share.target_member_joined_at))
  AND skill.enabled=true AND version.manifest_sha256=share.manifest_sha256
ORDER BY version.name,share.share_id LIMIT 256`, instanceID, projectID, memberID)
		if err != nil {
			return fmt.Errorf("list active project Skill shares: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			value, err := scanSkillImportShare(rows)
			if err != nil {
				return fmt.Errorf("scan active project Skill share: %w", err)
			}
			if skillimport.ValidateShare(value) != nil || value.State != skillimport.ShareActive || !value.OwnerStillCurrent ||
				(value.MemberID != "" && (value.MemberID != memberID || !value.TargetMemberStillCurrent)) {
				return domain.NewError(domain.CodeInvalidState, "stored active project Skill share is invalid")
			}
			values = append(values, value)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return values, nil
}

func (s *Store) GetSharedSkillImportContentForTask(ctx context.Context, taskID, ownerID, projectID, memberID, shareID string) (
	skillimport.Share, skillimport.VersionContent, error) {
	if s == nil || s.pool == nil || ctx == nil || !validSharedSkillTaskIdentity(taskID, ownerID, projectID, memberID) ||
		!skillimport.ValidShareID(shareID) {
		return skillimport.Share{}, skillimport.VersionContent{}, domain.InvalidArgument("shared_skill", "shared Skill identity is invalid")
	}
	var share skillimport.Share
	var content skillimport.VersionContent
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := verifySharedSkillTaskInTx(ctx, tx, taskID, ownerID, projectID, memberID); err != nil {
			return err
		}
		instanceID, err := personalServiceInstanceIDInTx(ctx, tx)
		if err != nil {
			return err
		}
		var ownerJoined pgtype.Timestamptz
		var memberJoined pgtype.Timestamptz
		var revokedAt pgtype.Timestamptz
		var storedShareID, skillOwner, skillID, digest, storedProjectID, state, idempotencyKey string
		var storedMemberID pgtype.Text
		var version int64
		var revision int64
		var requestDigest, ciphertext []byte
		var name, description string
		var createdAt, updatedAt time.Time
		err = tx.QueryRow(ctx, `SELECT share.share_id,share.owner_id,share.skill_id,share.skill_version,
encode(share.manifest_sha256,'hex'),share.project_id,share.target_member_id,
share.owner_project_member_joined_at,share.target_member_joined_at,
share.state,share.revision,share.idempotency_key,share.request_digest,
version.name,version.description,version.package_ciphertext,share.created_at,share.updated_at,share.revoked_at
FROM personal_skill_shares share
JOIN project_members owner_member ON owner_member.project_id=share.project_id AND owner_member.user_id=share.owner_id
JOIN users owner ON owner.id=owner_member.user_id AND owner.status='approved'
JOIN project_members consumer_member ON consumer_member.project_id=share.project_id AND consumer_member.user_id=$4
JOIN users consumer ON consumer.id=consumer_member.user_id AND consumer.status='approved'
JOIN personal_skills skill ON skill.service_instance_id=share.service_instance_id AND skill.owner_id=share.owner_id
 AND skill.skill_id=share.skill_id AND skill.enabled=true
JOIN personal_skill_versions version ON version.service_instance_id=share.service_instance_id
 AND version.owner_id=share.owner_id AND version.skill_id=share.skill_id AND version.version=share.skill_version
 AND version.manifest_sha256=share.manifest_sha256
WHERE share.service_instance_id=$1::uuid AND share.share_id=$2 AND share.project_id=$3 AND share.state='active'
  AND owner_member.role IN ('owner','member') AND consumer_member.role IN ('owner','member')
  AND owner_member.created_at=share.owner_project_member_joined_at
  AND (share.target_member_id IS NULL OR (share.target_member_id=$4 AND consumer_member.created_at=share.target_member_joined_at))
FOR SHARE OF share,owner_member,consumer_member,skill,version,owner,consumer`, instanceID, shareID, projectID, memberID).
			Scan(&storedShareID, &skillOwner, &skillID, &version, &digest, &storedProjectID, &storedMemberID,
				&ownerJoined, &memberJoined, &state, &revision, &idempotencyKey, &requestDigest,
				&name, &description, &ciphertext, &createdAt, &updatedAt, &revokedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "shared Skill is not available to this project member")
		}
		if err != nil {
			return fmt.Errorf("lock shared Skill version and project access: %w", err)
		}
		ownerJoinedTime := ownerJoined.Time.UTC()
		share = skillimport.Share{
			ID: skillimport.ShareID(storedShareID), OwnerID: skillOwner, SkillID: skillimport.SkillID(skillID),
			SkillVersion: version, Digest: digest, ProjectID: storedProjectID, OwnerJoinedAt: &ownerJoinedTime,
			MemberID: storedMemberID.String, Name: name, Description: description, State: skillimport.ShareState(state),
			Revision: revision, IdempotencyKey: idempotencyKey, RequestDigest: requestDigest,
			CreatedAt: createdAt.UTC(), UpdatedAt: updatedAt.UTC(), OwnerStillCurrent: true,
		}
		if memberJoined.Valid {
			memberJoinedTime := memberJoined.Time.UTC()
			share.MemberJoinedAt = &memberJoinedTime
			share.TargetMemberStillCurrent = true
		}
		if revokedAt.Valid {
			value := revokedAt.Time.UTC()
			share.RevokedAt = &value
		}
		content = skillimport.VersionContent{
			OwnerID: skillOwner, SkillID: skillimport.SkillID(skillID), Version: version, Digest: digest,
			Ciphertext: append([]byte(nil), ciphertext...), Name: name, Description: description, CreatedAt: createdAt.UTC(),
		}
		return nil
	})
	if err != nil {
		return skillimport.Share{}, skillimport.VersionContent{}, err
	}
	if skillimport.ValidateShare(share) != nil || skillimport.ValidateVersionContent(content) != nil {
		clear(content.Ciphertext)
		return skillimport.Share{}, skillimport.VersionContent{}, domain.NewError(domain.CodeInvalidState, "stored shared Skill version is invalid")
	}
	return share, content, nil
}

func verifySharedSkillTaskInTx(ctx context.Context, tx pgx.Tx, taskID, ownerID, projectID, memberID string) error {
	var storedOwner, storedProject, storedInitiator, status string
	err := tx.QueryRow(ctx, `SELECT owner_id,COALESCE(project_id,''),initiator_id,status
FROM tasks WHERE id=$1 FOR SHARE`, taskID).Scan(&storedOwner, &storedProject, &storedInitiator, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeNotFound, "project Task not found")
	}
	if err != nil {
		return fmt.Errorf("verify shared Skill Task identity: %w", err)
	}
	if storedOwner != ownerID || storedProject != projectID || storedInitiator != memberID || status != string(task.StatusRunning) {
		return domain.NewError(domain.CodeForbidden, "shared Skill is unavailable outside the current running project Task")
	}
	return nil
}

func validSharedSkillTaskIdentity(taskID, ownerID, projectID, memberID string) bool {
	return domain.ValidTaskID(taskID) && domain.ValidUserID(ownerID) && project.ValidID(projectID) && domain.ValidUserID(memberID)
}

const skillImportShareSelect = `SELECT share.share_id,share.owner_id,share.skill_id,share.skill_version,
encode(share.manifest_sha256,'hex'),share.project_id,COALESCE(share.target_member_id,''),
share.owner_project_member_joined_at,share.target_member_joined_at,
version.name,version.description,share.state,share.revision,share.idempotency_key,share.request_digest,
share.created_at,share.updated_at,share.revoked_at,
(EXISTS (SELECT 1 FROM personal_skills skill
 WHERE skill.service_instance_id=share.service_instance_id AND skill.owner_id=share.owner_id
   AND skill.skill_id=share.skill_id AND skill.enabled=true)),
(owner_member.created_at=share.owner_project_member_joined_at AND owner_member.role IN ('owner','member') AND owner.status='approved'),
(share.target_member_id IS NOT NULL AND target_member.created_at=share.target_member_joined_at AND
 target_member.role IN ('owner','member') AND target.status='approved')
FROM personal_skill_shares share
JOIN personal_skill_versions version ON version.service_instance_id=share.service_instance_id
 AND version.owner_id=share.owner_id AND version.skill_id=share.skill_id AND version.version=share.skill_version
 AND version.manifest_sha256=share.manifest_sha256
LEFT JOIN project_members owner_member ON owner_member.project_id=share.project_id AND owner_member.user_id=share.owner_id
LEFT JOIN users owner ON owner.id=owner_member.user_id
LEFT JOIN project_members target_member ON target_member.project_id=share.project_id AND target_member.user_id=share.target_member_id
LEFT JOIN users target ON target.id=target_member.user_id`

func loadSkillImportShare(ctx context.Context, queryer skillShareQueryer, instanceID, ownerID, shareID string,
	forUpdate bool) (skillimport.Share, error) {
	query := skillImportShareSelect + ` WHERE share.service_instance_id=$1::uuid AND share.owner_id=$2 AND share.share_id=$3`
	if forUpdate {
		query += ` FOR UPDATE OF share`
	}
	return scanSkillImportShare(queryer.QueryRow(ctx, query, instanceID, ownerID, shareID))
}

func loadSkillImportShareByIdempotency(ctx context.Context, queryer skillShareQueryer, instanceID, ownerID, key string,
	forUpdate bool) (skillimport.Share, error) {
	query := skillImportShareSelect + ` WHERE share.service_instance_id=$1::uuid AND share.owner_id=$2 AND share.idempotency_key=$3`
	if forUpdate {
		query += ` FOR UPDATE OF share`
	}
	return scanSkillImportShare(queryer.QueryRow(ctx, query, instanceID, ownerID, key))
}

func scanSkillImportShare(row pgx.Row) (skillimport.Share, error) {
	var value skillimport.Share
	var id, skillID, state string
	var ownerJoined, memberJoined, revokedAt pgtype.Timestamptz
	err := row.Scan(&id, &value.OwnerID, &skillID, &value.SkillVersion, &value.Digest, &value.ProjectID, &value.MemberID,
		&ownerJoined, &memberJoined, &value.Name, &value.Description, &state, &value.Revision,
		&value.IdempotencyKey, &value.RequestDigest, &value.CreatedAt, &value.UpdatedAt, &revokedAt,
		&value.SkillEnabled, &value.OwnerStillCurrent, &value.TargetMemberStillCurrent)
	if err != nil {
		return skillimport.Share{}, err
	}
	value.ID, value.SkillID, value.State = skillimport.ShareID(id), skillimport.SkillID(skillID), skillimport.ShareState(state)
	if ownerJoined.Valid {
		joined := ownerJoined.Time.UTC()
		value.OwnerJoinedAt = &joined
	}
	if memberJoined.Valid {
		joined := memberJoined.Time.UTC()
		value.MemberJoinedAt = &joined
	}
	if revokedAt.Valid {
		revoked := revokedAt.Time.UTC()
		value.RevokedAt = &revoked
	}
	value.CreatedAt, value.UpdatedAt = value.CreatedAt.UTC(), value.UpdatedAt.UTC()
	return value, nil
}

var _ app.SkillShareStore = (*Store)(nil)
