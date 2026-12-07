package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/skillimport"
	"morde/server/internal/domain/task"
)

func TestSkillShareManagementIsOwnerScopedAndVersionBound(t *testing.T) {
	owner := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession}
	base := newFakeSkillImportStore()
	skillID := "si_1234567"
	now := time.Now().UTC()
	base.skills[skillID] = skillimport.Skill{ID: skillimport.SkillID(skillID), OwnerID: owner.UserID,
		Version: 1, Digest: strings.Repeat("a", 64), Name: "Release checks", Enabled: true, Revision: 3,
		CreatedAt: now, UpdatedAt: now}
	store := &fakeSkillShareStore{fakeSkillImportStore: base, shares: make(map[string]skillimport.Share), now: now,
		memberJoinedAt: now.Add(-time.Hour), ownerJoinedAt: now.Add(-2 * time.Hour)}
	service := newSkillShareServiceForTest(t, store, newSkillImportAttachmentReader(owner.UserID))
	command := SkillShareCreateCommand{Version: 1, ExpectedSkillRevision: 3, ProjectID: "j1234567", MemberID: "u7654321", IdempotencyKey: "o1234567"}
	created, err := service.CreateShare(context.Background(), owner, skillID, command)
	if err != nil {
		t.Fatalf("create Skill share: %v", err)
	}
	if created.State != skillimport.ShareActive || created.Revision != 1 || created.MemberID != command.MemberID ||
		created.Version != 1 || created.Digest != base.skills[skillID].Digest || !created.OwnerStillCurrent ||
		!created.TargetMemberStillCurrent || !created.Available {
		t.Fatalf("created Skill share = %+v", created)
	}
	replayed, err := service.CreateShare(context.Background(), owner, skillID, command)
	if err != nil || replayed.ShareID != created.ShareID || !replayed.Replay {
		t.Fatalf("idempotent Skill share create = %+v, %v", replayed, err)
	}
	listed, err := service.ListShares(context.Background(), owner, skillID)
	if err != nil || len(listed) != 1 || listed[0].ShareID != created.ShareID {
		t.Fatalf("list Skill shares = %+v, %v", listed, err)
	}
	other := owner
	other.UserID = "u7654321"
	otherShares, err := service.ListShares(context.Background(), other, skillID)
	if err != nil || len(otherShares) != 0 {
		t.Fatalf("another member saw owner's personal shares: %+v, %v", otherShares, err)
	}
	revoked, err := service.RevokeShare(context.Background(), owner, skillID, created.ShareID, created.Revision)
	if err != nil || revoked.State != skillimport.ShareRevoked || revoked.Revision != 2 {
		t.Fatalf("revoke Skill share = %+v, %v", revoked, err)
	}
}

