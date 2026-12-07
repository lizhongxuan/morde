package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/skillimport"
	"morde/server/internal/domain/task"
)

type SkillShareStore interface {
	CreateSkillImportShare(context.Context, skillimport.Share, int64) (skillimport.Share, bool, error)
	ListSkillImportShares(context.Context, string, string) ([]skillimport.Share, error)
	RevokeSkillImportShare(context.Context, string, string, string, int64) (skillimport.Share, error)
	ListSharedSkillImportsForTask(context.Context, string, string, string, string) ([]skillimport.Share, error)
	GetSharedSkillImportContentForTask(context.Context, string, string, string, string, string) (skillimport.Share, skillimport.VersionContent, error)
}

type SkillShareCreateCommand struct {
	Version               int64
	ExpectedSkillRevision int64
	ProjectID             string
	MemberID              string
	IdempotencyKey        string
}

type SkillShareView struct {
	ShareID                  string
	SkillID                  string
	Version                  int64
	Digest                   string
	Name                     string
	Description              string
	ProjectID                string
	MemberID                 string
	TargetMemberStillCurrent bool
	OwnerStillCurrent        bool
	Available                bool
	State                    skillimport.ShareState
	Revision                 int64
	CreatedAt                time.Time
	UpdatedAt                time.Time
	RevokedAt                *time.Time
	Replay                   bool
}

type SharedSkillAccessView struct {
	ShareID     string
	OwnerID     string
	SkillID     string
	Version     int64
	Digest      string
	Name        string
	Description string
	ProjectID   string
	MemberID    string
}

func (s *SkillImportService) CreateShare(ctx context.Context, principal identity.Principal, skillID string,
	command SkillShareCreateCommand) (SkillShareView, error) {
	if err := validateSkillImportPrincipal(principal); err != nil {
		return SkillShareView{}, err
	}
	if ctx == nil || ctx.Err() != nil || skillimport.ValidateShareCreate(principal.UserID, skillID, command.Version,
		command.ExpectedSkillRevision, command.ProjectID, command.MemberID, command.IdempotencyKey) != nil {
		return SkillShareView{}, domain.InvalidArgument("personal_skill_share", "personal Skill share request is invalid")
	}
	store, err := s.skillShareStore()
	if err != nil {
		return SkillShareView{}, err
	}
	digest, err := skillShareRequestDigest(principal.UserID, skillID, command)
	if err != nil {
		return SkillShareView{}, fmt.Errorf("encode personal Skill share request: %w", err)
	}
	id, err := skillimport.NewShareID()
	if err != nil {
		return SkillShareView{}, fmt.Errorf("generate personal Skill share ID: %w", err)
	}
	now := s.now().UTC()
	value := skillimport.Share{
		ID: id, OwnerID: principal.UserID, SkillID: skillimport.SkillID(skillID), SkillVersion: command.Version,
		ProjectID: command.ProjectID, MemberID: command.MemberID, State: skillimport.ShareActive,
		Revision: 1, IdempotencyKey: command.IdempotencyKey, RequestDigest: digest,
		CreatedAt: now, UpdatedAt: now,
	}
	created, replay, err := store.CreateSkillImportShare(ctx, value, command.ExpectedSkillRevision)
	if err != nil {
		return SkillShareView{}, err
	}
	if skillimport.ValidateShare(created) != nil || created.OwnerID != principal.UserID || string(created.SkillID) != skillID ||
		created.SkillVersion != command.Version || created.ProjectID != command.ProjectID || created.MemberID != command.MemberID ||
		created.IdempotencyKey != command.IdempotencyKey || !bytes.Equal(created.RequestDigest, digest) {
		return SkillShareView{}, domain.NewError(domain.CodeInternal, "stored personal Skill share is invalid")
	}
	return skillShareView(created, replay), nil
}

