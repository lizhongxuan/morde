package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/skillimport"
)

func TestPostgresPersonalSkillShareFixedVersionMembershipFencesAndRevocationRace(t *testing.T) {
	store, _ := newTemporaryStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	projectOwner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	skillOwner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	member := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	viewer := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	projectID := mustID(t, project.NewID)
	projectValue, err := project.New(projectID, projectOwner.ID, "Skill share", "personal skill access test")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.CreateProject(ctx, projectOwner.ID, projectValue, "skill-share-project-create"); err != nil {
		t.Fatalf("create skill share project: %v", err)
	}
	for _, userID := range []string{skillOwner.ID, member.ID} {
		if _, err := store.pool.Exec(ctx, `INSERT INTO project_members(project_id,user_id,role,version) VALUES ($1,$2,'member',1)`, projectID, userID); err != nil {
			t.Fatalf("add project member %s: %v", userID, err)
		}
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO project_members(project_id,user_id,role,version) VALUES ($1,$2,'viewer',1)`, projectID, viewer.ID); err != nil {
		t.Fatalf("add project viewer: %v", err)
	}
	conversationID := mustID(t, domain.NewConversationID)
	projectConversation, _, err := store.CreateProjectConversation(ctx, projectOwner.ID,
		conversation.Conversation{ID: conversationID, OwnerID: projectOwner.ID, ProjectID: projectID},
		testIdempotency(projectOwner.ID, "project_conversation.create", "skill-share-conversation"))
	if err != nil {
		t.Fatalf("create project conversation: %v", err)
	}
	submission := newTestTaskSubmission(t, projectOwner.ID, "", "skill-share-task-create", "read the shared project Skill")
	submission.Task.ProjectID, submission.Task.InitiatorID = projectID, member.ID
	submission.Task.ConversationID, submission.Task.ModelID = projectConversation.ID, "p1234567"
	submission.Task.ExecutionLocation = "server"
	submission.Task.Authorization.TokenID = testSessionTokenID(member.ID)
	submission.Message.ConversationID, submission.Message.ActorID = projectConversation.ID, member.ID
	submission.Idempotency = testIdempotency(member.ID, "task.submit", "skill-share-task-create")
	created, err := store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatalf("create project Task for member: %v", err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "skill-share-task-worker", time.Minute)
	if err != nil || !found || claimed.ID != created.Task.ID {
		t.Fatalf("claim project Task: found=%t task=%q err=%v", found, claimed.ID, err)
	}
	claimed.AgentSessionID = "session-skill-share-integration"
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET agent_session_id=$2 WHERE id=$1`, claimed.ID, claimed.AgentSessionID); err != nil {
		t.Fatalf("persist Task session: %v", err)
	}

	instanceID := ""
	if err := store.pool.QueryRow(ctx, `SELECT instance_id::text FROM service_identity WHERE singleton=true`).Scan(&instanceID); err != nil {
		t.Fatalf("read service instance ID: %v", err)
	}
	const skillID = "si_1234567"
	firstCiphertext := bytes.Repeat([]byte{0x11}, 40)
	firstDigest := sha256.Sum256([]byte("immutable Skill version one manifest"))
	secondCiphertext := bytes.Repeat([]byte{0x22}, 40)
	secondDigest := sha256.Sum256([]byte("immutable Skill version two manifest"))
	if err := store.WithTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO personal_skills
(service_instance_id,owner_id,skill_id,current_version,enabled,revision,name,description)
VALUES ($1::uuid,$2,$3,1,true,1,'Release check','Fixed version test')`, instanceID, skillOwner.ID, skillID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO personal_skill_versions
(service_instance_id,owner_id,skill_id,version,manifest_sha256,package_ciphertext,name,description)
VALUES ($1::uuid,$2,$3,1,$4,$5,'Release check','Fixed version test')`, instanceID, skillOwner.ID, skillID, firstDigest[:], firstCiphertext)
		return err
	}); err != nil {
		t.Fatalf("create fixed personal Skill version one: %v", err)
	}
	viewerShareID, err := skillimport.NewShareID()
	if err != nil {
		t.Fatal(err)
	}
	viewerRequestDigest := sha256.Sum256([]byte("viewer share request"))
	viewerNow := time.Now().UTC()
	if _, _, err := store.CreateSkillImportShare(ctx, skillimport.Share{
		ID: viewerShareID, OwnerID: skillOwner.ID, SkillID: skillID, SkillVersion: 1, ProjectID: projectID,
		MemberID: viewer.ID, State: skillimport.ShareActive, Revision: 1, IdempotencyKey: "o4234567",
		RequestDigest: viewerRequestDigest[:], CreatedAt: viewerNow, UpdatedAt: viewerNow,
	}, 1); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("viewer was accepted as a shared Skill recipient: %v", err)
	}

	createShare := func(version, expectedRevision int64, targetID, idem string) skillimport.Share {
		t.Helper()
		shareID, err := skillimport.NewShareID()
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte("share request " + idem))
		now := time.Now().UTC()
		created, replay, err := store.CreateSkillImportShare(ctx, skillimport.Share{
			ID: shareID, OwnerID: skillOwner.ID, SkillID: skillID, SkillVersion: version, ProjectID: projectID,
			MemberID: targetID, State: skillimport.ShareActive, Revision: 1, IdempotencyKey: idem,
			RequestDigest: digest[:], CreatedAt: now, UpdatedAt: now,
		}, expectedRevision)
		if err != nil || replay {
			t.Fatalf("create fixed skill share: share=%+v replay=%t err=%v", created, replay, err)
		}
		return created
	}
	firstShare := createShare(1, 1, member.ID, "o1234567")
	listed, err := store.ListSkillImportShares(ctx, skillOwner.ID, skillID)
	if err != nil || len(listed) != 1 || listed[0].ID != firstShare.ID || !listed[0].SkillEnabled {
		t.Fatalf("owner list of skill shares = %+v, %v", listed, err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE personal_skills SET enabled=false WHERE service_instance_id=$1::uuid AND owner_id=$2 AND skill_id=$3`, instanceID, skillOwner.ID, skillID); err != nil {
		t.Fatalf("disable shared Skill for availability check: %v", err)
	}
	listed, err = store.ListSkillImportShares(ctx, skillOwner.ID, skillID)
	if err != nil || len(listed) != 1 || listed[0].SkillEnabled {
		t.Fatalf("disabled Skill share availability = %+v, %v", listed, err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE personal_skills SET enabled=true WHERE service_instance_id=$1::uuid AND owner_id=$2 AND skill_id=$3`, instanceID, skillOwner.ID, skillID); err != nil {
		t.Fatalf("re-enable shared Skill after availability check: %v", err)
	}
	otherShares, err := store.ListSkillImportShares(ctx, member.ID, skillID)
	if err != nil || len(otherShares) != 0 {
		t.Fatalf("another project member saw owner-scoped shares: %+v, %v", otherShares, err)
	}
	active, err := store.ListSharedSkillImportsForTask(ctx, claimed.ID, projectOwner.ID, projectID, member.ID)
	if err != nil || len(active) != 1 || active[0].ID != firstShare.ID || active[0].SkillVersion != 1 || !active[0].SkillEnabled {
		t.Fatalf("list current member's fixed Skill grant = %+v, %v", active, err)
	}
	readShare, readContent, err := store.GetSharedSkillImportContentForTask(ctx, claimed.ID, projectOwner.ID, projectID, member.ID, string(firstShare.ID))
	if err != nil || readShare.SkillVersion != 1 || readContent.Digest != hex.EncodeToString(firstDigest[:]) ||
		!bytes.Equal(readContent.Ciphertext, firstCiphertext) {
		t.Fatalf("read exact shared Skill version one: share=%+v content=%+v err=%v", readShare, readContent, err)
	}

	if err := store.WithTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO personal_skill_versions
(service_instance_id,owner_id,skill_id,version,manifest_sha256,package_ciphertext,name,description)
VALUES ($1::uuid,$2,$3,2,$4,$5,'Release check v2','New fixed version')`, instanceID, skillOwner.ID, skillID, secondDigest[:], secondCiphertext); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE personal_skills SET current_version=2,revision=2,updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND skill_id=$3`, instanceID, skillOwner.ID, skillID)
		return err
	}); err != nil {
		t.Fatalf("advance personal Skill to version two: %v", err)
	}
	active, err = store.ListSharedSkillImportsForTask(ctx, claimed.ID, projectOwner.ID, projectID, member.ID)
	if err != nil || len(active) != 1 || active[0].ID != firstShare.ID || active[0].SkillVersion != 1 {
		t.Fatalf("Skill update changed the existing fixed-version grant: %+v, %v", active, err)
	}
	readShare, readContent, err = store.GetSharedSkillImportContentForTask(ctx, claimed.ID, projectOwner.ID, projectID, member.ID, string(firstShare.ID))
	if err != nil || readShare.SkillVersion != 1 || readContent.Digest != hex.EncodeToString(firstDigest[:]) ||
		!bytes.Equal(readContent.Ciphertext, firstCiphertext) {
		t.Fatalf("share moved to the newer Skill version: share=%+v content=%+v err=%v", readShare, readContent, err)
	}

	commit := app.CloudDSHSkillReadCommit{
		TaskID: claimed.ID, OwnerID: projectOwner.ID, AgentSessionID: claimed.AgentSessionID,
		AuthorizationVersion: claimed.Authorization.Version, CallID: "skill-share-commit-1", SkillID: skillID,
		SkillVersion: "1", BundleVersion: "morde-project-shared-skill-v1", SkillSource: "project_share",
		SkillOwnerID: skillOwner.ID, SkillImportVersion: 1, SkillDigest: hex.EncodeToString(firstDigest[:]),
		SkillShareID: string(firstShare.ID), ProjectID: projectID, InitiatorID: member.ID,
		ContentSHA256: "",
		OutputSHA256:  "",
	}
	contentHash, outputHash := sha256.Sum256([]byte("content")), sha256.Sum256([]byte("output"))
	commit.ContentSHA256, commit.OutputSHA256 = hex.EncodeToString(contentHash[:]), hex.EncodeToString(outputHash[:])
	commit.SourceRef = sharedSkillReadSourceRef(commit)
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateCloudDSHSharedSkillReadInTx(ctx, tx, instanceID, commit); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("authorize Task commit for pinned Skill version one: %v", err)
	}
	revokeResult := make(chan error, 1)
	go func() {
		_, err := store.RevokeSkillImportShare(ctx, skillOwner.ID, skillID, string(firstShare.ID), firstShare.Revision)
		revokeResult <- err
	}()
	select {
	case err := <-revokeResult:
		_ = tx.Rollback(ctx)
		t.Fatalf("revocation passed the Task commit lock before commit completed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit shared Skill authorization fence: %v", err)
	}
	select {
	case err := <-revokeResult:
		if err != nil {
			t.Fatalf("revoke grant after Task commit fence: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("share revocation did not proceed after Task commit released its row lock")
	}
	if err := store.WithTx(ctx, func(tx pgx.Tx) error {
		return validateCloudDSHSharedSkillReadInTx(ctx, tx, instanceID, commit)
	}); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("revoked share still authorized a later Task commit: %v", err)
	}

	secondShare := createShare(2, 2, member.ID, "o2234567")
	var oldMemberJoined time.Time
	if err := store.pool.QueryRow(ctx, `SELECT created_at FROM project_members WHERE project_id=$1 AND user_id=$2`, projectID, member.ID).Scan(&oldMemberJoined); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `DELETE FROM project_members WHERE project_id=$1 AND user_id=$2`, projectID, member.ID); err != nil {
		t.Fatal(err)
	}
	newMemberJoined := oldMemberJoined.Add(time.Second)
	if _, err := store.pool.Exec(ctx, `INSERT INTO project_members(project_id,user_id,role,version,created_at) VALUES ($1,$2,'member',2,$3)`,
		projectID, member.ID, newMemberJoined); err != nil {
		t.Fatal(err)
	}
	active, err = store.ListSharedSkillImportsForTask(ctx, claimed.ID, projectOwner.ID, projectID, member.ID)
	if err != nil || len(active) != 0 {
		t.Fatalf("remove-and-reinvite resurrected a member-scoped grant: %+v, %v", active, err)
	}
	if _, _, err := store.GetSharedSkillImportContentForTask(ctx, claimed.ID, projectOwner.ID, projectID, member.ID, string(secondShare.ID)); err == nil || domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("reinvited member read an old generation grant: %v", err)
	}

	projectWideShare := createShare(2, 2, "", "o3234567")
	var oldOwnerJoined time.Time
	if err := store.pool.QueryRow(ctx, `SELECT created_at FROM project_members WHERE project_id=$1 AND user_id=$2`, projectID, skillOwner.ID).Scan(&oldOwnerJoined); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `DELETE FROM project_members WHERE project_id=$1 AND user_id=$2`, projectID, skillOwner.ID); err != nil {
		t.Fatal(err)
	}
	newOwnerJoined := oldOwnerJoined.Add(time.Second)
	if _, err := store.pool.Exec(ctx, `INSERT INTO project_members(project_id,user_id,role,version,created_at) VALUES ($1,$2,'member',2,$3)`,
		projectID, skillOwner.ID, newOwnerJoined); err != nil {
		t.Fatal(err)
	}
	active, err = store.ListSharedSkillImportsForTask(ctx, claimed.ID, projectOwner.ID, projectID, member.ID)
	if err != nil || len(active) != 0 {
		t.Fatalf("remove-and-reinvite resurrected an owner-generation grant: %+v, %v (share %s)", active, err, projectWideShare.ID)
	}
}
