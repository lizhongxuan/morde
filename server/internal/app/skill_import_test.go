package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
	"morde/server/internal/domain/skillimport"
)

func TestSkillImportPreviewConfirmActivationAndRead(t *testing.T) {
	ctx := context.Background()
	owner := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession}
	attachmentReader := newSkillImportAttachmentReader(owner.UserID)
	content := []byte("---\nname: Local notes\ndescription: Keep local notes\n---\n# Local notes\n")
	attachmentID := attachmentReader.add(t, "notes.skill.md", content)
	store := newFakeSkillImportStore()
	service := newSkillImportServiceForTest(t, store, attachmentReader)

	command := SkillImportPreviewCommand{IdempotencyKey: "o1234567", Files: []SkillImportFileSelection{{
		Path: "./SKILL.md", AttachmentID: attachmentID,
	}}}
	preview, err := service.Preview(ctx, owner, command)
	if err != nil {
		t.Fatalf("Preview() error = %v", err)
	}
	if preview.State != skillimport.PreviewPending || preview.FileCount != 1 || preview.TotalBytes != int64(len(content)) ||
		!skillimport.ValidDigest(preview.ManifestSHA256) || preview.Files[0].Path != "SKILL.md" ||
		!preview.ExpiresAt.Equal(service.now().Add(skillimport.PreviewTTL)) || preview.Replay {
		t.Fatalf("Preview() = %+v", preview)
	}
	storedPreview := store.previews[preview.PreviewID]
	if bytes.Contains(storedPreview.Ciphertext, content) {
		t.Fatal("preview stored plaintext package content")
	}

	replayedPreview, err := service.Preview(ctx, owner, command)
	if err != nil || !replayedPreview.Replay || replayedPreview.PreviewID != preview.PreviewID {
		t.Fatalf("Preview() replay = %+v, %v", replayedPreview, err)
	}
	if attachmentReader.opens != 2 {
		t.Fatalf("attachment reads = %d, want a fresh owner-checked read for each preview request", attachmentReader.opens)
	}

	otherOwner := identity.Principal{UserID: "u7654321", Role: identity.RoleUser, Kind: identity.KindSession}
	if _, err := service.Confirm(ctx, otherOwner, SkillImportConfirmCommand{
		PreviewID: preview.PreviewID, ManifestSHA256: preview.ManifestSHA256, IdempotencyKey: "o2345678",
	}); err == nil {
		t.Fatal("Confirm() allowed a different owner to confirm preview")
	}

	confirmed, err := service.Confirm(ctx, owner, SkillImportConfirmCommand{
		PreviewID: preview.PreviewID, ManifestSHA256: preview.ManifestSHA256, IdempotencyKey: "o2345678",
	})
	if err != nil {
		t.Fatalf("Confirm() error = %v", err)
	}
	if confirmed.Enabled || confirmed.Version != 1 || confirmed.Revision != 1 || confirmed.Name != "Local notes" || confirmed.Replay {
		t.Fatalf("Confirm() result = %+v", confirmed)
	}
	storedVersion := store.versions[confirmed.SkillID][1]
	if bytes.Contains(storedVersion.Ciphertext, content) {
		t.Fatal("version stored plaintext package content")
	}
	if active, err := service.ListActive(ctx, owner); err != nil || len(active) != 0 {
		t.Fatalf("ListActive() before enabling = %+v, %v", active, err)
	}
	allSkills, err := service.List(ctx, owner)
	if err != nil || len(allSkills) != 1 || allSkills[0].Enabled || allSkills[0].SkillID != confirmed.SkillID {
		t.Fatalf("List() before enabling = %+v, %v", allSkills, err)
	}
	if _, err := service.ReadActive(ctx, owner, confirmed.SkillID, 1, confirmed.Digest); err == nil {
		t.Fatal("ReadActive() returned a disabled Skill")
	}

	confirmedReplay, err := service.Confirm(ctx, owner, SkillImportConfirmCommand{
		PreviewID: preview.PreviewID, ManifestSHA256: preview.ManifestSHA256, IdempotencyKey: "o2345678",
	})
	if err != nil || !confirmedReplay.Replay || confirmedReplay.SkillID != confirmed.SkillID {
		t.Fatalf("Confirm() replay after activation = %+v, %v", confirmedReplay, err)
	}

	enabled, err := service.SetEnabled(ctx, owner, confirmed.SkillID, confirmed.Revision, true)
	if err != nil || !enabled.Enabled || enabled.Revision != 2 {
		t.Fatalf("SetEnabled(true) = %+v, %v", enabled, err)
	}
	active, err := service.ListActive(ctx, owner)
	if err != nil || len(active) != 1 || active[0].SkillID != confirmed.SkillID || !active[0].Enabled {
		t.Fatalf("ListActive() = %+v, %v", active, err)
	}
	bundle, err := service.ReadActive(ctx, owner, confirmed.SkillID, 1, confirmed.Digest)
	if err != nil || bundle.Name != "Local notes" || len(bundle.Files) != 1 || string(bundle.Files[0].Content) != string(content) {
		t.Fatalf("ReadActive() = %+v, %v", bundle, err)
	}
	if _, err := service.ReadActive(ctx, owner, confirmed.SkillID, 1, strings.Repeat("0", 64)); err == nil {
		t.Fatal("ReadActive() accepted an unexpected content digest")
	}

	if _, err := service.SetEnabled(ctx, owner, confirmed.SkillID, confirmed.Revision, false); err == nil {
		t.Fatal("SetEnabled() accepted a stale revision")
	}
	if _, err := service.SetEnabled(ctx, owner, confirmed.SkillID, enabled.Revision, false); err != nil {
		t.Fatalf("SetEnabled(false) error = %v", err)
	}
	if _, err := service.ReadActive(ctx, owner, confirmed.SkillID, 1, confirmed.Digest); err == nil {
		t.Fatal("ReadActive() returned a disabled Skill after deactivation")
	}

	store.versions[confirmed.SkillID][1] = skillimport.VersionContent{
		OwnerID: owner.UserID, SkillID: skillimport.SkillID(confirmed.SkillID), Version: 1,
		Digest: confirmed.Digest, Ciphertext: bytes.Repeat([]byte("x"), 40), Name: confirmed.Name,
		Description: confirmed.Description, CreatedAt: service.now(),
	}
	if _, err := service.ReadActive(ctx, owner, confirmed.SkillID, 1, confirmed.Digest); err == nil {
		t.Fatal("ReadActive() accepted tampered ciphertext")
	}
}

