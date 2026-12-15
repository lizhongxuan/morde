package postgres

import (
	"bytes"
	"context"
	"testing"
	"time"

	"morde/server/internal/domain/skillimport"
)

func TestPostgresSkillImportPreviewConfirmationActivationAndExactRead(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createTestUser(t, store, 4, 10_000, 20_000)
	otherOwner := createTestUser(t, store, 4, 10_000, 20_000)

	preview := newSkillImportPreviewForStoreTest(t, owner.ID, "o1234567", []byte("# PostgreSQL skill\n"), time.Now().UTC())
	created, replay, err := store.CreateSkillImportPreview(ctx, preview)
	if err != nil || replay || created.ID != preview.ID || created.ManifestSHA256 != preview.ManifestSHA256 {
		t.Fatalf("CreateSkillImportPreview() = %+v, replay=%t, err=%v", created, replay, err)
	}
	if _, err := store.GetSkillImportPreview(ctx, otherOwner.ID, string(preview.ID)); err == nil {
		t.Fatal("GetSkillImportPreview() exposed another owner's preview")
	}

	changed := newSkillImportPreviewForStoreTest(t, owner.ID, "o1234567", []byte("# Different package\n"), time.Now().UTC())
	if _, _, err := store.CreateSkillImportPreview(ctx, changed); err == nil {
		t.Fatal("CreateSkillImportPreview() replayed an idempotency key with different package contents")
	}

	confirmKey := "o2345678"
	skillID, err := skillimport.NewSkillID()
	if err != nil {
		t.Fatal(err)
	}
	createdAt := time.Now().UTC()
	skill := skillimport.Skill{ID: skillID, OwnerID: owner.ID, Version: 1, Digest: preview.ManifestSHA256,
		Name: "PostgreSQL skill", Enabled: false, Revision: 1, CreatedAt: createdAt, UpdatedAt: createdAt}
	version := skillimport.VersionContent{OwnerID: owner.ID, SkillID: skillID, Version: 1, Digest: preview.ManifestSHA256,
		Ciphertext: bytes.Repeat([]byte("v"), 48), Name: skill.Name, Description: skill.Description, CreatedAt: createdAt}
	confirmation := skillimport.Confirmation{OwnerID: owner.ID, PreviewID: string(preview.ID),
		ManifestSHA256: preview.ManifestSHA256, IdempotencyKey: confirmKey, Skill: skill, Version: version}
	imported, replay, err := store.CommitSkillImport(ctx, confirmation)
	if err != nil || replay || imported.ID != skillID || imported.Enabled || imported.Version != 1 {
		t.Fatalf("CommitSkillImport() = %+v, replay=%t, err=%v", imported, replay, err)
	}
	confirmed, err := store.GetSkillImportPreview(ctx, owner.ID, string(preview.ID))
	if err != nil || confirmed.State != skillimport.PreviewConfirmed || len(confirmed.Ciphertext) != 0 ||
		confirmed.ConfirmKey != confirmKey || confirmed.SkillID != skillID || confirmed.SkillVersion != 1 {
		t.Fatalf("confirmed preview = %+v, err=%v", confirmed, err)
	}
	var storedCiphertext []byte
	if err := pool.QueryRow(ctx, `SELECT package_ciphertext FROM personal_skill_versions
WHERE owner_id=$1 AND skill_id=$2 AND version=1`, owner.ID, string(skillID)).Scan(&storedCiphertext); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(storedCiphertext, version.Ciphertext) {
		t.Fatal("immutable version ciphertext changed during confirmation")
	}

	allSkills, err := store.ListSkillImports(ctx, owner.ID)
	if err != nil || len(allSkills) != 1 || allSkills[0].Enabled || allSkills[0].ID != skillID {
		t.Fatalf("ListSkillImports() before activation = %+v, %v", allSkills, err)
	}
	if values, err := store.ListActiveSkillImports(ctx, owner.ID); err != nil || len(values) != 0 {
		t.Fatalf("ListActiveSkillImports() before activation = %+v, %v", values, err)
	}
	if _, err := store.GetActiveSkillImportContent(ctx, owner.ID, string(skillID), 1); err == nil {
		t.Fatal("GetActiveSkillImportContent() returned an inactive Skill")
	}
	if values, err := store.ListActiveSkillImports(ctx, otherOwner.ID); err != nil || len(values) != 0 {
		t.Fatalf("ListActiveSkillImports() crossed owner boundary: %+v, %v", values, err)
	}

	activated, err := store.SetSkillImportEnabled(ctx, owner.ID, string(skillID), 1, true)
	if err != nil || !activated.Enabled || activated.Revision != 2 {
		t.Fatalf("SetSkillImportEnabled(true) = %+v, %v", activated, err)
	}
	if _, err := store.SetSkillImportEnabled(ctx, owner.ID, string(skillID), 1, false); err == nil {
		t.Fatal("SetSkillImportEnabled() accepted a stale revision")
	}
	active, err := store.ListActiveSkillImports(ctx, owner.ID)
	if err != nil || len(active) != 1 || active[0].ID != skillID || active[0].Digest != preview.ManifestSHA256 {
		t.Fatalf("ListActiveSkillImports() = %+v, %v", active, err)
	}
	content, err := store.GetActiveSkillImportContent(ctx, owner.ID, string(skillID), 1)
	if err != nil || content.OwnerID != owner.ID || content.SkillID != skillID || content.Version != 1 ||
		content.Digest != preview.ManifestSHA256 || !bytes.Equal(content.Ciphertext, version.Ciphertext) {
		t.Fatalf("GetActiveSkillImportContent() = %+v, %v", content, err)
	}

	replayed, replay, err := store.CommitSkillImport(ctx, skillimport.Confirmation{
		OwnerID: owner.ID, PreviewID: string(preview.ID), ManifestSHA256: preview.ManifestSHA256,
		IdempotencyKey: confirmKey,
	})
	if err != nil || !replay || replayed.ID != skillID || !replayed.Enabled || replayed.Revision != 2 {
		t.Fatalf("CommitSkillImport() replay after activation = %+v, replay=%t, err=%v", replayed, replay, err)
	}
	if _, _, err := store.CommitSkillImport(ctx, skillimport.Confirmation{
		OwnerID: owner.ID, PreviewID: string(preview.ID), ManifestSHA256: preview.ManifestSHA256,
		IdempotencyKey: "o3456789",
	}); err == nil {
		t.Fatal("CommitSkillImport() accepted a second confirmation key")
	}

	deactivated, err := store.SetSkillImportEnabled(ctx, owner.ID, string(skillID), activated.Revision, false)
	if err != nil || deactivated.Enabled || deactivated.Revision != 3 {
		t.Fatalf("SetSkillImportEnabled(false) = %+v, %v", deactivated, err)
	}
	if _, err := store.GetActiveSkillImportContent(ctx, owner.ID, string(skillID), 1); err == nil {
		t.Fatal("GetActiveSkillImportContent() returned a deactivated Skill")
	}
	var versions int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM personal_skill_versions WHERE owner_id=$1 AND skill_id=$2`,
		owner.ID, string(skillID)).Scan(&versions); err != nil || versions != 1 {
		t.Fatalf("immutable version count = %d, err=%v", versions, err)
	}
}

func TestPostgresSkillImportExpiryScrubsPreviewCiphertext(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createTestUser(t, store, 2, 4000, 8192)
	createdAt := time.Now().UTC().Add(-11 * time.Minute)
	preview := newSkillImportPreviewForStoreTest(t, owner.ID, "o4567890", []byte("# Expiring skill\n"), createdAt)
	created, _, err := store.CreateSkillImportPreview(ctx, preview)
	if err != nil || created.State != skillimport.PreviewPending {
		t.Fatalf("CreateSkillImportPreview(expired candidate) = %+v, %v", created, err)
	}
	expired, err := store.GetSkillImportPreview(ctx, owner.ID, string(preview.ID))
	if err != nil || expired.State != skillimport.PreviewExpired || len(expired.Ciphertext) != 0 {
		t.Fatalf("GetSkillImportPreview() did not scrub expired package: %+v, %v", expired, err)
	}
	if _, _, err := store.CommitSkillImport(ctx, skillimport.Confirmation{
		OwnerID: owner.ID, PreviewID: string(preview.ID), ManifestSHA256: preview.ManifestSHA256,
		IdempotencyKey: "o5678901",
	}); err == nil {
		t.Fatal("CommitSkillImport() accepted an expired preview")
	}
}

func newSkillImportPreviewForStoreTest(t *testing.T, ownerID, idempotencyKey string, content []byte, createdAt time.Time) skillimport.Preview {
	t.Helper()
	bundle, files, digest, total, err := skillimport.NormalizeBundle([]skillimport.FileInput{{Path: "SKILL.md", Content: content}})
	if err != nil || bundle.Name == "" {
		t.Fatalf("NormalizeBundle() = %+v, %v", bundle, err)
	}
	previewID, err := skillimport.NewPreviewID()
	if err != nil {
		t.Fatal(err)
	}
	createdAt = createdAt.UTC()
	return skillimport.Preview{
		ID: previewID, OwnerID: ownerID, IdempotencyKey: idempotencyKey, ManifestSHA256: digest,
		Files: files, FileCount: len(files), TotalBytes: total, Ciphertext: bytes.Repeat([]byte("p"), 48),
		State: skillimport.PreviewPending, ExpiresAt: createdAt.Add(skillimport.PreviewTTL), CreatedAt: createdAt, UpdatedAt: createdAt,
	}
}
