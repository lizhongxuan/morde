package skillimport

import (
	"strings"
	"testing"
	"time"
)

func TestSkillShareValidatesScopeVersionAndMembershipFence(t *testing.T) {
	now := time.Now().UTC()
	joined := now.Add(-time.Hour)
	ownerJoined := now.Add(-2 * time.Hour)
	value := Share{
		ID: "ss_1234567", OwnerID: "u1234567", SkillID: "si_1234567", SkillVersion: 2,
		Digest: strings.Repeat("a", 64), ProjectID: "j1234567", OwnerJoinedAt: &ownerJoined, MemberID: "u7654321",
		MemberJoinedAt: &joined, Name: "Release checks", Description: "Check a release",
		State: ShareActive, Revision: 1, IdempotencyKey: "o7654321", RequestDigest: make([]byte, 32),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := ValidateShare(value); err != nil {
		t.Fatalf("valid member Skill share rejected: %v", err)
	}
	invalid := value
	invalid.MemberJoinedAt = nil
	if err := ValidateShare(invalid); err == nil {
		t.Fatal("member share without a membership-generation fence was accepted")
	}
	invalid = value
	invalid.SkillVersion = 0
	if err := ValidateShare(invalid); err == nil {
		t.Fatal("share without an immutable version was accepted")
	}
	invalid = value
	invalid.ProjectID = "j1234568"
	invalid.MemberJoinedAt = nil
	invalid.MemberID = ""
	invalid.TargetMemberStillCurrent = true
	if err := ValidateShare(invalid); err == nil {
		t.Fatal("project-wide share with member availability state was accepted")
	}
}

func TestSkillShareCreateAndRevokeValidation(t *testing.T) {
	if err := ValidateShareCreate("u1234567", "si_1234567", 1, 3, "j1234567", "u7654321", "o1234567"); err != nil {
		t.Fatalf("valid share request rejected: %v", err)
	}
	if err := ValidateShareCreate("u1234567", "si_1234567", 1, 3, "j1234567", "u1234567", "o1234567"); err == nil {
		t.Fatal("sharing to the personal skill owner was accepted")
	}
	if err := ValidateShareRevoke("u1234567", "si_1234567", "ss_1234567", 1); err != nil {
		t.Fatalf("valid revocation rejected: %v", err)
	}
	if err := ValidateShareRevoke("u1234567", "si_1234567", "ss_1234567", 0); err == nil {
		t.Fatal("revocation without a revision fence was accepted")
	}
}