func TestSkillImportPreviewRejectsInvalidSelectionAndAttachmentMetadata(t *testing.T) {
	ctx := context.Background()
	owner := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession}
	reader := newSkillImportAttachmentReader(owner.UserID)
	good := []byte("# Skill\n")
	goodID := reader.add(t, "good.md", good)
	store := newFakeSkillImportStore()
	service := newSkillImportServiceForTest(t, store, reader)

	tests := []struct {
		name    string
		command SkillImportPreviewCommand
	}{
		{name: "absolute path", command: SkillImportPreviewCommand{IdempotencyKey: "o1234567", Files: []SkillImportFileSelection{{Path: "/SKILL.md", AttachmentID: goodID}}}},
		{name: "duplicate normalized path", command: SkillImportPreviewCommand{IdempotencyKey: "o1234567", Files: []SkillImportFileSelection{{Path: "SKILL.md", AttachmentID: goodID}, {Path: "./SKILL.md", AttachmentID: goodID}}}},
		{name: "invalid attachment id", command: SkillImportPreviewCommand{IdempotencyKey: "o1234567", Files: []SkillImportFileSelection{{Path: "SKILL.md", AttachmentID: "pa_short"}}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := service.Preview(ctx, owner, test.command); err == nil {
				t.Fatal("Preview() accepted invalid file selection")
			}
		})
	}

	badDigestID := "pa_0123456789abcdef0123456789abcdef"
	reader.values[badDigestID] = skillImportAttachmentFixture{
		content: []byte("# tampered\n"), metadata: personal.AttachmentMetadata{
			AttachmentID: badDigestID, ObjectType: personal.ObjectTypeLibraryItem, ObjectID: "library-entry-2",
			MediaType: "text/markdown", SizeBytes: int64(len(good)), SHA256: skillImportDigestHex(good),
		},
	}
	if _, err := service.Preview(ctx, owner, SkillImportPreviewCommand{
		IdempotencyKey: "o2345678", Files: []SkillImportFileSelection{{Path: "SKILL.md", AttachmentID: badDigestID}},
	}); err == nil {
		t.Fatal("Preview() accepted content that does not match attachment metadata")
	}
	if len(store.previews) != 0 {
		t.Fatalf("invalid previews persisted: %d", len(store.previews))
	}
}

