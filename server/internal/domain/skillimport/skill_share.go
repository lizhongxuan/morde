package skillimport

import (
	"errors"
	"strings"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/project"
)

type ShareID string
type ShareState string

const (
	ShareActive  ShareState = "active"
	ShareRevoked ShareState = "revoked"
)

// Share grants one current project member, or all current project members, read
// access to one exact immutable Skill version. The project membership creation
// time fences a member-scoped grant against remove-and-reinvite resurrection.
type Share struct {
	ID                       ShareID
	OwnerID                  string
	SkillID                  SkillID
	SkillVersion             int64
	Digest                   string
	ProjectID                string
	OwnerJoinedAt            *time.Time
	MemberID                 string
	MemberJoinedAt           *time.Time
	Name                     string
	Description              string
	SkillEnabled             bool
	State                    ShareState
	Revision                 int64
	IdempotencyKey           string
	RequestDigest            []byte
	CreatedAt                time.Time
	UpdatedAt                time.Time
	RevokedAt                *time.Time
	OwnerStillCurrent        bool
	TargetMemberStillCurrent bool
}

func NewShareID() (ShareID, error) {
	value, err := domain.NewOperationID()
	if err != nil {
		return "", err
	}
	return ShareID("ss_" + value[1:]), nil
}

func ValidShareID(value string) bool {
	if len(value) != len("ss_")+7 || !strings.HasPrefix(value, "ss_") {
		return false
	}
	for _, char := range value[len("ss_"):] {
		if (char < 'a' || char > 'z') && (char < '0' || char > '9') {
			return false
		}
	}
	return true
}

func ValidShareState(value ShareState) bool { return value == ShareActive || value == ShareRevoked }

func ValidateShare(value Share) error {
	if !ValidShareID(string(value.ID)) || ValidateOwner(value.OwnerID) != nil || !ValidSkillID(string(value.SkillID)) ||
		value.SkillVersion < 1 || !ValidDigest(value.Digest) || !project.ValidID(value.ProjectID) ||
		value.OwnerJoinedAt == nil || value.OwnerJoinedAt.IsZero() ||
		(value.MemberID != "" && (!domain.ValidUserID(value.MemberID) || value.MemberID == value.OwnerID || value.MemberJoinedAt == nil)) ||
		(value.MemberID == "" && value.MemberJoinedAt != nil) || value.Name == "" || len(value.Name) > MaxSkillNameBytes ||
		len(value.Description) > MaxDescriptionBytes || !ValidShareState(value.State) || value.Revision < 1 ||
		!domain.ValidOperationID(value.IdempotencyKey) || len(value.RequestDigest) != 32 || value.CreatedAt.IsZero() ||
		value.UpdatedAt.IsZero() || value.UpdatedAt.Before(value.CreatedAt) ||
		(value.State == ShareActive && value.RevokedAt != nil) ||
		(value.State == ShareRevoked && (value.RevokedAt == nil || value.RevokedAt.Before(value.CreatedAt))) {
		return errors.New("personal Skill share is invalid")
	}
	if value.OwnerJoinedAt.After(value.CreatedAt.Add(time.Minute)) ||
		(value.MemberJoinedAt != nil && (value.MemberJoinedAt.IsZero() || value.MemberJoinedAt.After(value.CreatedAt.Add(time.Minute)))) {
		return errors.New("personal Skill share target membership is invalid")
	}
	if value.TargetMemberStillCurrent && value.MemberID == "" {
		return errors.New("project-wide Skill share cannot have member availability state")
	}
	return nil
}

func ValidateShareCreate(ownerID, skillID string, skillVersion, expectedSkillRevision int64,
	projectID, memberID, idempotencyKey string) error {
	if ValidateOwner(ownerID) != nil || !ValidSkillID(skillID) || skillVersion < 1 || expectedSkillRevision < 1 ||
		!project.ValidID(projectID) || (memberID != "" && (!domain.ValidUserID(memberID) || memberID == ownerID)) ||
		!domain.ValidOperationID(idempotencyKey) {
		return errors.New("personal Skill share request is invalid")
	}
	return nil
}

func ValidateShareRevoke(ownerID, skillID, shareID string, expectedRevision int64) error {
	if ValidateOwner(ownerID) != nil || !ValidSkillID(skillID) || !ValidShareID(shareID) || expectedRevision < 1 {
		return errors.New("personal Skill share revocation is invalid")
	}
	return nil
}
