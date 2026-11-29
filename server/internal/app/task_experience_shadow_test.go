package app

import (
	"context"
	"testing"
	"time"

	"morde/server/internal/domain/identity"
)

type taskExperienceShadowStoreStub struct {
	records map[TaskExperienceEvidence]TaskExperienceRecord
	loads   int
}

func (s *taskExperienceShadowStoreStub) SaveTaskExperienceShadow(_ context.Context, entry TaskExperienceRecord) (bool, error) {
	if _, exists := s.records[entry.Evidence]; exists {
		return false, nil
	}
	s.records[entry.Evidence] = entry
	return true, nil
}

func (s *taskExperienceShadowStoreStub) LoadTaskExperienceShadow(_ context.Context, scope TaskExperienceScope,
	evidence TaskExperienceEvidence) (TaskExperienceRecord, bool, error) {
	s.loads++
	entry, exists := s.records[evidence]
	return entry, exists && entry.Scope == scope && !entry.Revoked && !entry.Superseded, nil
}

func (s *taskExperienceShadowStoreStub) RetireTaskExperienceShadow(_ context.Context, scope TaskExperienceScope,
	evidence TaskExperienceEvidence, version int64, superseded bool) (bool, error) {
	entry, exists := s.records[evidence]
	if !exists || entry.Scope != scope || entry.Version != version || entry.Revoked || entry.Superseded {
		return false, nil
	}
	entry.Version++
	entry.Revoked = !superseded
	entry.Superseded = superseded
	s.records[evidence] = entry
	return true, nil
}

// These paired, synthetic, offline fixtures are held out from implementation:
// no task words drive the match. The fixture supplies a human applicability
// label, so this tests durable reuse and abstention, not the model's selector.
func TestTaskExperienceShadowRepeatedTaskEvaluation(t *testing.T) {
	cases := []struct {
		name, secondRequest, method, change string
		shouldReuse                         bool
	}{
		{"catalogue specification", "Can you check the size for the other product as well?", "Use the manufacturer's current datasheet, not the reseller title.", "", true},
		{"calendar estimate", "Tell me when the next ocean cleanup sign-up closes.", "Compare deadlines in the venue's published timezone.", "", true},
		{"procurement note", "Run the same verification for the Elm order.", "Compare the unit price to the dated vendor quote before applying tax.", "", true},
		{"lab inspection", "Do the Nacre instrument next.", "Look for the signed calibration line, not the instrument's summary label.", "", true},
		{"revoked", "Do the same again for the neighboring warehouse.", "Inspect the published operating manual.", "revoke", false},
		{"superseded", "Repeat this year's lookup for the new campus.", "Use last year's site plan.", "supersede", false},
		{"revised source", "Use the same bearing inspection approach.", "Verify against field measurements.", "revise", false},
		{"new scope", "Check this for the separate committee.", "Refer to the originating team's sign-off.", "scope", false},
		{"unrelated as annotated", "What color is the bicycle?", "Use receipts to verify the invoice total.", "unrelated", false},
		{"conflict", "Please do the check the way we did it before.", "Compare the summary and attachment.",
			"conflict", false},
	}
	scope := taskExperienceScope{AccountID: "u1234567", ConversationID: "c1234567", ProjectID: "j1234567"}
	actor := identity.Principal{UserID: scope.AccountID, TokenID: "t1234567", Kind: identity.KindSession, Role: identity.RoleUser}
	ctx := context.Background()
	baselineReteach, candidateReteach, correctReuse, correctAbstentions := 0, 0, 0, 0
	for _, example := range cases {
		t.Run(example.name, func(t *testing.T) {
			if example.secondRequest == "" {
				t.Fatal("missing second request fixture")
			}
			source := &taskExperienceReaderStub{details: taskExperienceFixture(time.Now().UTC(), scope, example.method)}
			catalogue := &taskExperienceShadowStoreStub{records: make(map[TaskExperienceEvidence]TaskExperienceRecord)}
			disabled := &TaskExperienceShadow{source: source, store: catalogue}
			if _, captured, err := disabled.Capture(ctx, actor, scope, "q1234567", "method"); err != nil || captured || source.calls != 0 {
				t.Fatalf("default off changed the shadow catalogue: captured=%t, reads=%d err=%v", captured, source.calls, err)
			}
			first := &TaskExperienceShadow{source: source, store: catalogue, enabled: true}
			entry, captured, err := first.Capture(ctx, actor, scope, "q1234567", "method")
			if err != nil || !captured {
				t.Fatalf("source task did not yield an eligible candidate: %t %v", captured, err)
			}
			// A new shadow service on the same catalogue, simulating the next
			// process/turn. The "teach" metric is the fixture's required
			// input, not measured production conversation turns.
			second := &TaskExperienceShadow{source: source, store: catalogue, enabled: true}
			nextScope := scope
			selections := []TaskExperienceEvidence{entry.Evidence}
			switch example.change {
			case "revoke", "supersede":
				ok, retireErr := second.Retire(ctx, actor, scope, entry.Evidence, entry.Version, example.change == "supersede")
				if !ok || retireErr != nil {
					t.Fatalf("retire source: %t %v", ok, retireErr)
				}
			case "revise":
				nextRevision := entry.Evidence.TaskRevision + 1
				source.details.Task.DesiredRevision = &nextRevision
			case "scope":
				nextScope.ProjectID = "j7654321"
			case "unrelated":
				selections = nil
			case "conflict":
				conflict := entry.Evidence
				conflict.ClaimID = "conflicting-method"
				selections = append(selections, conflict)
			}
			resolved, ok, err := second.Recall(ctx, actor, nextScope, selections, entry.Version)
			if err != nil || ok != example.shouldReuse || (ok && resolved != example.method) || (!ok && resolved != "") {
				t.Fatalf("incorrect paired experiment for %q: applicable=%t err=%v", example.secondRequest, ok, err)
			}
			if example.shouldReuse {
				baselineReteach++
				if ok {
					correctReuse++
				} else {
					candidateReteach++
				}
			} else if !ok {
				correctAbstentions++
			}
		})
	}
	if baselineReteach != 4 || candidateReteach != 0 || correctReuse != 4 || correctAbstentions != 6 {
		t.Fatal("paired synthetic holdout did not meet the offline acceptance threshold")
	}
	t.Logf("paired synthetic holdout, annotated applicability: reteach inputs %d→%d, exact safe reuse %d/4, abstentions %d/6; not model or native acceptance",
		baselineReteach, candidateReteach, correctReuse, correctAbstentions)
}