func TestSharedSkillReadUsesCurrentProjectMemberAndAuthenticatedFixedVersion(t *testing.T) {
	ownerID, projectOwnerID, memberID := "u1111111", "u1234567", "u7654321"
	base := newFakeSkillImportStore()
	now := time.Now().UTC()
	shareStore := &fakeSkillShareStore{fakeSkillImportStore: base, shares: make(map[string]skillimport.Share),
		sharedContent: make(map[string]skillimport.VersionContent), memberJoinedAt: now.Add(-time.Hour),
		ownerJoinedAt: now.Add(-2 * time.Hour), now: now}
	service := newSkillShareServiceForTest(t, shareStore, newSkillImportAttachmentReader(ownerID))
	const skillID = "si_1234567"
	contentText := []byte("---\nname: Release checks\ndescription: Check a release\n---\nCheck the exact deployed revision.")
	bundle, _, digest, _, err := skillimport.NormalizeBundle([]skillimport.FileInput{{Path: "SKILL.md", Content: contentText}})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(bundle.Files)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := service.sealer.SealWithAAD(encoded, skillImportVersionAAD(ownerID, skillID, 2, digest))
	clear(encoded)
	if err != nil {
		t.Fatal(err)
	}
	joined := shareStore.memberJoinedAt
	ownerJoined := shareStore.ownerJoinedAt
	share := skillimport.Share{ID: "ss_1234567", OwnerID: ownerID, SkillID: skillID, SkillVersion: 2, Digest: digest,
		ProjectID: "j1234567", OwnerJoinedAt: &ownerJoined, MemberID: memberID, MemberJoinedAt: &joined, Name: bundle.Name, Description: bundle.Description,
		SkillEnabled: true, State: skillimport.ShareActive, Revision: 1, IdempotencyKey: "o1234567", RequestDigest: make([]byte, 32),
		CreatedAt: now, UpdatedAt: now, OwnerStillCurrent: true, TargetMemberStillCurrent: true}
	base.skills[skillID] = skillimport.Skill{ID: skillimport.SkillID(skillID), OwnerID: ownerID, Version: 2, Digest: digest,
		Name: bundle.Name, Description: bundle.Description, Enabled: true, Revision: 4, CreatedAt: now, UpdatedAt: now}
	base.versions[skillID] = map[int64]skillimport.VersionContent{2: {
		OwnerID: ownerID, SkillID: skillimport.SkillID(skillID), Version: 2, Digest: digest,
		Ciphertext: ciphertext, Name: bundle.Name, Description: bundle.Description, CreatedAt: now,
	}}
	shareStore.shares[string(share.ID)] = share
	shareStore.sharedContent[string(share.ID)] = base.versions[skillID][2]
	current := task.Task{ID: "q1234567", OwnerID: projectOwnerID, ProjectID: "j1234567", InitiatorID: memberID,
		ConversationID: "c1234567", ConversationContext: &task.ConversationContext{OwnerID: projectOwnerID,
			InitiatorID: memberID, ProjectID: "j1234567", ConversationID: "c1234567", Scope: "project"}}
	listed, err := service.ListSharedForTask(context.Background(), current)
	if err != nil || len(listed) != 1 || listed[0].ShareID != string(share.ID) || listed[0].OwnerID != ownerID {
		t.Fatalf("list shared Skill access = %+v, %v", listed, err)
	}
	access, got, err := service.ReadSharedForTask(context.Background(), current, string(share.ID))
	if err != nil || access.Digest != digest || len(got.Files) != 1 || string(got.Files[0].Content) != string(contentText) {
		t.Fatalf("read shared fixed Skill version = %+v, %+v, %v", access, got, err)
	}
	clearSkillBundle(got)
	wrongMember := current
	wrongMember.InitiatorID = "u2468135"
	wrongMember.ConversationContext = &task.ConversationContext{OwnerID: projectOwnerID, InitiatorID: wrongMember.InitiatorID,
		ProjectID: current.ProjectID, ConversationID: current.ConversationID, Scope: "project"}
	if _, _, err := service.ReadSharedForTask(context.Background(), wrongMember, string(share.ID)); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("non-target project member read shared Skill: %v", err)
	}
}

func newSkillShareServiceForTest(t *testing.T, store *fakeSkillShareStore, attachments SkillImportAttachmentReader) *SkillImportService {
	t.Helper()
	service := newSkillImportServiceForTest(t, store.fakeSkillImportStore, attachments)
	service.store = store
	return service
}

type fakeSkillShareStore struct {
	*fakeSkillImportStore
	shares         map[string]skillimport.Share
	sharedContent  map[string]skillimport.VersionContent
	now            time.Time
	ownerJoinedAt  time.Time
	memberJoinedAt time.Time
}

func (store *fakeSkillShareStore) CreateSkillImportShare(_ context.Context, value skillimport.Share,
	expectedRevision int64) (skillimport.Share, bool, error) {
	for _, existing := range store.shares {
		if existing.OwnerID == value.OwnerID && existing.IdempotencyKey == value.IdempotencyKey {
			if string(existing.SkillID) != string(value.SkillID) || existing.ProjectID != value.ProjectID || existing.MemberID != value.MemberID ||
				existing.SkillVersion != value.SkillVersion || len(existing.RequestDigest) != len(value.RequestDigest) {
				return skillimport.Share{}, false, domain.NewError(domain.CodeIdempotencyConflict, "share key conflict")
			}
			return cloneShare(existing), true, nil
		}
	}
	skill, ok := store.skills[string(value.SkillID)]
	if !ok || skill.OwnerID != value.OwnerID {
		return skillimport.Share{}, false, domain.NewError(domain.CodeNotFound, "skill not found")
	}
	if !skill.Enabled || skill.Version != value.SkillVersion || skill.Revision != expectedRevision {
		return skillimport.Share{}, false, domain.NewError(domain.CodeConflict, "skill changed")
	}
	value.Digest, value.Name, value.Description, value.SkillEnabled = skill.Digest, skill.Name, skill.Description, skill.Enabled
	ownerJoined := store.ownerJoinedAt
	value.OwnerJoinedAt = &ownerJoined
	value.OwnerStillCurrent = true
	if value.MemberID != "" {
		joined := store.memberJoinedAt
		value.MemberJoinedAt = &joined
		value.TargetMemberStillCurrent = true
	}
	value.CreatedAt, value.UpdatedAt = store.now, store.now
	store.shares[string(value.ID)] = cloneShare(value)
	return cloneShare(value), false, nil
}

