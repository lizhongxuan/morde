package postgres

import (
	"testing"

	"morde/server/internal/app"
)

func TestValidCloudDSHSharedSkillReadCommitBindsGrantAndAudience(t *testing.T) {
	commit := app.CloudDSHSkillReadCommit{
		TaskID: "q1234567", OwnerID: "u1234567", AgentSessionID: "session-shared-skill",
		AuthorizationVersion: 2, CallID: "shared-skill-call", SkillID: "si_1234567", SkillVersion: "9",
		BundleVersion: "morde-project-shared-skill-v1", SkillSource: "project_share", SkillOwnerID: "u7654321",
		SkillImportVersion: 9, SkillDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		SkillShareID: "ss_1234567", ProjectID: "j1234567", InitiatorID: "u1234567",
		ContentSHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		OutputSHA256:  "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
	}
	commit.SourceRef = sharedSkillReadSourceRef(commit)
	commit.FingerprintSHA256 = cloudDSHSkillReadFingerprint(commit)
	if !validCloudDSHSkillReadCommit(commit) {
		t.Fatal("valid fixed project Skill grant commit was rejected")
	}
	for name, change := range map[string]func(*app.CloudDSHSkillReadCommit){
		"alias is not the grant": func(value *app.CloudDSHSkillReadCommit) { value.SkillShareID = "ss_7654321" },
		"owner changed":          func(value *app.CloudDSHSkillReadCommit) { value.SkillOwnerID = "u2468135" },
		"target changed":         func(value *app.CloudDSHSkillReadCommit) { value.InitiatorID = "u7654321" },
		"version changed":        func(value *app.CloudDSHSkillReadCommit) { value.SkillVersion = "8" },
		"digest changed": func(value *app.CloudDSHSkillReadCommit) {
			value.SkillDigest = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
		},
		"project changed": func(value *app.CloudDSHSkillReadCommit) { value.ProjectID = "j7654321" },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := commit
			change(&invalid)
			invalid.FingerprintSHA256 = cloudDSHSkillReadFingerprint(invalid)
			if validCloudDSHSkillReadCommit(invalid) {
				t.Fatal("mismatched shared Skill source identity was accepted")
			}
		})
	}
}