func (s *SkillImportService) ListShares(ctx context.Context, principal identity.Principal, skillID string) ([]SkillShareView, error) {
	if err := validateSkillImportPrincipal(principal); err != nil {
		return nil, err
	}
	if ctx == nil || ctx.Err() != nil || !skillimport.ValidSkillID(skillID) {
		return nil, domain.InvalidArgument("personal_skill_share", "personal Skill share list request is invalid")
	}
	store, err := s.skillShareStore()
	if err != nil {
		return nil, err
	}
	values, err := store.ListSkillImportShares(ctx, principal.UserID, skillID)
	if err != nil {
		return nil, err
	}
	results := make([]SkillShareView, 0, len(values))
	for _, value := range values {
		if skillimport.ValidateShare(value) != nil || value.OwnerID != principal.UserID || string(value.SkillID) != skillID {
			return nil, domain.NewError(domain.CodeInternal, "stored personal Skill share metadata is invalid")
		}
		results = append(results, skillShareView(value, false))
	}
	return results, nil
}

func (s *SkillImportService) RevokeShare(ctx context.Context, principal identity.Principal, skillID, shareID string,
	expectedRevision int64) (SkillShareView, error) {
	if err := validateSkillImportPrincipal(principal); err != nil {
		return SkillShareView{}, err
	}
	if ctx == nil || ctx.Err() != nil || skillimport.ValidateShareRevoke(principal.UserID, skillID, shareID, expectedRevision) != nil {
		return SkillShareView{}, domain.InvalidArgument("personal_skill_share", "personal Skill share revocation is invalid")
	}
	store, err := s.skillShareStore()
	if err != nil {
		return SkillShareView{}, err
	}
	value, err := store.RevokeSkillImportShare(ctx, principal.UserID, skillID, shareID, expectedRevision)
	if err != nil {
		return SkillShareView{}, err
	}
	if skillimport.ValidateShare(value) != nil || value.OwnerID != principal.UserID || string(value.SkillID) != skillID ||
		string(value.ID) != shareID || value.State != skillimport.ShareRevoked {
		return SkillShareView{}, domain.NewError(domain.CodeInternal, "personal Skill share revocation result is invalid")
	}
	return skillShareView(value, false), nil
}

// ListSharedForTask returns only grants whose current project membership and
// fixed Skill version are still valid. The Store rechecks this scope in SQL.
func (s *SkillImportService) ListSharedForTask(ctx context.Context, current task.Task) ([]SharedSkillAccessView, error) {
	if err := validateSharedSkillTask(current); err != nil {
		return nil, err
	}
	if ctx == nil || ctx.Err() != nil {
		return nil, domain.InvalidArgument("personal_skill_share", "shared Skill list request is invalid")
	}
	store, err := s.skillShareStore()
	if err != nil {
		return nil, err
	}
	values, err := store.ListSharedSkillImportsForTask(ctx, current.ID, current.OwnerID, current.ProjectID, current.InitiatorID)
	if err != nil {
		return nil, err
	}
	results := make([]SharedSkillAccessView, 0, len(values))
	for _, value := range values {
		if skillimport.ValidateShare(value) != nil || value.State != skillimport.ShareActive || !value.SkillEnabled || !value.OwnerStillCurrent ||
			(value.MemberID != "" && (value.MemberID != current.InitiatorID || !value.TargetMemberStillCurrent)) {
			return nil, domain.NewError(domain.CodeInvalidState, "stored shared Skill access is invalid")
		}
		results = append(results, sharedSkillAccessView(value))
	}
	return results, nil
}