func (store *fakeSkillShareStore) ListSkillImportShares(_ context.Context, ownerID, skillID string) ([]skillimport.Share, error) {
	values := make([]skillimport.Share, 0)
	for _, value := range store.shares {
		if value.OwnerID == ownerID && string(value.SkillID) == skillID {
			value.SkillEnabled = store.skills[string(value.SkillID)].Enabled
			values = append(values, cloneShare(value))
		}
	}
	return values, nil
}

func (store *fakeSkillShareStore) RevokeSkillImportShare(_ context.Context, ownerID, skillID, shareID string,
	expectedRevision int64) (skillimport.Share, error) {
	value, ok := store.shares[shareID]
	if !ok || value.OwnerID != ownerID || string(value.SkillID) != skillID {
		return skillimport.Share{}, domain.NewError(domain.CodeNotFound, "skill share not found")
	}
	if value.State == skillimport.ShareRevoked {
		return cloneShare(value), nil
	}
	if value.Revision != expectedRevision {
		return skillimport.Share{}, domain.NewError(domain.CodeConflict, "skill share revision changed")
	}
	value.State, value.Revision, value.UpdatedAt = skillimport.ShareRevoked, value.Revision+1, store.now
	revokedAt := store.now
	value.RevokedAt = &revokedAt
	store.shares[shareID] = cloneShare(value)
	return cloneShare(value), nil
}

func (store *fakeSkillShareStore) ListSharedSkillImportsForTask(_ context.Context, taskID, ownerID, projectID, memberID string) ([]skillimport.Share, error) {
	values := make([]skillimport.Share, 0)
	for _, value := range store.shares {
		if value.State == skillimport.ShareActive && store.skills[string(value.SkillID)].Enabled && value.ProjectID == projectID &&
			(value.MemberID == "" || value.MemberID == memberID) &&
			(value.MemberID == "" || value.MemberJoinedAt != nil && value.MemberJoinedAt.Equal(store.memberJoinedAt)) {
			value.SkillEnabled = true
			value.OwnerStillCurrent = true
			value.TargetMemberStillCurrent = value.MemberID != ""
			values = append(values, cloneShare(value))
		}
	}
	return values, nil
}

func (store *fakeSkillShareStore) GetSharedSkillImportContentForTask(_ context.Context, taskID, ownerID, projectID, memberID, shareID string) (skillimport.Share, skillimport.VersionContent, error) {
	value, ok := store.shares[shareID]
	if !ok || value.State != skillimport.ShareActive || value.ProjectID != projectID ||
		!store.skills[string(value.SkillID)].Enabled ||
		(value.MemberID != "" && value.MemberID != memberID) ||
		(value.MemberID != "" && (value.MemberJoinedAt == nil || !value.MemberJoinedAt.Equal(store.memberJoinedAt))) {
		return skillimport.Share{}, skillimport.VersionContent{}, domain.NewError(domain.CodeNotFound, "shared skill not found")
	}
	value.SkillEnabled = true
	return cloneShare(value), cloneSkillImportVersion(store.sharedContent[shareID]), nil
}

func cloneShare(value skillimport.Share) skillimport.Share {
	value.RequestDigest = append([]byte(nil), value.RequestDigest...)
	if value.MemberJoinedAt != nil {
		joined := *value.MemberJoinedAt
		value.MemberJoinedAt = &joined
	}
	if value.OwnerJoinedAt != nil {
		joined := *value.OwnerJoinedAt
		value.OwnerJoinedAt = &joined
	}
	if value.RevokedAt != nil {
		revoked := *value.RevokedAt
		value.RevokedAt = &revoked
	}
	return value
}