func TestSkillImportConfirmationIsOneTimeAndExpires(t *testing.T) {
	ctx := context.Background()
	owner := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession}
	reader := newSkillImportAttachmentReader(owner.UserID)
	attachmentID := reader.add(t, "skill.md", []byte("# Skill\n"))
	store := newFakeSkillImportStore()
	service := newSkillImportServiceForTest(t, store, reader)
	preview, err := service.Preview(ctx, owner, SkillImportPreviewCommand{
		IdempotencyKey: "o1234567", Files: []SkillImportFileSelection{{Path: "SKILL.md", AttachmentID: attachmentID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	first, err := service.Confirm(ctx, owner, SkillImportConfirmCommand{
		PreviewID: preview.PreviewID, ManifestSHA256: preview.ManifestSHA256, IdempotencyKey: "o2345678",
	})
	if err != nil || first.Replay {
		t.Fatalf("first confirmation = %+v, %v", first, err)
	}
	if _, err := service.Confirm(ctx, owner, SkillImportConfirmCommand{
		PreviewID: preview.PreviewID, ManifestSHA256: preview.ManifestSHA256, IdempotencyKey: "o3456789",
	}); err == nil {
		t.Fatal("Confirm() accepted a second confirmation key")
	}

	expiring, err := service.Preview(ctx, owner, SkillImportPreviewCommand{
		IdempotencyKey: "o4567890", Files: []SkillImportFileSelection{{Path: "SKILL.md", AttachmentID: attachmentID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	service.now = func() time.Time { return expiring.ExpiresAt.Add(time.Nanosecond) }
	store.now = service.now
	if _, err := service.Confirm(ctx, owner, SkillImportConfirmCommand{
		PreviewID: expiring.PreviewID, ManifestSHA256: expiring.ManifestSHA256, IdempotencyKey: "o5678901",
	}); err == nil {
		t.Fatal("Confirm() accepted an expired preview")
	}
	if value := store.previews[expiring.PreviewID]; value.State != skillimport.PreviewExpired || len(value.Ciphertext) != 0 {
		t.Fatalf("expired preview retained content: %+v", value)
	}
}

type skillImportAttachmentFixture struct {
	content  []byte
	metadata personal.AttachmentMetadata
}

type skillImportAttachmentReader struct {
	ownerID string
	values  map[string]skillImportAttachmentFixture
	opens   int
}

func newSkillImportAttachmentReader(ownerID string) *skillImportAttachmentReader {
	return &skillImportAttachmentReader{ownerID: ownerID, values: make(map[string]skillImportAttachmentFixture)}
}

func (reader *skillImportAttachmentReader) add(t *testing.T, objectID string, content []byte) string {
	t.Helper()
	attachmentID := "pa_0123456789abcdef0123456789abcdef"
	metadata := personal.AttachmentMetadata{
		AttachmentID: attachmentID, ObjectType: personal.ObjectTypeLibraryItem, ObjectID: objectID,
		MediaType: "text/markdown", SizeBytes: int64(len(content)), SHA256: skillImportDigestHex(content),
	}
	reader.values[attachmentID] = skillImportAttachmentFixture{content: append([]byte(nil), content...), metadata: metadata}
	return attachmentID
}

func (reader *skillImportAttachmentReader) OpenPersonalAttachment(_ context.Context, principal identity.Principal,
	attachmentID string) (io.ReadCloser, personal.AttachmentMetadata, error) {
	reader.opens++
	if principal.UserID != reader.ownerID {
		return nil, personal.AttachmentMetadata{}, domain.NewError(domain.CodeForbidden, "attachment owner mismatch")
	}
	value, ok := reader.values[attachmentID]
	if !ok {
		return nil, personal.AttachmentMetadata{}, domain.NewError(domain.CodeNotFound, "attachment not found")
	}
	return io.NopCloser(bytes.NewReader(value.content)), value.metadata, nil
}

type fakeSkillImportStore struct {
	previews  map[string]skillimport.Preview
	previewID map[string]string
	skills    map[string]skillimport.Skill
	versions  map[string]map[int64]skillimport.VersionContent
	now       func() time.Time
}

func newFakeSkillImportStore() *fakeSkillImportStore {
	return &fakeSkillImportStore{
		previews: make(map[string]skillimport.Preview), previewID: make(map[string]string),
		skills: make(map[string]skillimport.Skill), versions: make(map[string]map[int64]skillimport.VersionContent), now: time.Now,
	}
}

func (store *fakeSkillImportStore) CreateSkillImportPreview(_ context.Context, value skillimport.Preview) (skillimport.Preview, bool, error) {
	key := value.OwnerID + ":" + value.IdempotencyKey
	if id := store.previewID[key]; id != "" {
		prior := store.previews[id]
		if prior.ManifestSHA256 != value.ManifestSHA256 || !sameSkillFileInfo(prior.Files, value.Files) {
			return skillimport.Preview{}, false, domain.NewError(domain.CodeConflict, "preview idempotency conflict")
		}
		return cloneSkillImportPreview(prior), true, nil
	}
	store.previews[string(value.ID)] = cloneSkillImportPreview(value)
	store.previewID[key] = string(value.ID)
	return cloneSkillImportPreview(value), false, nil
}

func (store *fakeSkillImportStore) GetSkillImportPreview(_ context.Context, ownerID, previewID string) (skillimport.Preview, error) {
	value, ok := store.previews[previewID]
	if !ok || value.OwnerID != ownerID {
		return skillimport.Preview{}, domain.NewError(domain.CodeNotFound, "preview not found")
	}
	if value.State == skillimport.PreviewPending && !value.ExpiresAt.After(store.now()) {
		value.State, value.Ciphertext = skillimport.PreviewExpired, nil
		store.previews[previewID] = value
	}
	return cloneSkillImportPreview(value), nil
}

func (store *fakeSkillImportStore) CommitSkillImport(_ context.Context, value skillimport.Confirmation) (skillimport.Skill, bool, error) {
	preview, ok := store.previews[value.PreviewID]
	if !ok || preview.OwnerID != value.OwnerID {
		return skillimport.Skill{}, false, domain.NewError(domain.CodeNotFound, "preview not found")
	}
	if preview.ManifestSHA256 != value.ManifestSHA256 {
		return skillimport.Skill{}, false, domain.NewError(domain.CodeConflict, "preview digest changed")
	}
	if preview.State == skillimport.PreviewConfirmed {
		if preview.ConfirmKey != value.IdempotencyKey {
			return skillimport.Skill{}, false, domain.NewError(domain.CodeConflict, "preview was already confirmed")
		}
		return store.skills[string(preview.SkillID)], true, nil
	}
	if preview.State != skillimport.PreviewPending || !preview.ExpiresAt.After(store.now()) {
		preview.State, preview.Ciphertext = skillimport.PreviewExpired, nil
		store.previews[value.PreviewID] = preview
		return skillimport.Skill{}, false, domain.NewError(domain.CodeTransferExpired, "preview expired")
	}
	if skillimport.ValidateConfirmation(value) != nil {
		return skillimport.Skill{}, false, domain.InvalidArgument("confirmation", "confirmation invalid")
	}
	skill := value.Skill
	store.skills[string(skill.ID)] = skill
	if store.versions[string(skill.ID)] == nil {
		store.versions[string(skill.ID)] = make(map[int64]skillimport.VersionContent)
	}
	store.versions[string(skill.ID)][1] = cloneSkillImportVersion(value.Version)
	preview.State, preview.Ciphertext, preview.ConfirmKey = skillimport.PreviewConfirmed, nil, value.IdempotencyKey
	preview.SkillID, preview.SkillVersion = skill.ID, 1
	store.previews[value.PreviewID] = preview
	return skill, false, nil
}

func (store *fakeSkillImportStore) ListActiveSkillImports(_ context.Context, ownerID string) ([]skillimport.Skill, error) {
	values := make([]skillimport.Skill, 0)
	for _, value := range store.skills {
		if value.OwnerID == ownerID && value.Enabled {
			values = append(values, value)
		}
	}
	return values, nil
}

func (store *fakeSkillImportStore) ListSkillImports(_ context.Context, ownerID string) ([]skillimport.Skill, error) {
	values := make([]skillimport.Skill, 0)
	for _, value := range store.skills {
		if value.OwnerID == ownerID {
			values = append(values, value)
		}
	}
	return values, nil
}

func (store *fakeSkillImportStore) GetActiveSkillImportContent(_ context.Context, ownerID, skillID string, version int64) (skillimport.VersionContent, error) {
	value, ok := store.skills[skillID]
	if !ok || value.OwnerID != ownerID || !value.Enabled || value.Version != version {
		return skillimport.VersionContent{}, domain.NewError(domain.CodeNotFound, "active skill not found")
	}
	return cloneSkillImportVersion(store.versions[skillID][version]), nil
}

func (store *fakeSkillImportStore) SetSkillImportEnabled(_ context.Context, ownerID, skillID string,
	expectedRevision int64, enabled bool) (skillimport.Skill, error) {
	value, ok := store.skills[skillID]
	if !ok || value.OwnerID != ownerID {
		return skillimport.Skill{}, domain.NewError(domain.CodeNotFound, "skill not found")
	}
	if value.Revision != expectedRevision {
		return skillimport.Skill{}, domain.NewError(domain.CodeConflict, "revision changed")
	}
	if value.Enabled != enabled {
		value.Enabled = enabled
		value.Revision++
		value.UpdatedAt = store.now()
		store.skills[skillID] = value
	}
	return value, nil
}

func newSkillImportServiceForTest(t *testing.T, store *fakeSkillImportStore, attachments SkillImportAttachmentReader) *SkillImportService {
	t.Helper()
	sealer, err := NewSealer(bytes.Repeat([]byte("s"), 32))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewSkillImportService(store, attachments, sealer)
	if err != nil {
		t.Fatal(err)
	}
	service.now = func() time.Time { return time.Date(2026, 12, 8, 1, 2, 3, 0, time.UTC) }
	store.now = service.now
	return service
}

func cloneSkillImportPreview(value skillimport.Preview) skillimport.Preview {
	value.Files = append([]skillimport.FileInfo(nil), value.Files...)
	value.Ciphertext = append([]byte(nil), value.Ciphertext...)
	return value
}

func cloneSkillImportVersion(value skillimport.VersionContent) skillimport.VersionContent {
	value.Ciphertext = append([]byte(nil), value.Ciphertext...)
	return value
}

func skillImportDigestHex(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

var _ SkillImportStore = (*fakeSkillImportStore)(nil)
var _ SkillImportAttachmentReader = (*skillImportAttachmentReader)(nil)