func (s *SkillImportService) ReadSharedForTask(ctx context.Context, current task.Task, shareID string) (SharedSkillAccessView,
	skillimport.Bundle, error) {
	if err := validateSharedSkillTask(current); err != nil {
		return SharedSkillAccessView{}, skillimport.Bundle{}, err
	}
	if ctx == nil || ctx.Err() != nil || !skillimport.ValidShareID(shareID) {
		return SharedSkillAccessView{}, skillimport.Bundle{}, domain.InvalidArgument("personal_skill_share", "shared Skill request is invalid")
	}
	store, err := s.skillShareStore()
	if err != nil {
		return SharedSkillAccessView{}, skillimport.Bundle{}, err
	}
	share, content, err := store.GetSharedSkillImportContentForTask(ctx, current.ID, current.OwnerID,
		current.ProjectID, current.InitiatorID, shareID)
	if err != nil {
		return SharedSkillAccessView{}, skillimport.Bundle{}, err
	}
	if skillimport.ValidateShare(share) != nil || share.State != skillimport.ShareActive || !share.SkillEnabled ||
		string(share.ID) != shareID || (share.MemberID != "" && share.MemberID != current.InitiatorID) ||
		!share.OwnerStillCurrent || (share.MemberID != "" && !share.TargetMemberStillCurrent) ||
		skillimport.ValidateVersionContent(content) != nil || content.OwnerID != share.OwnerID ||
		content.SkillID != share.SkillID || content.Version != share.SkillVersion || content.Digest != share.Digest {
		return SharedSkillAccessView{}, skillimport.Bundle{}, domain.NewError(domain.CodeConflict, "shared Skill grant or version changed")
	}
	plain, err := s.sealer.OpenWithAAD(content.Ciphertext,
		skillImportVersionAAD(share.OwnerID, string(share.SkillID), share.SkillVersion, share.Digest))
	if err != nil {
		return SharedSkillAccessView{}, skillimport.Bundle{}, domain.NewError(domain.CodeInvalidState, "shared Skill version authentication failed")
	}
	defer clear(plain)
	bundle, err := skillimport.DecodeBundle(plain, share.Digest)
	if err != nil || bundle.Name != share.Name || bundle.Description != share.Description {
		clearSkillBundle(bundle)
		return SharedSkillAccessView{}, skillimport.Bundle{}, domain.NewError(domain.CodeInvalidState, "shared Skill version contents are invalid")
	}
	return sharedSkillAccessView(share), bundle, nil
}

func (s *SkillImportService) skillShareStore() (SkillShareStore, error) {
	store, ok := s.store.(SkillShareStore)
	if !ok {
		return nil, domain.NewError(domain.CodeInvalidState, "personal Skill sharing is unavailable")
	}
	return store, nil
}

func validateSharedSkillTask(current task.Task) error {
	contextValue := current.ConversationContext
	if !domain.ValidTaskID(current.ID) || !domain.ValidUserID(current.OwnerID) || !domain.ValidUserID(current.InitiatorID) ||
		!project.ValidID(current.ProjectID) || !domain.ValidConversationID(current.ConversationID) || contextValue == nil ||
		contextValue.Scope != "project" || contextValue.OwnerID != current.OwnerID ||
		contextValue.InitiatorID != current.InitiatorID || contextValue.ProjectID != current.ProjectID ||
		contextValue.ConversationID != current.ConversationID || current.InitiatorID == "" {
		return domain.NewError(domain.CodeForbidden, "shared Skill is unavailable outside the current project task")
	}
	return nil
}

func skillShareRequestDigest(ownerID, skillID string, command SkillShareCreateCommand) ([]byte, error) {
	encoded, err := json.Marshal(struct {
		OwnerID               string
		SkillID               string
		Version               int64
		ExpectedSkillRevision int64
		ProjectID             string
		MemberID              string
	}{ownerID, skillID, command.Version, command.ExpectedSkillRevision, command.ProjectID, command.MemberID})
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(encoded)
	return digest[:], nil
}

func skillShareView(value skillimport.Share, replay bool) SkillShareView {
	var revokedAt *time.Time
	if value.RevokedAt != nil {
		copy := value.RevokedAt.UTC()
		revokedAt = &copy
	}
	return SkillShareView{
		ShareID: string(value.ID), SkillID: string(value.SkillID), Version: value.SkillVersion, Digest: value.Digest,
		Name: value.Name, Description: value.Description, ProjectID: value.ProjectID, MemberID: value.MemberID,
		TargetMemberStillCurrent: value.TargetMemberStillCurrent, State: value.State, Revision: value.Revision,
		OwnerStillCurrent: value.OwnerStillCurrent,
		Available: value.State == skillimport.ShareActive && value.SkillEnabled && value.OwnerStillCurrent &&
			(value.MemberID == "" || value.TargetMemberStillCurrent),
		CreatedAt: value.CreatedAt, UpdatedAt: value.UpdatedAt, RevokedAt: revokedAt, Replay: replay,
	}
}

func sharedSkillAccessView(value skillimport.Share) SharedSkillAccessView {
	return SharedSkillAccessView{
		ShareID: string(value.ID), OwnerID: value.OwnerID, SkillID: string(value.SkillID),
		Version: value.SkillVersion, Digest: value.Digest, Name: value.Name,
		Description: value.Description, ProjectID: value.ProjectID, MemberID: value.MemberID,
	}
}