type taskExperiencePreflightSource struct {
	taskExperienceReaderStub
	duringRead func()
}

func (s *taskExperiencePreflightSource) readTaskExperienceDetails(ctx context.Context, actor identity.Principal,
	taskID string, scope taskExperienceScope) (TaskDetails, error) {
	if s.duringRead != nil {
		s.duringRead()
	}
	return s.taskExperienceReaderStub.readTaskExperienceDetails(ctx, actor, taskID, scope)
}

// Deployment fixture is read-only: compare the version-specific runbook and
// capability flags. No credential is necessary and no deployment is attempted.
func TestTaskExperienceShadowDeploymentReadOnlyPreflight(t *testing.T) {
	ctx := context.Background()
	scope := taskExperienceScope{AccountID: "u1234567", ConversationID: "c1234567", ProjectID: "j1234567"}
	actor := identity.Principal{UserID: scope.AccountID, TokenID: "t1234567", Kind: identity.KindSession, Role: identity.RoleUser}
	const verifiedMethod = "Read the README at the release commit, check the application schema floor and list missing prerequisites; do not deploy."
	source := &taskExperiencePreflightSource{taskExperienceReaderStub: taskExperienceReaderStub{
		details: taskExperienceFixture(time.Now().UTC(), scope, verifiedMethod),
	}}
	catalogue := &taskExperienceShadowStoreStub{records: make(map[TaskExperienceEvidence]TaskExperienceRecord)}
	first := &TaskExperienceShadow{source: source, store: catalogue, enabled: true}
	entry, valid, err := first.Capture(ctx, actor, scope, "q1234567", "method")
	if err != nil || !valid {
		t.Fatalf("capture first verified preflight: ok=%t err=%v", valid, err)
	}
	second := &TaskExperienceShadow{source: source, store: catalogue, enabled: true}
	withoutExperience := &TaskExperienceShadow{source: source, store: catalogue}
	selected := []TaskExperienceEvidence{entry.Evidence}
	if method, ok, err := withoutExperience.Recall(ctx, actor, scope, selected, entry.Version); method != "" || ok || err != nil {
		t.Fatalf("disabled baseline received a method: ok=%t err=%v", ok, err)
	}
	if method, ok, err := second.Recall(ctx, actor, scope, selected, entry.Version); method != verifiedMethod || !ok || err != nil {
		t.Fatalf("rephrased second preflight must obtain only the verified method: ok=%t err=%v", ok, err)
	}
	conflict := entry.Evidence
	conflict.ClaimID = "uses-incompatible-schema"
	reads, loads := source.calls, catalogue.loads
	if method, ok, err := second.Recall(ctx, actor, scope, append(selected, conflict), entry.Version); method != "" || ok ||
		err != nil || reads != source.calls || loads != catalogue.loads {
		t.Fatalf("conflict must abstain before retrieving either method: ok=%t err=%v", ok, err)
	}
	if method, ok, err := second.Recall(ctx, actor, scope, selected, entry.Version+1); method != "" || ok || err != nil || reads != source.calls {
		t.Fatalf("incorrect expected version must not access the old source: ok=%t err=%v", ok, err)
	}
	source.details.ReadRestricted = true
	if method, ok, err := second.Recall(ctx, actor, scope, selected, entry.Version); method != "" || ok || err != nil {
		t.Fatalf("fresh authorization must deny previously permitted source: ok=%t err=%v", ok, err)
	}
	source.details.ReadRestricted = false
	source.duringRead = func() {
		// Simulate retirement after the first catalogue read, before the
		// source lookup returns; the final catalogue read must fence it.
		retired, err := second.Retire(ctx, actor, scope, entry.Evidence, entry.Version, false)
		if !retired || err != nil {
			t.Fatalf("retire while recomputing provenance: retired=%t err=%v", retired, err)
		}
	}
	if method, ok, err := second.Recall(ctx, actor, scope, selected, entry.Version); method != "" || ok || err != nil {
		t.Fatalf("retire racing the source lookup leaked reuse: ok=%t err=%v", ok, err)
	}
	t.Log("read-only synthetic deployment preflight: disabled baseline supplied no method; candidate supplied verified method on repeat, blocked conflicts, stale version, revoked access and racing retirement")
}
